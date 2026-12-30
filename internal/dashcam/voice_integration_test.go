//go:build integration

package dashcam

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/features"
	"github.com/karlo/fms-backend/internal/platform/authctx"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// voiceRouter mounts the routes as cmd/api does.
func voiceRouter(h *Handler) http.Handler {
	r := chi.NewRouter()
	r.Group(func(g chi.Router) { g.Use(features.NewHandler(h.pool).RequireFeature("dashcams")); h.VoiceRoutes(g) })
	return r
}

func voiceAPI(t *testing.T, h *Handler) func(c *auth.Claims, method, target, body string) *httptest.ResponseRecorder {
	r := voiceRouter(h)
	return func(c *auth.Claims, method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), c)))
		return w
	}
}

func planner(tenant int64, perms ...string) *auth.Claims {
	return &auth.Claims{TenantID: tenant, Role: auth.RoleOperator, FallbackRank: true, PlatformUserID: "rina", Features: []string{"dashcams"},
		TMS: &authctx.ProductAccess{Permissions: perms, Features: []string{"dispatch"}}}
}

func wantError(t *testing.T, w *httptest.ResponseRecorder, status int, code, field string) {
	t.Helper()
	var e struct{ Error, Code, Field string }
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	if w.Code != status || e.Code != code || e.Field != field || e.Error == "" {
		t.Errorf("got %d %s, want %d %s %q", w.Code, w.Body, status, code, field)
	}
}

func TestVoiceTemplatesIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := dbtest.Tenant(t, pool, "templates A"), dbtest.Tenant(t, pool, "templates B")
	do := voiceAPI(t, (&Handler{pool: pool}).WithNames(people{"rina": "Rina Planner"}))
	const path = "/v1/dashcam-voice-templates"
	rina, reader, foreign := planner(a, "dispatch.incident.followUp"), planner(a, "dispatch.incident.read"), planner(b, "dispatch.incident.followUp")

	w := do(rina, http.MethodPost, path, `{"text":"  Pak, mohon istirahat  "}`)
	var made VoiceTemplate
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || w.Code != http.StatusCreated || made.Text != "Pak, mohon istirahat" || *made.CreatedByName != "Rina Planner" || made.CreatedAt.IsZero() {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	wantError(t, do(rina, http.MethodPost, path, `{"text":"PAK, mohon istirahat"}`), http.StatusConflict, "TEMPLATE_DUPLICATE", "text")
	for _, body := range []string{`{"text":"  "}`, `{"text":"` + strings.Repeat("a", 121) + `"}`, `not json`} {
		wantError(t, do(rina, http.MethodPost, path, body), http.StatusBadRequest, "TEMPLATE_INVALID", "text")
	}
	if w := do(rina, http.MethodPost, path, `{"text":"`+strings.Repeat("é", 120)+`"}`); w.Code != http.StatusCreated {
		t.Errorf("120 characters: %d %s", w.Code, w.Body)
	}
	if w := do(foreign, http.MethodPost, path, `{"text":"Pak, mohon istirahat"}`); w.Code != http.StatusCreated {
		t.Errorf("the same text in another company: %d %s", w.Code, w.Body)
	}

	one := fmt.Sprintf("%s/%d", path, made.ID)
	wantError(t, do(reader, http.MethodPost, path, `{"text":"x"}`), http.StatusForbidden, "FORBIDDEN", "")
	wantError(t, do(reader, http.MethodDelete, one, ""), http.StatusForbidden, "FORBIDDEN", "")
	wantError(t, do(foreign, http.MethodDelete, one, ""), http.StatusNotFound, "TEMPLATE_NOT_FOUND", "")

	var l struct {
		Items []VoiceTemplate
		Total int
	}
	if w := do(reader, http.MethodGet, path, ""); json.Unmarshal(w.Body.Bytes(), &l) != nil || l.Total != 2 || len(l.Items) != 2 || l.Items[0].ID != made.ID {
		t.Errorf("list: %d %s", w.Code, w.Body)
	}
	if w := do(rina, http.MethodDelete, one, ""); w.Code != http.StatusNoContent {
		t.Errorf("delete: %d %s", w.Code, w.Body)
	}
	wantError(t, do(rina, http.MethodDelete, one, ""), http.StatusNotFound, "TEMPLATE_NOT_FOUND", "")

	noCamera := planner(a, "dispatch.incident.followUp")
	noCamera.Perms, noCamera.Features = []string{}, []string{}
	if w := do(noCamera, http.MethodGet, path, ""); w.Code != http.StatusForbidden {
		t.Errorf("a company without dashcams: %d", w.Code)
	}
}

func TestWhoReadsTemplatesAndHistoryIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a := newFleet(t, pool, "voice readers")
	cam := dbtest.QueryID(t, pool, a.tenant, `SELECT id FROM dashcams`)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	do := voiceAPI(t, &Handler{pool: pool, tel: telemetry.NewClient(closed.URL, "", time.Second)})
	fms := func(role string, all bool, perms ...string) *auth.Claims {
		return &auth.Claims{TenantID: a.tenant, Role: role, GrantsAll: all, Perms: perms, Features: []string{"dashcams"}}
	}
	admin := planner(a.tenant)
	admin.TMS.GrantsAll = true
	for name, c := range map[string]struct {
		who  *auth.Claims
		want int
	}{
		"driver":                      {planner(a.tenant, "shipment.read", "shipment.update", "order.read"), http.StatusForbidden},
		"office without the rights":   {planner(a.tenant, "order.read", "dispatch.read"), http.StatusForbidden},
		"sees incidents":              {planner(a.tenant, "dispatch.incident.read"), http.StatusOK},
		"follows up incidents":        {planner(a.tenant, "dispatch.incident.followUp"), http.StatusOK},
		"manages dashcams":            {fms(auth.RoleOperator, false, "dashcams.manage"), http.StatusOK},
		"FMS operator, may also talk": {fms(auth.RoleOperator, false, "vehicles.view"), http.StatusOK},
		"Administrator in TMS":        {admin, http.StatusOK},
		"Administrator in FMS":        {fms(auth.RoleAdmin, true), http.StatusOK},
		"Karlo staff":                 {fms(auth.RolePlatformAdmin, true), http.StatusOK},
	} {
		for _, path := range []string{"/v1/dashcam-voice-templates", fmt.Sprintf("/v1/dashcams/%d/commands", cam)} {
			w := do(c.who, http.MethodGet, path, "")
			if w.Code != c.want {
				t.Errorf("%s, %s: %d %s, want %d", name, path, w.Code, w.Body, c.want)
			}
			if c.want == http.StatusForbidden {
				wantError(t, w, c.want, "FORBIDDEN", "")
			}
		}
	}
}

func TestSpeakAndCallIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := newFleet(t, pool, "speak A"), newFleet(t, pool, "speak B")
	cam, foreignCam := dbtest.QueryID(t, pool, a.tenant, `SELECT id FROM dashcams`), dbtest.QueryID(t, pool, b.tenant, `SELECT id FROM dashcams`)
	online, down := true, false
	var got map[string]any
	var calledBy string
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "/v1/dashcams/" + a.device
		switch {
		case down:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.Method == http.MethodPost && r.URL.Path == base+"/text":
			got = nil
			_ = json.NewDecoder(r.Body).Decode(&got)
			_ = json.NewEncoder(w).Encode(map[string]bool{"sent": online, "offline": !online})
		case r.URL.Path == base+"/intercom":
			calledBy = r.URL.Query().Get("actor")
			_, _ = w.Write([]byte(`{"url":"https://camera.invalid/call"}`))
		case r.URL.Path == base+"/commands" && r.URL.Query().Get("limit") == "200":
			rows := []string{}
			for i := range 50 {
				rows = append(rows, fmt.Sprintf(`{"id":%d,"kind":"setting_values","actor":"fms:sop (1)","request":{"values":{"dms.phone.pre_record_s":8}},"outcome":"ok","error":null,"at":"2026-12-20T08:00:00Z"}`, 100-i))
			}
			rows = append(rows,
				fmt.Sprintf(`{"id":12,"kind":"text","actor":"staging:fms:Tono (company %d, u9)","request":{"content":"Pesan B","speak":true},"outcome":"ok","error":null,"at":"2026-12-20T07:30:00Z"}`, b.tenant),
				`{"id":11,"kind":"text","actor":"staging:fms:Siapa (u8)","request":{"content":"Pesan lama","speak":true},"outcome":"ok","error":null,"at":"2026-12-20T07:20:00Z"}`,
				fmt.Sprintf(`{"id":9,"kind":"text","actor":"staging:fms:Rina Planner (company %d, u1)","request":{"content":"Pak, istirahat","speak":true},"outcome":"failed","error":"camera busy","at":"2026-12-20T07:00:00Z"}`, a.tenant),
				fmt.Sprintf(`{"id":8,"kind":"intercom","actor":"fms:(company %d, 42)","outcome":"ok","error":null,"at":"2026-12-20T06:00:00Z"}`, a.tenant))
			_, _ = w.Write([]byte("[" + strings.Join(rows, ",") + "]"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tel.Close()
	h := (&Handler{pool: pool, tel: telemetry.NewClient(tel.URL, "", 5*time.Second)}).WithNames(people{"rina": "Rina Planner"})
	do := voiceAPI(t, h)
	rina, reader := planner(a.tenant, "dispatch.incident.followUp"), planner(a.tenant, "dispatch.incident.read")
	actor := fmt.Sprintf("fms:Rina Planner (company %d, rina)", a.tenant)
	path := func(id int64, what string) string { return fmt.Sprintf("/v1/dashcams/%d/%s", id, what) }

	if w := do(rina, http.MethodPost, path(cam, "speak"), `{"text":" Pak, istirahat "}`); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"sent":true,"offline":false,"command_id":null}` {
		t.Errorf("speak: %d %s", w.Code, w.Body)
	}
	if got["content"] != "Pak, istirahat" || got["speak"] != true || got["actor"] != actor {
		t.Errorf("sent to telemetry: %v", got)
	}
	online = false
	if w := do(rina, http.MethodPost, path(cam, "speak"), `{"text":"x"}`); strings.TrimSpace(w.Body.String()) != `{"sent":false,"offline":true,"command_id":null}` {
		t.Errorf("speak to an offline camera: %d %s", w.Code, w.Body)
	}
	if w := do(rina, http.MethodGet, path(cam, "intercom"), ""); strings.TrimSpace(w.Body.String()) != `{"url":"https://camera.invalid/call"}` || calledBy != actor {
		t.Errorf("intercom: %d %s, by %q", w.Code, w.Body, calledBy)
	}

	w := do(reader, http.MethodGet, path(cam, "commands"), "")
	want := `{"items":[` +
		`{"id":9,"kind":"text","text":"Pak, istirahat","speak":true,"at":"2026-12-20T07:00:00Z","outcome":"failed","error":"camera busy","actor_name":"Rina Planner"},` +
		`{"id":8,"kind":"intercom","text":null,"speak":null,"at":"2026-12-20T06:00:00Z","outcome":"ok","error":null,"actor_name":null}],"total":2,"commands_known":true}`
	if strings.TrimSpace(w.Body.String()) != want {
		t.Errorf("commands: %d %s\nwant %s", w.Code, w.Body, want)
	}
	dbtest.Exec(t, pool, b.tenant, `UPDATE dashcams SET vss_device_id = $1`, a.device)
	w = do(planner(b.tenant, "dispatch.incident.read"), http.MethodGet, path(foreignCam, "commands"), "")
	if !strings.HasSuffix(strings.TrimSpace(w.Body.String()), `"total":1,"commands_known":true}`) || !strings.Contains(w.Body.String(), "Pesan B") {
		t.Errorf("the other company of the camera: %d %s", w.Code, w.Body)
	}
	var l httpxList
	if w := do(reader, http.MethodGet, path(cam, "commands")+"?limit=1", ""); json.Unmarshal(w.Body.Bytes(), &l) != nil || l.Total != 1 || l.Items[0].ID != 9 {
		t.Errorf("one command: %s", w.Body)
	}

	console := &auth.Claims{TenantID: a.tenant, Role: auth.RoleOperator, Perms: []string{"vehicles.view"}, Features: []string{"dashcams"}}
	if w := do(console, http.MethodPost, path(cam, "speak"), `{"text":"x"}`); w.Code != http.StatusOK {
		t.Errorf("an FMS operator: %d %s", w.Code, w.Body)
	}
	wantError(t, do(reader, http.MethodPost, path(cam, "speak"), `{"text":"x"}`), http.StatusForbidden, "FORBIDDEN", "")
	wantError(t, do(reader, http.MethodGet, path(cam, "intercom"), ""), http.StatusForbidden, "FORBIDDEN", "")
	wantError(t, do(rina, http.MethodPost, path(cam, "speak"), `{"text":"`+strings.Repeat("a", 121)+`"}`), http.StatusBadRequest, "SPEAK_INVALID", "text")
	wantError(t, do(rina, http.MethodPost, path(foreignCam, "speak"), `{"text":"x"}`), http.StatusNotFound, "DASHCAM_NOT_FOUND", "")
	for _, what := range []string{"intercom", "commands"} {
		wantError(t, do(rina, http.MethodGet, path(foreignCam, what), ""), http.StatusNotFound, "DASHCAM_NOT_FOUND", "")
	}
	down = true
	wantError(t, do(rina, http.MethodPost, path(cam, "speak"), `{"text":"x"}`), http.StatusBadGateway, "TELEMETRY_UNAVAILABLE", "")
	wantError(t, do(rina, http.MethodGet, path(cam, "intercom"), ""), http.StatusBadGateway, "TELEMETRY_UNAVAILABLE", "")
	if w := do(rina, http.MethodGet, path(cam, "commands"), ""); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"items":[],"total":0,"commands_known":false}` {
		t.Errorf("history while telemetry is down: %d %s", w.Code, w.Body)
	}
}

