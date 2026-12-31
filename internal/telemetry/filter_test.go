package telemetry

import (
	"testing"
	"time"
)

func TestFilterTeleportsPointsWithoutAFix(t *testing.T) {
	start := time.Date(2026, 12, 24, 6, 12, 0, 0, time.UTC)
	at := func(min int, lat, lon float64) Position {
		return Position{Time: start.Add(time.Duration(min) * time.Minute), Lat: &lat, Lon: &lon}
	}
	noCoords := Position{Time: start.Add(2 * time.Minute)}
	for name, tc := range map[string]struct {
		in      []Position
		want    int
		located int
	}{
		"0,0 first":              {[]Position{at(0, 0, 0), at(1, -7.3432, 110.495), at(2, -7.3433, 110.495)}, 3, 2},
		"0,0 and one real point": {[]Position{at(0, 0, 0), at(1, -7.3432, 110.495)}, 2, 1},
		"0,0 in the middle":      {[]Position{at(0, -7.3432, 110.495), at(1, 0, 0), at(2, -7.3433, 110.495)}, 2, 2},
		"0,0 after a long gap":   {[]Position{at(0, -7.3432, 110.495), at(6000, 0, 0), at(6001, -7.3433, 110.495)}, 2, 2},
		"only 0,0":               {[]Position{at(0, 0, 0)}, 1, 0},
		"on the equator":         {[]Position{at(0, 0, 109.33), at(1, 0, 109.331), at(2, 0, 109.332)}, 3, 3},
		"no coordinates":         {[]Position{at(0, -7.3432, 110.495), noCoords, at(3, -7.3433, 110.495)}, 3, 2},
		"a real jump":            {[]Position{at(0, -7.3432, 110.495), at(1, -6.2, 106.8), at(2, -7.3433, 110.495)}, 2, 2},
	} {
		t.Run(name, func(t *testing.T) {
			got := FilterTeleports(tc.in)
			if len(got) != tc.want {
				t.Fatalf("got %d points, want %d", len(got), tc.want)
			}
			located := 0
			for _, p := range got {
				if p.Lat == nil {
					continue
				}
				located++
				if *p.Lat == 0 && *p.Lon == 0 {
					t.Error("a position at 0,0 was kept")
				}
			}
			if located != tc.located {
				t.Errorf("got %d points with a position, want %d", located, tc.located)
			}
			if *tc.in[0].Lat == 0 && *tc.in[0].Lon == 0 && !got[0].Time.Equal(tc.in[0].Time) {
				t.Error("the first point lost its time and sensor data")
			}
		})
	}
}
