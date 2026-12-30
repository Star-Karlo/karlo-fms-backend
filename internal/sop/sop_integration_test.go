//go:build integration

package sop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/authctx"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

type names map[string]string

func (n names) UserName(_ context.Context, id string) (string, error) {
	if v, ok := n[id]; ok {
		return v, nil
	}
	return "", errors.New("auth is down")
}

// fixture is one company's SOP endpoints.
type fixture struct {
	t      *testing.T
	pool   *db.Pool
	tenant int64
	h      *Handler
}

func newFixture(t *testing.T) fixture {
	pool := dbtest.Open(t)
	return fixture{t: t, pool: pool, tenant: dbtest.Tenant(t, pool, "sop"),
		h: NewHandler(pool, telemetry.NewClient("http://127.0.0.1:0", "", time.Second)).WithNames(names{"rina": "Rina Admin", "budi": "Budi Admin"})}
}

func (f fixture) fmsAdmin() *auth.Claims {
	return &auth.Claims{TenantID: f.tenant, Role: auth.RoleAdmin, PlatformUserID: "budi"}
}

// tms is a TMS user with the given keys and no FMS role of their own.
func (f fixture) tms(perms ...string) *auth.Claims {
	return &auth.Claims{TenantID: f.tenant, Role: auth.RoleOperator, FallbackRank: true, PlatformUserID: "rina",
		TMS: &authctx.ProductAccess{Permissions: perms, Features: []string{"dispatch", "order"}}}
}

func (f fixture) do(c *auth.Claims, method, body string, header ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.request(c, method, "/v1/company/sop", body, header...)
}

func (f fixture) request(c *auth.Claims, method, path, body string, header ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := chi.NewRouter()
	f.h.Routes(r)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), c)))
	return w
}

func (f fixture) get() (Settings, string, string) {
	f.t.Helper()
	w := f.do(f.fmsAdmin(), http.MethodGet, "")
	if w.Code != http.StatusOK {
		f.t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	return f.decode(w), w.Header().Get("ETag"), w.Body.String()
}

func (f fixture) decode(w *httptest.ResponseRecorder) Settings {
	f.t.Helper()
	var s Settings
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		f.t.Fatalf("%v: %s", err, w.Body)
	}
	return s
}

// save expects 200 and returns the answer.
func (f fixture) save(c *auth.Claims, body string, header ...string) Settings {
	f.t.Helper()
	w := f.do(c, http.MethodPut, body, header...)
	if w.Code != http.StatusOK {
		f.t.Fatalf("save %s: %d %s", body, w.Code, w.Body)
	}
	return f.decode(w)
}

func (f fixture) refused(w *httptest.ResponseRecorder, status int, code, field string) {
	f.t.Helper()
	var e struct{ Error, Code, Field string }
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	if w.Code != status || e.Code != code || e.Field != field || e.Error == "" {
		f.t.Fatalf("got %d %s, want %d %s %q", w.Code, w.Body, status, code, field)
	}
}

