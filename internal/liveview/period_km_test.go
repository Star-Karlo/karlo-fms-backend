package liveview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/telemetry"
)

func TestBothReportsGiveOneKmForAPeriod(t *testing.T) {
	from := time.Date(2026, 12, 22, 0, 0, 0, 0, wib)
	to := from.AddDate(0, 0, 3)
	pos := func(at time.Time, lat, lon float64, speed *float64) telemetry.Position {
		return telemetry.Position{Time: at, Lat: &lat, Lon: &lon, Speed: speed}
	}
	fast, still := 60.0, 0.0
	morning := from.Add(8 * time.Hour)
	cases := []struct {
		name string
		all  []telemetry.Position
		want float64
	}{
		{"no GPS", nil, 0},
		{"one point", []telemetry.Position{pos(morning, -6.3, 107.3, &fast)}, 0},
		{"more than 3 km between two points", []telemetry.Position{
			pos(morning, -6.3, 107.30, &fast), pos(morning.Add(5*time.Minute), -6.3, 107.35, &fast)}, 5.5},
		{"a silence of a day", []telemetry.Position{
			pos(morning, -6.3, 107.30, &fast), pos(morning.Add(26*time.Hour), -6.3, 107.35, &fast)}, 5.5},
		{"a point without a speed", []telemetry.Position{
			pos(morning, -6.3, 107.30, &fast), pos(morning.Add(time.Minute), -6.3, 107.31, nil), pos(morning.Add(2*time.Minute), -6.3, 107.32, &fast)}, 2.2},
		{"parked, the GPS jumps 33 m and back", []telemetry.Position{
			pos(morning, -6.3, 107.3000, &still), pos(morning.Add(time.Minute), -6.3, 107.3003, &still), pos(morning.Add(2*time.Minute), -6.3, 107.3000, &still),
			pos(morning.Add(3*time.Minute), -6.3, 107.3003, &still), pos(morning.Add(4*time.Minute), -6.3, 107.3000, &still)}, 0},
		{"points before the period do not count", []telemetry.Position{
			pos(from.Add(-time.Minute), -6.3, 107.0, &fast), pos(from, -6.3, 107.30, &fast), pos(from.Add(5*time.Minute), -6.3, 107.31, &fast)}, 1.1},
	}
	for _, c := range cases {
		fuel := &FuelTrip{}
		fuelFromPoints(fuel, "", c.all, from, to, sop.Settings{}, func([]riseCandidate) []RefuelEvent { return nil })
		var window []telemetry.Position
		for _, p := range c.all {
			if !p.Time.Before(from) {
				window = append(window, p)
			}
		}
		beh := behaviorFromPoints(trackerPoints(window), 60, 30, func(float64, float64) string { return "" })
		if fuel.DistanceKm != c.want || beh.Summary.DistanceKm != c.want {
			t.Errorf("%s: fuel %v, behavior %v, want %v", c.name, fuel.DistanceKm, beh.Summary.DistanceKm, c.want)
		}
	}
}

func TestAParkedTruckUsesNoEstimatedFuel(t *testing.T) {
	from := time.Date(2026, 12, 22, 9, 0, 0, 0, wib)
	lat, lon, drift, ratio := -6.3, 107.3, 107.3003, 4.0
	all := []telemetry.Position{{Time: from, Lat: &lat, Lon: &lon}, {Time: from.Add(time.Minute), Lat: &lat, Lon: &drift}}
	out := &FuelTrip{FuelRatioKmpl: &ratio}
	fuelFromPoints(out, "", all, from, from.Add(time.Hour), sop.Settings{FuelPricePerLitre: 6800}, func([]riseCandidate) []RefuelEvent { return nil })
	if out.DistanceKm != 0 || out.EstimatedLiters == nil || *out.EstimatedLiters != 0 || *out.EstimatedCostRp != 0 {
		t.Errorf("got %v km, %v litres", out.DistanceKm, out.EstimatedLiters)
	}
}

func TestDailyTotalsOnlyForWholeDays(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "history") {
			t.Error("the daily totals must not read GPS")
		}
		_, _ = w.Write([]byte(`[{"imei":"1","day":"2026-11-01","distance_km":100},{"imei":"1","day":"2026-11-02","distance_km":20.04},{"imei":"2","day":"2026-11-02","distance_km":7}]`))
	}))
	defer srv.Close()
	s := NewService(nil, telemetry.NewClient(srv.URL, "", time.Second))
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, wib)
	if km, _, ok := s.dailyTotals(t.Context(), "1", from, from.AddDate(0, 0, 30)); !ok || km != 120 {
		t.Errorf("30 whole days: %v %v, want 120", km, ok)
	}
	if _, _, ok := s.dailyTotals(t.Context(), "1", from.Add(time.Hour), from.AddDate(0, 0, 30)); ok {
		t.Error("a period that starts at 01:00 has no daily total")
	}
	if periodPoints(from, from.AddDate(0, 0, 7)) != 0 || periodPoints(from, from.AddDate(0, 0, 8)) != 5000 {
		t.Error("up to 7 days every point is read, longer is sampled")
	}
}

func TestPeriodSlot(t *testing.T) {
	h := NewHandler(nil).WithBulk(1, 7)
	h.bulkSem <- struct{}{}
	now := time.Now()
	for _, c := range []struct {
		name     string
		from, to time.Time
		waits    bool
	}{
		{"the last 7 days", now.AddDate(0, 0, -7), now, true},
		{"longer than 7 days, sampled", now.AddDate(0, 0, -8), now, false},
		{"a week in the archive", now.AddDate(0, 0, -30), now.AddDate(0, 0, -23), false},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		ran := false
		err := h.inPeriodSlot(ctx, c.from, c.to, func() error { ran = true; return nil })
		cancel()
		if ran == c.waits || (err != nil) != c.waits {
			t.Errorf("%s: ran %v, %v", c.name, ran, err)
		}
	}
	<-h.bulkSem
	if err := h.inPeriodSlot(context.Background(), now.AddDate(0, 0, -1), now, func() error { return nil }); err != nil || len(h.bulkSem) != 0 {
		t.Errorf("a free slot: %v, %d still held", err, len(h.bulkSem))
	}
}
