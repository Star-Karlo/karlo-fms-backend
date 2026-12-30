package liveview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/config"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// Fuel-trip analysis: actual fuel used over a trip, from the vehicle's fuel-level
// sensor (Teltonika "Fuel Level (CAN)", a percentage) rather than the configured
// km/L estimate. Distance comes from the GPS track (haversine); fuel used comes
// from the sensor's level drops (refuels — level rises — are separated out).
// Real efficiency (km/L) then falls out of distance ÷ litres.
//
// The level is coarse (integer %), so a short trip can show 0% used and thus a
// null km/L — surfaced honestly in Note rather than reported as "infinite".

// fuelTripFields asks the telemetry API for the fuel-carrying metadata blob in
// addition to position — heavier than the trip-history projection, but a fuel
// trip is requested on demand, not on every history load.
var fuelTripFields = []string{"lat", "lon", "speed", "time", "ignition", "jalan", "kota", "provinsi", "metadata"}

const (
	// A level rise this large counts as a refuel. Set well above sensor noise:
	// on bumpy roads the fuel sloshes and the sender momentarily reads high, so a
	// small blip is NOT a refuel — only a sustained double-digit jump is.
	refuelMinPct  = 12.0
	maxTripGapSec = 600.0 // gap between fixes over this = offline, not engine-on time

	// After the engine starts, a CAN fuel gauge re-initialises: it dips, then
	// climbs back to the real level. Readings this soon after ignition-on are
	// the gauge, not the tank.
	gaugeSettleSec = 120.0
	// How far apart two readings at the SAME PLACE can be and still be one
	// fill. Three hours, not one.
	//
	// A fill at a pump is over in minutes, and an hour was generous for that.
	// A fill at a LOADING POINT is not: the truck is fuelled from a bowser
	// and then loaded for an hour and a half, and a damped sender reports
	// that climb in pieces across the whole stop. On 28 Oct 2026 the first
	// piece and the last were sixty-five minutes apart, so they stayed
	// separate and one visit to one tank was reported as two refuels.
	//
	// The risk this accepts is two GENUINE fills at the same place inside
	// three hours showing as one. On a 340-litre tank that is a truck
	// filling twice at the same pump in an afternoon, which is not a thing
	// that happens — and if it did, the litres would still be right, since
	// the merge sums them.
	samePlaceWindow = 3 * time.Hour
	// Suspected theft: a single-transmission fuel DROP while the truck is STOPPED.
	// Judged in LITRES when a tank size is set (the company's fuel_theft_min_l —
	// what an operator actually watches for), falling back to a percentage
	// otherwise. A drop while moving, or across a long offline gap, is ordinary
	// consumption, not theft.
	theftMinPct    = 15.0 // fallback threshold when the vehicle has no tank size
	theftMaxGapMin = 30.0

	// A drop has to be big enough that the SENSOR could have meant it.
	//
	// These senders report whole percent, so one step on a 340 L tank is 3.4 L
	// — and the default 5 L minimum is less than two of them. K-9467-BF's sender
	// wanders in a 54-58% band while parked, and every downward wobble in that
	// band cleared the bar: four "thefts" in two days, 7 to 14 L each, none of
	// them fuel. Three steps is the smallest move that is clearly the tank and
	// not the quantiser.
	theftMinSensorSteps = 3.0

	// ...and slow enough that fuel could physically have left.
	//
	// Two of those four drained their litres in FOUR SECONDS and THREE. That is
	// 200+ L/min; a forecourt pump manages about 40, and a hose and jerrycan far
	// less. A drop faster than this is the sender changing its mind, whatever
	// else it might be — nothing was siphoned.
	theftMaxLitresPerMin = 60.0

	// How much is read before the window, so that a window opening in the
	// middle of a false dip can see the level it fell from. Overnight parking
	// is the long case.
	fuelLookback = 12 * time.Hour
	// Farther than this from the last reading before the window, the truck
	// drove without reporting, and what it burned is not this window's.
	fuelLookbackMaxKm = 2.0
)

// Demo fuel-theft: one clearly-flagged sample event for a specific truck +
// window, so the historical view can be shown end-to-end before real siphoning
// data exists. Guarded tightly by IMEI + date so it never appears elsewhere.
//
// OFF BY DEFAULT. The IMEI below belongs to a real vehicle in a real account,
// so with the demo on, that customer sees two fabricated thefts — with
// locations and rupiah amounts — rendered exactly like genuine detections, and
// nothing in the UI distinguishes them. A demo that is indistinguishable from
// evidence has to be opt-in, per environment.
//
// Set FUEL_DEMO_THEFT=true in a demo environment to show it.
var demoTheftEnabled = config.EnvBool("FUEL_DEMO_THEFT", false)

const mockTheftIMEI = "354002392595920"

var (
	mockTheftFrom = time.Date(2026, 8, 6, 0, 0, 0, 0, time.UTC)
	mockTheftTo   = time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC) // through Aug 8 (exclusive of Aug 9)
)

// mockTheftSpots pins the demo thefts to FIXED moments inside the window, so each
// one shows up once, at the same place, only when the queried range covers that
// moment — instead of floating to 25%/70% of whatever slice is on screen. Times
// are UTC (WIB−7); the spot snaps onto the real route position nearest that time.
var mockTheftSpots = []struct {
	at           time.Time
	liters       float64
	fbLat, fbLon float64 // fallback location if the route has no fix near `at`
	fbAddr       string
}{
	{time.Date(2026, 8, 7, 4, 34, 0, 0, time.UTC), 44, -7.05, 111.30, "Grobogan, Jawa Tengah"}, // ~11:34 WIB
	{time.Date(2026, 8, 7, 9, 55, 0, 0, time.UTC), 49, -6.75, 111.55, "Rembang, Jawa Tengah"},  // ~16:55 WIB
}

