//go:build integration

package alert

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/coldstore"
	"github.com/karlo/fms-backend/internal/platform/authctx"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
)

type names map[string]string

func (n names) UserName(_ context.Context, id string) (string, error) {
	if v, ok := n[id]; ok {
		return v, nil
	}
	return "", errors.New("auth is down")
}

type fixture struct {
	t      *testing.T
	pool   *db.Pool
	tenant int64
	h      *Handler
}

func newFixture(t *testing.T) fixture {
	pool := dbtest.Open(t)
	return fixture{t: t, pool: pool, tenant: dbtest.Tenant(t, pool, "alerts"),
		h: NewHandler(pool, nil, 0).WithNames(names{"rina": "Rina Planner", "budi": "Budi Operator"})}
}

func (f fixture) id(sql string, args ...any) int64 {
	f.t.Helper()
	return dbtest.QueryID(f.t, f.pool, f.tenant, sql, append([]any{f.tenant}, args...)...)
}

// truck inserts a vehicle; group is a fleet group's master-data id, "" = none.
func (f fixture) truck(plate, group, truckType string, cargo []string) int64 {
	f.t.Helper()
	var gid *int64
	if group != "" {
		g := f.id(`INSERT INTO fleet_groups (tenant_id, name, master_data_id) VALUES ($1, $2, $3) RETURNING id`, plate, group)
		gid = &g
	}
	return f.id(`INSERT INTO vehicles (tenant_id, license_plate, fleet_group_id, md_truck_type_id, md_cargo_type_ids, master_data_id)
		VALUES ($1, $2, $3, NULLIF($4, ''), COALESCE($5, '{}'::text[]), $6) RETURNING id`,
		plate, gid, truckType, cargo, fmt.Sprintf("md-%d-%s", f.tenant, plate))
}

