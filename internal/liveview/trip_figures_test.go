package liveview

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/telemetry"
)

const (
	tripFiguresFile = "testdata/trip_figures.json"
	tripLimit       = 80.0
	tripIdleMin     = 10.0
)

// tripDepot is the geofence of these tests: every made-up trip starts there.
var tripDepot = struct {
	Name     string
	Lat, Lon float64
}{"Gudang Test", -7.0, 110.0}

type tripCase struct {
	name        string
	points      []telemetry.Position
	from, to    time.Time
	tank, ratio *float64
}

// tripFigures is what one case returns. Reads lists the telemetry requests of
// the three routes together.
type tripFigures struct {
	Fuel          json.RawMessage `json:"fuel"`
	Behavior      json.RawMessage `json:"behavior"`
	HistorySHA256 string          `json:"history_sha256"`
	Reads         []string        `json:"reads"`
}

// tripPart is n points, step apart. A level of 0 is a point without one.
type tripPart struct {
	n             int
	step          time.Duration
	on            bool
	speed, km     float64
	level, burned float64
}

var tripStart = time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)

func tripOf(parts ...tripPart) []telemetry.Position {
	out := []telemetry.Position{}
	at, km := tripStart, 0.0
	for _, part := range parts {
		for range part.n {
			at = at.Add(part.step)
			km += part.step.Hours()*part.speed + part.km
			lat, lon, speed, on := tripDepot.Lat, tripDepot.Lon+km/110, part.speed, part.on
			io := map[string]float64{}
			if part.level > 0 {
				io["Fuel Level (CAN)"] = part.level
			}
			if part.burned > 0 {
				io["Fuel Rate"] = part.burned
			}
			md, _ := json.Marshal(io)
			out = append(out, telemetry.Position{Time: at, Lat: &lat, Lon: &lon, Speed: &speed, Ignition: &on,
				Jalan: "Jalan Test", Provinsi: "Jawa Tengah", Metadata: md})
		}
	}
	return out
}

func tripCases(t *testing.T) []tripCase {
	t.Helper()
	wib := func(s string) time.Time {
		at, err := time.Parse(time.RFC3339, s+"+07:00")
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	m := time.Minute
	theft := []tripPart{{15, m, true, 40, 0, 50, 0}, {2, m, false, 0, 0, 50, 0}, {1, 5 * m, false, 0, 0, 42, 0}, {15, m, false, 0, 0, 42, 0}, {20, m, true, 40, 0, 42, 0}}
	gap := tripOf(tripPart{20, m, true, 50, 0, 60, 0}, tripPart{1, time.Hour, true, 50, 0, 52, 0}, tripPart{20, m, true, 90, 0, 52, 0})
	gap[8].Lat, gap[8].Lon = nil, nil
	farLat := -1.0
	gap[12].Lat = &farLat
	october := loadK9467(t, "2026-10-26T00:00:00Z", "2026-10-28T00:00:00Z")
	december := loadDecember(t)
	end := tripStart.Add(6 * time.Hour)
	return []tripCase{
		{"real truck, October", october, wib("2026-10-26T19:00:00"), wib("2026-10-27T09:00:00"), ptrF(340), ptrF(3)},
		{"real truck, December, whole days", december, wib("2026-12-13T00:00:00"), wib("2026-12-15T23:59:59"), ptrF(300), ptrF(3)},
		{"real truck, December, part of a day", december, wib("2026-12-13T12:30:00"), wib("2026-12-14T15:00:00"), ptrF(300), nil},
		{"no fuel sensor", tripOf(tripPart{30, m, true, 45, 0, 0, 0}, tripPart{30, m, true, 0, 0, 0, 0}), tripStart, end, ptrF(200), ptrF(3)},
		{"fuel rate only", tripOf(tripPart{30, m, true, 45, 0, 0, 14}, tripPart{30, m, true, 0, 0, 0, 2}), tripStart, end, ptrF(200), nil},
		{"no tank size", tripOf(theft...), tripStart, end, nil, ptrF(3)},
		{"no points", tripOf(), tripStart, end, ptrF(200), ptrF(3)},
		{"GPS gap, a point without a position and a jump", gap, tripStart, end, ptrF(200), nil},
		{"theft", tripOf(theft...), tripStart, end, ptrF(100), nil},
		{"refuel in several rises", tripOf(tripPart{20, m, true, 40, 0, 40, 0}, tripPart{10, m, true, 0, 0, 48, 0}, tripPart{10, m, true, 0, 0, 47, 0},
			tripPart{10, m, true, 0, 0, 58, 0}, tripPart{30, m, true, 0, 0, 57, 0}, tripPart{15, m, true, 0, 0, 70, 0}, tripPart{20, m, true, 40, 0, 70, 0}), tripStart, end, ptrF(200), nil},
		{"engine off", tripOf(tripPart{40, m, false, 0, 0, 50, 0}), tripStart, end, ptrF(200), nil},
		{"period starts inside the trip", tripOf(theft...), tripStart.Add(16*m + 30*time.Second), end, ptrF(100), nil},
	}
}

// sensorOnly keeps the climbs that need no filling station to be believed.
func sensorOnly(cands []riseCandidate) []RefuelEvent {
	var out []RefuelEvent
	for _, c := range cands {
		if c.accepted {
			out = append(out, c.event)
		}
	}
	return out
}

func loadTripFigures(t *testing.T) map[string]tripFigures {
	t.Helper()
	b, err := os.ReadFile(tripFiguresFile)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]tripFigures
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// sameJSON fails on the first line that differs.
func sameJSON(t *testing.T, what string, got, want any) {
	t.Helper()
	lines := func(v any) [][]byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := json.Indent(&out, b, "", " "); err != nil {
			t.Fatal(err)
		}
		return bytes.Split(out.Bytes(), []byte("\n"))
	}
	g, w := lines(got), lines(want)
	for i := range min(len(g), len(w)) {
		if !bytes.Equal(g[i], w[i]) {
			t.Errorf("%s, line %d: got %s, want %s", what, i+1, g[i], w[i])
			return
		}
	}
	if len(g) != len(w) {
		t.Errorf("%s: got %d lines, want %d", what, len(g), len(w))
	}
}

