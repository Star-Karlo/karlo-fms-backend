//go:build integration

package liveview

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/routing"
	"github.com/karlo/fms-backend/internal/telemetry"
)

type tripServer struct {
	points []telemetry.Position
	reads  []url.Values
	down   bool
	router chi.Router
}

func newTripServer(t *testing.T, pool *db.Pool, hotDays int, m routing.Matcher) *tripServer {
	s := &tripServer{router: chi.NewRouter()}
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.reads = append(s.reads, r.URL.Query())
		if s.down {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		from, _ := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		to, _ := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
		page := []telemetry.Position{}
		for _, p := range s.points {
			if !p.Time.Before(from) && !p.Time.After(to) {
				page = append(page, p)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"points": page})
	}))
	t.Cleanup(tel.Close)
	h := NewHandler(NewService(pool, telemetry.NewClient(tel.URL, "", 5*time.Second))).WithBulk(4, hotDays)
	if m != nil {
		h.WithMatcher(m)
	}
	h.IntegrationRoutes(s.router)
	return s
}

func (s *tripServer) get(tid int64, imei string, from, to time.Time) (int, string) {
	s.reads = nil
	q := url.Values{"from": {from.Format(time.RFC3339)}, "to": {to.Format(time.RFC3339)}}
	req := httptest.NewRequest(http.MethodGet, "/v1/integration/vehicles/"+imei+"/trip?"+q.Encode(), nil)
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tid, Role: auth.RoleOperator})))
	return w.Code, w.Body.String()
}