// detectTheft is the real detection: a fuel-level DROP of dropPct over gapMin
// minutes that's too large + too fast to be consumption is flagged as theft.
// mock tags the event when the underlying reading is fabricated (the detector
// itself is identical either way). minLiters is the company's minimum loss,
// used when the tank size is known.
func detectTheft(dropPct, gapMin float64, prev, pt telemetry.Position, tank *float64, minLiters float64, mock bool) (TheftEvent, bool) {
	// One transmission, short gap — a drop spread over a long offline gap is
	// consumption, not a siphon.
	if gapMin < 0 || gapMin > theftMaxGapMin {
		return TheftEvent{}, false
	}
	// Theft happens at a STOP — you can't siphon a moving truck, and a drop while
	// driving is ordinary burn. (Mock/demo events carry no speed and pass.)
	if pt.Speed != nil && *pt.Speed > movingSpeed {
		return TheftEvent{}, false
	}
	// ...and "stopped" means the TRUCK is still, not merely that its speed
	// rounded to zero. K-9467-BF was shunted a few metres twice on 21 October:
	// speed 0, Movement 1, position changed, fuel dipped three points and came
	// back within ninety seconds. That is the tank sloshing, and it was being
	// reported as a siphon.
	for _, md := range []json.RawMessage{prev.Metadata, pt.Metadata} {
		if moving, known := deviceMoving(md); known && moving {
			return TheftEvent{}, false
		}
	}
	// An ignition transition is not a loss either. The other two of those four
	// landed exactly on the engine stopping: 58% with the engine running,
	// 54% three seconds later with it off. The level the sender reports shifts
	// with the engine state; the fuel does not.
	if prev.Ignition != nil && pt.Ignition != nil && *prev.Ignition != *pt.Ignition {
		return TheftEvent{}, false
	}
	hasTank := tank != nil && *tank > 0
	var liters float64
	if hasTank {
		// Judge in litres: a single-transmission loss of more than
		// minLiters, and of at least three of the sensor's own steps so
		// a 1%-resolution sender's wobble cannot raise the alarm.
		liters = *tank * dropPct / 100
		if liters < minLiters || liters < theftMinSensorSteps*(*tank)/100 {
			return TheftEvent{}, false
		}
		// Could fuel have left this fast? Below a second of elapsed time the
		// question is meaningless — two readings in the same moment — and the
		// answer is the same either way: not a siphon.
		if gapMin <= 0 || liters/gapMin > theftMaxLitresPerMin {
			return TheftEvent{}, false
		}
	} else if dropPct < theftMinPct {
		return TheftEvent{}, false // no tank size — fall back to the % threshold
	}
	te := TheftEvent{
		Time: pt.Time, Lat: pt.Lat, Lon: pt.Lon,
		Address: joinAddr(pt.Jalan, pt.Kota, pt.Provinsi), Pct: round1(dropPct), IsMock: mock, EndTime: pt.Time,
	}
	if hasTank {
		te.Liters = round1(liters)
	}
	return te, true
}

// dedupThefts collapses falls that are the SAME theft, within ~250 m and
// samePlaceWindow of an earlier one, and adds them up: one siphoning shows up
// across several nearby readings, but it is one theft of the whole amount.
func dedupThefts(ts []TheftEvent) []TheftEvent {
	out := []TheftEvent{}
	for _, t := range ts {
		merged := false
		for i := range out {
			k := &out[i]
			near := t.Lat != nil && t.Lon != nil && k.Lat != nil && k.Lon != nil && haversine(*t.Lat, *t.Lon, *k.Lat, *k.Lon) < 0.25
			if near && t.Time.Sub(k.EndTime) < samePlaceWindow {
				k.Pct, k.Liters, k.CostRp = round1(k.Pct+t.Pct), round1(k.Liters+t.Liters), round0(k.CostRp+t.CostRp)
				k.EndTime = t.EndTime
				merged = true
				break
			}
		}
		if !merged {
			out = append(out, t)
		}
	}
	return out
}

// dedupRefuels collapses refuel readings that are the SAME fill — within
// ~250 m and samePlaceWindow of an earlier one, summing the rise, so
// one top-up shows as one event rather than several. Separate fills (a
// different place or a different time) stay apart.
//
// THE SUM IS NOT AN APPROXIMATION, and this is worth stating because the
// obvious "tidy" is to take the overall climb instead. A tank balance needs
// the GROSS fuel added: used = start − end + in. Over a long fill the truck
// is also burning, so the gauge sags between pieces of the ramp, and the
// overall peak-minus-floor is the fill MINUS that burn. Adding the pieces up
// is the closer answer, and taking the span instead would understate
// consumption by exactly the amount the engine used while standing there.
//
// So the split was never an arithmetic problem. It was a display one: three
// events for one visit to one pump.
func dedupRefuels(rs []RefuelEvent) []RefuelEvent {
	out := []RefuelEvent{}
	for _, r := range rs {
		merged := false
		for i := range out {
			k := &out[i]
			near := r.Lat != nil && r.Lon != nil && k.Lat != nil && k.Lon != nil &&
				haversine(*r.Lat, *r.Lon, *k.Lat, *k.Lon) < 0.25
			soon := r.Time.Sub(k.Time) < samePlaceWindow && k.Time.Sub(r.Time) < samePlaceWindow
			if near && soon {
				k.Pct = round1(k.Pct + r.Pct)
				k.Liters = round1(k.Liters + r.Liters)
				k.CostRp = round0(k.CostRp + r.CostRp)
				k.LevelAfterPct, k.seen = r.LevelAfterPct, r.seen
				merged = true
				break
			}
		}
		if !merged {
			out = append(out, r)
		}
	}
	return out
}

// fuelPt is one fuel-level reading with the fix it came on, so an event keeps
// its time and place.
type fuelPt struct {
	lvl float64
	p   telemetry.Position
}

