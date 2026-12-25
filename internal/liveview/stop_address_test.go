package liveview

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/karlo/fms-backend/internal/telemetry"
)

func TestStopAddress(t *testing.T) {
	pts := func(addresses ...string) (out []TripPoint) {
		for _, a := range addresses {
			out = append(out, TripPoint{Address: a})
		}
		return out
	}
	for _, c := range []struct {
		name string
		pts  []TripPoint
		want string
	}{
		{"no points", nil, ""},
		{"no point carries one", pts("", ""), ""},
		{"one of many", pts("", "Jalan A", ""), "Jalan A"},
		{"most points win", pts("Jalan A", "Jalan B", "", "Jalan B"), "Jalan B"},
		{"the first of two equals", pts("Jalan A", "Jalan B"), "Jalan A"},
	} {
		if got := stopAddress(c.pts); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStopsOfARealTruckHaveAnAddress(t *testing.T) {
	raw, err := os.ReadFile("testdata/k9467bf_2026-10-26_27.json")
	if err != nil {
		t.Fatal(err)
	}
	var ps []telemetry.Position
	if err := json.Unmarshal(raw, &ps); err != nil {
		t.Fatal(err)
	}
	stops := behaviorFromPoints(trackerPoints(ps), 60, 10, func(float64, float64) string { return "" }).Stops
	with := 0
	for _, s := range stops {
		if s.Address != "" {
			with++
		}
	}
	t.Logf("%d of %d stops have an address", with, len(stops))
	if len(stops) == 0 || with == 0 {
		t.Errorf("%d of %d stops have an address", with, len(stops))
	}
}
