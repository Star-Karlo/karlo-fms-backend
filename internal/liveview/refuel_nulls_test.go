package liveview

import (
	"encoding/json"
	"testing"

	"github.com/karlo/fms-backend/internal/sop"
)

// Telemetry stores "Fuel Level (CAN)": null when the gauge cannot be believed.
// Such a fix carries no level; it is not a zero and not the end of the series.
func TestANullLevelIsNoReading(t *testing.T) {
	if v, ok := fuelLevelPct(json.RawMessage(`{"Fuel Level (CAN)":null,"_fuel_null":"engine_off"}`)); ok {
		t.Fatalf("null read as %v", v)
	}
	ps := track(leg{62, 20, 40}, leg{61, 20, 0}, leg{100, 30, 40})
	for i := 20; i < 40; i++ {
		ps[i].Metadata = json.RawMessage(`{"Fuel Level (CAN)":null}`)
	}
	tank := 300.0
	got := risesInSeries(ps, levelSeries(ps, &tank), &tank)
	if len(got) != 1 || got[0].rise != 38 {
		t.Fatalf("want the one 38-point fill across the nulls, got %+v", got)
	}
}

// 354002392596845, 12 December 2026, shunting in a port: the level read 62 for
// five minutes between two hours of 50. The engine restarted before and after,
// which nulls the readings around it, so the fall back to 50 was first seen
// more than ten minutes after the peak and was booked as a 12-point fill.
func TestASloshBetweenNullsIsNotARefuel(t *testing.T) {
	ps := track(leg{50, 30, 0}, leg{50, 3, 0}, leg{62, 4, 0}, leg{50, 18, 0}, leg{50, 40, 40})
	for i := range ps {
		if (i >= 30 && i < 33) || (i >= 37 && i < 45) {
			ps[i].Metadata = json.RawMessage(`{"Fuel Level (CAN)":null}`)
		}
	}
	tank := 300.0
	for _, r := range refuelsFromRises(ps, levelSeries(ps, &tank), &tank) {
		t.Errorf("booked %v points at %s", r.Pct, r.Time)
	}
	out := &FuelTrip{TankLiters: &tank}
	fuelFromPoints(out, "IMEI", ps, ps[0].Time, ps[len(ps)-1].Time, sop.Settings{FuelTheftMinL: 5}, sensorOnly)
	if len(out.Refuels) != 0 {
		t.Errorf("the fall back was taken for a theft of a fill: %+v", out.Refuels)
	}
}
