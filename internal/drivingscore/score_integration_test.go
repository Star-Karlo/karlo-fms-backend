//go:build integration

package drivingscore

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
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
)

type fleet struct {
	t      *testing.T
	pool   *db.Pool
	tenant int64
	now    time.Time
}

// Sunday noon: the day, the week and the month all began at different times.
func newFleet(t *testing.T) fleet {
	pool := dbtest.Open(t)
	return fleet{t, pool, dbtest.Tenant(t, pool, "driving score"), at(t, "2026-12-20 12:00:00")}
}

func (f fleet) driver(name string) int64 {
	return dbtest.QueryID(f.t, f.pool, f.tenant, `INSERT INTO employees (tenant_id, full_name, master_data_id) VALUES ($1, $2, $3) RETURNING id`,
		f.tenant, name, fmt.Sprintf("md-%d-%s", f.tenant, name))
}

func (f fleet) truck(plate string, driver *int64) int64 {
	return dbtest.QueryID(f.t, f.pool, f.tenant, `INSERT INTO vehicles (tenant_id, license_plate, current_driver_id, md_truck_type_id) VALUES ($1, $2, $3, $2) RETURNING id`,
		f.tenant, plate, driver)
}

func (f fleet) alerts(truck, driver int64, code string, times ...string) {
	for _, s := range times {
		dbtest.Exec(f.t, f.pool, f.tenant, `INSERT INTO alerts (tenant_id, vehicle_id, driver_id, alert_code, occurred_at) VALUES ($1, $2, $3, $4, $5)`,
			f.tenant, truck, driver, code, at(f.t, s))
	}
}

func (f fleet) get(query string) *httptest.ResponseRecorder {
	h := NewHandler(f.pool)
	h.now = func() time.Time { return f.now }
	r := chi.NewRouter()
	h.Routes(r)
	req := httptest.NewRequest(http.MethodGet, "/v1/driving-score"+query, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: f.tenant, Role: auth.RoleOperator, FallbackRank: true})))
	return w
}

func (f fleet) score(query string) Score {
	f.t.Helper()
	w := f.get(query)
	var s Score
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != http.StatusOK || len(s.Events) != 10 {
		f.t.Fatalf("%s: %d %s (%v)", query, w.Code, w.Body, err)
	}
	return s
}

func (s Score) event(key string) Event {
	for _, e := range s.Events {
		if e.Key == key {
			return e
		}
	}
	return Event{}
}

func (f fleet) want(query string, score float64, band string) Score {
	f.t.Helper()
	s := f.score(query)
	if s.Score == nil || *s.Score != score || *s.Band != band {
		got, _ := json.Marshal(s)
		f.t.Fatalf("%s: want %v %s, got %s", query, score, band, got)
	}
	return s
}

