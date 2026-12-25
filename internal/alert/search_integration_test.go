//go:build integration

package alert

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/store"
)

const (
	drivingKeys = `,"event_keys":["overspeed","harsh","stop","idle","overtime"]`
	dashcamKeys = `,"event_keys":["drowsy","phone","distraction","seatbelt","smoking"]`
)

// search asks for the alerts of each truck from its start on; rest is more JSON
// fields, with a leading comma. It fails unless every count adds up to total.
func (f fixture) search(starts map[int64]time.Time, rest string) SearchResult {
	f.t.Helper()
	var vs []SearchVehicle
	for id, from := range starts {
		v := SearchVehicle{VehicleID: id}
		if !from.IsZero() {
			v.From = from.Format(time.RFC3339Nano)
		}
		vs = append(vs, v)
	}
	list, _ := json.Marshal(vs)
	w := f.do(f.tms(), http.MethodPost, "/v1/alerts/search", `{"vehicles":`+string(list)+rest+`}`)
	var res SearchResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); w.Code != http.StatusOK || err != nil {
		f.t.Fatalf("search: %d %s", w.Code, w.Body)
	}
	var byKey, byVehicle int64
	for _, n := range res.ByEventKey {
		byKey += n
	}
	for _, v := range res.ByVehicle {
		byVehicle += v.Total
	}
	if byKey != res.Total || byVehicle != res.Total {
		f.t.Fatalf("total %d, by event %d, by vehicle %d", res.Total, byKey, byVehicle)
	}
	return res
}

func ids(items []DTO) string {
	out := []int64{}
	for _, a := range items {
		out = append(out, a.ID)
	}
	return fmt.Sprint(out)
}

func TestSearchCountsEachTruckFromItsOwnStart(t *testing.T) {
	f := newFixture(t)
	a, b := f.truck("B 1 A", "", "", nil), f.truck("B 2 B", "", "", nil)
	now := time.Now().Truncate(time.Second)
	startA, startB := now.Add(-48*time.Hour), now.Add(-time.Hour)
	f.alert(a, "SOP_OVERSPEED", startA.Add(-time.Second))
	atStart := f.alert(a, "SOP_OVERSPEED", startA)
	before := startB
	if m := httpx.Midnight(now); m.Before(before) {
		before = m
	}
	f.alert(b, "SOP_LONG_STOP", before.Add(-time.Second)) // inside truck A's window only
	stopB := f.alert(b, "SOP_LONG_STOP", startB.Add(time.Minute))
	f.alert(a, "OVERSPEED", now) // belongs to no event
	f.alert(f.truck("NOT ASKED", "", "", nil), "SOP_OVERSPEED", now)

	res := f.search(map[int64]time.Time{a: startA, b: startB}, "")
	if ids(res.Items) != ids([]DTO{{ID: stopB}, {ID: atStart}}) || res.Total != 2 || res.ByEventKey["overspeed"] != 1 || res.ByEventKey["stop"] != 1 {
		t.Fatalf("got %+v", res)
	}
	if v := res.ByVehicle; len(v) != 2 || v[0].VehicleID != a || v[0].LicensePlate != "B 1 A" || v[0].EventCounts["overspeed"] != 1 || v[1].VehicleID != b {
		t.Fatalf("by vehicle: %+v", v)
	}
}

func TestSearchSplitsByEventNotByDevice(t *testing.T) {
	f := newFixture(t)
	v := f.truck("B 3 C", "", "", nil)
	now := time.Now()
	harsh := f.id(`INSERT INTO alerts (tenant_id, vehicle_id, alert_code, device_source, occurred_at) VALUES ($1, $2, 'HARSH_BRAKING', 'camera', $3) RETURNING id`, v, now)
	phone := f.id(`INSERT INTO alerts (tenant_id, vehicle_id, alert_code, device_source, occurred_at, payload) VALUES ($1, $2, 'DMS_PHONE', 'camera', $3, '{"alarm_id":"A-1"}') RETURNING id`, v, now)
	start := map[int64]time.Time{v: now.Add(-time.Hour)}
	if res := f.search(start, drivingKeys); res.Total != 1 || res.Items[0].ID != harsh || *res.Items[0].EventKey != "harsh" {
		t.Fatalf("driving: %+v", res)
	}
	if res := f.search(start, dashcamKeys); res.Total != 1 || res.Items[0].ID != phone || *res.Items[0].AlarmID != "A-1" {
		t.Fatalf("dashcam: %+v", res)
	}
	f.event("phone", false, nil, nil, nil)
	w := f.do(f.tms(), http.MethodPost, "/v1/alerts/search", fmt.Sprintf(`{"vehicles":[{"vehicle_id":%d,"from":%q}]%s}`, v, now.Add(-time.Hour).Format(time.RFC3339), dashcamKeys))
	if got := w.Body.String(); got != `{"items":[],"total":0,"by_event_key":{},"by_vehicle":[]}`+"\n" {
		t.Fatalf("nothing found: %s", got)
	}
}