// trustedLevels keeps the fuel readings a CAN gauge can be believed on: the
// engine running, and past the first gaugeSettleSec after it started.
//
// Observed on K-9467-BF, 26-27 October 2026. Parked all night at 52%, the
// tracker reported 8% for the 37 minutes the engine was off after a brief
// start, and 54% the moment it ran again: 150 L that neither burned nor came
// back, and it showed up as a refuel. At a pump on the Surabaya–Gempol toll,
// the gauge read 15% eleven seconds after the engine restarted, then 32, 48,
// 55, 61 over six minutes of driving: a damped gauge catching up with a fill,
// not fuel arriving at 30 km/h. With the engine off, or in the first two
// minutes after it starts, the reading is the gauge, not the tank.
//
// Ignition is followed over every fix, not only those carrying a level: the
// engine often starts on a fix that has no fuel reading. A device that never
// reports ignition keeps every reading; there is nothing to judge it by.
func trustedLevels(ps []telemetry.Position) []fuelPt {
	var out []fuelPt
	on, known := false, false
	var onSince time.Time // zero: the engine was already running when the window opened
	for _, p := range ps {
		if p.Ignition != nil {
			if *p.Ignition && known && !on {
				onSince = p.Time
			}
			on, known = *p.Ignition, true
		}
		lvl, ok := fuelLevelPct(p.Metadata)
		if !ok {
			continue
		}
		if p.Ignition == nil && !known {
			out = append(out, fuelPt{lvl, p})
			continue
		}
		if !on || p.Time.Sub(onSince).Seconds() < gaugeSettleSec {
			continue
		}
		out = append(out, fuelPt{lvl, p})
	}
	return out
}

// levelMedianWindow is how wide the smoothing window is, and it is the only
// number this detector is tuned on.
//
// A healthy reading on a CAN sender moves one point at a time. K-9467-BF,
// 13 December 2026, six hours and 637 fixes while the truck ran normally:
// 48 47 46 44 45 46 45 44 43 42 43 42 41 40 — not one change of three points
// or more. That is what the gauge does when nothing is wrong with it.
//
// Everything that ever went wrong on this truck was an EXCURSION: the level
// left that baseline and came back to it. Seven times in one night it fell
// 68 -> 54 and was back at 68 within ten minutes. Once it read 61 for a single
// fix between two hours of 100, then climbed back to 100 over eighteen. Twice
// it dropped forty points while the engine was off and recovered the moment it
// started. None of them moved the tank.
//
// A refuel is the one thing that DOES move it. 28 -> 52 and then 52 51 50 49.
// 36 -> 68 and then 68 67 66. 62 -> 100 and then 100 99 98 97 96. The level
// steps up, stays up, and resumes falling by burn.
//
// So the test is not the shape of the climb — not how fast it rose, not how
// far it fell first, not whether the floor was zero. Those are endless, and
// three guards written against three of them missed the fourth and threw away
// a real 72-litre fill for being three litres a minute too quick. The test is
// whether the BASELINE moved, and a median over a window longer than any
// excursion is what makes the two distinguishable: anything that comes back
// inside the window is erased, anything that persists is untouched.
//
// Eleven minutes, measured against 65 hours of this truck (2,847 fixes) and
// the October capture: every window from 11 to 45 minutes finds all three
// genuine fills and none of the ten phantoms, so the exact value is not
// load-bearing. Eleven is the shortest that still erases the longest dropout
// seen (eighteen minutes), and it reports the litres most accurately — the
// 72-litre fill measures 72.0 at eleven minutes and 66.0 at forty-five.
const levelMedianWindow = 11 * time.Minute

// smoothLevels replaces every reading with the median of the readings within
// half a window either side of it.
//
// The median, not the mean: a mean lets a 40-point dropout drag the baseline
// down in proportion to how deep it was, which is exactly the influence a
// wrong reading must not have. A median ignores it entirely as long as the
// good readings outnumber it, and in every excursion observed they do.
func smoothLevels(tr []fuelPt) []fuelPt {
	if len(tr) < 3 {
		return tr
	}
	half := levelMedianWindow / 2
	out := make([]fuelPt, len(tr))
	win := make([]float64, 0, 64)
	lo, hi := 0, 0
	for i, p := range tr {
		// Both ends only ever move forward: the series is in time order.
		for tr[lo].p.Time.Before(p.p.Time.Add(-half)) {
			lo++
		}
		for hi+1 < len(tr) && !tr[hi+1].p.Time.After(p.p.Time.Add(half)) {
			hi++
		}
		if hi < i {
			hi = i
		}
		win = win[:0]
		for _, q := range tr[lo : hi+1] {
			win = append(win, q.lvl)
		}
		sort.Float64s(win)
		// The position is the reading's own, not the median's: a refuel is
		// still placed where the truck was when the level moved.
		out[i] = fuelPt{lvl: medianOf(win, p.lvl), p: p.p}
	}
	return out
}

// levelSeries is the fuel series everything in this package is judged on: the
// readings the gauge can be believed on, without its false dips, smoothed.
//
// The median removes an excursion shorter than half its window, whichever way
// it goes. falseDips removes the ones that last longer, by where the level
// settles afterwards.
func levelSeries(ps []telemetry.Position, tank *float64) []fuelPt {
	tr := trustedLevels(ps)
	skip := falseDips(smoothLevels(tr), tank)
	kept := make([]fuelPt, 0, len(tr))
	for i, p := range tr {
		if !skip[i] {
			kept = append(kept, p)
		}
	}
	return smoothLevels(kept)
}

// levelsFrom cuts the series to the window asked for, keeping the reading just
// before it when the truck has not been somewhere else in between.
//
// That reading is the level the window opens on. Without it a fill that shows
// up on the first reading after midnight belongs to neither day: yesterday
// ends before it and today starts on it.
func levelsFrom(tr []fuelPt, from time.Time) []fuelPt {
	k := sort.Search(len(tr), func(i int) bool { return !tr[i].p.Time.Before(from) })
	if k == 0 || k == len(tr) {
		return tr[k:]
	}
	a, b := tr[k-1].p, tr[k].p
	if a.Lat == nil || a.Lon == nil || b.Lat == nil || b.Lon == nil ||
		haversine(*a.Lat, *a.Lon, *b.Lat, *b.Lon) > fuelLookbackMaxKm {
		return tr[k:]
	}
	return tr[k-1:]
}

