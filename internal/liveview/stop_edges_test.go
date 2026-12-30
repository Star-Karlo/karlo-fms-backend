package liveview

import (
	"testing"
	"time"
)

func TestStopsCutByThePeriod(t *testing.T) {
	from := time.Date(2026, 12, 24, 0, 0, 0, 0, wib)
	to := from.AddDate(0, 0, 1)
	at := func(when time.Time, lon float64) TripPoint {
		lat := -6.3
		return TripPoint{Time: when, Lat: &lat, Lon: &lon}
	}
	here, there := 107.30, 107.40
	track := func(lon float64, lo, hi time.Time) (out []TripPoint) {
		for ; !lo.After(hi); lo = lo.Add(5 * time.Minute) {
			out = append(out, at(lo, lon))
		}
		return out
	}
	h := func(n int) time.Time { return from.Add(time.Duration(n) * time.Hour) }
	cases := []struct {
		name       string
		pts        []TripPoint
		start, end bool
	}{
		{"over midnight at the start", append(track(here, from, h(3)), at(h(4), there), at(h(24), here)), true, false},
		{"the whole period", track(here, from, to), true, true},
		{"inside the period", append(append([]TripPoint{at(from, there)}, track(here, h(2), h(4))...), at(to, there)), false, false},
		{"GPS off at both edges", track(here, h(2), h(4)), false, false},
	}
	for _, c := range cases {
		stops := behaviorFromPoints(c.pts, 60, 30, func(float64, float64) string { return "" }).Stops
		markCutStops(stops, c.pts, from, to)
		if len(stops) != 1 || stops[0].CutStart != c.start || stops[0].CutEnd != c.end {
			t.Errorf("%s: %+v, want one stop, cut %v and %v", c.name, stops, c.start, c.end)
		}
	}
	markCutStops(nil, nil, from, to)
	markCutStops([]IdleStop{}, []TripPoint{at(from, here)}, from, to)

	lat := -6.3
	stop := &IdleStop{Lat: &lat, Lon: &here}
	if cut, got := stopEdge([]TripPoint{at(h(-1), here), at(h(-2), here), at(h(-3), there)}, stop); !cut || got == nil || !got.Equal(h(-2)) {
		t.Errorf("began at 22:00: %v %v", cut, got)
	}
	if cut, _ := stopEdge([]TripPoint{at(h(-1), there)}, stop); cut {
		t.Error("the truck came from elsewhere: the stop began inside the period")
	}
	if cut, got := stopEdge([]TripPoint{at(h(-1), here)}, stop); !cut || got != nil {
		t.Errorf("never seen elsewhere: %v %v, want cut without a time", cut, got)
	}
	if cut, got := stopEdge(nil, stop); !cut || got != nil {
		t.Errorf("nothing read: %v %v, want cut without a time", cut, got)
	}
}