func TestSearchPagesDoNotOverlap(t *testing.T) {
	f := newFixture(t)
	v, out := f.truck("B 4 D", "g1", "", nil), f.truck("B 5 E", "g2", "", nil)
	at := time.Now().Add(-time.Minute)
	for range 25 {
		f.alert(v, "SOP_LONG_STOP", at) // one moment, so only the id orders them
		f.alert(out, "SOP_LONG_STOP", at)
	}
	f.event("stop", true, []string{"g1"}, nil, nil)
	seen, last := map[int64]bool{}, int64(math.MaxInt64)
	for _, off := range []int{0, 10, 20} {
		res := f.search(map[int64]time.Time{v: at, out: at}, fmt.Sprintf(`,"limit":10,"offset":%d`, off))
		if res.Total != 25 || len(res.ByVehicle) != 1 || len(res.Items) != min(10, 25-off) {
			t.Fatalf("offset %d: total %d, %d items, %+v", off, res.Total, len(res.Items), res.ByVehicle)
		}
		for _, a := range res.Items {
			if seen[a.ID] = true; a.ID >= last {
				t.Fatalf("offset %d: alert %d after %d, want newest first", off, a.ID, last)
			}
			last = a.ID
		}
	}
	if len(seen) != 25 {
		t.Fatalf("pages overlap: %d distinct alerts of 25", len(seen))
	}
}

func TestSearchIgnoresAnotherCompanysTruck(t *testing.T) {
	f, other := newFixture(t), newFixture(t)
	mine, theirs := f.truck("MINE", "", "", nil), other.truck("THEIRS", "", "", nil)
	now := time.Now()
	f.alert(mine, "DMS_PHONE", now)
	other.alert(theirs, "DMS_PHONE", now)
	start := now.Add(-time.Hour)
	if res := f.search(map[int64]time.Time{mine: start, theirs: start}, ""); res.Total != 1 || *res.Items[0].VehicleID != mine {
		t.Fatalf("got %+v", res)
	}

	body := fmt.Sprintf(`{"vehicles":[{"vehicle_id":%d,"from":%q}]}`, theirs, start.Format(time.RFC3339))
	target := fmt.Sprintf("/v1/alerts/search?account_id=%d", other.tenant)
	for role, want := range map[string]int64{"operator": 0, "platform_admin": 1} {
		c := f.tms()
		c.Role = role
		var res SearchResult
		w := f.do(c, http.MethodPost, target, body)
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Total != want {
			t.Fatalf("%s asking for another account: %d %s, want %d", role, w.Code, w.Body, want)
		}
	}
}

func TestSearchWithoutAStartCountsFromMidnight(t *testing.T) {
	f := newFixture(t)
	a, midnight := f.truck("B 3 C", "", "", nil), httpx.Midnight(time.Now())
	f.alert(a, "SOP_OVERSPEED", midnight.Add(-time.Second))
	first := f.alert(a, "SOP_OVERSPEED", midnight)
	if res := f.search(map[int64]time.Time{a: {}}, ""); ids(res.Items) != ids([]DTO{{ID: first}}) || res.Total != 1 {
		t.Fatalf("got %+v", res)
	}
}

func TestListPagesOfEventsAtTheSameSecond(t *testing.T) {
	f := newFixture(t)
	a, at := f.truck("B 4 D", "", "", nil), time.Now().Truncate(time.Second)
	for range 1200 {
		f.alert(a, "SOP_OVERSPEED", at)
	}
	seen := map[int64]bool{}
	err := db.Tx(t.Context(), f.pool, f.tenant, func(tx pgx.Tx) error {
		for off := int32(0); off < 1200; off += 500 {
			rows, err := store.New(tx).ListAlerts(t.Context(), store.ListAlertsParams{Lim: 500, Off: off})
			if err != nil {
				return err
			}
			for _, r := range rows {
				seen[r.ID] = true
			}
		}
		return nil
	})
	if err != nil || len(seen) != 1200 {
		t.Fatalf("%d different events, %v", len(seen), err)
	}
}