// One read, with the hours before the period, gives the figures of both routes.
func TestTripFiguresFromOneRead(t *testing.T) {
	saved := loadTripFigures(t)
	for _, c := range tripCases(t) {
		var read, period []telemetry.Position
		for _, p := range c.points {
			if p.Time.Before(c.from.Add(-fuelLookback)) || p.Time.After(c.to) {
				continue
			}
			read = append(read, p)
			if !p.Time.Before(c.from) {
				period = append(period, p)
			}
		}
		fuel := &FuelTrip{TankLiters: c.tank, FuelRatioKmpl: c.ratio, KmplConfigured: c.ratio, Refuels: []RefuelEvent{}, Thefts: []TheftEvent{}}
		fuelFromPoints(fuel, "IMEI", read, c.from, c.to, sop.Settings{FuelTheftMinL: 5, FuelPricePerLitre: 6800}, sensorOnly)
		sameJSON(t, c.name+", fuel", fuel, saved[c.name].Fuel)

		var want BehaviorResult
		if err := json.Unmarshal(saved[c.name].Behavior, &want); err != nil {
			t.Fatal(err)
		}
		got := behaviorFromPoints(trackerPoints(period), tripLimit, tripIdleMin, func(lat, lon float64) string {
			if haversine(lat, lon, tripDepot.Lat, tripDepot.Lon) <= 0.2 {
				return tripDepot.Name
			}
			return ""
		})
		markCutStops(got.Stops, trackerPoints(period), c.from, c.to)

		sameJSON(t, c.name+", stops", got.Stops, want.Stops)
		sameJSON(t, c.name+", events", got.Events, want.Events)
	}
}