func TestScoreExampleIntegration(t *testing.T) {
	f := newFleet(t)
	ahmad := f.driver("Ahmad")
	a, b := f.truck("B 1 A", &ahmad), f.truck("B 2 B", nil)
	f.alerts(a, ahmad, "SOP_OVERSPEED", "2026-12-20 08:00:00", "2026-12-20 09:00:00")
	f.alerts(b, ahmad, "SOP_OVERSPEED", "2026-12-20 10:00:00") // on another truck, before the swap
	f.alerts(a, ahmad, "EXCEEDED_IDLE", "2026-12-20 08:30:00")
	f.alerts(a, ahmad, "DMS_EYE_CLOSED", "2026-12-20 11:00:00")
	f.alerts(a, ahmad, "DMS_FATIGUE", "2026-12-20 11:00:00") // the same moment of drowsiness
	f.alerts(a, ahmad, "SOP_OVERTIME_DRIVING", "2026-12-20 11:30:00")
	f.alerts(a, ahmad, "SOP_OFFLINE", "2026-12-20 11:40:00") // no SOP event type
	f.alerts(a, ahmad, "DMS_PHONE", "2026-12-19 23:59:59")   // yesterday
	dbtest.Exec(t, f.pool, f.tenant, `UPDATE alerts SET check_status = 'false_alert' WHERE alert_code = 'EXCEEDED_IDLE'`)

	q := fmt.Sprintf("?vehicle_id=%d", a)
	s := f.want(q, 92, "good")
	if *s.Deduction != 8 || s.Driver.ID != ahmad || s.Driver.Name != "Ahmad" || s.Driver.MasterDataID == nil || s.LicensePlate != "B 1 A" || s.Period != "daily" ||
		!s.From.Equal(at(t, "2026-12-20 00:00:00")) || !s.To.Equal(at(t, "2026-12-21 00:00:00")) || s.Daily != nil {
		t.Errorf("score %+v", s)
	}
	for key, want := range map[string]Event{
		"overspeed": {"overspeed", "Overspeed", "driving", true, true, 1, 3, 3},
		"idle":      {"idle", "Idle", "driving", true, true, 2, 1, 2},
		"drowsy":    {"drowsy", "Drowsiness / Microsleep", "dashcam", true, true, 3, 1, 3},
		"overtime":  {"overtime", "Overtime Driving", "driving", true, false, 1, 1, 0},
		"phone":     {"phone", "Menggunakan Telepon", "dashcam", true, true, 2, 0, 0},
	} {
		if got := s.event(key); got != want {
			t.Errorf("%s: %+v, want %+v", key, got, want)
		}
	}

	daily := f.want(q+"&days=7", 92, "good").Daily
	if len(daily) != 7 || daily[0] != (Day{"2026-12-14", 100, 0, 0}) || daily[5] != (Day{"2026-12-19", 98, 0, 1}) || daily[6] != (Day{"2026-12-20", 92, 5, 1}) {
		t.Errorf("daily %+v", daily)
	}
	if n := len(f.score(q + "&days=30").Daily); n != 30 {
		t.Errorf("30 days: %d rows", n)
	}

	// The truck gets another driver, who starts clean; the score stays with Ahmad.
	budi := f.driver("Budi")
	dbtest.Exec(t, f.pool, f.tenant, `UPDATE vehicles SET current_driver_id = CASE id WHEN $1 THEN $2::bigint ELSE $3::bigint END`, a, budi, ahmad)
	f.want(q, 100, "good")
	f.want(fmt.Sprintf("?vehicle_id=%d", b), 92, "good")
}

func TestScoreSettingsIntegration(t *testing.T) {
	f := newFleet(t)
	ahmad := f.driver("Ahmad")
	a, b := f.truck("wingbox", &ahmad), f.truck("tronton", nil)
	for _, truck := range []int64{a, b} {
		f.alerts(truck, ahmad, "DMS_PHONE", "2026-12-20 08:00:00")
	}
	f.alerts(a, ahmad, "DMS_SMOKING", "2026-12-20 09:00:00", "2026-12-14 09:00:00", "2026-12-13 09:00:00", "2026-12-01 09:00:00", "2026-11-30 09:00:00")
	set := func(sql string) { dbtest.Exec(t, f.pool, f.tenant, sql, f.tenant) }
	q := fmt.Sprintf("?vehicle_id=%d", a)
	f.want(q, 97, "good")

	// The two calls at one moment were one event; now only the one on the wingbox
	// counts, and out of scope is not off for the truck asked about.
	set(`INSERT INTO company_event_settings (tenant_id, event_key, weight, scope_truck_types) VALUES ($1, 'phone', 20, '{tronton}')`)
	if s := f.want(q, 79, "warning"); s.event("phone") != (Event{"phone", "Menggunakan Telepon", "dashcam", false, true, 20, 1, 20}) {
		t.Errorf("phone out of the truck's scope: %+v", s.event("phone"))
	}
	set(`UPDATE company_event_settings SET active = false WHERE tenant_id = $1`)
	if s := f.want(q, 99, "good"); s.event("phone") != (Event{"phone", "Menggunakan Telepon", "dashcam", false, true, 20, 0, 0}) {
		t.Errorf("phone switched off: %+v", s.event("phone"))
	}

	set(`UPDATE company_sop_settings SET score_period = 'weekly' WHERE tenant_id = $1`)
	f.want(q, 98, "good")
	set(`UPDATE company_sop_settings SET score_period = 'monthly' WHERE tenant_id = $1`)
	f.want(q, 96, "good")
	set(`INSERT INTO company_event_settings (tenant_id, event_key, weight) VALUES ($1, 'smoking', 60)`)
	f.want(q, 0, "bad")
}

