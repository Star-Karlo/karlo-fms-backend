package liveview

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/telemetry"
)

// leg is a stretch of 90-second fixes at one level, parked or driving.
type leg struct {
	lvl   float64
	fixes int
	kmh   float64
}

// track lays legs end to end, engine running throughout: the case ignition
// cannot help with, because this sender also dips with the key on.
func track(legs ...leg) []telemetry.Position {
	on := true
	at := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)
	lat, lon := -7.1, 112.4
	var ps []telemetry.Position
	for _, l := range legs {
		for range l.fixes {
			at = at.Add(90 * time.Second)
			lon -= l.kmh * 1.5 / 60 / 110.5
			la, lo, sp := lat, lon, l.kmh
			ps = append(ps, telemetry.Position{Time: at, Lat: &la, Lon: &lo, Speed: &sp, Ignition: &on,
				Metadata: json.RawMessage(fmt.Sprintf(`{"Fuel Level (CAN)":%g}`, l.lvl))})
		}
	}
	return ps
}

func TestFalseDips(t *testing.T) {
	tank := 300.0
	for _, c := range []struct {
		name    string
		legs    []leg
		refuels []float64 // points
		end     float64
	}{
		{
			"parked dip that climbs back while driving is not a refuel",
			[]leg{{100, 20, 0}, {61, 40, 0}, {81, 1, 40}, {91, 1, 40}, {95, 1, 40}, {98, 1, 40}, {99, 20, 40}},
			nil, 99,
		},
		{
			"a fill is kept when a dip follows it",
			[]leg{{62, 20, 0}, {100, 40, 40}, {100, 20, 0}, {61, 10, 0}, {95, 2, 40}, {99, 20, 40}},
			[]float64{38}, 99,
		},
		{
			"a fill during a dip is measured from the level before the dip",
			[]leg{{68, 20, 40}, {54, 40, 0}, {95, 20, 40}},
			[]float64{27}, 95,
		},
		{
			"a fall that stays down once the truck drives is the tank",
			[]leg{{80, 20, 40}, {50, 20, 0}, {50, 20, 40}, {90, 20, 40}},
			[]float64{40}, 90,
		},
		{
			"hours parked at the low level do not make it true",
			[]leg{{92, 20, 40}, {54, 300, 0}, {91, 20, 40}},
			nil, 91,
		},
		{
			"a dip still open when the window ends does not end the balance",
			[]leg{{92, 20, 40}, {54, 40, 0}},
			nil, 92,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			ps := track(c.legs...)
			tr := levelSeries(ps, &tank)
			got := refuelsFromRises(ps, tr, &tank)
			if len(got) != len(c.refuels) {
				t.Fatalf("want refuels %v, got %+v", c.refuels, got)
			}
			for i, want := range c.refuels {
				if got[i].Pct != want {
					t.Errorf("refuel %d is %.1f points, want %.0f", i, got[i].Pct, want)
				}
			}
			if end := tr[len(tr)-1].lvl; end != c.end {
				t.Errorf("series ends at %.0f%%, want %.0f%%", end, c.end)
			}
		})
	}
}

// A long gap with distance in it is driving the tracker did not report, not a
// dip: the fall is burn, and the fill that follows it is real.
func TestAFallExplainedByDistanceIsBurn(t *testing.T) {
	tank := 300.0
	ps := track(leg{90, 20, 40})
	after := track(leg{50, 20, 40}, leg{50, 10, 0}, leg{92, 20, 40})
	for i := range after {
		after[i].Time = after[i].Time.Add(5 * time.Hour)
		lon := *after[i].Lon - 1.8 // about 200 km on
		after[i].Lon = &lon
	}
	ps = append(ps, after...)
	got := refuelsFromRises(ps, levelSeries(ps, &tank), &tank)
	if len(got) != 1 || got[0].Pct != 42 {
		t.Fatalf("want one 42-point refuel, got %+v", got)
	}
}

// A window that opens on a false reading sees the level before it.
func TestWindowOpeningInADip(t *testing.T) {
	tank := 300.0
	ps := track(leg{68, 20, 0}, leg{54, 20, 0}, leg{68, 20, 40})
	from := ps[30].Time // the middle of the dip
	tr := levelsFrom(levelSeries(ps, &tank), from)
	if tr[0].lvl != 68 {
		t.Errorf("window opens at %.0f%%, want 68%%", tr[0].lvl)
	}
	if got := refuelsFromRises(ps, tr, &tank); len(got) != 0 {
		t.Errorf("booked a refuel nobody bought: %+v", got)
	}
}

// A fill that shows on the first reading of a window belongs to that window.
func TestAFillAcrossMidnightIsCountedOnce(t *testing.T) {
	tank := 300.0
	ps := track(leg{40, 20, 40}, leg{40, 10, 0}, leg{90, 20, 40})
	from := ps[30].Time // the first reading at 90
	if got := refuelsFromRises(ps, levelsFrom(levelSeries(ps, &tank), from), &tank); len(got) != 1 {
		t.Errorf("the day it shows up in: want 1 refuel, got %d", len(got))
	}
	before := ps[:30]
	if got := refuelsFromRises(before, levelSeries(before, &tank), &tank); len(got) != 0 {
		t.Errorf("the day before: want none, got %d", len(got))
	}
}

// The smoothed level is always one the sensor reported.
func TestMedianNeverInventsALevel(t *testing.T) {
	if got := medianOf([]float64{5, 30}, 30); got != 30 {
		t.Errorf("got %g, want 30", got)
	}
	if got := medianOf([]float64{5, 5, 30, 30}, 5); got != 5 {
		t.Errorf("got %g, want 5", got)
	}
}

// The refuel goes to the pump, not to the yard the truck left before it and
// not to the traffic light after it.
func TestFillStopIsTheNearestOneLongEnough(t *testing.T) {
	at := func(m float64) time.Time {
		return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC).Add(time.Duration(m * float64(time.Minute)))
	}
	yard := stopRun{begin: at(-360), finish: at(0)}
	pump := stopRun{begin: at(8), finish: at(14)}
	light := stopRun{begin: at(16), finish: at(17)}
	stops := []stopRun{yard, pump, light}
	for _, c := range []struct {
		seen float64
		want stopRun
	}{{12, pump}, {15, pump}, {18, pump}, {5, yard}} {
		if got, ok := fillStop(stops, at(c.seen)); !ok || got.begin != c.want.begin {
			t.Errorf("seen at minute %.0f: placed at the stop from %s, want %s", c.seen, got.begin.Format("15:04"), c.want.begin.Format("15:04"))
		}
	}
	if _, ok := fillStop(stops[:1], at(21)); ok {
		t.Error("a stop that ended 21 minutes ago is too old to be the fill")
	}
}

func TestThefts(t *testing.T) {
	tank := 300.0
	fall := func(legs ...leg) []TheftEvent {
		ps := track(legs...)
		at := ps[30]
		return confirmThefts([]TheftEvent{{Time: at.Time, Pct: 20}}, levelSeries(ps, &tank))
	}
	if got := fall(leg{80, 30, 0}, leg{60, 20, 0}, leg{60, 20, 40}); len(got) != 1 {
		t.Error("fuel that is still gone after driving off is a suspected theft")
	}
	if got := fall(leg{80, 30, 0}, leg{60, 20, 0}, leg{79, 20, 40}); got == nil || len(got) != 0 {
		t.Error("a level that came back was never a theft, and no theft is an empty list, not null")
	}
	if got := fall(leg{80, 30, 0}, leg{60, 20, 0}); len(got) != 0 {
		t.Error("not confirmed until the truck has driven")
	}
}