func (f fixture) alert(vehicle int64, code string, at time.Time) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO alerts (tenant_id, vehicle_id, alert_code, alert_name, occurred_at) VALUES ($1, $2, $3, $3, $4) RETURNING id`, vehicle, code, at)
}

func (f fixture) tms(perms ...string) *auth.Claims {
	return &auth.Claims{TenantID: f.tenant, Role: auth.RoleOperator, FallbackRank: true, PlatformUserID: "rina",
		TMS: &authctx.ProductAccess{Permissions: perms, Features: []string{"dispatch"}}}
}

// operator is an FMS console user, with a row in users.
func (f fixture) operator() *auth.Claims {
	uid := f.id(`INSERT INTO users (tenant_id, email, password_hash) VALUES ($1, $2, 'x') RETURNING id`, fmt.Sprintf("op-%d@test.invalid", f.tenant))
	return &auth.Claims{TenantID: f.tenant, Role: auth.RoleOperator, PlatformUserID: "budi",
		RegisteredClaims: jwt.RegisteredClaims{Subject: strconv.FormatInt(uid, 10)}}
}

func (f fixture) do(c *auth.Claims, method, target, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := chi.NewRouter()
	f.h.Routes(r)
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), c)))
	return w
}

// read answers a 200 GET into dst.
func (f fixture) read(target string, dst any) {
	f.t.Helper()
	w := f.do(f.tms(), http.MethodGet, target, "")
	if w.Code != http.StatusOK {
		f.t.Fatalf("%s: %d %s", target, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
		f.t.Fatal(err)
	}
}

func (f fixture) refused(w *httptest.ResponseRecorder, status int, code, field string) {
	f.t.Helper()
	var e struct{ Error, Code, Field string }
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	if w.Code != status || e.Code != code || e.Field != field || e.Error == "" {
		f.t.Fatalf("got %d %s, want %d %s %q", w.Code, w.Body, status, code, field)
	}
}

func (f fixture) event(key string, active bool, groups, types, cargo []string) {
	f.t.Helper()
	dbtest.Exec(f.t, f.pool, f.tenant, `INSERT INTO company_event_settings (tenant_id, event_key, active, scope_groups, scope_truck_types, scope_cargo_types)
		VALUES ($1, $2, $3, COALESCE($4, '{}'::text[]), COALESCE($5, '{}'::text[]), COALESCE($6, '{}'::text[]))
		ON CONFLICT (tenant_id, event_key) DO UPDATE SET active = EXCLUDED.active, scope_groups = EXCLUDED.scope_groups,
			scope_truck_types = EXCLUDED.scope_truck_types, scope_cargo_types = EXCLUDED.scope_cargo_types`, f.tenant, key, active, groups, types, cargo)
}

func TestSopFilterMatchesApplies(t *testing.T) {
	f := newFixture(t)
	trucks := []int64{
		f.truck("FULL", "g1", "t1", []string{"c1", "c2"}),
		f.truck("GROUP", "g2", "", nil),
		f.truck("BARE", "", "", nil),
	}
	now := time.Now()
	codes := []string{"SOP_LONG_STOP", "DMS_PHONE", "OVERSPEED"} // the last belongs to no event
	for _, v := range trucks {
		for _, c := range codes {
			f.alert(v, c, now.Add(-time.Minute))
		}
	}
	dbtest.Exec(t, f.pool, f.tenant, `INSERT INTO alerts (tenant_id, alert_code, occurred_at) VALUES ($1, 'SOP_LONG_STOP', now())`, f.tenant)
	all := map[int64]time.Time{}
	for _, v := range trucks {
		all[v] = now.Add(-time.Hour)
	}
	kept := func() map[string]bool {
		var l httpx.List[DTO]
		f.read("/v1/alerts?sop=1", &l)
		if l.Total != int64(len(l.Items)) {
			t.Fatalf("total %d with %d items", l.Total, len(l.Items))
		}
		out := map[string]bool{}
		for _, a := range l.Items {
			vid := int64(0)
			if a.VehicleID != nil {
				vid = *a.VehicleID
			}
			out[fmt.Sprint(vid, *a.AlertCode)] = true
		}
		return out
	}
	for _, active := range []bool{true, false} {
		for _, groups := range [][]string{nil, {"g1"}, {"g1", "g2"}} {
			for _, types := range [][]string{nil, {"t1"}, {"t2"}} {
				for _, cargo := range [][]string{nil, {"c2", "c9"}, {"c9"}} {
					f.event("stop", active, groups, types, cargo)
					got := kept()
					searched := map[string]bool{}
					for _, a := range f.search(all, "").Items {
						searched[fmt.Sprint(*a.VehicleID, *a.AlertCode)] = true
					}
					var events []sop.EventSetting
					var vehicles map[int64]sop.ScopeVehicle
					if err := db.Tx(context.Background(), f.pool, f.tenant, func(tx pgx.Tx) (err error) {
						events, vehicles, err = sop.LoadScope(context.Background(), tx, f.tenant, trucks)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					for _, v := range append([]int64{0}, trucks...) { // 0: an alert without a vehicle
						for _, c := range codes {
							if v == 0 && c != "SOP_LONG_STOP" {
								continue
							}
							key := sop.EventKey(&c)
							want := key != nil && sop.Applies(events, vehicles[v], *key)
							if got[fmt.Sprint(v, c)] != want {
								t.Errorf("active %v groups %v types %v cargo %v, truck %d %s: SQL %v, Applies %v", active, groups, types, cargo, v, c, !want, want)
							}
							if v != 0 && searched[fmt.Sprint(v, c)] != want { // a search names its trucks, so never finds truck 0
								t.Errorf("active %v groups %v types %v cargo %v, truck %d %s: search %v, Applies %v", active, groups, types, cargo, v, c, !want, want)
							}
						}
					}
				}
			}
		}
	}
}

func TestSopListAndSummaryIntegration(t *testing.T) {
	f := newFixture(t)
	in, out := f.truck("IN", "g1", "", nil), f.truck("OUT", "g2", "", nil)
	now := time.Now()
	for i := range 20 {
		f.alert(in, "SOP_LONG_STOP", now.Add(-time.Duration(i)*time.Minute))
	}
	for i := range 15 {
		f.alert(out, "SOP_LONG_STOP", now.Add(-time.Duration(i)*time.Minute)) // outside the scope
		f.alert(in, "DMS_PHONE", now.Add(-time.Duration(i)*time.Minute))      // switched off
	}
	f.event("stop", true, []string{"g1"}, nil, nil)
	f.event("phone", false, nil, nil, nil)

	seen := map[int64]bool{}
	for _, off := range []int{0, 10} {
		var l httpx.List[DTO]
		f.read(fmt.Sprintf("/v1/alerts?sop=1&limit=10&offset=%d", off), &l)
		if l.Total != 20 || len(l.Items) != 10 {
			t.Fatalf("offset %d: total %d, %d items, want 20 and 10", off, l.Total, len(l.Items))
		}
		for _, a := range l.Items {
			seen[a.ID] = true
			if *a.VehicleID != in || *a.EventKey != "stop" {
				t.Fatalf("kept %+v", a)
			}
		}
	}
	if len(seen) != 20 {
		t.Fatalf("pages overlap: %d distinct alerts", len(seen))
	}
	var all httpx.List[DTO]
	if f.read("/v1/alerts", &all); all.Total != 50 {
		t.Fatalf("without sop=1: %d, want all 50", all.Total)
	}

	from := "from=" + url.QueryEscape(now.Add(-time.Hour).Format(time.RFC3339))
	var s AlertSummary
	f.read("/v1/alerts/summary?sop=1&"+from, &s)
	if s.Total != 20 || len(s.Items) != 1 || s.ByEventKey["stop"] != 20 || len(s.ByEventKey) != 1 || s.Items[0].EventCounts["stop"] != 20 {
		t.Fatalf("summary with sop=1: %+v", s)
	}
	f.alert(in, "OVERSPEED", now)
	s = AlertSummary{}
	f.read("/v1/alerts/summary?"+from, &s)
	if s.Total != 51 || s.ByCode["OVERSPEED"] != 1 || s.ByEventKey["stop"] != 35 || s.ByEventKey["phone"] != 15 || len(s.ByEventKey) != 2 {
		t.Fatalf("summary: %+v", s)
	}
}

func TestBadQueryIntegration(t *testing.T) {
	f := newFixture(t)
	for target, field := range map[string]string{
		"/v1/alerts?vehicle_id=abc":                        "vehicle_id",
		"/v1/alerts?from=yesterday":                        "from",
		"/v1/alerts?to=12":                                 "to",
		"/v1/alerts?sop=yes":                               "sop",
		"/v1/alerts/summary":                               "from",
		"/v1/alerts/summary?from=x":                        "from",
		"/v1/alerts/summary?from=2026-12-02&to=2026-12-01": "from",
		"/v1/alerts/summary?from=2026-12-02&sop=2":         "sop",
	} {
		f.refused(f.do(f.tms(), http.MethodGet, target, ""), http.StatusBadRequest, "INVALID_QUERY", field)
	}
}

func TestFollowUpIntegration(t *testing.T) {
	f := newFixture(t)
	v := f.truck("B 1 T", "", "", nil)
	driver := f.id(`INSERT INTO employees (tenant_id, full_name) VALUES ($1, 'Ahmad') RETURNING id`)
	a := f.id(`INSERT INTO alerts (tenant_id, vehicle_id, driver_id, alert_code, occurred_at, payload)
		VALUES ($1, $2, $3, 'DMS_PHONE', now(), '{"alarm_id":"A-1"}') RETURNING id`, v, driver)
	path := fmt.Sprintf("/v1/alerts/%d/check", a)
	const body = `{"check_status":"followed_up","note":"called"}`
	planner := f.tms(PermFollowUp)

	check := func(c *auth.Claims, body string) DTO {
		t.Helper()
		w := f.do(c, http.MethodPatch, path, body)
		var d DTO
		if err := json.Unmarshal(w.Body.Bytes(), &d); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		return d
	}
	d := check(planner, body)
	if d.LicensePlate == nil || *d.LicensePlate != "B 1 T" || d.DriverName == nil || *d.DriverName != "Ahmad" || *d.AlarmID != "A-1" || *d.EventKey != "phone" {
		t.Fatalf("not the whole alert: %+v", d)
	}
	if d.CheckedBy != nil || d.CheckedByName == nil || *d.CheckedByName != "Rina Planner" || d.CheckedAt == nil {
		t.Fatalf("who: %+v", d)
	}
	if d := check(planner, `{"check_status":"unchecked"}`); d.CheckedByName != nil || d.CheckedBy != nil {
		t.Fatalf("unchecked keeps a person: %+v", d)
	}
	op := f.operator()
	if d := check(op, body); d.CheckedBy == nil || *d.CheckedByName != "Budi Operator" {
		t.Fatalf("console operator: %+v", d)
	}

	f.refused(f.do(f.tms("dispatch.incident.read"), http.MethodPatch, path, body), http.StatusForbidden, "FORBIDDEN", "")
	notEntitled := f.tms(PermFollowUp)
	notEntitled.TMS.Features = nil
	f.refused(f.do(notEntitled, http.MethodPatch, path, body), http.StatusForbidden, "FORBIDDEN", "")
	f.refused(f.do(planner, http.MethodPatch, path, `{"check_status":"done"}`), http.StatusBadRequest, "INVALID_CHECK_STATUS", "check_status")
	f.refused(f.do(planner, http.MethodPatch, path, `{`), http.StatusBadRequest, "INVALID_BODY", "")
	other := planner
	other.TenantID = dbtest.Tenant(t, f.pool, "alerts other")
	f.refused(f.do(other, http.MethodPatch, path, body), http.StatusNotFound, "ALERT_NOT_FOUND", "")
}

func TestTwoFollowUpsAtOnceIntegration(t *testing.T) {
	f := newFixture(t)
	v := f.truck("B 1 AA", "", "", nil)
	path := fmt.Sprintf("/v1/alerts/%d/check", f.alert(v, "DMS_PHONE", time.Now()))
	planner := f.tms(PermFollowUp)
	save := func(note, seen string) *httptest.ResponseRecorder {
		return f.do(planner, http.MethodPatch, path, fmt.Sprintf(`{"check_status":"followed_up","note":%q,"seen":{"checked_at":%s}}`, note, seen))
	}
	answers := make(chan *httptest.ResponseRecorder, 2)
	for _, note := range []string{"first", "second"} {
		go func() { answers <- save(note, "null") }()
	}
	kept, refused := <-answers, <-answers
	if kept.Code != http.StatusOK {
		kept, refused = refused, kept
	}
	if kept.Code != http.StatusOK || refused.Code != http.StatusConflict {
		t.Fatalf("two at once: %d and %d, want one 200 and one 409", kept.Code, refused.Code)
	}
	var won DTO
	var lost struct {
		Code  string
		Alert DTO
	}
	if err := errors.Join(json.Unmarshal(kept.Body.Bytes(), &won), json.Unmarshal(refused.Body.Bytes(), &lost)); err != nil {
		t.Fatal(err)
	}
	if lost.Code != "ALERT_CHANGED" || *lost.Alert.Note != *won.Note || !lost.Alert.CheckedAt.Equal(*won.CheckedAt) {
		t.Fatalf("refused with %+v, want the saved follow-up %+v", lost, won)
	}
	if w := save("again", `"`+lost.Alert.CheckedAt.Format(time.RFC3339Nano)+`"`); w.Code != http.StatusOK {
		t.Fatalf("save again after reading the first: %d %s", w.Code, w.Body)
	}
	if w := f.do(planner, http.MethodPatch, path, `{"check_status":"followed_up","note":"web"}`); w.Code != http.StatusOK {
		t.Fatalf("a caller without seen: %d", w.Code)
	}
	f.do(planner, http.MethodPatch, path, `{"check_status":"checked","note":""}`)
	if w := save("after a read mark", "null"); w.Code != http.StatusOK {
		t.Fatalf("an alert only marked as read: %d", w.Code)
	}
}

func TestMarkAllReadIntegration(t *testing.T) {
	f := newFixture(t)
	v := f.truck("B 2 T", "", "", nil)
	followed, done := f.alert(v, "DMS_PHONE", time.Now()), f.alert(v, "DMS_PHONE", time.Now())
	f.do(f.tms(PermFollowUp), http.MethodPatch, fmt.Sprintf("/v1/alerts/%d/check", followed), `{"check_status":"followed_up","note":"called"}`)
	f.do(f.tms(PermFollowUp), http.MethodPatch, fmt.Sprintf("/v1/alerts/%d/check", done), `{"check_status":"checked"}`)

	list := func() map[int64]DTO {
		var l httpx.List[DTO]
		f.read("/v1/alerts", &l)
		out := map[int64]DTO{}
		for _, a := range l.Items {
			out[a.ID] = a
		}
		return out
	}
	markAll := func(c *auth.Claims) {
		if w := f.do(c, http.MethodPost, "/v1/notifications/mark-all-read", ""); w.Code != http.StatusOK {
			t.Fatalf("mark all: %d %s", w.Code, w.Body)
		}
	}
	noNote, blankNote := f.alert(v, "DMS_PHONE", time.Now()), f.alert(v, "DMS_PHONE", time.Now())
	op := f.operator()
	f.do(op, http.MethodPatch, fmt.Sprintf("/v1/alerts/%d/check", noNote), `{"check_status":"followed_up"}`)
	f.do(op, http.MethodPatch, fmt.Sprintf("/v1/alerts/%d/check", blankNote), `{"check_status":"followed_up","note":" \n"}`)
	markAll(op)
	got := list()
	for _, id := range []int64{noNote, blankNote} {
		if a := got[id]; a.CheckStatus != "followed_up" || !a.FollowedUp {
			t.Fatalf("a follow-up without a note after mark all: %+v, want it still followed up", a)
		}
	}
	if a := got[done]; *a.CheckedByName != "Rina Planner" || a.CheckedBy != nil {
		t.Fatalf("already checked: %+v, want its person kept", a)
	}
	a := got[followed]
	if a.CheckStatus != "checked" || *a.CheckedByName != "Rina Planner" || a.CheckedBy != nil || a.Note == nil || *a.Note != "called" || !a.FollowedUp {
		t.Fatalf("marked read: %+v, want the follow-up of the planner", a)
	}

	next := f.alert(v, "DMS_PHONE", time.Now())
	op.PlatformUserID = "nobody"
	markAll(op)
	if a := list()[next]; a.CheckStatus != "checked" || a.CheckedByName != nil || a.FollowedUp {
		t.Fatalf("auth down: %+v, want checked without a name, not followed up", a)
	}
}

// coldS3 serves one archive object as an S3 bucket would.
func coldS3(t *testing.T, key string, rows ...string) *coldstore.Store {
	t.Helper()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(strings.Join(rows, "\n")))
	_ = zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%s</Key></Contents></ListBucketResult>`, key)
			return
		}
		_, _ = w.Write(gz.Bytes())
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL_S3", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_PROFILE", "")
	return coldstore.New(context.Background(), "ap-southeast-3", "archive-test")
}