// medianOf is the middle of the sorted readings. With an even count there are
// two middles, and it takes the one nearer own, the reading being smoothed.
//
// Never their average: at the edge of a dip the two middles are 30 and 5, and
// 17 is a level no sensor reported and no tank held. It then becomes the level
// the rest of the dip is measured against.
func medianOf(sorted []float64, own float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	lo, hi := sorted[(n-1)/2], sorted[n/2]
	if math.Abs(own-lo) <= math.Abs(hi-own) {
		return lo
	}
	return hi
}

// nearestFixCoords finds the fix closest in time to t that actually has a GPS
// coordinate, and returns its lat/lon plus address parts. Used to place an event
// (a refuel) whose own fix reported a sensor value but no position, so it can be
// pinned on the map instead of falling at (0,0). Returns nil lat if no fix in the
// window has coords at all.
func nearestFixCoords(ps []telemetry.Position, t time.Time) (lat, lon *float64, address, province string) {
	var best *telemetry.Position
	var bestGap time.Duration
	for i := range ps {
		if ps[i].Lat == nil || ps[i].Lon == nil {
			continue
		}
		gap := ps[i].Time.Sub(t)
		if gap < 0 {
			gap = -gap
		}
		if best == nil || gap < bestGap {
			best, bestGap = &ps[i], gap
		}
	}
	if best == nil {
		return nil, nil, "", ""
	}
	return best.Lat, best.Lon, joinAddr(best.Jalan, best.Kota, best.Provinsi), best.Provinsi
}

// mockTheftEvents fabricates the demo: the fixed-timestamp thefts (see
// mockTheftSpots) whose moment falls inside [from,to]. Each is placed on the real
// route fix nearest its time (fallback coords if none within 2h), so it appears
// once, in the same place, only when the window covers it.
func mockTheftEvents(from, to time.Time, ps []telemetry.Position, tank *float64, price float64) []TheftEvent {
	tankL := 250.0 // a typical truck tank, so the % reads sensibly
	if tank != nil && *tank > 0 {
		tankL = *tank
	}
	out := []TheftEvent{}
	for _, s := range mockTheftSpots {
		if s.at.Before(from) || !s.at.Before(to) {
			continue // this theft's moment isn't in the queried window
		}
		te := TheftEvent{IsMock: true, Time: s.at, Pct: round1(s.liters / tankL * 100), Liters: s.liters, CostRp: round0(s.liters * price)}
		// Snap onto the actual route: the fix closest in time to the fixed moment.
		var best *telemetry.Position
		var bestGap time.Duration
		for i := range ps {
			p := ps[i]
			if p.Lat == nil || p.Lon == nil || p.Time.IsZero() {
				continue
			}
			gap := p.Time.Sub(s.at)
			if gap < 0 {
				gap = -gap
			}
			if best == nil || gap < bestGap {
				best, bestGap = &ps[i], gap
			}
		}
		if best != nil && bestGap <= 2*time.Hour {
			te.Lat, te.Lon, te.Address = best.Lat, best.Lon, joinAddr(best.Jalan, best.Kota, best.Provinsi)
		} else {
			lat, lon := s.fbLat, s.fbLon
			te.Lat, te.Lon, te.Address = &lat, &lon, s.fbAddr
		}
		out = append(out, te)
	}
	return out
}

// RefuelEvent is one detected refuel (a fuel-level rise) with where + how much.
type RefuelEvent struct {
	Time     time.Time `json:"time"`
	Lat      *float64  `json:"lat" extensions:"x-nullable"`
	Lon      *float64  `json:"lon" extensions:"x-nullable"`
	Address  string    `json:"address"`
	Province string    `json:"province"`
	Pct      float64   `json:"pct"`      // level rise
	Liters   float64   `json:"liters"`   // tank × pct
	PriceRp  float64   `json:"price_rp"` // Rp/L applied (the company's)
	CostRp   float64   `json:"cost_rp"`  // liters × price
	// The tank level just before and just after the refuel.
	LevelBeforePct float64 `json:"level_before_pct"`
	LevelAfterPct  float64 `json:"level_after_pct"`

	seen time.Time // when the last rise of it was read
}

// TheftEvent is a suspected fuel theft (a large, fast level DROP that burning
// fuel can't explain — e.g. siphoning while parked). IsMock flags demo data.
type TheftEvent struct {
	Time    time.Time `json:"time"`
	Lat     *float64  `json:"lat" extensions:"x-nullable"`
	Lon     *float64  `json:"lon" extensions:"x-nullable"`
	Address string    `json:"address"`
	Pct     float64   `json:"pct"`     // level drop
	Liters  float64   `json:"liters"`  // tank × pct
	CostRp  float64   `json:"cost_rp"` // liters × price (value lost)
	IsMock  bool      `json:"is_mock"` // demo/sample event, not real telemetry

	// EndTime is when the last fall of it was read; the same as time for a
	// single fall.
	EndTime time.Time `json:"end_time,omitzero" validate:"optional"`
}