// roads answers every matched piece and every route with the same length.
func roads(t *testing.T, km float64) routing.Matcher {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"trip":{"legs":[{"shape":"_p~iF~ps|U_ulLnnqC"}],"summary":{"length":%g}}}`, km)
	}))
	t.Cleanup(srv.Close)
	return routing.NewValhalla(srv.URL)
}

func tripTenant(t *testing.T, pool *db.Pool, name string) (tid, vehicle int64, imei string) {
	tid = dbtest.Tenant(t, pool, name)
	vehicle = truck(t, pool, tid, 1, "active", true)
	t.Cleanup(func() {
		dbtest.Exec(t, pool, tid, `DELETE FROM vehicles`)
		dbtest.Exec(t, pool, tid, `DELETE FROM trackers`)
	})
	return tid, vehicle, fmt.Sprintf("TEST-%d-1", tid)
}

func TestTripOfAnotherCompanyIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, _, imeiA := tripTenant(t, pool, "trip A")
	b, _, imeiB := tripTenant(t, pool, "trip B")
	s := newTripServer(t, pool, 36500, nil)
	to := tripStart.Add(time.Hour)

	unknown, unknownBody := s.get(a, "NOBODY", tripStart, to)
	if unknown != http.StatusNotFound || len(s.reads) != 0 {
		t.Errorf("unknown tracker: %d, %d reads", unknown, len(s.reads))
	}
	for _, c := range []struct {
		tid        int64
		own, other string
	}{{a, imeiA, imeiB}, {b, imeiB, imeiA}} {
		if code, body := s.get(c.tid, c.other, tripStart, to); code != unknown || body != unknownBody || len(s.reads) != 0 {
			t.Errorf("tracker of the other company: %d %s, %d reads", code, body, len(s.reads))
		}
		if code, body := s.get(c.tid, c.own, tripStart, to); code != http.StatusOK || len(s.reads) != 1 {
			t.Errorf("own tracker: %d %s, %d reads", code, body, len(s.reads))
		}
	}
	s.down = true
	if code, body := s.get(a, imeiA, tripStart, to); code != http.StatusBadGateway || strings.Contains(body, imeiA) {
		t.Errorf("telemetry down: %d %s", code, body)
	}
}

func TestTripPeriodIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid, _, imei := tripTenant(t, pool, "trip period")
	s := newTripServer(t, pool, 7, nil)
	now := time.Now().UTC().Truncate(time.Second)
	hot, week := hotStart(now, 7), 7*24*time.Hour
	early := now.Add(-5 * time.Second)
	for _, c := range []struct {
		name     string
		from, to time.Time
		code     int
		readFrom time.Time
	}{
		{"the latest 7 days, worked out 5 s ago", early.Add(-week), early, 200, hot},
		{"worked out just before midnight UTC", hot.Add(-5 * time.Second), hot.Add(week - 5*time.Second), 200, hot},
		{"starts 2 hours after the hot tier", hot.Add(2 * time.Hour), hot.Add(3 * time.Hour), 200, hot},
		{"the 12 hours before fit", hot.Add(36 * time.Hour), hot.Add(40 * time.Hour), 200, hot.Add(24 * time.Hour)},
		{"starts before the hot tier", hot.Add(-2 * time.Minute), hot.Add(time.Hour), 400, time.Time{}},
		{"longer than 7 days", now.Add(-week - time.Second), now, 400, time.Time{}},
		{"ends before it starts", now, now.Add(-time.Hour), 400, time.Time{}},
	} {
		code, body := s.get(tid, imei, c.from, c.to)
		var reads []string
		for _, r := range s.reads {
			reads = append(reads, r.Get("from"))
		}
		var want []string
		if c.code == http.StatusOK {
			// With under 12 hours of hot tier before the period, the read starts at its edge.
			at := c.readFrom
			if b := c.from.Add(-fuelLookback); b.After(at) {
				at = b
			}
			want = []string{at.Format(time.RFC3339)}
		}
		if code != c.code || !slices.Equal(reads, want) {
			t.Errorf("%s: %d %s, reads from %v, want %d and %v", c.name, code, body, reads, c.code, want)
		}
	}
}

func TestTripCasesIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid, id, imei := tripTenant(t, pool, "trip cases")
	// The stop limit of the company, not the 120 minutes the behavior route starts from.
	dbtest.Exec(t, pool, tid, `INSERT INTO company_sop_settings (tenant_id, speed_limit_kmh, stop_max_min) VALUES ($1, 80, 10)
		ON CONFLICT (tenant_id) DO UPDATE SET speed_limit_kmh = 80, stop_max_min = 10`, tid)
	cases := map[string]tripCase{}
	for _, c := range tripCases(t) {
		cases[c.name] = c
	}
	// The level climbs 8 points while driving, which is no refuel.
	below := cases["theft"]
	below.points = tripOf(tripPart{20, time.Minute, true, 40, 0, 50, 0}, tripPart{40, time.Minute, true, 40, 0, 58, 0})

	noTank := cases["refuel in several rises"]
	noTank.tank = nil

	const fig = "distance_km gps_off_km idle_s moving_s "
	for _, c := range []struct {
		name string
		c    tripCase
		m    routing.Matcher
		// has lists the optional fields of the answer, in this order.
		has   string
		check func(Trip) bool
	}{
		{"theft", cases["theft"], roads(t, 40), fig + "fuel_used_liters fuel_basis refuels thefts", func(a Trip) bool {
			return *a.DistanceKm == 40 && *a.FuelUsedLiters == 0 && a.FuelBasis == "sensor" && len(a.Thefts) == 1 && *a.Thefts[0].Liters == 8 && len(a.Refuels) == 0 && len(a.Stops) == 1
		}},
		{"no fuel sensor", cases["no fuel sensor"], roads(t, 40), "distance_km gps_off_km idle_s moving_s fuel_used_liters fuel_basis", func(a Trip) bool {
			return a.IdleLph == 2.5 && a.FuelBasis == "estimate" && *a.FuelUsedLiters > 0 && a.KmPerLiter == nil && *a.IdleS == 1800 && *a.MovingS == 29*60
		}},
		{"fuel rate only", cases["fuel rate only"], roads(t, 40), fig + "fuel_used_liters fuel_basis km_per_liter", func(a Trip) bool {
			return a.FuelBasis == "obd_rate"
		}},
		{"no tank size", noTank, roads(t, 40), fig + "refuels thefts", func(a Trip) bool {
			return len(a.Refuels) == 1 && a.Refuels[0].Liters == nil && a.Refuels[0].Pct > 0
		}},
		{"balance below zero", below, roads(t, 40), fig + "refuels thefts", nil},
		{"no points", cases["no points"], roads(t, 40), "", func(a Trip) bool {
			return a.GPSOffTotalS == 6*3600 && a.GPSOffLongestS == 6*3600 && len(a.Flags) == 0 && len(a.Line) == 0
		}},
		{"GPS gap", cases["GPS gap, a point without a position and a jump"], roads(t, 40), fig + "fuel_used_liters fuel_basis km_per_liter refuels thefts", func(a Trip) bool {
			return *a.DistanceKm == 120 && *a.GPSOffKm == 40 && a.GPSOffLongestS > 3600 && len(a.Overspeed) == 20
		}},
		{"partly matched", cases["theft"], roads(t, 1), "idle_s moving_s fuel_used_liters fuel_basis refuels thefts", func(a Trip) bool {
			return slices.Equal(a.Flags, []string{"partialMatch"}) && len(a.Line) == 2
		}},
		{"no road engine", cases["GPS gap, a point without a position and a jump"], nil, "idle_s moving_s fuel_used_liters fuel_basis refuels thefts", func(a Trip) bool {
			return slices.Equal(a.Flags, []string{"partialMatch"}) && len(a.Line) == 39 && len(a.PieceStarts) == 1 && a.GPSOffLongestS > 3600
		}},
	} {
		dbtest.Exec(t, pool, tid, `UPDATE vehicles SET fuel_tank_liters = $2, fuel_ratio_kmpl = 3 WHERE id = $1`, id, c.c.tank)
		s := newTripServer(t, pool, 36500, c.m)
		s.points = c.c.points
		code, body := s.get(tid, imei, c.c.from, c.c.to)
		var raw map[string]any
		var got Trip
		if code != http.StatusOK || json.Unmarshal([]byte(body), &raw) != nil || json.Unmarshal([]byte(body), &got) != nil {
			t.Fatalf("%s: %d %s", c.name, code, body)
		}
		var has []string
		for _, k := range []string{"distance_km", "gps_off_km", "idle_s", "moving_s", "fuel_used_liters", "fuel_basis", "km_per_liter", "refuels", "thefts"} {
			if _, ok := raw[k]; ok {
				has = append(has, k)
			}
		}
		if strings.Join(has, " ") != strings.TrimSpace(c.has) || len(s.reads) != 1 || (c.check != nil && !c.check(got)) {
			got.Line = got.Line[:min(len(got.Line), 2)]
			t.Errorf("%s: %d reads, fields %v, answer %+v", c.name, len(s.reads), has, got)
		}
	}
}