func TestScoreRefusalsIntegration(t *testing.T) {
	f, other := newFleet(t), newFleet(t)
	truck, foreign := f.truck("B 1 X", nil), other.truck("B 1 X", nil)

	w := f.get(fmt.Sprintf("?vehicle_id=%d&days=7", truck))
	var s map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &s)
	for _, k := range []string{"driver", "score", "deduction", "band"} {
		if v, sent := s[k]; !sent || v != nil {
			t.Errorf("no driver: %s = %v (sent %v), want null", k, v, sent)
		}
	}
	if d, ok := s["daily"].([]any); !ok || len(d) != 0 {
		t.Errorf("no driver: daily = %v, want []", s["daily"])
	}

	for query, want := range map[string]struct {
		status      int
		code, field string
	}{
		fmt.Sprintf("?vehicle_id=%d&days=8", truck): {http.StatusBadRequest, "SCORE_INVALID_DAYS", "days"},
		"":                                     {http.StatusBadRequest, "INVALID_QUERY", "vehicle_id"},
		"?vehicle_id=x":                        {http.StatusBadRequest, "INVALID_QUERY", "vehicle_id"},
		fmt.Sprintf("?vehicle_id=%d", foreign): {http.StatusNotFound, "VEHICLE_NOT_FOUND", ""},
	} {
		w := f.get(query)
		var e struct{ Code, Field string }
		_ = json.Unmarshal(w.Body.Bytes(), &e)
		if w.Code != want.status || e.Code != want.code || e.Field != want.field {
			t.Errorf("%q: %d %s, want %+v", query, w.Code, w.Body, want)
		}
	}
}

func (f fleet) post(tenant int64, body string) (Score, int) {
	h := NewHandler(f.pool)
	h.now = func() time.Time { return f.now }
	r := chi.NewRouter()
	h.Routes(r)
	req := httptest.NewRequest(http.MethodPost, "/v1/driving-score", strings.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tenant, Role: auth.RoleOperator, FallbackRank: true})))
	var out Score
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out, w.Code
}

func TestScoreBelongsToTheDriverOfTheOrder(t *testing.T) {
	f := newFleet(t)
	paired, ofOrder := f.driver("Paired"), f.driver("Order")
	truck := f.truck("B 1 ORD", &paired)
	f.alerts(truck, paired, "SOP_OVERSPEED", "2026-12-20 07:00:00", "2026-12-20 09:00:00", "2026-12-20 09:02:00", "2026-12-20 10:00:00")
	body := func(driver, orderDriver string) string {
		return fmt.Sprintf(`{"vehicle_id":%d,"driver_master_data_id":"md-%d-%s","days":7,"orders":[{"vehicle_id":%d,"driver_master_data_id":"md-%d-%s","from":"2026-12-20T08:00:00+07:00"}]}`,
			truck, f.tenant, driver, truck, f.tenant, orderDriver)
	}
	names := func(s Score) string {
		out := ""
		for _, i := range s.Incidents {
			out += fmt.Sprintf("%s %s %v;", i.OccurredAt.In(f.now.Location()).Format("15:04"), *i.DriverName, i.Points > 0)
		}
		return out
	}

	got, code := f.post(f.tenant, body("Order", "Order"))
	if code != 200 || got.Driver == nil || got.Driver.ID != ofOrder || names(got) != "10:00 Order true;09:02 Order false;09:00 Order true;" {
		t.Fatalf("driver of the order: %d %+v %s", code, got.Driver, names(got))
	}
	if d := got.Daily[6]; d.Driving != 2 || d.Score != *got.Score {
		t.Fatalf("trend: %+v, score %v", d, *got.Score)
	}
	got, _ = f.post(f.tenant, body("Paired", "Order"))
	if names(got) != "07:00 Paired true;" {
		t.Fatalf("paired driver keeps only what came before the order: %s", names(got))
	}
	got, _ = f.post(f.tenant, body("Paired", "Unknown"))
	if names(got) != "07:00 Paired true;" {
		t.Fatalf("an unknown driver's alerts fell back to the paired one: %s", names(got))
	}
	if _, code = f.post(f.tenant, body("Unknown", "Order")); code != 404 {
		t.Fatalf("unknown driver: %d", code)
	}
	if _, code = f.post(dbtest.Tenant(t, f.pool, "other"), body("Order", "Order")); code != 404 {
		t.Fatalf("another company: %d", code)
	}
}

