//go:build integration

package docs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/karlo/fms-backend/internal/alert"
	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/controltower"
	"github.com/karlo/fms-backend/internal/customreport"
	"github.com/karlo/fms-backend/internal/dashcam"
	"github.com/karlo/fms-backend/internal/hangar"
	"github.com/karlo/fms-backend/internal/liveview"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/platformadmin"
	"github.com/karlo/fms-backend/internal/routing"
	"github.com/karlo/fms-backend/internal/scorecard"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// noCompanies makes the platform comparisons skip every account, so master data is never called.
type noCompanies struct{}

func (noCompanies) CompanyForTenant(context.Context, int64) (string, bool) { return "", false }

// The swagger marks these lists as never null, so an answer with nothing to list must say [].
func TestEmptyListsIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "empty lists")
	id := func(sql string, args ...any) int64 {
		t.Helper()
		return dbtest.QueryID(t, pool, tid, sql, append([]any{tid}, args...)...)
	}
	// dbtest.Tenant doesn't clear these tables; this runs before its cleanup.
	t.Cleanup(func() {
		for _, table := range []string{"driver_score_events", "report_definitions", "hangars"} {
			dbtest.Exec(t, pool, tid, `DELETE FROM `+table+` WHERE tenant_id = $1`, tid)
		}
	})

	imei := fmt.Sprintf("EMPTY-%d", tid)
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/live"):
			_, _ = fmt.Fprintf(w, `[{"imei":%q,"time":%q,"lat":-7,"lon":110,"speed":20}]`, imei, time.Now().UTC().Format(time.RFC3339))
		case strings.HasPrefix(r.URL.Path, "/v1/history"):
			_, _ = w.Write([]byte(`{"points":[]}`))
		default:
			_, _ = w.Write([]byte(`null`))
		}
	}))
	defer tel.Close()
	client := telemetry.NewClient(tel.URL, "", 5*time.Second)
	live := liveview.NewService(pool, client)

	tracker := id(`INSERT INTO trackers (tenant_id, imei) VALUES ($1, $2) RETURNING id`, imei)
	truck := id(`INSERT INTO vehicles (tenant_id, license_plate, tracker_id) VALUES ($1, 'B 1 EL', $2) RETURNING id`, tracker)
	camera := id(`INSERT INTO dashcams (tenant_id, vss_device_id, vehicle_id) VALUES ($1, $2, $3) RETURNING id`, imei+"-cam", truck)
	workshop := id(`INSERT INTO hangars (tenant_id, name, lat, lon) VALUES ($1, 'Workshop', -7, 110) RETURNING id`)
	alertID := id(`INSERT INTO alerts (tenant_id, alert_code, occurred_at) VALUES ($1, 'OVERSPEED', now() - interval '3 days') RETURNING id`)
	user := id(`INSERT INTO users (tenant_id, email, password_hash) VALUES ($1, $2, 'x') RETURNING id`, fmt.Sprintf("empty-%d@test.invalid", tid))
	driver := id(`INSERT INTO employees (tenant_id, full_name, role) VALUES ($1, 'Driver', 'driver') RETURNING id`)
	id(`INSERT INTO driver_score_events (tenant_id, driver_id, event_type, score, period) VALUES ($1, $2, 'overspeed', 0.01, date_trunc('month', now())) RETURNING id`, driver)
	id(`INSERT INTO report_definitions (tenant_id, user_id, name, spec) VALUES ($1, $2, 'Unreadable', '"not a spec"') RETURNING id`, user)

	r := chi.NewRouter()
	liveHandler := liveview.NewHandler(live).WithMatcher(routing.NewValhalla("http://unused.invalid"))
	liveHandler.Routes(r)
	liveHandler.ServiceRoutes(r)
	alert.NewHandler(pool, nil, 0).Routes(r)
	controltower.NewHandler(controltower.NewService(pool, live)).Routes(r)
	hangar.NewHandler(pool, live).WithRouter(routing.NewValhalla("http://unused.invalid")).Routes(r)
	scorecard.NewHandler(pool).Routes(r)
	dashcam.NewHandler(context.Background(), pool, client, "").Routes(r)
	customreport.NewHandler(customreport.NewService(pool, nil)).Routes(r)
	platformadmin.NewHandler(pool, live).WithResolver(noCompanies{}).WithMasterDataClient(&mdclient.Client{}).Routes(r)

	// "All accounts" joins the groups of every tenant, most of them empty.
	across, err := controltower.NewService(pool, live).GetAcross(context.Background(), &tid, time.Now().Add(-time.Hour), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"moving", "idle", "parking", "offline"} {
		if across.Groups[state] == nil {
			t.Errorf("all accounts: the %s group is null", state)
		}
	}

	const window = "from=2026-12-01T00:00:00Z&to=2026-12-01T03:00:00Z"
	for _, c := range []struct {
		path  string
		lists []string // keys that must hold []; none = the answer itself
	}{
		{"/v1/analytics/history", []string{"days", "vehicles"}},
		{fmt.Sprintf("/v1/alerts/%d", alertID), []string{"history"}},
		{fmt.Sprintf("/v1/vehicles/%d/fuel-trip?%s", truck, window), []string{"thefts", "refuels"}},
		{fmt.Sprintf("/v1/vehicles/%d/history?source=both&%s", truck, window), []string{"items"}},
		{fmt.Sprintf("/v1/devices/%s/history/snapped?%s", imei, window), []string{"geometry", "piece_starts"}},
		{fmt.Sprintf("/v1/hangars/%d/route?vehicle_id=%d", workshop, truck), []string{"geometry"}},
		{"/v1/driver-scorecard/cohorts", []string{"factors"}},
		{"/v1/control-tower", []string{"alerts"}},
		{fmt.Sprintf("/v1/dashcams/%d/videos?date=2026-12-01", camera), nil},
		{"/v1/reports/custom", []string{"sections"}},
		{"/v1/platform/trackers/diff", []string{"rows"}},
		{"/v1/platform/trackers/history-diff", []string{"conflicts"}},
	} {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tid, Role: auth.RolePlatformAdmin,
			RegisteredClaims: jwt.RegisteredClaims{Subject: strconv.FormatInt(user, 10)}})))
		body := strings.TrimSpace(w.Body.String())
		if w.Code != http.StatusOK || !json.Valid([]byte(body)) {
			t.Errorf("%s: %d %s", c.path, w.Code, body)
			continue
		}
		if c.lists == nil && body != "[]" {
			t.Errorf("%s: %s, want []", c.path, body)
		}
		for _, key := range c.lists {
			if !strings.Contains(body, fmt.Sprintf("%q:[]", key)) {
				t.Errorf("%s: %q is not []: %s", c.path, key, body)
			}
		}
	}
}