// FuelTrip is the actual-fuel picture for one vehicle over a time range.
type FuelTrip struct {
	Points     int     `json:"points"`
	DistanceKm float64 `json:"distance_km"`

	FuelReadings int      `json:"fuel_readings"` // points that carried a fuel level
	FuelStartPct *float64 `json:"fuel_start_pct" extensions:"x-nullable"`
	FuelEndPct   *float64 `json:"fuel_end_pct" extensions:"x-nullable"`

	TankLiters    *float64 `json:"tank_liters" extensions:"x-nullable"`     // from the vehicle record
	FuelRatioKmpl *float64 `json:"fuel_ratio_kmpl" extensions:"x-nullable"` // configured, for comparison

	UsedPct    *float64 `json:"used_pct" extensions:"x-nullable"`    // total drop (consumption), refuel-adjusted
	UsedLiters *float64 `json:"used_liters" extensions:"x-nullable"` // tank × used_pct (nil = no tank set)
	CostRp     *float64 `json:"cost_rp" extensions:"x-nullable"`     // used_liters × price

	RefuelPct    *float64      `json:"refuel_pct" extensions:"x-nullable"`
	RefuelLiters *float64      `json:"refuel_liters" extensions:"x-nullable"`
	RefuelCostRp *float64      `json:"refuel_cost_rp" extensions:"x-nullable"` // all refuels together
	RefuelEvents int           `json:"refuel_events"`
	Refuels      []RefuelEvent `json:"refuels"` // where + how much + cost, per refuel

	// Suspected fuel thefts (large fast drops). Always surfaced on the history —
	// no toggle — because a theft is not something to opt into seeing.
	Thefts []TheftEvent `json:"thefts"`
	// Null without a tank size, or when the gauge could not be read.
	TheftLiters *float64 `json:"theft_liters" extensions:"x-nullable"`

	KmplActual     *float64 `json:"kmpl_actual" extensions:"x-nullable"`     // distance ÷ used_liters (sensor-measured)
	KmplConfigured *float64 `json:"kmpl_configured" extensions:"x-nullable"` // = fuel_ratio_kmpl (echo)

	// Operating time over the window, from ignition + speed per fix.
	EngineHours *float64 `json:"engine_hours" extensions:"x-nullable"` // ignition-on time
	IdleHours   *float64 `json:"idle_hours" extensions:"x-nullable"`   // engine-on but speed ≈ 0
	MovingHours *float64 `json:"moving_hours" extensions:"x-nullable"` // engine-on and moving
	// Idle time at the idle litres per hour of the SOP. Null when no GPS point
	// says whether the engine was on, and for a period over 7 days, which is
	// worked out from only some of its GPS points. 0 when the truck did not idle.
	IdleCostRp *float64 `json:"idle_cost_rp" extensions:"x-nullable"`

	// What the distance would take at the set km/L, for a vehicle that sent no
	// fuel reading in the period. An estimate: idling is not in it.
	EstimatedLiters *float64 `json:"estimated_liters" extensions:"x-nullable"`
	EstimatedCostRp *float64 `json:"estimated_cost_rp" extensions:"x-nullable"`

	// Cost efficiency. Fuel cost basis is sensor-measured when a fuel sensor +
	// tank are set (captures idle burn); otherwise the configured km/L rate
	// (which does NOT see idle, so it under-counts on idle-heavy trips).
	CostBasis   string   `json:"cost_basis,omitempty" validate:"optional"` // "sensor" | "rate" | ""
	CostPerKm   *float64 `json:"cost_per_km" extensions:"x-nullable"`      // fuel cost ÷ distance
	CostPerHour *float64 `json:"cost_per_hour" extensions:"x-nullable"`    // fuel cost ÷ engine-on hours

	Note string `json:"note,omitempty" validate:"optional"`

	idleSec, movingSec float64
	dailyKm            *float64 // from the daily totals, for a sampled period
	balanceFailed      bool     // the tank balance came out below zero
}

// fuelTrip godoc
//
//	@Summary		Actual fuel used over a trip (from the fuel-level sensor)
//	@Description	Distance travelled (GPS) + fuel-level sensor drops → litres used, refuels, and REAL km/L for the window. A fall in the gauge that climbs back once the truck drives is a sensor fault: it is neither a theft nor, on the way up, a refuel. A suspected theft is therefore listed only after the truck has driven again. Falls back to a note when the vehicle has no fuel sensor or the level did not move. Every cost uses the fuel price in force for the company today (its own SOP price, or the national one), also for an older period.
//	@Tags			live-view
//	@Security		BearerAuth
//	@Produce		json
//	@Param			vehicle_id	path		int		true	"vehicle id"
//	@Param			from		query		string	true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param			to			query		string	true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Success		200	{object}	liveview.FuelTrip
//	@Failure		400	{object}	map[string]string
//	@Failure		404	{object}	map[string]string
//	@Failure		500	{object}	map[string]string
//	@Failure		502	{object}	map[string]string
//	@Failure		504	{object}	map[string]string
//	@Router			/v1/vehicles/{vehicle_id}/fuel-trip [get]
func (h *Handler) fuelTrip(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "vehicle_id"), 10, 64)
	if err != nil {
		httpx.InvalidQuery(w, &httpx.ParamError{Param: "vehicle_id", Msg: "invalid vehicle_id"})
		return
	}
	h.fuelTripFor(w, r, id, http.StatusGatewayTimeout)
}

// fuelTripFor is the body of the endpoint, shared with the by-plate route so the
// two cannot drift apart in their parameters or their output. slow is the status
// of a read that ran out of time.
func (h *Handler) fuelTripFor(w http.ResponseWriter, r *http.Request, id int64, slow int) {
	q := r.URL.Query()
	from, to, err := httpx.ParseRange(q)
	if err != nil {
		httpx.InvalidQuery(w, err)
		return
	}
	var out *FuelTrip
	err = h.inPeriodSlot(r.Context(), from, to, func() (err error) {
		out, err = h.svc.FuelTrip(r.Context(), auth.EffectiveTenant(r), id, from, to)
		return err
	})
	switch {
	case err == nil:
		httpx.JSON(w, http.StatusOK, out)
	case errors.Is(err, errVehicleNotFound):
		httpx.ErrorCode(w, http.StatusNotFound, "VEHICLE_NOT_FOUND", "", err.Error())
	case errors.Is(err, errTelemetry):
		httpx.ErrorCode(w, historyStatus(err, slow), "TELEMETRY_UNAVAILABLE", "", "fuel trip unavailable: "+err.Error())
	default:
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "fuel trip failed: "+err.Error())
	}
}

var (
	errVehicleNotFound = errors.New("vehicle not found")
	errTelemetry       = errors.New("telemetry unavailable")
)

