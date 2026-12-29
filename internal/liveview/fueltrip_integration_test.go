//go:build integration

package liveview

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

var fuelStart = time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)

// fuelTrack is a drive at 50 %, a stop where the tank falls to 42 % in five
// minutes, a drive at 42 %, a fill to 80 % and a drive on.
func fuelTrack() []map[string]any {
	var out []map[string]any
	at, lon := fuelStart, 110.0
	add := func(n int, step time.Duration, ignition bool, speed, level float64) {
		for range n {
			at = at.Add(step)
			lon += step.Hours() * speed / 110
			out = append(out, map[string]any{"imei": "x", "time": at.Format(time.RFC3339), "lat": -7.0, "lon": lon,
				"speed": speed, "ignition": ignition, "metadata": map[string]any{"Fuel Level (CAN)": level}})
		}
	}
	add(15, time.Minute, true, 40, 50)
	add(2, time.Minute, false, 0, 50)
	add(1, 5*time.Minute, false, 0, 42)
	add(1, time.Minute, false, 0, 42)
	add(20, time.Minute, true, 40, 42)
	add(5, time.Minute, true, 0, 80)
	add(20, time.Minute, true, 40, 80)
	return out
}

func TestFuelTripIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "fuel trip")
	other := dbtest.Tenant(t, pool, "fuel trip other")
	tracked, bare, foreign := truck(t, pool, tid, 1, "active", true), truck(t, pool, tid, 2, "active", false), truck(t, pool, other, 1, "active", true)
	dbtest.Exec(t, pool, tid, `UPDATE vehicles SET fuel_tank_liters = 100 WHERE id = $1`, tracked)

	points := fuelTrack()
	var calls atomic.Int32
	down := false
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if down {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"points": points})
	}))
	defer tel.Close()
	h := NewHandler(NewService(pool, telemetry.NewClient(tel.URL, "", 5*time.Second).WithHotDays(10000)))
	r := chi.NewRouter()
	h.Routes(r)
	h.IntegrationRoutes(r)
	window := "?from=" + fuelStart.Format("2006-01-02T15:04:05Z") + "&to=" + fuelStart.Add(3*time.Hour).Format("2006-01-02T15:04:05Z")
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tid, Role: auth.RoleOperator})))
		return w
	}
	// Both routes: by id for the console, by plate for outside systems.
	both := func(id int64, n int, query string, check func(route string, w *httptest.ResponseRecorder)) {
		check("by id", get(fmt.Sprintf("/v1/vehicles/%d/fuel-trip%s", id, query)))
		check("by plate", get(fmt.Sprintf("/v1/vehicles/by-plate/B%d%dT/fuel-trip%s", tid, n, query)))
	}
	ok := func(route string, w *httptest.ResponseRecorder) FuelTrip {
		t.Helper()
		var f FuelTrip
		if err := json.Unmarshal(w.Body.Bytes(), &f); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %s", route, w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), `"thefts":[`) || !strings.Contains(w.Body.String(), `"refuels":[`) {
			t.Fatalf("%s: a list is null: %s", route, w.Body)
		}
		return f
	}
	refused := func(status int, code, field string) func(string, *httptest.ResponseRecorder) {
		return func(route string, w *httptest.ResponseRecorder) {
			t.Helper()
			var e struct{ Error, Code, Field string }
			_ = json.Unmarshal(w.Body.Bytes(), &e)
			if w.Code != status || e.Code != code || e.Field != field {
				t.Errorf("%s: %d %s, want %d %s %q", route, w.Code, w.Body, status, code, field)
			}
		}
	}

	// 8 L leaves the tank: a theft until the company's minimum is above it.
	for _, c := range []struct {
		min    float64
		thefts int
	}{{0, 1}, {8, 1}, {10, 0}} { // 0: never saved, the default 5
		if c.min > 0 {
			dbtest.Exec(t, pool, tid, `INSERT INTO company_sop_settings (tenant_id, fuel_theft_min_l) VALUES ($1, $2)
				ON CONFLICT (tenant_id) DO UPDATE SET fuel_theft_min_l = EXCLUDED.fuel_theft_min_l`, tid, c.min)
		}
		both(tracked, 1, window, func(route string, w *httptest.ResponseRecorder) {
			if f := ok(route, w); len(f.Thefts) != c.thefts || len(f.Refuels) != 1 {
				t.Errorf("%s, minimum %v: thefts %+v refuels %+v, want %d and 1", route, c.min, f.Thefts, f.Refuels, c.thefts)
			}
		})
	}
	// The display switches do not hide anything here.
	dbtest.Exec(t, pool, tid, `UPDATE company_sop_settings SET fuel_theft_min_l = 5, fuel_theft_on = false, refuel_on = false WHERE tenant_id = $1`, tid)
	both(tracked, 1, window, func(route string, w *httptest.ResponseRecorder) {
		if f := ok(route, w); len(f.Thefts) != 1 || len(f.Refuels) != 1 {
			t.Errorf("%s: switches hid thefts %+v or refuels %+v", route, f.Thefts, f.Refuels)
		}
	})

	// 38 L go in and 8 L are lost, at the price of the company.
	dbtest.Exec(t, pool, other, `INSERT INTO company_sop_settings (tenant_id, fuel_price_per_litre) VALUES ($1, 9000)`, other)
	t.Cleanup(func() { dbtest.Exec(t, pool, tid, `DELETE FROM fuel_prices WHERE fuel_type = 'liveview-test'`) })
	dbtest.Exec(t, pool, tid, `INSERT INTO fuel_prices (fuel_type, price, effective_from) VALUES
		('liveview-test', 7000, CURRENT_DATE - 1), ('liveview-test', 8000, CURRENT_DATE + 1)`)
	for _, c := range []struct {
		name, fuelType string
		own            any
		price          float64
	}{
		{"national price", "biosolar", nil, 6800},
		{"another national price", "liveview-test", nil, 7000},
		{"own price", "biosolar", 10000, 10000},
	} {
		dbtest.Exec(t, pool, tid, `UPDATE company_sop_settings SET fuel_type = $2, fuel_price_per_litre = $3 WHERE tenant_id = $1`, tid, c.fuelType, c.own)
		both(tracked, 1, window, func(route string, w *httptest.ResponseRecorder) {
			f := ok(route, w)
			if r := f.Refuels[0]; r.PriceRp != c.price || r.CostRp != 38*c.price || f.Thefts[0].CostRp != 8*c.price {
				t.Errorf("%s, %s: refuel %v at %v, theft %v, want price %v", route, c.name, r.CostRp, r.PriceRp, f.Thefts[0].CostRp, c.price)
			}
			// 5 minutes at the pump with the engine on, at 2.5 litres per hour.
			if idle := math.Round(300 * 2.5 / 3600 * c.price); f.TheftLiters == nil || *f.TheftLiters != 8 || f.IdleCostRp == nil || *f.IdleCostRp != idle {
				t.Errorf("%s, %s: want 8 litres stolen and idle cost %v, got %s", route, c.name, idle, w.Body)
			}
		})
	}

	for _, c := range []struct {
		days  int
		known bool
	}{{7, true}, {8, false}} {
		period := "?from=" + fuelStart.Format("2006-01-02T15:04:05Z") + "&to=" + fuelStart.AddDate(0, 0, c.days).Format("2006-01-02T15:04:05Z")
		both(tracked, 1, period, func(route string, w *httptest.ResponseRecorder) {
			f := ok(route, w)
			if (f.IdleHours != nil) != c.known || (f.IdleCostRp != nil) != c.known {
				t.Errorf("%s, %d days: idle hours and cost known = %v is wanted, got %s", route, c.days, c.known, w.Body)
			}
		})
	}

	before := calls.Load()
	both(bare, 2, window, func(route string, w *httptest.ResponseRecorder) {
		if f := ok(route, w); f.Note != "This vehicle has no GPS tracker, so there is no fuel data." || len(f.Thefts)+len(f.Refuels) != 0 {
			t.Errorf("%s: no tracker: %+v", route, f)
		}
	})
	if calls.Load() != before {
		t.Error("telemetry was asked for a truck without a tracker")
	}

	both(tracked, 1, "?from=yesterday&to=2026-12-01", refused(http.StatusBadRequest, "INVALID_QUERY", "from"))
	refused(http.StatusNotFound, "VEHICLE_NOT_FOUND", "")("another company's truck", get(fmt.Sprintf("/v1/vehicles/%d/fuel-trip%s", foreign, window)))
	refused(http.StatusNotFound, "VEHICLE_NOT_FOUND", "")("unknown plate", get("/v1/vehicles/by-plate/NOPE/fuel-trip"+window))
	down = true
	both(tracked, 1, window, refused(http.StatusBadGateway, "TELEMETRY_UNAVAILABLE", ""))
	down = false

	// A truck that reports a fuel rate but no tank level.
	points = nil
	for i := range 10 {
		points = append(points, map[string]any{"time": fuelStart.Add(time.Duration(i) * time.Minute).Format(time.RFC3339), "lat": -7.0, "lon": 110.0,
			"speed": 40, "ignition": true, "metadata": map[string]any{"Fuel Rate": 12}})
	}
	both(tracked, 1, window, func(route string, w *httptest.ResponseRecorder) {
		if f := ok(route, w); f.CostBasis != "obd_rate" {
			t.Errorf("%s: cost basis %q", route, f.CostBasis)
		}
	})
}
