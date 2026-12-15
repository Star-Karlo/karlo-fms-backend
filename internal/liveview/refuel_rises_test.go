package liveview

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/telemetry"
)

// The real trip, through the new detector: same answer as the stop-based one.
//
// K-9467-BF filled at Rest Area Km 754 on the Surabaya–Gempol toll — 24% going
// in, a damped gauge climbing to 61% over the first six minutes of driving
// out. The climb is therefore seen while MOVING, which is exactly where the
// original walk refused to look, and the pin still has to land at the rest
// area rather than on the motorway where the number caught up.
func TestRisesFindTheRealFillAndPlaceItAtTheRestArea(t *testing.T) {
	tank := 340.0
	ps := loadK9467(t, "2026-10-26T11:30:00Z", "2026-10-27T01:55:00Z")
	refuels := dedupRefuels(refuelsFromRises(ps, trustedLevels(ps), &tank))

	if len(refuels) != 1 {
		t.Fatalf("want exactly the rest-area refuel, got %d: %+v", len(refuels), refuels)
	}
	r := refuels[0]
	if !strings.Contains(r.Address, "Rest Area Km 754") {
		t.Errorf("refuel placed at %q, want Rest Area Km 754 — the gauge caught up on the "+
			"road, but the fuel went in at the stop", r.Address)
	}
	wib := r.Time.In(time.FixedZone("WIB", 7*3600))
	if wib.Format("02 Jan 15:04") != "26 Oct 19:34" {
		t.Errorf("refuel at %s, want 26 Oct 19:34 WIB, when the truck stopped", wib.Format("02 Jan 15:04"))
	}
	if math.Abs(r.Pct-37) > 1 {
		t.Errorf("refuel %.1f%%, want 37%% (24%% → 61%%)", r.Pct)
	}
}

// The overnight false reading is still not a refuel.
//
// Parked at Rembang at 52%, the tracker reported 8% for the 37 minutes the
// engine was off and 54% once it ran again. That 8% → 54% climb is the one
// the old detector booked as 150 L of fuel that neither burned nor arrived.
// It is excluded here for the same reason as before — trustedLevels drops
// engine-off readings — and this pins that the rise walk did not reintroduce
// it by reading the raw series.
func TestTheOvernightGaugeArtefactIsStillNotAFill(t *testing.T) {
	tank := 340.0
	ps := loadK9467(t, "2026-10-26T20:00:00Z", "2026-10-27T01:55:00Z")
	if rs := dedupRefuels(refuelsFromRises(ps, trustedLevels(ps), &tank)); len(rs) != 0 {
		t.Errorf("the engine-off reading was booked as %d refuel(s): %+v", len(rs), rs)
	}
}

// A ninety-minute ramp at a standstill — the case that broke the stop-based
// detector and the reason this one exists.
//
// A truck fuelled at its loading point and was then loaded for an hour and a
// half. The sender is damped and the truck is not moving, so the gauge crawls
// from 40% to 72% across the whole stop and there is never a settled level
// "coming out". The old detector measured a rise of almost nothing and
// dropped the fill; the balance then came out at 40 − 72 = −32 and clamped to
// a confident 0 L.
func TestASlowRampAtAStandstillIsAFill(t *testing.T) {
	tank := 340.0
	on := true
	at := time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC)

	type fix struct {
		min   float64
		speed float64
		lvl   float64
	}
	var fixes []fix
	// Driving in, steady at 40%.
	for m := 0.0; m < 20; m += 2 {
		fixes = append(fixes, fix{m, 45, 40})
	}
	// Standing at the loading point from 20 min. The gauge creeps up over
	// ninety minutes: no jump anywhere, just a climb that never stops.
	lvl := 40.0
	for m := 20.0; m <= 110; m += 3 {
		fixes = append(fixes, fix{m, 0, math.Round(lvl)})
		lvl += 32.0 / 30.0 // 40 → 72 across the load
	}
	// Away again, holding at 72%.
	for m := 115.0; m <= 140; m += 5 {
		fixes = append(fixes, fix{m, 45, 72})
	}

	var ps []telemetry.Position
	for _, f := range fixes {
		speed := f.speed
		md, _ := json.Marshal(map[string]any{"Fuel Level (CAN)": f.lvl})
		ps = append(ps, telemetry.Position{
			Time:  at.Add(time.Duration(f.min * float64(time.Minute))),
			Speed: &speed, Ignition: &on, Metadata: md,
		})
	}

	rs := dedupRefuels(refuelsFromRises(ps, trustedLevels(ps), &tank))
	if len(rs) != 1 {
		t.Fatalf("a 32-point climb across a 90-minute load was not seen as a fill: got %d. "+
			"This is the trip that reported 0 L over 124 km.", len(rs))
	}
	if math.Abs(rs[0].Pct-32) > 2 {
		t.Errorf("fill measured at %.1f%%, want about 32%% (40%% → 72%%)", rs[0].Pct)
	}
	// Placed where the truck stood, not where the gauge happened to be read.
	if rs[0].Time.Sub(at).Minutes() > 25 {
		t.Errorf("fill placed %.0f min in, want at the stop that began at 20 min",
			rs[0].Time.Sub(at).Minutes())
	}
}

