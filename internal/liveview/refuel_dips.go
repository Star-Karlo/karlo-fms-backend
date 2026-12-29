package liveview

import (
	"sort"

	"github.com/karlo/fms-backend/internal/telemetry"
)

// A false dip is a fall in the gauge that the tank never made.
//
// THE RULE. Fuel leaves a tank in two ways: the engine burns it, or somebody
// takes it. Burning needs distance, and neither of the two puts the fuel back.
// So a fall the truck's driving cannot explain, followed by a climb back to
// the level it left, is one sensor event with two edges. Neither edge is fuel,
// and above all the second edge is not a refuel.
//
// WHERE IT COMES FROM. K-9467-BF's sender drops to 54-61% while the truck is
// parked and climbs back over the first minutes of driving: 28 times in the
// 30 days to 15 December 2026. Each climb back looks exactly like a fill.
//
// WHY THE SPEED OF THE EDGES IS NOT THE TEST. It was, and it got 14 December
// backwards. The truck filled 62 -> 100 at Rest Area KM 13 (12:00-12:20 WIB);
// the gauge showed it as one jump as the truck pulled away, because that is
// when this sender wakes up. Ninety minutes later, parked in Lamongan, it
// dropped to 61 and climbed back to 100. Both the fill and the drop are far
// faster than a pump, so "two impossible edges" threw out the real 100 and
// booked the climb back as the fill: right litres, wrong town.
//
// What separates them is where the level SETTLES once the truck is driving.
// After a fill it stays up. After a false dip it is back where it was.
const (
	// The smallest fall worth questioning. Below it the sender's own wobble
	// and ordinary burn between two fixes are the likelier explanation.
	dipMinPct = 5.0
	// How close to the old level counts as having come back to it.
	dipReturnPct = 3.0
	// How long the truck must DRIVE at the lower level before it is believed.
	// Driving, not waiting: parked, this sender holds a false level for hours.
	// The climb back takes about eight minutes of driving; fifteen clears it.
	dipSettleMin = 15.0
	// The most and the least a truck burns, in litres per km. The most decides
	// whether driving explains a fall; the least, how far below the old level
	// still counts as back at it. Both lean the same way: towards leaving the
	// reading alone. Distance is a straight line between fixes, so the most is
	// well above the 0.4-0.6 a loaded tractor really does.
	burnMaxLPerKm = 1.0
	burnMinLPerKm = 0.2
	// Tank assumed when the vehicle has none set. Small on purpose: a small
	// tank makes burn explain more, so fewer falls are questioned.
	dipDefaultTank = 200.0
)

// falseDips marks the readings taken while the gauge was in a false dip.
//
// It reads the smoothed series, so a single high spike cannot become the level
// everything after it is measured against.
//
// A dip still open when the window ends is marked too. Nobody can say yet
// whether it will come back, and ending the tank balance on it would report
// forty points burned by a parked truck.
func falseDips(tr []fuelPt, tank *float64) []bool {
	skip := make([]bool, len(tr))
	if len(tr) == 0 {
		return skip
	}
	base := 0
	for i := 1; i < len(tr); {
		if tr[base].lvl-tr[i].lvl < dipMinPct+burnPct(tr[base].p, tr[i].p, burnMaxLPerKm, tank) {
			base = i
			i++
			continue
		}
		back, held := len(tr), false
		var driven float64
		for j := i; j < len(tr); j++ {
			if tr[j].lvl >= tr[base].lvl-dipReturnPct-burnPct(tr[base].p, tr[j].p, burnMinLPerKm, tank) {
				back = j
				break
			}
			if j > i && tr[j].p.Speed != nil && *tr[j].p.Speed > movingSpeed {
				driven += min(tr[j].p.Time.Sub(tr[j-1].p.Time).Minutes(), maxTripGapSec/60)
			}
			if driven >= dipSettleMin {
				held = true
				break
			}
		}
		if held { // the truck drove on at this level: it is the tank
			base = i
			i++
			continue
		}
		for k := i; k < back; k++ {
			skip[k] = true
		}
		i = back
	}
	return skip
}