func TestScoreStaysWithTheDriverAfterTheOrderEnds(t *testing.T) {
	f := newFleet(t)
	f.driver("Budi")
	andi := f.driver("Andi")
	truck := f.truck("B 1 END", &andi)
	f.alerts(truck, andi, "SOP_OVERSPEED", "2026-12-20 07:00:00", "2026-12-20 08:00:00", "2026-12-20 09:00:00", "2026-12-20 10:00:00", "2026-12-20 11:00:00")
	other := newFleet(t)
	theirs := other.driver("Theirs")
	theirTruck := other.truck("B 2 END", &theirs)
	other.alerts(theirTruck, theirs, "SOP_OVERSPEED", "2026-12-20 09:00:00")

	order := func(truck int64, driver, from, to string) string {
		if to != "" {
			to = fmt.Sprintf(`,"to":"2026-12-20T%s:00+07:00"`, to)
		}
		return fmt.Sprintf(`{"vehicle_id":%d,"driver_master_data_id":"%s","from":"2026-12-20T%s:00+07:00"%s}`, truck, driver, from, to)
	}
	mdBudi, mdAndi, mdTheirs := fmt.Sprintf("md-%d-Budi", f.tenant), fmt.Sprintf("md-%d-Andi", f.tenant), fmt.Sprintf("md-%d-Theirs", other.tenant)
	post := func(driver string, orders ...string) (Score, int) {
		return f.post(f.tenant, fmt.Sprintf(`{"vehicle_id":%d,"driver_master_data_id":"%s","days":30,"orders":[%s]}`, truck, driver, strings.Join(orders, ",")))
	}
	running, ended := order(truck, mdBudi, "08:00", ""), order(truck, mdBudi, "08:00", "10:30")
	for name, c := range map[string]struct {
		driver string
		orders []string
		want   int
	}{
		"before the end":                    {mdBudi, []string{running}, 4},
		"after the end":                     {mdBudi, []string{ended}, 3},
		"the paired driver after the end":   {mdAndi, []string{ended}, 2},
		"no order":                          {mdAndi, nil, 5},
		"two orders of one truck":           {mdBudi, []string{order(truck, mdBudi, "08:00", "08:30"), order(truck, mdBudi, "09:30", "10:30")}, 2},
		"two orders at one time":            {mdBudi, []string{running, order(truck, mdAndi, "09:30", "")}, 2},
		"a truck of another company":        {mdBudi, []string{order(theirTruck, mdBudi, "08:00", "")}, 0},
		"a driver of another company drove": {mdBudi, []string{order(truck, mdTheirs, "08:00", "")}, 0},
	} {
		got, code := post(c.driver, c.orders...)
		if day := got.Daily; code != 200 || len(got.Incidents) != c.want || day[29].Driving != c.want {
			t.Errorf("%s: %d, %d incidents, want %d", name, code, len(got.Incidents), c.want)
		}
	}
	if got, _ := post(mdAndi, ended); len(got.VehicleIDs) != 1 || got.VehicleIDs[0] != truck {
		t.Errorf("trucks of the saved alerts: %v", got.VehicleIDs)
	}
	if _, code := post(mdTheirs, ended); code != 404 {
		t.Errorf("score of a driver of another company: %d", code)
	}
	if _, code := post(mdBudi, order(truck, mdBudi, "08:00", "07:00")); code != 400 {
		t.Errorf("an end before the start: %d", code)
	}

	dbtest.Exec(t, f.pool, f.tenant, `INSERT INTO alerts (tenant_id, vehicle_id, driver_id, alert_code, occurred_at)
		SELECT $1, $2, $3, 'SOP_OVERSPEED', $4::timestamptz - n * interval '30 seconds' FROM generate_series(1, 1200) n`, f.tenant, truck, andi, at(t, "2026-12-20 10:29:30"))
	many := make([]string, 5000)
	for i := range many {
		many[i] = order(truck, mdBudi, "00:00", "10:30")
	}
	began := time.Now()
	got, code := post(mdBudi, many...)
	if code != 200 || len(got.Incidents) != 1204 {
		t.Fatalf("1,200 more events, 5,000 orders: %d, %d incidents", code, len(got.Incidents))
	}
	t.Logf("1,200 events and 5,000 orders took %s", time.Since(began))
}

