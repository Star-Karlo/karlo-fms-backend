package liveview

import (
	"testing"
	"time"
)

func at(min, metres float64) TripPoint {
	lat, lon := -6.20634+metres/111195, 106.45183
	return TripPoint{
		Time: time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC).Add(time.Duration(min * float64(time.Minute))),
		Lat:  &lat, Lon: &lon,
	}
}

func TestStopClusters(t *testing.T) {
	noFix := at(150, 0)
	noFix.Lat, noFix.Lon = nil, nil
	cases := []struct {
		name string
		pts  []TripPoint
		want []float64 // minutes of each stop longer than 10
	}{
		{"no points", nil, nil},
		{"one point", []TripPoint{at(0, 0)}, nil},
		{"a short move in the yard is one stop", []TripPoint{at(0, 0), at(347, 38), at(348.5, 76), at(350, 41), at(419, 30), at(424, 102), at(427, 266)}, []float64{424}},
		{"two stops exactly 5 minutes apart are one", []TripPoint{at(0, 0), at(60, 0), at(62, 300), at(65, 0), at(120, 0)}, []float64{120}},
		{"more than 5 minutes apart are two", []TripPoint{at(0, 0), at(60, 0), at(62, 300), at(65.5, 0), at(120.5, 0)}, []float64{60, 55}},
		{"close in time but at another place are two", []TripPoint{at(0, 0), at(60, 0), at(62, 300), at(120, 300)}, []float64{60, 58}},
		{"a point before parking does not split the stop", []TripPoint{at(0, -55), at(2, -120), at(4, 0), at(200, 0), at(202, 20), at(400, 20)}, []float64{396}},
		{"three parts are one stop", []TripPoint{at(0, 0), at(60, 0), at(62, 300), at(64, 0), at(120, 0), at(122, 300), at(124, 0), at(180, 0)}, []float64{180}},
		{"a long silence at one place is one stop", []TripPoint{at(0, 0), at(300, 5), at(302, 900)}, []float64{300}},
		{"driving is not a stop", []TripPoint{at(0, 0), at(1, 700), at(2, 1400), at(3, 2100), at(15, 9000)}, nil},
		{"a point without a position does not split it", []TripPoint{at(0, 0), at(149, 0), noFix, at(151, 0), at(200, 0)}, []float64{200}},
	}
	for _, c := range cases {
		var got []float64
		for _, s := range stopClusters(c.pts) {
			if s.DwellMin > 10 {
				got = append(got, s.DwellMin)
			}
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: got %v, want %v", c.name, got, c.want)
			}
		}
	}
}

func TestStoodStill(t *testing.T) {
	cases := []struct {
		name string
		pts  []TripPoint
		want bool
	}{
		{"no points", nil, false},
		{"one point", []TripPoint{at(0, 0)}, false},
		{"parked, GPS drifts", []TripPoint{at(0, 0), at(10, 8), at(20, -6), at(30, 12)}, true},
		{"parked, one point far off", []TripPoint{at(0, 0), at(10, 5), at(12, 300), at(14, 0), at(30, 5)}, true},
		{"drives off at the end", []TripPoint{at(0, 0), at(30, 5), at(31, 700)}, false},
		{"arrives after the start", []TripPoint{at(0, 900), at(1, 0), at(30, 5)}, false},
		{"two places", []TripPoint{at(0, 0), at(30, 0), at(32, 800), at(60, 800)}, false},
		{"driving", []TripPoint{at(0, 0), at(1, 700), at(2, 1400)}, false},
	}
	for _, c := range cases {
		res := behaviorFromPoints(c.pts, 80, 120, func(float64, float64) string { return "" })
		if res.StoodStill != c.want {
			t.Errorf("%s: got %v, want %v", c.name, res.StoodStill, c.want)
		}
		if len(res.Stops) != 0 {
			t.Errorf("%s: a stop under the limit is listed", c.name)
		}
	}
}