// burnPct is how far the level falls driving from a to b at lPerKm.
func burnPct(a, b telemetry.Position, lPerKm float64, tank *float64) float64 {
	if a.Lat == nil || a.Lon == nil || b.Lat == nil || b.Lon == nil {
		return 0
	}
	litres := dipDefaultTank
	if tank != nil && *tank > 0 {
		litres = *tank
	}
	return haversine(*a.Lat, *a.Lon, *b.Lat, *b.Lon) * lPerKm / litres * 100
}

// confirmThefts keeps the falls the tank still shows once the gauge can be
// believed again.
//
// A suspected theft is found in the raw readings, where a false dip looks just
// like one: 71 of them on K-9467-BF in 57 days. Each was also taken off the
// fuel used. If the level is back at the next believed reading, nothing left
// the tank. If there is no next reading yet, the truck has not run since, and
// the theft shows once it has.
//
// What this cannot see is fuel taken and replaced within one stop.
func confirmThefts(ts []TheftEvent, tr []fuelPt) []TheftEvent {
	out := []TheftEvent{}
	for _, t := range ts {
		k := sort.Search(len(tr), func(i int) bool { return !tr[i].p.Time.Before(t.Time) })
		if k == 0 || k == len(tr) {
			continue
		}
		if tr[k-1].lvl-tr[k].lvl >= t.Pct/2 {
			out = append(out, t)
		}
	}
	return out
}

// wholeThefts gives the falls of one standstill their full size as one theft.
//
// A theft of several falls is found only in part: a fall below the smallest
// theft, or one just as the engine stops, is not a theft on its own. The size
// is what the believed readings before and after lost, and never more than the
// raw level fell while the truck stood there.
func wholeThefts(ts []TheftEvent, raw, tr []fuelPt, stops []stopRun) []TheftEvent {
	out := []TheftEvent{}
	for i := 0; i < len(ts); {
		t := ts[i]
		s := sort.Search(len(stops), func(k int) bool { return !stops[k].finish.Before(t.Time) })
		if s == len(stops) || stops[s].begin.After(t.Time) {
			out = append(out, t)
			i++
			continue
		}
		biggest := t.Pct
		for i++; i < len(ts) && !ts[i].Time.After(stops[s].finish) && ts[i].Time.Sub(t.EndTime) < samePlaceWindow; i++ {
			t.EndTime, biggest = ts[i].Time, max(biggest, ts[i].Pct)
		}
		first := sort.Search(len(tr), func(k int) bool { return !tr[k].p.Time.Before(t.Time) })
		last := sort.Search(len(tr), func(k int) bool { return !tr[k].p.Time.Before(t.EndTime) })
		believed := tr[first-1].lvl - tr[last].lvl

		// From the reading the truck arrived with to the lowest one at the stop.
		from := sort.Search(len(raw), func(k int) bool { return !raw[k].p.Time.Before(stops[s].begin) })
		from = max(from-1, 0)
		high, low := raw[from].lvl, raw[from].lvl
		for k := from; k < len(raw) && !raw[k].p.Time.After(stops[s].finish); k++ {
			if raw[k].p.Time.Before(t.Time) {
				high, low = max(high, raw[k].lvl), raw[k].lvl
			} else {
				low = min(low, raw[k].lvl)
			}
		}
		t.Pct = round1(max(biggest, min(believed, high-low)))
		out = append(out, t)
	}
	return out
}

// theftsOfAFill keeps the thefts that can explain why a climb is gone again:
// the level stood for riseHoldMin before the first fall, so there was fuel to
// take. A slosh comes back down sooner.
func theftsOfAFill(ts []TheftEvent, raw []fuelPt) []TheftEvent {
	var out []TheftEvent
	for _, t := range ts {
		k := sort.Search(len(raw), func(i int) bool { return !raw[i].p.Time.Before(t.Time) }) - 1
		if k < 0 {
			continue
		}
		stood := k
		for stood > 0 && raw[stood-1].lvl >= raw[k].lvl-riseNoisePct {
			stood--
		}
		if raw[k].p.Time.Sub(raw[stood].p.Time).Minutes() >= riseHoldMin {
			out = append(out, t)
		}
	}
	return out
}