func TestHistoryWithoutTelemetryKeepsTheRecordingsIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := newFleet(t, pool, "outage A"), newFleet(t, pool, "outage B")
	for i, status := range []string{"done", "failed", "expired", "playing", "delivering"} {
		dbtest.Exec(t, pool, a.tenant, `INSERT INTO dashcam_voice_messages (tenant_id, dashcam_id, vss_device_id, slot, status, created_by_name, created_at)
SELECT $1, id, $2, $3, $4, 'Rina', $5::timestamptz FROM dashcams`, a.tenant, a.device, 34+i%2, status, fmt.Sprintf("2026-12-20T0%d:30:00Z", 5+i))
	}
	dbtest.Exec(t, pool, b.tenant, `UPDATE dashcams SET vss_device_id = $1`, a.device)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for name, answer := range map[string]http.HandlerFunc{
		"down":     nil,
		"an error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"slow":     func(http.ResponseWriter, *http.Request) { time.Sleep(300 * time.Millisecond) },
		"no JSON":  func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
	} {
		t.Run(name, func(t *testing.T) {
			url := closed.URL
			if answer != nil {
				tel := httptest.NewServer(answer)
				defer tel.Close()
				url = tel.URL
			}
			do := voiceAPI(t, &Handler{pool: pool, tel: telemetry.NewClient(url, "", 100*time.Millisecond)})
			for tenant, want := range map[int64]string{a.tenant: "unknown unknown expired failed ok", b.tenant: ""} {
				cam := dbtest.QueryID(t, pool, tenant, `SELECT id FROM dashcams`)
				w := do(planner(tenant, "dispatch.incident.read"), http.MethodGet, fmt.Sprintf("/v1/dashcams/%d/commands", cam), "")
				var l CommandList
				if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil || w.Code != http.StatusOK || l.CommandsKnown {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				got := []string{}
				for _, c := range l.Items {
					got = append(got, c.Outcome)
				}
				if strings.Join(got, " ") != want {
					t.Errorf("outcomes %v, want %q", got, want)
				}
			}
		})
	}
}

func TestRecordedMessagesInTheHistoryIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := newFleet(t, pool, "history A"), newFleet(t, pool, "history B")
	dbtest.Exec(t, pool, b.tenant, `UPDATE dashcams SET vss_device_id = $1`, a.device)
	cam := dbtest.QueryID(t, pool, a.tenant, `SELECT id FROM dashcams`)
	camB := dbtest.QueryID(t, pool, b.tenant, `SELECT id FROM dashcams`)
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"id":1,"kind":"text","actor":"staging:fms:Rina (company %d, u1)","request":{"content":"Pak, istirahat","speak":true},"outcome":"ok","error":null,"at":"2026-12-20T07:00:00Z"}]`, a.tenant)
	}))
	defer tel.Close()
	do := voiceAPI(t, &Handler{pool: pool, tel: telemetry.NewClient(tel.URL, "", 5*time.Second)})
	add := func(tenant, dashcam int64, status, at string) {
		dbtest.Exec(t, pool, tenant, `INSERT INTO dashcam_voice_messages (tenant_id, dashcam_id, vss_device_id, slot, status, created_by_name, created_at)
VALUES ($1, $2, $3, 35, $4, 'Rina', $5::timestamptz)`, tenant, dashcam, a.device, status, at)
	}
	history := func(tenant, dashcam int64, query string) []CommandDTO {
		t.Helper()
		var l struct{ Items []CommandDTO }
		w := do(planner(tenant, "dispatch.incident.read"), http.MethodGet, fmt.Sprintf("/v1/dashcams/%d/commands%s", dashcam, query), "")
		if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return l.Items
	}

	for i, status := range []string{"done", "failed", "expired", "playing"} {
		add(a.tenant, cam, status, fmt.Sprintf("2026-12-20T0%d:30:00Z", 5+i))
	}
	got := []string{}
	for _, c := range history(a.tenant, cam, "") {
		got = append(got, c.Kind+" "+c.Outcome)
	}
	if want := "voice waiting,voice expired,text ok,voice failed,voice ok"; strings.Join(got, ",") != want {
		t.Errorf("history %v, want %s", got, want)
	}
	if l := history(b.tenant, camB, ""); len(l) != 0 {
		t.Errorf("the other company of the camera sees %v", l)
	}
	for i := range 50 {
		add(b.tenant, camB, "done", fmt.Sprintf("2026-12-21T00:%02d:00Z", i))
	}
	if l := history(b.tenant, camB, "?limit=100"); len(l) != 50 || l[0].At != "2026-12-21T00:49:00Z" {
		t.Errorf("50 messages: %d, first %+v", len(l), l[0])
	}
	if l := history(b.tenant, camB, "?limit=7"); len(l) != 7 {
		t.Errorf("limit 7: %d", len(l))
	}
}
