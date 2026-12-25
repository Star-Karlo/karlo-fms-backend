package alert

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

func TestSearchRefusesBadBody(t *testing.T) {
	r := chi.NewRouter()
	NewHandler(nil, nil, 0).Routes(r) // no pool: a body that passes would panic
	const truck = `{"vehicle_id":1,"from":"2026-12-22T13:05:00Z"}`
	with := func(rest string) string { return `{"vehicles":[` + truck + `],` + rest + `}` }
	many := make([]string, searchMaxVehicles+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"vehicle_id":%d,"from":"2026-12-22T13:05:00Z"}`, i+1)
	}
	for _, c := range []struct{ name, body, field string }{
		{"not JSON", `{`, ""},
		{"unknown field", with(`"to":"2026-12-23T00:00:00Z"`), ""},
		{"no vehicles", `{}`, "vehicles"},
		{"empty vehicles", `{"vehicles":[]}`, "vehicles"},
		{"too many vehicles", `{"vehicles":[` + strings.Join(many, ",") + `]}`, "vehicles"},
		{"vehicle twice", `{"vehicles":[` + truck + `,` + truck + `]}`, "vehicles.1.vehicle_id"},
		{"no vehicle id", `{"vehicles":[{"from":"2026-12-22T13:05:00Z"}]}`, "vehicles.0.vehicle_id"},
		{"vehicle id as text", `{"vehicles":[{"vehicle_id":"1","from":"2026-12-22T13:05:00Z"}]}`, "vehicles.vehicle_id"},
		{"start without a timezone", `{"vehicles":[{"vehicle_id":1,"from":"2026-12-22T13:05:00"}]}`, "vehicles.0.from"},
		{"empty event keys", with(`"event_keys":[]`), "event_keys"},
		{"unknown event key", with(`"event_keys":["overspeed","speeding"]`), "event_keys"},
		{"limit 0", with(`"limit":0`), "limit"},
		{"limit 501", with(`"limit":501`), "limit"},
		{"negative offset", with(`"offset":-1`), "offset"},
		{"offset past what the database takes", with(`"offset":3000000000`), "offset"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/alerts/search", strings.NewReader(c.body)))
			var e struct{ Error, Code, Field string }
			_ = json.Unmarshal(w.Body.Bytes(), &e)
			if w.Code != http.StatusBadRequest || e.Code != "INVALID_BODY" || e.Field != c.field || e.Error == "" {
				t.Fatalf("got %d %s, want 400 INVALID_BODY %q", w.Code, w.Body, c.field)
			}
		})
	}
}

func TestSearchParams(t *testing.T) {
	one := []SearchVehicle{{VehicleID: 7, From: "2026-12-22T20:05:00+07:00"}}
	p, bad := SearchRequest{Vehicles: one}.params(time.Now())
	if bad != nil || p.Lim != 50 || p.Off != 0 || len(p.EventCodes) != 14 || p.Froms[0].Time.UTC().Hour() != 13 {
		t.Fatalf("defaults: %+v %v", p, bad)
	}
	p, bad = SearchRequest{Vehicles: one, EventKeys: []string{"stop", "harsh"}}.params(time.Now())
	if got := fmt.Sprint(p.EventCodes, p.EventKeys); bad != nil || got != "[HARSH_BRAKING HARSH_ACCEL SHARP_TURN SOP_LONG_STOP] [harsh harsh harsh stop]" {
		t.Fatalf("codes of two events: %s %v", got, bad)
	}
}

func TestSearchOpenFrom(t *testing.T) {
	now := time.Date(2026, 12, 26, 16, 59, 0, 0, time.UTC) // 23:59 WIB
	const yesterday, today = "2026-12-25T20:00:00+07:00", "2026-12-26T10:00:00+07:00"
	for name, c := range map[string]struct {
		from, open string
		now        time.Time
		want       string
	}{
		"nothing sent":                      {"", "", now, "2026-12-25T17:00:00Z"},
		"next order today":                  {today, "", now, "2026-12-25T17:00:00Z"},
		"ended order of yesterday evening":  {today, yesterday, now, "2026-12-25T13:00:00Z"},
		"order that runs since yesterday":   {yesterday, today, now, "2026-12-25T13:00:00Z"},
		"next order of yesterday, midnight": {today, "", now.Add(time.Minute), "2026-12-26T03:00:00Z"},
		"no order, midnight":                {"", "", now.Add(time.Minute), "2026-12-26T17:00:00Z"},
	} {
		var periods []SearchPeriod
		if c.open != "" {
			periods = []SearchPeriod{{From: c.open}}
		}
		p, bad := SearchRequest{Vehicles: []SearchVehicle{{VehicleID: 7, From: c.from, OrderPeriods: periods}}}.params(c.now)
		if got := p.OpenFroms[0].Time.UTC().Format(time.RFC3339); bad != nil || got != c.want {
			t.Errorf("%s: got %s %v, want %s", name, got, bad, c.want)
		}
	}
	for field, period := range map[string]SearchPeriod{
		"from": {From: "x"},
		"to":   {From: today, To: today},
	} {
		if _, bad := (SearchRequest{Vehicles: []SearchVehicle{{VehicleID: 7, OrderPeriods: []SearchPeriod{period}}}}).params(now); bad == nil || bad.Param != "vehicles.0.order_periods.0."+field {
			t.Errorf("a wrong %s: %+v", field, bad)
		}
	}
	if _, bad := (SearchRequest{Vehicles: []SearchVehicle{{VehicleID: 7, OrderPeriods: make([]SearchPeriod, 101)}}}).params(now); bad == nil {
		t.Error("101 periods were taken")
	}
}
