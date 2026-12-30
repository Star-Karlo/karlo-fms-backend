package liveview

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/telemetry"
)

func TestGPSGaps(t *testing.T) {
	from := time.Date(2026, 12, 24, 0, 0, 0, 0, wib)
	to := from.AddDate(0, 0, 1)
	yes, no := true, false
	min := func(m int) time.Time { return from.Add(time.Duration(m) * time.Minute) }
	p := func(m int, lon float64, engine *bool) TripPoint {
		lat := -6.3
		return TripPoint{Time: min(m), Lat: &lat, Lon: &lon, Ignition: engine, Address: "Jalan A"}
	}
	every := func(lo, hi, step int, lon float64, engine *bool) (out []TripPoint) {
		for ; lo <= hi; lo += step {
			out = append(out, p(lo, lon, engine))
		}
		return out
	}
	join := func(parts ...[]TripPoint) (out []TripPoint) {
		for _, x := range parts {
			out = append(out, x...)
		}
		return out
	}
	type gap struct {
		start, end int
		parked     bool
	}
	cases := []struct {
		name string
		pts  []TripPoint
		want []gap
	}{
		{"no GPS at all", nil, []gap{{0, 1440, true}}},
		{"one point, engine on", []TripPoint{p(600, 107.3, &yes)}, []gap{{0, 600, false}, {600, 1440, false}}},
		{"a night of parking with a missed report", every(0, 1440, 12, 107.3, &no), nil},
		{"parked and silent for hours at one place", join(every(0, 60, 5, 107.3, &no), every(600, 1440, 5, 107.3, &no)), nil},
		{"silent on the road", join(every(0, 60, 5, 107.3, &yes), every(90, 1440, 5, 107.5, &yes)), []gap{{60, 90, false}}},
		{"exactly 10 minutes", join(every(0, 60, 5, 107.3, &yes), every(70, 1440, 5, 107.5, &yes)), nil},
		{"start and end, engine off", every(60, 1200, 5, 107.3, &no), []gap{{0, 60, true}, {1200, 1440, true}}},
	}
	for _, c := range cases {
		got := gpsGaps(c.pts, from, to, to)
		if len(got) != len(c.want) {
			t.Errorf("%s: %+v, want %v", c.name, got, c.want)
			continue
		}
		for i, w := range c.want {
			if g := got[i]; !g.Start.Equal(min(w.start)) || !g.End.Equal(min(w.end)) || g.MaybeParked != w.parked {
				t.Errorf("%s: %+v, want %v", c.name, g, w)
			}
		}
	}
	if got := gpsGaps(every(0, 60, 5, 107.3, &yes), from, to, min(65)); len(got) != 0 {
		t.Errorf("a period that is still running: %+v, want no gap after now", got)
	}

	g := gpsGaps(every(60, 1440, 5, 107.3, &no), from, to, to)[0]
	if !g.onlyParked([]TripPoint{p(-300, 107.3, &no)}, g.After) {
		t.Error("the truck stood there before the period: only parked")
	}
	if g.onlyParked(nil, g.After) || !g.MaybeParked {
		t.Error("nothing read outside the period: still open")
	}
	if g.onlyParked([]TripPoint{p(-300, 107.9, &no)}, g.After) || g.MaybeParked {
		t.Error("it came from elsewhere: GPS was off")
	}
}

func TestARealTruckHasNoGPSGapWhileParked(t *testing.T) {
	for _, file := range []string{"k9467bf_2026-10-26_27.json", "k9467bf_2026-12-12_15.json"} {
		raw, err := os.ReadFile("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		var ps []telemetry.Position
		if err := json.Unmarshal(raw, &ps); err != nil {
			t.Fatal(err)
		}
		pts := trackerPoints(ps)
		from, to := pts[0].Time, pts[len(pts)-1].Time
		if got := gpsGaps(pts, from, to, to); len(got) != 0 {
			t.Errorf("%s: %+v, want none", file, got)
		}
	}
}