func TestArchivedAlertsIntegration(t *testing.T) {
	f := newFixture(t)
	in, out := f.truck("COLD IN", "g1", "", nil), f.truck("COLD OUT", "g2", "", nil)
	f.event("phone", true, []string{"g1"}, nil, nil)
	at := time.Now().Add(-40 * 24 * time.Hour).UTC()
	row := func(id, vehicle int64, code, extra string) string {
		return fmt.Sprintf(`{"id":%d,"vehicle_id":%d,"alert_code":%q,"occurred_at":%q,"check_status":"unchecked"%s}`, id, vehicle, code, at.Format(time.RFC3339), extra)
	}
	f.h.cold = coldS3(t, coldstore.Key("alerts", f.tenant, at, 1),
		row(1, in, "DMS_PHONE", `,"payload":{"alarm_id":"A-9"},"checked_by_name":"Rina Planner"`),
		row(2, in, "DMS_PHONE", ``), // archived before these fields existed
		row(3, out, "DMS_PHONE", ``),
		row(4, in, "OVERSPEED", ``),
		row(5, in, "SOP_OVERSPEED", `,"payload":{"limit_kmh":60}`))
	f.h.alertDays = 30
	f.alert(in, "DMS_PHONE", time.Now()) // still in the database

	from := "from=" + url.QueryEscape(at.Add(-time.Hour).Format(time.RFC3339))
	var l httpx.List[DTO]
	f.read("/v1/alerts?"+from, &l)
	byID := map[int64]DTO{}
	for _, a := range l.Items {
		byID[a.ID] = a
	}
	if l.Total != 6 || *byID[1].AlarmID != "A-9" || *byID[1].CheckedByName != "Rina Planner" || *byID[5].LimitKmh != 60 {
		t.Fatalf("archived: total %d %+v", l.Total, byID)
	}
	if a := byID[2]; a.AlarmID != nil || a.CheckedByName != nil {
		t.Fatalf("older archive row: %+v", a)
	}
	if w := f.do(f.tms(), http.MethodGet, "/v1/alerts/1?occurred_at="+url.QueryEscape(at.Format(time.RFC3339)), ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"history":[]`) {
		t.Fatalf("archived alert: %d %s, want an empty history", w.Code, w.Body)
	}
	l = httpx.List[DTO]{}
	f.read("/v1/alerts?sop=1&"+from, &l)
	if l.Total != 4 { // the new one, 1, 2 and 5
		t.Fatalf("sop=1 across the archive: %d %+v", l.Total, l.Items)
	}
}

func TestAlertsOfOneDriverIntegration(t *testing.T) {
	f := newFixture(t)
	a, b := f.truck("B 1 DRV", "", "", nil), f.truck("B 2 DRV", "", "", nil)
	driver := f.id(`INSERT INTO employees (tenant_id, full_name) VALUES ($1, 'Ahmad') RETURNING id`)
	now := time.Now()
	first, second, other := f.alert(a, "SOP_OVERSPEED", now.Add(-time.Hour)), f.alert(b, "DMS_PHONE", now), f.alert(a, "SOP_OVERSPEED", now)
	dbtest.Exec(t, f.pool, f.tenant, `UPDATE alerts SET driver_id = $1 WHERE id <> $2`, driver, other)

	var l struct {
		Total int64
		Items []DTO
	}
	f.read(fmt.Sprintf("/v1/alerts?sop=1&driver_id=%d", driver), &l)
	if l.Total != 2 || len(l.Items) != 2 || l.Items[0].ID != second || l.Items[1].ID != first || *l.Items[0].DriverName != "Ahmad" {
		t.Fatalf("alerts of the driver: %+v", l)
	}
	f.refused(f.do(f.tms(), http.MethodGet, "/v1/alerts?driver_id=x", ""), http.StatusBadRequest, "INVALID_QUERY", "driver_id")
}
