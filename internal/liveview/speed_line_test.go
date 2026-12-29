package liveview

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"
)

// drive is n points, 10 seconds apart, on a winding road; speedAt gives each its speed.
func drive(n int, speedAt func(i int) float64) []TripPoint {
	out := make([]TripPoint, n)
	for i := range out {
		lat, lon, speed := -7+0.05*math.Sin(float64(i)/300), 110+float64(i)*1e-4, speedAt(i)
		out[i] = TripPoint{Lat: &lat, Lon: &lon, Speed: &speed, Time: tripStart.Add(time.Duration(i) * 10 * time.Second),
			Address: []string{"Jalan Tol Surabaya, Gempol, Pasuruan, Jawa Timur", "Jalan Raya Porong, Porong, Sidoarjo, Jawa Timur"}[i/500%2]}
	}
	return out
}

// red is the seconds the line is drawn above limit: a segment has the speed of its first point.
func red(l SpeedLine, limit float64) map[int64]bool {
	out := map[int64]bool{}
	for i := 1; i < len(l.Times); i++ {
		if s := l.Speeds[i-1]; s != nil && *s > limit {
			for at := l.Times[i-1]; at < l.Times[i]; at += 10 {
				out[at] = true
			}
		}
	}
	return out
}

func TestSpeedLineKeepsEveryPointUpToTheLimit(t *testing.T) {
	for _, n := range []int{0, 1, 2, 2000} {
		pts := drive(n, func(int) float64 { return 50 })
		got := speedLine(pts, 80)
		if len(got.Coordinates) != n || len(got.Times) != n || len(got.Speeds) != n {
			t.Errorf("%d points: got %d coordinates, %d times, %d speeds", n, len(got.Coordinates), len(got.Times), len(got.Speeds))
		}
		for i, p := range pts {
			if got.Coordinates[i] != [2]float64{*p.Lon, *p.Lat} || got.Times[i] != p.Time.Unix() || *got.Speeds[i] != *p.Speed {
				t.Fatalf("%d points: point %d differs", n, i)
			}
		}
	}
	if b, _ := json.Marshal(speedLine(nil, 80)); string(b) != `{"coordinates":[],"times":[],"speeds":[],"addresses":[],"total_points":0}` {
		t.Errorf("no points: %s", b)
	}
}

func TestSpeedLineAddressesAndMissingValues(t *testing.T) {
	pts := drive(5, func(int) float64 { return 50 })
	pts[0].Address, pts[1].Address, pts[2].Address, pts[3].Address, pts[4].Address = "A", "A", "B", "", "A"
	pts[1].Speed, pts[2].Lat = nil, nil
	got := speedLine(pts, 80)
	want := []SpeedLineAddress{{0, "A"}, {2, ""}, {3, "A"}}
	if len(got.Times) != 4 || got.Speeds[1] != nil || !slices.Equal(got.Addresses, want) {
		t.Errorf("got %d points, speed %v, addresses %v; want 4, nil, %v", len(got.Times), got.Speeds[1], got.Addresses, want)
	}
}

func TestThinningKeepsEveryOverspeedStretch(t *testing.T) {
	speeds := map[string]func(i int) float64{
		"one point": func(i int) float64 {
			if i == 31234 {
				return 95
			}
			return 60
		},
		"the first and the last points": func(i int) float64 {
			if i < 3 || i > 59996 {
				return 95
			}
			return 60
		},
		"a long one and many short ones": func(i int) float64 {
			if i > 20000 && i < 29000 || i%400 < 2 {
				return 95
			}
			return 60
		},
	}
	for name, at := range speeds {
		pts := drive(60000, at)
		got := speedLine(pts, 80)
		if got.TotalPoints != len(pts) {
			t.Errorf("%s: %d points in all, want %d", name, got.TotalPoints, len(pts))
		}
		stretches := 0
		for i := range pts {
			if at(i) > 80 && (i == 0 || at(i-1) <= 80) {
				stretches++
			}
		}
		if limit := maxSpeedLine + 2*stretches; len(got.Times) > limit {
			t.Errorf("%s: %d points, want at most %d", name, len(got.Times), limit)
		}
		want := map[int64]bool{}
		for i := range len(pts) - 1 {
			if at(i) > 80 {
				want[pts[i].Time.Unix()] = true
			}
		}
		drawn := red(got, 80)
		if len(drawn) != len(want) {
			t.Errorf("%s: %d points drawn above the limit, want %d", name, len(drawn), len(want))
		}
		for sec := range want {
			if !drawn[sec] {
				t.Fatalf("%s: the point at %d is not drawn above the limit", name, sec)
			}
		}
		if got.Times[0] != pts[0].Time.Unix() || got.Times[len(got.Times)-1] != pts[59999].Time.Unix() || !slices.IsSorted(got.Times) {
			t.Errorf("%s: the ends or the order are lost", name)
		}
		b, _ := json.Marshal(got)
		t.Logf("%s: %d points, %d KB", name, len(got.Times), len(b)/1000)
	}
}

func TestThinningKeepsTheShape(t *testing.T) {
	pts := drive(60000, func(int) float64 { return 60 })
	got := speedLine(pts, 80)
	at := 0
	for _, p := range pts {
		for got.Times[at+1] < p.Time.Unix() {
			at++
		}
		a, b := got.Coordinates[at], got.Coordinates[at+1]
		share := float64(p.Time.Unix()-got.Times[at]) / float64(got.Times[at+1]-got.Times[at])
		if off := haversine(*p.Lat, *p.Lon, a[1]+share*(b[1]-a[1]), a[0]+share*(b[0]-a[0])); off > 0.1 {
			t.Fatalf("the line is %.0f m from the point at %s", off*1000, p.Time)
		}
	}
}