func TestSearchKeepsOpenAlertsOfAnEndedOrder(t *testing.T) {
	f := newFixture(t)
	a, midnight := f.truck("B 4 D", "", "", nil), httpx.Midnight(time.Now())
	ended, next := midnight.Add(-4*time.Hour), midnight.Add(10*time.Hour)
	mark := func(id int64, status, note string) {
		f.id(`UPDATE alerts SET check_status = $3, note = NULLIF($4, '') WHERE tenant_id = $1 AND id = $2 RETURNING id`, id, status, note)
	}
	f.alert(a, "SOP_OVERSPEED", ended.Add(-time.Second))
	evening := f.alert(a, "SOP_OVERSPEED", ended)
	onlyRead := f.alert(a, "SOP_OVERSPEED", midnight.Add(time.Hour))
	mark(onlyRead, "checked", " \n")
	for i, status := range []string{"followed_up", "false_alert", "checked"} {
		mark(f.alert(a, "SOP_OVERSPEED", midnight.Add(time.Duration(i+2)*time.Hour)), status, "Driver ditelepon")
	}
	handled := f.alert(a, "SOP_OVERSPEED", next)
	mark(handled, "followed_up", "Driver ditelepon")

	body := func(rest string) string {
		return fmt.Sprintf(`{"vehicles":[{"vehicle_id":%d,"from":%q%s}]}`, a, next.Format(time.RFC3339), rest)
	}
	period := func(from, to time.Time) string {
		return fmt.Sprintf(`,"order_periods":[{"from":%q,"to":%q}]`, from.Format(time.RFC3339), to.Format(time.RFC3339))
	}
	for name, c := range map[string]struct {
		rest string
		want []int64
	}{
		"ended order from yesterday": {period(ended, midnight.Add(-time.Hour)), []int64{handled, onlyRead, evening}},
		"only today":                 {"", []int64{handled, onlyRead}},
	} {
		w := f.do(f.tms(), http.MethodPost, "/v1/alerts/search", body(c.rest))
		var res SearchResult
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		got := []int64{}
		for _, i := range res.Items {
			got = append(got, i.ID)
			if i.FollowedUp != (i.ID == handled) {
				t.Errorf("%s: alert %d followed_up %v", name, i.ID, i.FollowedUp)
			}
		}
		if !slices.Equal(got, c.want) || res.Total != int64(len(c.want)) || res.ByEventKey["overspeed"] != res.Total {
			t.Errorf("%s: got %v (total %d), want %v", name, got, res.Total, c.want)
		}
	}
}

func TestSearchTellsAlertsOnAnOrderApart(t *testing.T) {
	f := newFixture(t)
	a, b, midnight := f.truck("B 5 E", "", "", nil), f.truck("B 6 F", "", "", nil), httpx.Midnight(time.Now())
	at := func(h int) time.Time { return midnight.Add(time.Duration(h) * time.Hour) }
	first := f.alert(a, "SOP_OVERSPEED", at(-4))
	atTheEnd := f.alert(a, "SOP_OVERSPEED", at(2))
	between := f.alert(a, "SOP_LONG_STOP", at(3))
	second := f.alert(a, "SOP_LONG_STOP", at(5))
	free := f.alert(b, "SOP_LONG_STOP", at(1))

	for want, ids := range map[string][]int64{
		``:                  {second, between, atTheEnd, free, first},
		`,"on_order":true`:  {second, first},
		`,"on_order":false`: {between, atTheEnd, free},
	} {
		w := f.do(f.tms(), http.MethodPost, "/v1/alerts/search", fmt.Sprintf(`{"vehicles":[{"vehicle_id":%d,"order_periods":[{"from":%q,"to":%q},{"from":%q}]},{"vehicle_id":%d}]%s}`,
			a, at(-4).Format(time.RFC3339), at(2).Format(time.RFC3339), at(4).Format(time.RFC3339), b, want))
		var res SearchResult
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		got := []int64{}
		for _, i := range res.Items {
			got = append(got, i.ID)
		}
		if !slices.Equal(got, ids) || res.Total != int64(len(ids)) {
			t.Errorf("%q: got %v (total %d), want %v", want, got, res.Total, ids)
		}
		if want == "" {
			if v := res.ByVehicle; fmt.Sprint(v[0].EventCounts, v[0].OnOrder, v[1].EventCounts, v[1].OnOrder) != "map[overspeed:2 stop:2] map[overspeed:1 stop:1] map[stop:1] map[]" {
				t.Errorf("counts: %+v", v)
			}
		}
	}
}