// A slosh is not a fill. The level reads high for one fix on a bad road and
// is back where it was by the next; counting it invents fuel that was never
// bought. This is the hold check, and it is the only thing between this
// detector and a noisy sender.
func TestABumpIsStillNotAFill(t *testing.T) {
	tank := 340.0
	on := true
	at := time.Date(2026, 10, 26, 3, 0, 0, 0, time.UTC)
	var ps []telemetry.Position
	for i, lvl := range []float64{40, 40, 40, 55, 40, 40, 39, 39} {
		speed := 40.0
		md, _ := json.Marshal(map[string]any{"Fuel Level (CAN)": lvl})
		ps = append(ps, telemetry.Position{
			Time: at.Add(time.Duration(i) * 90 * time.Second), Speed: &speed, Ignition: &on, Metadata: md,
		})
	}
	if rs := refuelsFromRises(ps, trustedLevels(ps), &tank); len(rs) != 0 {
		t.Errorf("a 15-point spike that vanished was booked as %d refuel(s): %+v", len(rs), rs)
	}
}

// A dip mid-climb must not split one fill into two that each fall under the
// threshold — which would drop both and leave the balance short by the whole
// tank. A damped sender wobbles on the way up; the climb is one event.
func TestAWobbleDoesNotSplitAFill(t *testing.T) {
	tank := 340.0
	on := true
	at := time.Date(2026, 10, 26, 3, 0, 0, 0, time.UTC)
	var ps []telemetry.Position
	// 40 → 72 with a one-point sag partway up, then held.
	for i, lvl := range []float64{40, 40, 48, 55, 54, 63, 70, 72, 72, 72, 72, 72} {
		speed := 0.0
		md, _ := json.Marshal(map[string]any{"Fuel Level (CAN)": lvl})
		ps = append(ps, telemetry.Position{
			Time: at.Add(time.Duration(i) * 3 * time.Minute), Speed: &speed, Ignition: &on, Metadata: md,
		})
	}
	rs := refuelsFromRises(ps, trustedLevels(ps), &tank)
	if len(rs) != 1 {
		t.Fatalf("the wobble split one fill into %d: %+v", len(rs), rs)
	}
	if math.Abs(rs[0].Pct-32) > 1 {
		t.Errorf("fill measured at %.1f%%, want 32%% — the whole climb, not a piece of it", rs[0].Pct)
	}
}