func TestTrendAndGroupsIntegration(t *testing.T) {
	f, other := newFleet(t), newFleet(t)
	ahmad, theirs := f.driver("Ahmad"), other.driver("Ahmad")
	truck, theirTruck := f.truck("B 1 TRD", &ahmad), other.truck("B 1 TRD", &theirs)
	other.alerts(theirTruck, theirs, "SOP_OVERSPEED", "2026-12-18 08:00:00", "2026-12-20 09:00:00")
	ask := func(f fleet, truck int64, driver string, days int) Score {
		t.Helper()
		got, code := f.post(f.tenant, fmt.Sprintf(`{"vehicle_id":%d,"driver_master_data_id":"%s","days":%d,"orders":[]}`, truck, driver, days))
		if code != http.StatusOK {
			t.Fatalf("%d", code)
		}
		return got
	}
	md := fmt.Sprintf("md-%d-Ahmad", f.tenant)

	got := ask(f, truck, md, 7)
	if *got.Trend != (Trend{100, TrendDay{100, "2026-12-20", 7}, TrendDay{100, "2026-12-20", 7}, 0, 0, 0}) || got.Groups[0] != (Group{Key: "driving"}) || got.Groups[1] != (Group{Key: "dashcam"}) {
		t.Errorf("no incident: %+v %+v", got.Trend, got.Groups)
	}

	f.alerts(truck, ahmad, "SOP_OVERSPEED", "2026-12-01 08:00:00", "2026-12-20 08:00:00", "2026-12-20 09:00:00")
	f.alerts(truck, ahmad, "DMS_PHONE", "2026-12-20 10:00:00")
	got = ask(f, truck, md, 7)
	speed, phone := got.event("overspeed"), got.event("phone")
	today := 100 - 2*speed.Weight - phone.Weight
	if *got.Trend != (Trend{oneDecimal((600 + today) / 7), TrendDay{today, "2026-12-20", 1}, TrendDay{100, "2026-12-19", 6}, oneDecimal((300+today)/4 - 100), 2, 1}) {
		t.Errorf("7 days: %+v", got.Trend)
	}
	if got.Groups[0] != (Group{"driving", 2, 2 * speed.Weight}) || got.Groups[1] != (Group{"dashcam", 1, phone.Weight}) || got.Groups[0].Points+got.Groups[1].Points != *got.Deduction {
		t.Errorf("groups %+v, deduction %v", got.Groups, *got.Deduction)
	}
	if got = ask(f, truck, md, 30); got.Trend.Driving != 3 || got.Trend.Highest != (TrendDay{100, "2026-12-19", 28}) || got.Groups[0].Count != 2 {
		t.Errorf("30 days: %+v, groups %+v", got.Trend, got.Groups)
	}
	if got = ask(other, theirTruck, fmt.Sprintf("md-%d-Ahmad", other.tenant), 7); got.Trend.Driving != 2 || got.Trend.Dashcam != 0 || got.Groups[0].Count != 1 {
		t.Errorf("the other company: %+v, groups %+v", got.Trend, got.Groups)
	}
	if s := f.score(fmt.Sprintf("?vehicle_id=%d", truck)); s.Trend != nil || len(s.Groups) != 2 {
		t.Errorf("without days: %+v", s)
	}
	if s := f.score(fmt.Sprintf("?vehicle_id=%d&days=7", f.truck("B 2 TRD", nil))); s.Trend != nil || len(s.Groups) != 2 {
		t.Errorf("without a driver: %+v", s)
	}
}