// FuelTrip computes the actual-fuel analysis for a vehicle over [from,to]. A
// vehicle that is not the tenant's gives errVehicleNotFound, a failed telemetry
// read errTelemetry; one without a tracker gets empty figures and a note.
func (s *Service) FuelTrip(ctx context.Context, tenantID, vehicleID int64, from, to time.Time) (*FuelTrip, error) {
	var imei *string
	var ratio, tank *float64
	var rules sop.Settings
	if err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`SELECT t.imei, v.fuel_ratio_kmpl, v.fuel_tank_liters
			 FROM vehicles v LEFT JOIN trackers t ON t.id = v.tracker_id
			 WHERE v.id = $1`, vehicleID).Scan(&imei, &ratio, &tank)
		if errors.Is(err, pgx.ErrNoRows) {
			return errVehicleNotFound
		}
		if err != nil {
			return err
		}
		rules, err = sop.Load(ctx, tx, tenantID)
		return err
	}); err != nil {
		return nil, err
	}

	out := &FuelTrip{TankLiters: tank, FuelRatioKmpl: ratio, KmplConfigured: ratio, Refuels: []RefuelEvent{}, Thefts: []TheftEvent{}}
	if imei == nil {
		out.Note = "This vehicle has no GPS tracker, so there is no fuel data."
		return out, nil
	}

	all, err := s.positions(ctx, *imei, from.Add(-fuelLookback), from, to, fuelTripFields, periodPoints(from, to))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errTelemetry, err)
	}
	if periodPoints(from, to) > 0 {
		if km, _, ok := s.dailyTotals(ctx, *imei, from, to); ok {
			out.dailyKm = &km
		}
	}
	fuelFromPoints(out, *imei, all, from, to, rules, func(cands []riseCandidate) []RefuelEvent {
		return s.promoteAtStations(ctx, tenantID, cands)
	})
	if periodPoints(from, to) > 0 {
		out.IdleCostRp = nil
	}
	return out, nil
}