// A top-up below the sensor-only floor is held back, not thrown away.
//
// 20 litres into a 340-litre tank moves the gauge about six points — under
// refuelMinPct, so the sensor alone cannot tell it from noise. It becomes a
// candidate rather than a refuel, and only a filling station under the truck
// promotes it (promoteAtStations). What must never happen is the climb being
// discarded at this stage, because then no amount of corroboration can bring
// it back and the balance loses the litres for good.
func TestASmallTopUpSurvivesAsACandidate(t *testing.T) {
	tank := 340.0
	on := true
	at := time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC)
	var ps []telemetry.Position
	// Standing still for twenty minutes while the gauge climbs 40 → 46.
	for i, lvl := range []float64{40, 40, 41, 43, 45, 46, 46, 46, 46, 46} {
		speed := 0.0
		md, _ := json.Marshal(map[string]any{"Fuel Level (CAN)": lvl})
		ps = append(ps, telemetry.Position{
			Time: at.Add(time.Duration(i) * 3 * time.Minute), Speed: &speed, Ignition: &on, Metadata: md,
		})
	}
	trusted := trustedLevels(ps)

	// Not a refuel on the sensor alone.
	if rs := refuelsFromRises(ps, trusted, &tank); len(rs) != 0 {
		t.Errorf("a 6-point climb was accepted without corroboration: %+v", rs)
	}
	// But still a candidate, with the dwell that lets a station vouch for it.
	cands := risesInSeries(ps, trusted, &tank)
	if len(cands) != 1 {
		t.Fatalf("the top-up was discarded: got %d candidates, want 1", len(cands))
	}
	if cands[0].accepted {
		t.Error("a 6-point climb must not be accepted on the sensor alone")
	}
	if cands[0].dwellMin < stationDwellMin {
		t.Errorf("dwell %.0f min, want at least %.0f so a station can vouch for it",
			cands[0].dwellMin, stationDwellMin)
	}
}

// Noise is still noise. One or two points of sender wobble is below
// riseMinPct and must not even become a candidate — otherwise every truck
// parked near a filling station collects phantom top-ups.
func TestSenderWobbleIsNotEvenACandidate(t *testing.T) {
	tank := 340.0
	on := true
	at := time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC)
	var ps []telemetry.Position
	for i, lvl := range []float64{40, 41, 40, 41, 42, 41, 41, 41} {
		speed := 0.0
		md, _ := json.Marshal(map[string]any{"Fuel Level (CAN)": lvl})
		ps = append(ps, telemetry.Position{
			Time: at.Add(time.Duration(i) * 3 * time.Minute), Speed: &speed, Ignition: &on, Metadata: md,
		})
	}
	if cands := risesInSeries(ps, trustedLevels(ps), &tank); len(cands) != 0 {
		t.Errorf("sender wobble became %d candidate(s): %+v", len(cands), cands)
	}
}

// One visit to one tank is one event, even when the gauge reports the climb
// in pieces across ninety minutes.
//
// 28 Oct 2026: a truck fuelled at its loading point and was then loaded. The
// damped sender climbed in steps, the walk saw two separate runs, and the
// first and last were sixty-five minutes apart — outside the old one-hour
// merge window — so a driver who filled once was shown two refuels.
//
// The LITRES must not change. The merge sums the pieces, which is the gross
// fuel added; taking the overall span instead would quietly understate
// consumption by whatever the engine burned while standing there.
func TestOneVisitToOnePumpIsOneEvent(t *testing.T) {
	lat, lon := -7.45, 112.70
	at := time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC)
	rs := dedupRefuels([]RefuelEvent{
		{Time: at, Lat: &lat, Lon: &lon, Pct: 18, Liters: 61, CostRp: 414800},
		// The rest of the same ramp, sixty-five minutes later: one hour apart
		// was the old cut-off and it fell on the wrong side of it.
		{Time: at.Add(65 * time.Minute), Lat: &lat, Lon: &lon, Pct: 14, Liters: 48, CostRp: 326400},
	})
	if len(rs) != 1 {
		t.Fatalf("one fill reported as %d events: %+v", len(rs), rs)
	}
	if rs[0].Pct != 32 {
		t.Errorf("merged to %.1f%%, want 32%% — the pieces are summed, because a tank "+
			"balance needs the gross fuel added, not the net climb", rs[0].Pct)
	}
	if rs[0].Liters != 109 {
		t.Errorf("merged to %.0f L, want 109 L", rs[0].Liters)
	}
}

// Two fills at genuinely different places stay apart, however close in time.
// Widening the window must not start folding a pump on the toll into a bowser
// at the yard.
func TestTwoPlacesStayTwoFills(t *testing.T) {
	lat1, lon1 := -7.45, 112.70
	lat2, lon2 := -7.50, 112.90 // tens of kilometres away
	at := time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC)
	rs := dedupRefuels([]RefuelEvent{
		{Time: at, Lat: &lat1, Lon: &lon1, Pct: 18},
		{Time: at.Add(40 * time.Minute), Lat: &lat2, Lon: &lon2, Pct: 14},
	})
	if len(rs) != 2 {
		t.Errorf("two fills at different places merged into %d: %+v", len(rs), rs)
	}
}

