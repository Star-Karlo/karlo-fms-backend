//go:build integration

package dashcam

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/features"
	"github.com/karlo/fms-backend/internal/platform/authctx"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/roles"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// The gates are mounted here as cmd/api mounts them.
func TestCameraReadsForTMSIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := newFleet(t, pool, "tms reads A"), newFleet(t, pool, "tms reads B")
	clip := a.clip(t, pool, nil, 1, "2026-12-01 08:00:00", "ready", nil, 1)
	foreignClip := b.clip(t, pool, nil, 1, "2026-12-01 08:00:00", "ready", nil, 1)
	cam := dbtest.QueryID(t, pool, a.tenant, `SELECT id FROM dashcams`)
	foreignCam := dbtest.QueryID(t, pool, b.tenant, `SELECT id FROM dashcams`)
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/dashcams" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`{"url":"https://camera.invalid/live"}`))
	}))
	defer tel.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_PROFILE", "")
	h := NewHandler(context.Background(), pool, telemetry.NewClient(tel.URL, "", 5*time.Second), "ap-southeast-3")

	r := chi.NewRouter()
	has := features.NewHandler(pool).RequireFeature("dashcams")
	role := roles.NewHandler(pool)
	r.Group(func(g chi.Router) {
		g.Use(has, role.RequireOrTMS("dashcams.manage", "dispatch.incident.read"))
		h.ReadRoutes(g)
	})
	r.Group(func(g chi.Router) { g.Use(has, role.Require("dashcams.manage")); h.Routes(g) })

	planner := func(features []string, perms ...string) *auth.Claims {
		return &auth.Claims{TenantID: a.tenant, Role: auth.RoleOperator, FallbackRank: true, Perms: []string{}, Features: features,
			TMS: &authctx.ProductAccess{Permissions: perms, Features: []string{"dispatch"}}}
	}
	reader := planner([]string{"dashcams"}, "dispatch.incident.read")
	console := &auth.Claims{TenantID: a.tenant, Role: auth.RoleManager, Perms: []string{"dashcams.manage"}, Features: []string{"dashcams"}}
	reads := []string{"/v1/dashcams", fmt.Sprintf("/v1/dashcams/%d/live?channel=1&stream=main", cam), "/v1/video-clips", fmt.Sprintf("/v1/video-clips/%d/url", clip)}

	for name, c := range map[string]struct {
		who            *auth.Claims
		method, target string
		want           int
	}{
		"another company's camera": {reader, http.MethodGet, fmt.Sprintf("/v1/dashcams/%d/live", foreignCam), http.StatusNotFound},
		"another company's clip":   {reader, http.MethodGet, fmt.Sprintf("/v1/video-clips/%d/url", foreignClip), http.StatusNotFound},
		"recordings":               {reader, http.MethodGet, fmt.Sprintf("/v1/dashcams/%d/videos", cam), http.StatusForbidden},
		"download":                 {reader, http.MethodPost, fmt.Sprintf("/v1/dashcams/%d/download", cam), http.StatusForbidden},
		"summary":                  {reader, http.MethodGet, "/v1/video-clips/summary?from=2026-12-01&to=2026-12-01", http.StatusForbidden},
		"delete":                   {reader, http.MethodDelete, fmt.Sprintf("/v1/video-clips/%d", clip), http.StatusForbidden},
		"console summary":          {console, http.MethodGet, "/v1/video-clips/summary?from=2026-12-01&to=2026-12-01", http.StatusOK},
	} {
		req := httptest.NewRequest(c.method, c.target, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), c.who)))
		if w.Code != c.want {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, c.want)
		}
	}
	for name, c := range map[string]struct {
		who  *auth.Claims
		want int
	}{
		"with the key":             {reader, http.StatusOK},
		"FMS console":              {console, http.StatusOK},
		"without the key":          {planner([]string{"dashcams"}, "dispatch.read"), http.StatusForbidden},
		"company without dashcams": {planner([]string{}, "dispatch.incident.read"), http.StatusForbidden},
	} {
		for _, target := range reads {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), c.who)))
			if w.Code != c.want {
				t.Errorf("%s, %s: %d %s, want %d", name, target, w.Code, w.Body, c.want)
			}
		}
	}
}

func TestClipsOfOneAlarmIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a := newFleet(t, pool, "alarm clips")
	s := func(v string) *string { return &v }
	road := a.clip(t, pool, s("A-1"), 1, "2026-12-01 08:00:00", "ready", nil, 1)
	a.clip(t, pool, s("A-1"), 2, "2026-12-01 08:00:00", "ready", nil, 2)
	a.clip(t, pool, s("A-2"), 1, "2026-12-01 09:00:00", "ready", nil, 3)
	dbtest.Exec(t, pool, a.tenant, `UPDATE video_clips SET clip_stop = clip_start + interval '12 seconds' WHERE id = $1`, road)
	h := &Handler{pool: pool}
	w := request(t, h, a.tenant, http.MethodGet, "/v1/video-clips?alarm_id=A-1&status=ready")
	var l httpxList
	if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil || l.Total != 2 || len(l.Items) != 2 {
		t.Fatalf("clips of A-1: %d %s", w.Code, w.Body)
	}
	for _, c := range l.Items {
		switch {
		case c.ID == road && (c.ClipStop == nil || *c.ClipStop != "2026-12-01T15:00:12+07:00" || *c.DurationS != 12):
			t.Errorf("road clip %+v", c)
		case c.ID != road && (c.ClipStop != nil || c.DurationS != nil):
			t.Errorf("a clip without a stored end: %+v", c)
		}
	}
	for target, field := range map[string]string{"?from=2026-12-01T00:00:00Z": "from", "?to=x": "to", "?vehicle_id=x": "vehicle_id"} {
		w := request(t, h, a.tenant, http.MethodGet, "/v1/video-clips"+target)
		var e struct{ Code, Field string }
		_ = json.Unmarshal(w.Body.Bytes(), &e)
		if w.Code != http.StatusBadRequest || e.Code != "INVALID_QUERY" || e.Field != field {
			t.Errorf("%s: %d %s", target, w.Code, w.Body)
		}
	}
}

func TestAlarmAlertKeepsSpeedAndAlarmIDIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a := newFleet(t, pool, "alarm alerts")
	speed := 64.0
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]telemetry.DashcamAlarm{
			{ID: 1, DeviceID: a.device, AlarmID: "A-1", Code: 116, OccurredAt: "2026-12-01T01:00:00Z", Speed: &speed},
			{ID: 2, DeviceID: a.device, Code: 116, OccurredAt: "2026-12-01T02:00:00Z"},
		})
	}))
	defer tel.Close()
	p := NewAlarmPoller(pool, telemetry.NewClient(tel.URL, "", 5*time.Second), nil)
	p.cursor = 0
	if err := p.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	type row struct {
		speed   *float64
		payload string
	}
	var got []row
	if err := db.Tx(context.Background(), pool, a.tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(context.Background(), `SELECT actual_value::float8, payload::text FROM alerts ORDER BY occurred_at`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.speed, &r.payload); err != nil {
				return err
			}
			got = append(got, r)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].speed == nil || *got[0].speed != 64 || got[0].payload != `{"alarm_id": "A-1"}` || got[1].speed != nil || got[1].payload != `{}` {
		t.Fatalf("alerts %+v", got)
	}
}

func TestCameraStateIsUnknownWithoutThePlatformIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a := newFleet(t, pool, "camera state")
	for name, c := range map[string]struct {
		answer        http.HandlerFunc
		online, known bool
	}{
		"online": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `[{"device_id":%q,"online":true}]`, a.device)
		}, true, true},
		"offline": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `[{"device_id":%q,"online":false}]`, a.device)
		}, false, true},
		"an error": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, false, false},
		"slow":     {func(http.ResponseWriter, *http.Request) { time.Sleep(300 * time.Millisecond) }, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			tel := httptest.NewServer(c.answer)
			defer tel.Close()
			w := request(t, &Handler{pool: pool, tel: telemetry.NewClient(tel.URL, "", 100*time.Millisecond)}, a.tenant, http.MethodGet, "/v1/dashcams")
			var l struct{ Items []DTO }
			if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil || w.Code != http.StatusOK || len(l.Items) != 1 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if got := l.Items[0]; got.Online != c.online || got.OnlineKnown != c.known {
				t.Errorf("online %v known %v, want %v %v", got.Online, got.OnlineKnown, c.online, c.known)
			}
		})
	}
}

func TestDownloadStatusIsOfTheOwnCompanyIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := newFleet(t, pool, "download A"), newFleet(t, pool, "download B")
	id := a.clip(t, pool, nil, 1, "2026-12-01 08:00:00", "pending", nil, 1)
	job := fmt.Sprintf("job-%d", id)
	dbtest.Exec(t, pool, a.tenant, `UPDATE video_clips SET job_id = $1 WHERE id = $2`, job, id)
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"status":"pending"}`)) }))
	defer tel.Close()
	h := &Handler{pool: pool, tel: telemetry.NewClient(tel.URL, "", 5*time.Second)}
	for tenant, want := range map[int64]int{a.tenant: http.StatusOK, b.tenant: http.StatusNotFound} {
		if w := request(t, h, tenant, http.MethodGet, "/v1/dashcams/downloads/"+job); w.Code != want {
			t.Errorf("got %d %s, want %d", w.Code, w.Body, want)
		}
	}
}