// fuelFromPoints fills out, which carries the tank size and the set km/L, from
// GPS points in time order. It reads nothing itself. The points start
// fuelLookback before from; without those hours a refuel or a loss at the start
// of the window can be missed. promote picks the climbs that count as refuels.
func fuelFromPoints(out *FuelTrip, imei string, all []telemetry.Position, from, to time.Time, rules sop.Settings, promote func([]riseCandidate) []RefuelEvent) {
	tank, ratio, price := out.TankLiters, out.FuelRatioKmpl, rules.FuelPricePerLitre
	hasTank := tank != nil && *tank > 0
	inWindow := func(ps []telemetry.Position) []telemetry.Position {
		return ps[sort.Search(len(ps), func(i int) bool { return !ps[i].Time.Before(from) }):]
	}
	track := trackerPoints(inWindow(all))
	still := out.dailyKm == nil && oneStop(stopClusters(track))
	switch {
	case out.dailyKm != nil:
		out.DistanceKm = *out.dailyKm
	case still:
		out.DistanceKm = 0
	default:
		out.DistanceKm = trackKm(track)
	}
	all = telemetry.FilterTeleports(all)
	// Everything but the fuel series is about the window alone.
	ps := inWindow(all)

	out.Points = len(ps)

	// Operating time from ignition + speed.
	// Time is summed over the gaps BETWEEN consecutive fixes; a gap longer than
	// maxTripGapSec is treated as offline (parked, not reporting) and skipped so
	// an overnight stop doesn't inflate engine hours.
	var engineSec, idleSec, movingSec float64
	// Fuel burned from the ECU's instantaneous fuel-rate (L/h), integrated over
	// engine-on time. This is the OBD path: vehicles that report "Fuel Rate" but
	// have no tank-level sensor still get real consumption/km-L/cost (and it
	// captures idle burn, which the configured km/L rate does not).
	var rateLiters float64
	for i := range ps {
		p := ps[i]
		if i > 0 && p.Ignition != nil && *p.Ignition {
			dt := p.Time.Sub(ps[i-1].Time).Seconds()
			if dt > 0 && dt <= maxTripGapSec {
				engineSec += dt
				if p.Speed != nil && *p.Speed > movingSpeed {
					movingSec += dt
				} else {
					idleSec += dt
				}
				if r, ok := fuelRate(p.Metadata); ok && r > 0 {
					rateLiters += r * dt / 3600.0 // L/h × h
				}
			}
		}
	}
	out.idleSec, out.movingSec = idleSec, movingSec
	if engineSec > 0 {
		out.EngineHours = ptrF(round1(engineSec / 3600))
		out.IdleHours = ptrF(round1(idleSec / 3600))
		out.MovingHours = ptrF(round1(movingSec / 3600))
	}
	if price > 0 && slices.ContainsFunc(ps, func(p telemetry.Position) bool { return p.Ignition != nil }) {
		out.IdleCostRp = ptrF(round0(math.Trunc(idleSec) / 3600 * rules.IdleRate() * price))
	}

	// Rp/km and Rp/hour, from the best fuel-cost basis available. Runs on both
	// exit paths (with or without a usable fuel sensor), so it's a closure.
	finish := func() {
		// Thefts: for the demo truck + window show exactly two mock spots at
		// DIFFERENT locations; otherwise dedupe close real detections (one
		// siphoning shows as several nearby readings) into one spot each.
		//
		// Note the demo REPLACES real detections rather than adding to them, so
		// while it was unconditionally on, any genuine siphoning on this truck
		// in this window was silently discarded. Another reason it defaults off.
		if demoTheftEnabled && imei == mockTheftIMEI && from.Before(mockTheftTo) && to.After(mockTheftFrom) {
			out.Thefts = mockTheftEvents(from, to, ps, tank, price)
		} else {
			out.Thefts = dedupThefts(out.Thefts)
		}
		if hasTank && (out.FuelStartPct != nil || len(out.Thefts) > 0) {
			var pct float64
			for _, th := range out.Thefts {
				pct += th.Pct
			}
			out.TheftLiters = ptrF(round1(*tank * pct / 100))
		}

		var costRp float64
		switch {
		case out.CostRp != nil && *out.CostRp > 0:
			costRp, out.CostBasis = *out.CostRp, "sensor"
		case ratio != nil && *ratio > 0 && out.DistanceKm > 0:
			costRp, out.CostBasis = out.DistanceKm / *ratio * price, "rate"
		default:
			return
		}
		if out.DistanceKm > 0 {
			out.CostPerKm = ptrF(round0(costRp / out.DistanceKm))
		}
		if engineSec > 0 {
			out.CostPerHour = ptrF(round0(costRp / (engineSec / 3600)))
		}
	}

	// Fuel level (%) per point, keeping the point so a refuel keeps its location.
	var fps []fuelPt
	for _, p := range ps {
		if lvl, ok := fuelLevelPct(p.Metadata); ok {
			fps = append(fps, fuelPt{lvl, p})
		}
	}
	out.FuelReadings = len(fps)

	if len(fps) < 2 {
		// No tank-level sensor. If the ECU reported a fuel RATE, we still have real
		// consumption — just not refuels/theft (those need a level to see a jump).
		if rateLiters > 0 {
			used := round1(rateLiters)
			costRp := rateLiters * price
			cost := round0(costRp)
			out.UsedLiters, out.CostRp, out.CostBasis = &used, &cost, "obd_rate"
			if tank != nil && *tank > 0 {
				up := round1(rateLiters / *tank * 100)
				out.UsedPct = &up
			}
			if out.DistanceKm > 0 {
				out.KmplActual = ptrF(round1(out.DistanceKm / rateLiters))
				out.CostPerKm = ptrF(round0(costRp / out.DistanceKm))
			}
			if engineSec > 0 {
				out.CostPerHour = ptrF(round0(costRp / (engineSec / 3600)))
			}
			out.Note = "Fuel from the engine's OBD fuel-rate — consumption, km/L and cost. Refuels and theft need a tank-level sensor."
			return
		}
		if ratio != nil && *ratio > 0 && len(fps) == 0 && (out.DistanceKm > 0 || still) {
			litres := out.DistanceKm / *ratio
			out.EstimatedLiters, out.EstimatedCostRp = ptrF(round1(litres)), ptrF(round0(litres*price))
		}
		out.Note = "No fuel-sensor readings in this window — showing distance only."
		finish() // still yields Rp/km + Rp/hour from the configured km/L rate
		return
	}

	// Theft: walk the raw series for large fast drops. Consumption is NOT summed
	// per drop — that counts a noisy sensor's down-and-up jitter as burnt fuel
	// and over-counts badly — it is derived from the tank BALANCE below
	// (start − end + refuels − thefts).
	for i := 1; i < len(fps); i++ {
		if d := fps[i-1].lvl - fps[i].lvl; d > 0 {
			// A big drop over a short interval is theft, not consumption — the
			// SAME detector the mock runs through.
			if te, ok := detectTheft(d, fps[i].p.Time.Sub(fps[i-1].p.Time).Minutes(), fps[i-1].p, fps[i].p, tank, rules.FuelTheftMinL, false); ok {
				out.Thefts = append(out.Thefts, te)
			}
		}
	}

	// The balance is taken between readings the gauge can be believed on. The
	// raw first and last readings are not that: a window that ends while the
	// engine is off can end on a level the tank never had (see trustedLevels).
	// Smoothed, so that one bad reading cannot be the start or the end of the
	// balance either: a window that opens or closes on a dropout would report
	// a tank that gained or lost forty points it never had.
	trusted := levelsFrom(levelSeries(all, tank), from)
	out.Thefts = wholeThefts(confirmThefts(out.Thefts, trusted), fps, trusted, stopRuns(ps))
	if hasTank {
		for i := range out.Thefts {
			litres := *tank * out.Thefts[i].Pct / 100
			out.Thefts[i].Liters, out.Thefts[i].CostRp = round1(litres), round0(litres*price)
		}
	}
	if len(trusted) < 2 {
		// The engine was off, or only just started, for the whole window. Falling
		// back to the raw readings would bring back exactly the level the tank
		// never had, so say plainly that the gauge could not be read.
		out.Note = "The engine was off for almost all of this period, and the fuel gauge cannot be " +
			"read with the engine off. Distance is shown; fuel used, refuels and suspected losses are not."
		finish()
		return
	}
	start, end := trusted[0].lvl, trusted[len(trusted)-1].lvl
	out.FuelStartPct, out.FuelEndPct = &start, &end

	// Refuels: every climb in the trusted series that sticks. See
	// refuelsFromRises for why this is no longer judged across stops.
	// A known SPBU under the truck vouches for a fill too small for the
	// sensor's own floor — it never invents one. See promoteAtStations.
	cands := risesInSeries(all, trusted, tank, theftsOfAFill(out.Thefts, fps)...)
	if hasTank {
		for i := range cands {
			cands[i].event.PriceRp, cands[i].event.CostRp = price, round0(*tank*cands[i].rise/100*price)
		}
	}
	out.Refuels = promote(cands)
	// Two stops at the same pump (the truck pulled forward) are one fill.
	out.Refuels = dedupRefuels(out.Refuels)
	for i := range out.Refuels {
		// A stop that began before the window is reported from its start.
		if out.Refuels[i].Time.Before(from) {
			out.Refuels[i].Time = from
		}
	}
	out.RefuelEvents = len(out.Refuels)
	var refuelPct float64
	for _, re := range out.Refuels {
		refuelPct += re.Pct
	}
	var theftPct float64
	for _, tf := range out.Thefts {
		theftPct += tf.Pct
	}
	// Fuel actually burned, by tank balance: what left the tank is the net level
	// fall plus everything that was added (refuels) minus what was siphoned
	// (thefts). This reconciles with the level + refuels a user can see, and does
	// not accumulate sensor jitter. Clamp at 0 (can't burn a negative amount).
	usedPct := start - end + refuelPct - theftPct
	// Kept before the clamp, because the clamp destroys the evidence that the
	// sum failed: a balance of -18 and a trip that genuinely burned nothing
	// both leave 0 behind, and they want opposite words.
	out.balanceFailed = usedPct < 0
	if usedPct < 0 {
		usedPct = 0
	}
	out.UsedPct = ptrF(round1(usedPct))
	if refuelPct > 0 {
		out.RefuelPct = ptrF(round1(refuelPct))
	}

	if tank != nil && *tank > 0 {
		usedL := *tank * usedPct / 100
		out.UsedLiters = ptrF(round1(usedL))
		out.CostRp = ptrF(round0(usedL * price))
		if refuelPct > 0 {
			out.RefuelLiters = ptrF(round1(*tank * refuelPct / 100))
			out.RefuelCostRp = ptrF(round0(*tank * refuelPct / 100 * price))
		}
		if usedL > 0 && out.DistanceKm > 0 {
			out.KmplActual = ptrF(round1(out.DistanceKm / usedL))
		}
	}

	// The note has to distinguish "nothing happened" from "the sum failed",
	// because the clamp above makes them look identical and they are not.
	//
	// Observed on K-9467-BF, 20-21 October: the balance came out NEGATIVE — the
	// level rose 46 points over a refuel the sensor sampled in pieces, and
	// refuels + thefts outweighed the fall — so used clamped to 0 and the panel
	// reported "0 L, Rp 0, fuel level did not change measurably" for a truck
	// that had driven 74 km and burned 26.6 L by its own CAN counter. Every
	// part of that sentence was wrong, and it read as reassurance.
	switch {
	case tank == nil || *tank == 0:
		out.Note = "Set a Fuel Tank (L) on the vehicle to convert % used into litres and km/L."
	case out.balanceFailed:
		// Deliberately silent, at the product owner's request (28 Oct 2026).
		//
		// This branch used to carry a paragraph explaining that the tank
		// balance had come out below zero. It was accurate and it was the
		// thing that finally made this fault visible — but it is English, it
		// is four lines long, and it sits on a panel a customer reads, where
		// CLAUDE.md asks for Bahasa and for brevity.
		//
		// The case is NOT silent to the reader: the console shows a dash
		// instead of a figure and a one-line Bahasa caveat of its own, so
		// nothing is reported as measured when it is not. This is the long
		// English version being dropped, not the warning.
		//
		// The branch stays rather than being deleted, so a failed balance
		// cannot fall through to the sentences below and be described as a
		// level that did not move — which is exactly the wrong explanation
		// this branch was added to stop.
	case usedPct == 0 && start != end:
		// The sum came out at exactly zero while the gauge moved. Rarer than
		// the case above and not the same thing: here the terms cancelled
		// rather than went negative.
		out.Note = "Fuel used came out at zero even though the level moved, so the refuels or " +
			"suspected losses recorded for this period cancel the fall exactly. The litres and " +
			"cost cannot be relied on."
	case usedPct == 0:
		out.Note = "Fuel level did not change measurably this trip (coarse 1% sensor) — km/L needs a longer trip."
	}
	finish()
}