// And the same place on a different day is a different fill. The window is
// three hours, not "anywhere on this trip".
func TestTheSamePumpTomorrowIsANewFill(t *testing.T) {
	lat, lon := -7.45, 112.70
	at := time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC)
	rs := dedupRefuels([]RefuelEvent{
		{Time: at, Lat: &lat, Lon: &lon, Pct: 18},
		{Time: at.Add(20 * time.Hour), Lat: &lat, Lon: &lon, Pct: 30},
	})
	if len(rs) != 2 {
		t.Errorf("two visits a day apart merged into %d: %+v", len(rs), rs)
	}
}

// A sensor dropout to 0 is not a fill.
//
// K-9467-BF, 13-15 December 2026. The sender fell to 0 while the ignition flag
// still read on — so trustedLevels kept the reading — and returned to the level
// the tank had never left. The climb out of that hole is big, sustained and
// sits at a stop, so every guard this file owns passes it: riseNoisePct sees no
// dip, risenAndHeld sees a level that holds because it is the TRUE level, and
// refuelMinPct is cleared three times over.
//
// It was booked as 39 L once and 114 L twice. Worse than the phantom litres is
// where they land: usedPct = start - end + refuelPct, so every invented litre
// was also charged as burned, and the panel reported 288 L and 1.3 km/L for a
// truck that had done 374 km.
func TestASensorDropoutToZeroIsNotAFill(t *testing.T) {
	tank := 300.0
	on := true
	at := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)

	var ps []telemetry.Position
	add := func(i int, lvl, speed float64) {
		md, _ := json.Marshal(map[string]any{"Fuel Level (CAN)": lvl})
		ps = append(ps, telemetry.Position{
			Time:  at.Add(time.Duration(i) * 3 * time.Minute),
			Speed: &speed, Ignition: &on, Metadata: md,
		})
	}
	i := 0
	for ; i < 6; i++ { // running, the tank really at 38%
		add(i, 38, 45)
	}
	for ; i < 18; i++ { // the sender drops out for half an hour, truck standing
		add(i, 0, 0)
	}
	for ; i < 34; i++ { // and comes back on the level it never left
		add(i, 38, 45)
	}

	if rs := dedupRefuels(refuelsFromRises(ps, trustedLevels(ps), &tank)); len(rs) != 0 {
		t.Errorf("a 0%% -> 38%% dropout was booked as %d refuel(s): %+v — that is 114 L "+
			"and Rp 775.000 of fuel that never entered the tank", len(rs), rs)
	}
}

// ...and the guard must not swallow a genuine fill of a nearly-empty tank.
//
// The floor that matters is 0, which the sender cannot mean literally. A truck
// that comes in on its last few percent and fills to the top is the case this
// panel exists for, and it has to survive.
func TestAFillFromANearlyEmptyTankIsStillAFill(t *testing.T) {
	tank := 300.0
	on := true
	at := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)

	var ps []telemetry.Position
	add := func(i int, lvl, speed float64) {
		md, _ := json.Marshal(map[string]any{"Fuel Level (CAN)": lvl})
		ps = append(ps, telemetry.Position{
			Time:  at.Add(time.Duration(i) * 3 * time.Minute),
			Speed: &speed, Ignition: &on, Metadata: md,
		})
	}
	i := 0
	for ; i < 6; i++ { // limping in on 4%
		add(i, 4, 40)
	}
	for ; i < 10; i++ { // standing at the pump, the gauge climbing
		add(i, 4+float64(i-5)*14, 0)
	}
	for ; i < 26; i++ { // away again, full and holding
		add(i, 60, 40)
	}

	rs := dedupRefuels(refuelsFromRises(ps, trustedLevels(ps), &tank))
	if len(rs) != 1 {
		t.Fatalf("a real 4%% -> 60%% fill was dropped: got %d refuel(s): %+v", len(rs), rs)
	}
	if math.Abs(rs[0].Pct-56) > 2 {
		t.Errorf("fill measured at %.1f%%, want about 56%% (4%% -> 60%%)", rs[0].Pct)
	}
}