func (f fixture) tmsRules() bool {
	f.t.Helper()
	var on bool
	if err := db.Tx(context.Background(), f.pool, f.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT tms_rules_at IS NOT NULL FROM company_sop_settings WHERE tenant_id = $1`, f.tenant).Scan(&on)
	}); err != nil {
		f.t.Fatal(err)
	}
	return on
}

func TestReadIntegration(t *testing.T) {
	f := newFixture(t)
	s, tag, body := f.get()
	if s.UpdatedAt != nil || s.UpdatedByName != nil || !strings.Contains(body, `"updated_at":null`) || len(s.Events) != 10 {
		t.Fatalf("never saved: %s", body)
	}
	if s.FuelTheftMinL != 5 || s.DrivingLimitMin != 240 || s.RestResetMin != 30 || s.TempMaxC != 8 || s.ScorePeriod != "daily" ||
		s.Sensors != (Sensors{true, true, true, true}) || s.SpeedLimitKmh != 80 {
		t.Fatalf("defaults: %s", body)
	}
	w := f.do(f.tms(), http.MethodGet, "", "If-None-Match", tag)
	if w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != tag {
		t.Fatalf("unchanged: %d %q", w.Code, w.Body)
	}
	f.save(f.fmsAdmin(), `{"idle_min":20}`)
	if w := f.do(f.tms(), http.MethodGet, "", "If-None-Match", tag); w.Code != http.StatusOK {
		t.Fatalf("after a save: %d, want 200", w.Code)
	}
}

func TestPermissionsIntegration(t *testing.T) {
	f := newFixture(t)
	driving, sensor := f.tms(permDriving), f.tms(permSensor)
	operator := &auth.Claims{TenantID: f.tenant, Role: auth.RoleOperator}
	const events, theft = `{"events":[{"key":"phone","weight":4}]}`, `{"fuel_theft_min_l":10}`

	f.save(driving, events)
	f.save(sensor, theft)
	f.save(f.fmsAdmin(), `{"offline_min":45,"fuel_theft_min_l":12,"idle_min":10}`)
	for _, c := range []struct {
		who  *auth.Claims
		body string
	}{
		{driving, theft},
		{sensor, events},
		{driving, `{"idle_min":10,"sensors":{"door":false}}`},
		{f.tms(permDriving, permSensor), `{"offline_min":45}`},
		{f.tms(permDriving, permSensor), `{"custom_fuel_price":null}`},
		{f.tms("sop.driving.read"), events},
		{f.tms(), events},
		{f.tms(), `{}`},
		{operator, events},
		{operator, theft},
	} {
		f.refused(f.do(c.who, http.MethodPut, c.body), http.StatusForbidden, "SOP_FORBIDDEN", "")
	}

	// The fuel price has the permission of the price in TMS. Saving it changes
	// nothing else, the SOP stays off, and another company keeps its price.
	price, other := f.tms(permFuelPrice), newFixture(t)
	before, version, _ := f.get()
	after := f.save(price, `{"custom_fuel_price":9100}`, "If-Match", version)
	if after.FuelPricePerLitre != 9100 || after.SopEnabled != before.SopEnabled || after.SpeedLimitKmh != before.SpeedLimitKmh || f.tmsRules() {
		t.Errorf("after a fuel price save: %+v", after)
	}
	if s, _, _ := other.get(); s.CustomFuelPrice != nil {
		t.Errorf("another company got the price %v", *s.CustomFuelPrice)
	}
	for _, body := range []string{`{}`, theft, `{"custom_fuel_price":9100,"fuel_type":"dexlite"}`, `{"custom_fuel_price":9100,"idle_min":10}`} {
		f.refused(f.do(price, http.MethodPut, body), http.StatusForbidden, "SOP_FORBIDDEN", "")
	}
	f.refused(f.do(driving, http.MethodPut, `{"custom_fuel_price":9100}`), http.StatusForbidden, "SOP_FORBIDDEN", "")

	// An empty save would switch the SOP on, so it needs a right too.
	_, tag, _ := f.get()
	f.refused(f.do(f.tms(), http.MethodPut, `{}`, "If-Match", tag), http.StatusForbidden, "SOP_FORBIDDEN", "")
	if s, _, _ := f.get(); s.SopEnabled || f.tmsRules() {
		t.Fatal("a refused save switched the SOP on")
	}
}

func TestPartialSaveIntegration(t *testing.T) {
	f := newFixture(t)
	f.save(f.fmsAdmin(), `{"custom_fuel_price":9000,"events":[{"key":"stop","scope":{"groups":["g1"],"truck_types":["t1"]}}]}`)
	before, _, _ := f.get()
	after := f.save(f.fmsAdmin(), `{"speed_limit_kmh":65}`)
	want := before
	want.SpeedLimitKmh, want.UpdatedAt = 65, after.UpdatedAt
	if !reflect.DeepEqual(after, want) {
		t.Fatalf("only the speed limit should change\n got %+v\nwant %+v", after, want)
	}
	if after.UpdatedByName == nil || *after.UpdatedByName != "Budi Admin" {
		t.Fatalf("saved by %v", after.UpdatedByName)
	}

	// The console sends back everything it read.
	_, _, echo := f.get()
	again := f.save(f.fmsAdmin(), echo)
	again.UpdatedAt = after.UpdatedAt
	if !reflect.DeepEqual(again, after) {
		t.Fatalf("an echo changed something\n got %+v\nwant %+v", again, after)
	}

	if s := f.save(f.fmsAdmin(), `{"idle_min":7}`); s.CustomFuelPrice == nil || *s.CustomFuelPrice != 9000 {
		t.Fatalf("own price lost by a save without it: %v", s.CustomFuelPrice)
	}
	if s := f.save(f.fmsAdmin(), `{"custom_fuel_price":null}`); s.CustomFuelPrice != nil {
		t.Fatalf("null should follow the national price: %v", *s.CustomFuelPrice)
	}
	s := f.save(f.fmsAdmin(), `{"events":[{"key":"stop","scope":{"groups":["g2"]}}]}`)
	if e := find(t, s.Events, "stop"); fmt.Sprint(e.Scope) != "{[g2] [] []}" {
		t.Fatalf("scope %+v", e.Scope)
	}
	f.refused(f.do(f.fmsAdmin(), http.MethodPut, `{"events":[{"key":"stop","weight":101}]}`), http.StatusBadRequest, "SOP_INVALID_VALUE", "events.stop.weight")
}

func TestFirstTMSSaveIntegration(t *testing.T) {
	everything := func(f fixture) *auth.Claims {
		// A TMS company admin: FMS ranks a role that grants everything as admin.
		return &auth.Claims{TenantID: f.tenant, Role: auth.RoleAdmin, PlatformUserID: "rina",
			TMS: &authctx.ProductAccess{GrantsAll: true, Features: []string{"dispatch"}}}
	}
	for name, c := range map[string]struct {
		console     string // saved from the FMS console before
		who         func(fixture) *auth.Claims
		body        string
		speed, stop float64
		theft       float64
	}{
		"sensor page only":           {"", func(f fixture) *auth.Claims { return f.tms(permSensor) }, `{"sensors":{"door":false}}`, 50, 120, 5},
		"a sent limit is kept":       {"", func(f fixture) *auth.Claims { return f.tms(permDriving) }, `{"speed_limit_kmh":70}`, 70, 120, 5},
		"the SOP was on already":     {`{"sop_enabled":true}`, everything, `{"fuel_theft_min_l":10}`, 80, 300, 10},
		"a role that grants it all":  {"", everything, `{}`, 50, 120, 5},
		"the console set limits off": {`{"speed_limit_kmh":90}`, everything, `{}`, 50, 120, 5},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if c.console != "" {
				f.save(f.fmsAdmin(), c.console)
				if f.tmsRules() {
					t.Fatal("a console save must not switch the TMS rules on")
				}
			}
			start, tag, _ := f.get()
			if start.OverspeedMin != 30 {
				t.Fatalf("a company that only uses FMS starts at %d minutes, want 30", start.OverspeedMin)
			}
			s := f.save(c.who(f), c.body, "If-Match", tag)
			if !s.SopEnabled || !f.tmsRules() || s.OverspeedMin != 1 {
				t.Fatalf("not switched on: %+v", s)
			}
			if s.SpeedLimitKmh != c.speed || float64(s.StopMaxMin) != c.stop || s.FuelTheftMinL != c.theft {
				t.Fatalf("speed %v stop %v theft %v, want %v %v %v", s.SpeedLimitKmh, s.StopMaxMin, s.FuelTheftMinL, c.speed, c.stop, c.theft)
			}
			// A later save fills in nothing by itself.
			f.save(f.fmsAdmin(), `{"sop_enabled":false,"speed_limit_kmh":90,"overspeed_min":5}`)
			_, tag, _ = f.get()
			if s := f.save(c.who(f), `{}`, "If-Match", tag); s.SopEnabled || s.SpeedLimitKmh != 90 || s.OverspeedMin != 5 {
				t.Fatalf("a later save changed limits: %+v", s)
			}
		})
	}
}

func TestVersionsIntegration(t *testing.T) {
	f := newFixture(t)
	_, first, neverSaved := f.get()
	_ = f.save(f.tms(permDriving), `{"idle_min":11}`, "If-Match", first)

	stale := f.do(f.tms(permDriving), http.MethodPut, `{"idle_min":99}`, "If-Match", first)
	f.refused(stale, http.StatusPreconditionFailed, "SOP_VERSION_CONFLICT", "")
	if b := stale.Body.String(); !strings.Contains(b, "SOP changed by Rina Admin at ") || !strings.Contains(b, " WIB since you loaded it; reload the page") ||
		!strings.Contains(b, `"updated_by_name":"Rina Admin"`) || !strings.Contains(b, `"updated_at":"2`) {
		t.Fatalf("conflict body %s", b)
	}

	// The console sends no If-Match: the updated_at it loaded is its version.
	f.refused(f.do(f.fmsAdmin(), http.MethodPut, neverSaved), http.StatusPreconditionFailed, "SOP_VERSION_CONFLICT", "")
	_, _, console := f.get()
	saved := f.do(f.fmsAdmin(), http.MethodPut, console)
	if saved.Code != http.StatusOK {
		t.Fatalf("fresh console save: %d %s", saved.Code, saved.Body)
	}
	f.refused(f.do(f.fmsAdmin(), http.MethodPut, console), http.StatusPreconditionFailed, "SOP_VERSION_CONFLICT", "")
	f.save(f.fmsAdmin(), saved.Body.String()) // its own last answer is the current version
	f.save(f.fmsAdmin(), `{"idle_min":12}`)   // no version sent: not checked
	f.refused(f.do(f.fmsAdmin(), http.MethodPut, `{"updated_at":"yesterday"}`), http.StatusBadRequest, "SOP_INVALID_VALUE", "updated_at")
	if s, _, _ := f.get(); s.IdleMin != 12 {
		t.Fatalf("idle_min %d after refused saves, want 12", s.IdleMin)
	}

	// Two saves that loaded the same version: exactly one goes through.
	_, tag, _ := f.get()
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = f.do(f.tms(permDriving), http.MethodPut, fmt.Sprintf(`{"idle_min":%d}`, 20+i), "If-Match", tag).Code
		}()
	}
	wg.Wait()
	if codes[0]+codes[1] != http.StatusOK+http.StatusPreconditionFailed {
		t.Fatalf("codes %v, want one 200 and one 412", codes)
	}
}

func TestNameUnknownIntegration(t *testing.T) {
	f := newFixture(t)
	f.save(f.fmsAdmin(), `{"idle_min":9}`)
	f.h.WithNames(names{})
	s := f.save(f.fmsAdmin(), `{"idle_min":8}`)
	if s.IdleMin != 8 || s.UpdatedByName != nil || s.UpdatedAt == nil {
		t.Fatalf("saved %+v, want the change with no name", s)
	}
	if w := f.do(f.tms(permDriving), http.MethodPut, `{}`, "If-Match", `"1"`); !strings.Contains(w.Body.String(), "SOP changed at ") {
		t.Fatalf("conflict without a name: %s", w.Body)
	}
}

func TestEventSettingsAreIsolatedIntegration(t *testing.T) {
	a := newFixture(t)
	a.save(a.fmsAdmin(), `{"events":[{"key":"phone","active":false}]}`)
	other := dbtest.Tenant(t, a.pool, "sop other")
	var n int
	if err := db.Tx(context.Background(), a.pool, other, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM company_event_settings`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("another company sees %d rows (%v)", n, err)
	}
}