// Twice the price is twice every cost, whatever the cost is based on.
func TestEveryFuelCostUsesTheGivenPrice(t *testing.T) {
	seen := map[string]int{}
	for _, c := range tripCases(t) {
		costs := func(price float64) map[string]float64 {
			out := &FuelTrip{TankLiters: c.tank, FuelRatioKmpl: c.ratio}
			fuelFromPoints(out, "IMEI", c.points, c.from, c.to, sop.Settings{FuelTheftMinL: 5, FuelPricePerLitre: price}, sensorOnly)
			got := map[string]float64{}
			for name, v := range map[string]*float64{"used": out.CostRp, "per km, " + out.CostBasis: out.CostPerKm, "per hour, " + out.CostBasis: out.CostPerHour} {
				if v != nil && *v > 0 {
					got[name] = *v
				}
			}
			if out.RefuelCostRp != nil {
				got["all refuels"] = *out.RefuelCostRp
			}
			for _, r := range out.Refuels {
				got["refuel"] += r.CostRp
				got["refuel price"] = r.PriceRp
			}
			for _, th := range out.Thefts {
				got["theft"] += th.CostRp
			}
			return got
		}
		one, two := costs(6800), costs(13600)
		for name, v := range one {
			if v > 0 {
				seen[name]++
			}
			if math.Abs(two[name]-2*v) > 3 { // each is rounded to a whole rupiah
				t.Errorf("%s, %s: %v at 6800 and %v at 13600", c.name, name, v, two[name])
			}
		}
	}
	for _, name := range []string{"used", "refuel", "all refuels", "refuel price", "theft", "per km, sensor", "per hour, sensor", "per km, rate", "per hour, rate", "per km, obd_rate", "per hour, obd_rate"} {
		if seen[name] == 0 {
			t.Errorf("no case has the cost %q", name)
		}
	}
}

// A tank of 200 L filled from 60 to 85 percent while the engine is off.
func TestRefuelWithTheEngineOff(t *testing.T) {
	m := time.Minute
	fill := []tripPart{{15, m, true, 40, 0, 60, 0}, {3, m, false, 0, 0, 60, 0}, {7, m, false, 0, 0, 85, 0}}
	drive := func(n int) []tripPart { return append(slices.Clone(fill), tripPart{n, m, true, 40, 0, 85, 0}) }
	// 30 L leave the parked tank in 5 minutes, then the truck drives on.
	loss := []tripPart{{1, m, false, 0, 0, 82, 0}, {1, m, false, 0, 0, 79, 0}, {1, m, false, 0, 0, 76, 0}, {1, m, false, 0, 0, 73, 0},
		{6, m, false, 0, 0, 70, 0}, {25, m, true, 40, 0, 70, 0}}
	var normal []tripPart
	for level := 70.0; level > 40; level-- {
		normal = append(normal, tripPart{6, m, true, 50, 0, level, 0})
	}
	normal = append(normal, tripPart{12, m, false, 0, 0, 41, 0})
	for level := 85.0; level > 70; level-- {
		normal = append(normal, tripPart{6, m, true, 50, 0, level, 0})
	}
	slosh := []tripPart{{15, m, true, 40, 0, 60, 0}}
	for range 20 {
		slosh = append(slosh, tripPart{2, m, false, 0, 0, 64, 0}, tripPart{2, m, false, 0, 0, 60, 0})
	}
	for _, c := range []struct {
		name                   string
		parts                  []tripPart
		refuelL, theftL, usedL float64
	}{
		{"the engine did not run again", fill, 0, 0, 0},
		{"the engine ran for less than 2 minutes", drive(1), 0, 0, 0},
		{"drove on for 12 minutes", drive(12), 50, 0, 0},
		{"drove on for 30 minutes, then the loss", append(drive(30), loss...), 50, 30, 0},
		{"drove on for 12 minutes, then the loss", append(drive(12), loss...), 50, 30, 0},
		{"drove on for 4 minutes, then the loss", append(drive(4), loss...), 50, 30, 0},
		{"a refuel in the middle of a normal trip", normal, 88, 0, 86},
		{"sloshed up and down while parked", append(slices.Clone(slosh), tripPart{25, m, true, 40, 0, 60, 0}), 0, 0, 0},
	} {
		tank := 200.0
		out := &FuelTrip{TankLiters: &tank}
		fuelFromPoints(out, "IMEI", tripOf(c.parts...), tripStart, tripStart.Add(6*time.Hour), sop.Settings{FuelTheftMinL: 5}, sensorOnly)
		var refuelL, theftL float64
		for _, r := range out.Refuels {
			refuelL += r.Liters
			if c.usedL == 0 && (r.LevelBeforePct != 60 || r.LevelAfterPct != 85) {
				t.Errorf("%s: refuel from %v to %v percent, want 60 to 85", c.name, r.LevelBeforePct, r.LevelAfterPct)
			}
		}
		for _, l := range out.Thefts {
			theftL += l.Liters
		}
		if refuelL != c.refuelL || theftL != c.theftL || *out.UsedLiters != c.usedL {
			t.Errorf("%s: refuel %v L, theft %v L, used %v L, want %v, %v and %v", c.name, refuelL, theftL, *out.UsedLiters, c.refuelL, c.theftL, c.usedL)
		}
	}
}