// fuelLevelPct pulls "Fuel Level (CAN)" (a percentage) from a point's metadata.
func fuelLevelPct(md json.RawMessage) (float64, bool) {
	if len(md) == 0 {
		return 0, false
	}
	var m map[string]any
	if err := json.Unmarshal(md, &m); err != nil {
		return 0, false
	}
	for _, k := range []string{"Fuel Level (CAN)", "Fuel Level", "fuel_level"} {
		if v, ok := m[k]; ok {
			if f, ok := ioNum(v); ok {
				// Zero is the gauge saying nothing, not a tank saying empty.
				//
				// A CAN sender reports 0 when it has no answer — a frame the
				// bus never carried, a sender that has not woken. A truck at a
				// genuine 0% is stranded on the shoulder, not driving 374 km,
				// so nothing real is lost by refusing it.
				//
				// K-9467-BF, 13-15 December 2026: the level fell to 0 and came
				// back on the level the tank had never left. Each climb out of
				// that hole cleared refuelMinPct and was booked as a fill —
				// 39 L once and 114 L twice, Rp 1.815.000 of fuel nobody
				// bought. risenAndHeld cannot catch it, because the level it
				// climbs to is the true one and therefore holds. The floor is
				// the lie, so the floor is what has to go.
				if f <= 0 {
					return 0, false
				}
				return f, true
			}
		}
	}
	return 0, false
}

// deviceMoving reads the tracker's own Movement flag.
//
// Distinct from speed, and that difference is the whole point: a truck being
// shunted a few metres around a yard reports speed 0 with Movement 1, and the
// fuel in its tank sloshes exactly as much as it would at 40 km/h. Judging
// "is it stationary" by speed alone called that a theft.
func deviceMoving(md json.RawMessage) (bool, bool) {
	if len(md) == 0 {
		return false, false
	}
	var m map[string]any
	if err := json.Unmarshal(md, &m); err != nil {
		return false, false
	}
	for _, k := range []string{"Movement", "movement"} {
		if v, ok := m[k]; ok {
			if f, ok := ioNum(v); ok {
				return f > 0, true
			}
		}
	}
	return false, false
}

// fuelRate reads the ECU's instantaneous fuel consumption rate (litres/hour)
// from an OBD device's metadata. Distinct from fuel LEVEL: rate is what's being
// burned now, which integrates to consumption; it can't reveal a refuel or theft.
func fuelRate(md json.RawMessage) (float64, bool) {
	if len(md) == 0 {
		return 0, false
	}
	var m map[string]any
	if err := json.Unmarshal(md, &m); err != nil {
		return 0, false
	}
	for _, k := range []string{"Fuel Rate", "Fuel Rate (CAN)", "fuel_rate"} {
		if v, ok := m[k]; ok {
			if f, ok := ioNum(v); ok {
				return f, true
			}
		}
	}
	return 0, false
}

// ioNum coerces a JSON metadata value (number or numeric string) to float64.
func ioNum(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return f, true
		}
	case string:
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func ptrF(f float64) *float64  { return &f }
func round0(f float64) float64 { return float64(int64(f + 0.5)) }

// joinAddr builds a compact address from the geocoded parts, skipping blanks.
func joinAddr(parts ...string) string {
	out := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		if out != "" {
			out += ", "
		}
		out += p
	}
	return out
}