// realSeries builds positions from readings as the tracker actually sent them.
func realSeries(t *testing.T, rows [][3]any) []telemetry.Position {
	t.Helper()
	on := true
	var ps []telemetry.Position
	for _, r := range rows {
		ts, err := time.Parse(time.RFC3339, r[0].(string))
		if err != nil {
			t.Fatalf("bad timestamp %v: %v", r[0], err)
		}
		lvl := float64(r[1].(int))
		speed := float64(r[2].(int))
		md, _ := json.Marshal(map[string]any{"Fuel Level (CAN)": lvl})
		ps = append(ps, telemetry.Position{Time: ts, Speed: &speed, Ignition: &on, Metadata: md})
	}
	return ps
}

// A sender railing to full scale is not a fill. REAL READINGS.
//
// K-9467-BF, 14 December 2026. The tank sat at 62% for nine minutes at a
// standstill, then read 100% on the very next fix as the truck pulled away,
// and held exactly 100 — the top of the sender's range — for every reading
// after. 38 points on a 300 L tank is 114 L in 90 seconds: 76 L/min, when a
// forecourt pump manages about 40.
//
// risenAndHeld passes it for the worst possible reason: it DID hold. The ECU's
// own Fuel Consumed counter climbed straight through the jump, so the engine
// was burning the whole time and nothing was poured in.
func TestAFullScaleSensorPegIsNotAFill(t *testing.T) {
	tank := 300.0
	ps := realSeries(t, [][3]any{
		{"2026-12-14T05:12:05Z", 62, 0},
		{"2026-12-14T05:13:35Z", 62, 0},
		{"2026-12-14T05:15:05Z", 62, 0},
		{"2026-12-14T05:17:15Z", 62, 0},
		{"2026-12-14T05:18:45Z", 62, 0},
		{"2026-12-14T05:20:15Z", 62, 0},
		{"2026-12-14T05:21:45Z", 100, 12},
		{"2026-12-14T05:23:15Z", 100, 39},
		{"2026-12-14T05:24:45Z", 100, 32},
		{"2026-12-14T05:26:15Z", 100, 37},
		{"2026-12-14T05:27:45Z", 100, 25},
		{"2026-12-14T05:29:15Z", 100, 24},
	})
	if rs := dedupRefuels(refuelsFromRises(ps, trustedLevels(ps), &tank)); len(rs) != 0 {
		t.Errorf("a 62%% -> 100%% sensor peg was booked as %d refuel(s): %+v — "+
			"114 L and Rp 775.200 at 76 L/min, on a truck that was accelerating away", len(rs), rs)
	}
}

// A droop that comes back is not a fill either. REAL READINGS.
//
// Same truck, five hours earlier: 67% falls to 54% in THIRTEEN SECONDS and is
// back at 68% three minutes later. The fall is 180 L/min, which the theft
// detector correctly refuses to believe (theftMaxLitresPerMin is 60) — and
// then the climb out of it was booked as 39 L of fuel. Falls were judged on
// physics; rises were not.
//
// Too slow for the rate guard (13 points across a 90-second cadence is only
// 26 L/min), and riseHoldMin cannot see it because the level it returns to is
// the real one. The round trip is the only tell.
func TestADroopThatRecoversIsNotAFill(t *testing.T) {
	tank := 300.0
	ps := realSeries(t, [][3]any{
		{"2026-12-14T01:12:17Z", 67, 0},
		{"2026-12-14T01:15:17Z", 67, 0},
		{"2026-12-14T01:18:17Z", 67, 0},
		{"2026-12-14T01:19:12Z", 67, 0},
		{"2026-12-14T01:19:25Z", 54, 0},
		{"2026-12-14T01:20:44Z", 54, 0},
		{"2026-12-14T01:22:14Z", 68, 0},
		{"2026-12-14T01:23:44Z", 68, 0},
		{"2026-12-14T01:25:14Z", 67, 0},
		{"2026-12-14T01:27:34Z", 67, 0},
		{"2026-12-14T01:29:04Z", 67, 0},
		{"2026-12-14T01:30:34Z", 67, 0},
		{"2026-12-14T01:32:04Z", 67, 0},
	})
	if rs := dedupRefuels(refuelsFromRises(ps, trustedLevels(ps), &tank)); len(rs) != 0 {
		t.Errorf("a 67%% -> 54%% -> 68%% droop was booked as %d refuel(s): %+v — "+
			"the tank ended where it started", len(rs), rs)
	}
}
