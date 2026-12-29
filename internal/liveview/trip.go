package liveview

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/routing"
	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// tripFields is fuelTripFields plus the part of the address only stops and
// events use.
var tripFields = append([]string{"kecamatan"}, fuelTripFields...)

// tripFromGrace accepts the latest 7 days from a caller that worked them out
// just before midnight UTC, when the oldest day leaves the hot tier. The read
// still starts at the hot tier.
const tripFromGrace = time.Minute

const flagPartialMatch = "partialMatch"

// TripFuelEvent is one refuel or one suspected fuel theft.
type TripFuelEvent struct {
	Time time.Time `json:"time"`
	// EndTime is when the last fall of a theft was read. A refuel does not have it.
	EndTime time.Time `json:"end_time,omitzero" validate:"optional"`
	Lat     *float64  `json:"lat" extensions:"x-nullable"`
	Lon     *float64  `json:"lon" extensions:"x-nullable"`
	Address string    `json:"address"`
	// Pct is how much the tank level rose (refuel) or fell (theft).
	Pct float64 `json:"pct"`
	// Liters is left out when the vehicle has no tank size.
	Liters *float64 `json:"liters,omitempty" validate:"optional"`
	// LevelBeforePct and LevelAfterPct are the tank level around a refuel. A
	// theft does not have them.
	LevelBeforePct *float64 `json:"level_before_pct,omitempty" validate:"optional"`
	LevelAfterPct  *float64 `json:"level_after_pct,omitempty" validate:"optional"`
}

// Trip is what one GPS read says about a period. A figure that could not be
// measured is left out, never 0.
type Trip struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// DistanceKm is measured along roads and includes GPSOffKm. Left out with
	// fewer than two GPS points, and with the flag partialMatch.
	DistanceKm *float64 `json:"distance_km,omitempty" validate:"optional"`
	// GPSOffKm is the road across the GPS silences over 10 minutes.
	GPSOffKm *float64 `json:"gps_off_km,omitempty" validate:"optional"`
	// GPSOffTotalS and GPSOffLongestS count every silence over 10 minutes, the
	// start and the end of the period included.
	GPSOffTotalS   int64 `json:"gps_off_total_s"`
	GPSOffLongestS int64 `json:"gps_off_longest_s"`
	// IdleS is engine on and standing still, MovingS engine on and driving.
	// Left out when no GPS point says whether the engine is on.
	IdleS   *int64 `json:"idle_s,omitempty" validate:"optional"`
	MovingS *int64 `json:"moving_s,omitempty" validate:"optional"`
	// IdleLph is the fuel an idling engine burns in litres per hour, from the
	// company's SOP.
	IdleLph float64 `json:"idle_lph"`
	// FuelUsedLiters is left out without a tank size (a tank level sensor needs
	// it), when the tank balance is below zero, and for a vehicle without a fuel
	// sensor that has no km per litre set.
	FuelUsedLiters *float64 `json:"fuel_used_liters,omitempty" validate:"optional"`
	// FuelBasis says where FuelUsedLiters comes from: the tank level, the fuel
	// rate of the engine, or an estimate from the distance and the km per litre
	// set on the vehicle. An estimate has no KmPerLiter.
	FuelBasis  string   `json:"fuel_basis,omitempty" enums:"sensor,obd_rate,estimate" validate:"optional"`
	KmPerLiter *float64 `json:"km_per_liter,omitempty" validate:"optional"`
	// Line is the path on the roads as [lon, lat], or the GPS points when the
	// roads could not be matched.
	Line [][2]float64 `json:"line"`
	// PieceStarts are the indexes in Line where a new piece starts: the line
	// from the point before it was not seen.
	PieceStarts []int `json:"piece_starts"`
	// SpeedLine is the path through the GPS points themselves, with the time,
	// speed and address of each point. It does not follow the roads.
	SpeedLine SpeedLine `json:"speed_line"`
	// Stops are at least as long as the stop limit of the company's SOP.
	Stops []IdleStop `json:"stops"`
	// Overspeed has one entry for each GPS point above the speed limit of the
	// company's SOP.
	Overspeed []BehaviorEvent `json:"overspeed"`
	// Refuels and Thefts are left out when the tank level could not be read.
	Refuels []TripFuelEvent `json:"refuels,omitzero" validate:"optional"`
	Thefts  []TripFuelEvent `json:"thefts,omitzero" validate:"optional"`
	// Flags says why a figure is missing. partialMatch: the roads were matched
	// only partly or not at all, so there is no distance and no km per litre.
	Flags []string `json:"flags"`
}

// integrationTrip godoc
//
//	@Summary		The figures and map points of a trip, from one GPS read
//	@Description	Distance on roads with GPS silences filled, engine idle and moving time, fuel used, the line, stops, overspeed points, refuels and suspected fuel thefts of the tracker IMEI, all from the same GPS points. The IMEI is looked up in the caller's account only. The period is at most 7 days and must lie in telemetry's hot history (from midnight UTC, 7 days ago by default); an older one answers 400 PERIOD_TOO_OLD. A figure that could not be measured is left out, never 0. Stops and overspeed use the limits of the company's SOP. Accepts a per-tenant API token or a user login.
//	@Tags			integration
//	@Security		BearerAuth
//	@Produce		json
//	@Param			imei	path		string	true	"tracker IMEI"
//	@Param			from	query		string	true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param			to		query		string	true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Success		200		{object}	liveview.Trip
//	@Failure		400		{object}	map[string]string
//	@Failure		401		{object}	map[string]string
//	@Failure		404		{object}	map[string]string
//	@Failure		500		{object}	map[string]string
//	@Failure		502		{object}	map[string]string
//	@Router			/v1/integration/vehicles/{imei}/trip [get]
func (h *Handler) integrationTrip(w http.ResponseWriter, r *http.Request) {
	from, to, err := httpx.ParseRange(r.URL.Query())
	if err != nil {
		httpx.InvalidQuery(w, err)
		return
	}
	hot := hotStart(time.Now(), h.hotDays)
	switch {
	case !to.After(from):
		httpx.InvalidQuery(w, &httpx.ParamError{Param: "to", Msg: "to must be after from"})
		return
	case to.Sub(from) > maxBulkWindow:
		httpx.InvalidQuery(w, &httpx.ParamError{Param: "from", Msg: "the period must be 7 days or less"})
		return
	case from.Before(hot.Add(-tripFromGrace)):
		httpx.ErrorCode(w, http.StatusBadRequest, "PERIOD_TOO_OLD", "from", "from must be on or after "+hot.Format(time.RFC3339))
		return
	}
	ctx := r.Context()
	out, err := h.trip(ctx, auth.TenantID(ctx), chi.URLParam(r, "imei"), from, to, hot)
	answerTrip(ctx, w, out, err)
}

func answerTrip(ctx context.Context, w http.ResponseWriter, out *Trip, err error) {
	switch {
	case err == nil:
		httpx.JSON(w, http.StatusOK, out)
	case ctx.Err() != nil: // the caller went away
	case errors.Is(err, errVehicleNotFound):
		httpx.ErrorCode(w, http.StatusNotFound, "VEHICLE_NOT_FOUND", "", "no vehicle with that IMEI in this account")
	case errors.Is(err, errTelemetry):
		slog.WarnContext(ctx, "trip: GPS read failed", "error", err)
		httpx.ErrorCode(w, http.StatusBadGateway, "TELEMETRY_UNAVAILABLE", "", "the GPS history could not be read")
	default:
		slog.ErrorContext(ctx, "trip failed", "error", err)
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "the trip could not be worked out")
	}
}

func (h *Handler) trip(ctx context.Context, tenantID int64, imei string, from, to, hot time.Time) (*Trip, error) {
	tank, ratio, rules, err := h.tripVehicle(ctx, tenantID,
		`SELECT v.fuel_tank_liters, v.fuel_ratio_kmpl FROM vehicles v JOIN trackers t ON t.id = v.tracker_id WHERE t.imei = $1`, imei)
	if err != nil {
		return nil, err
	}
	start := from.Add(-fuelLookback)
	if start.Before(hot) {
		start = hot
	}
	all, err := h.readTrip(ctx, imei, start, to)
	if err != nil {
		return nil, err
	}
	return h.tripFromPoints(ctx, tenantID, tank, ratio, rules, all, from, to)
}

func (h *Handler) tripVehicle(ctx context.Context, tenantID int64, query, imei string) (tank, ratio *float64, rules sop.Settings, err error) {
	err = db.Tx(ctx, h.svc.pool, tenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, query, imei).Scan(&tank, &ratio)
		if errors.Is(err, pgx.ErrNoRows) {
			return errVehicleNotFound
		}
		if err != nil {
			return err
		}
		rules, err = sop.Load(ctx, tx, tenantID)
		return err
	})
	return tank, ratio, rules, err
}

func (h *Handler) tripFromPoints(ctx context.Context, tenantID int64, tank, ratio *float64, rules sop.Settings, all []telemetry.Position, from, to time.Time) (*Trip, error) {
	out := &Trip{From: from, To: to, IdleLph: rules.IdleRate(), Flags: []string{}}
	period := all[sort.Search(len(all), func(i int) bool { return !all[i].Time.Before(from) }):]
	pts := trackerPoints(period)

	// No IMEI: the demo thefts of fuel-trip stay out.
	fuel := &FuelTrip{TankLiters: tank}
	fuelFromPoints(fuel, "", all, from, to, rules, func(cands []riseCandidate) []RefuelEvent {
		return h.svc.promoteAtStations(ctx, tenantID, cands)
	})
	out.setFuel(fuel)

	for _, p := range pts {
		if p.Ignition != nil {
			idle, moving := int64(fuel.idleSec), int64(fuel.movingSec)
			out.IdleS, out.MovingS = &idle, &moving
			break
		}
	}

	beh := behaviorFromPoints(pts, rules.SpeedLimitKmh, float64(rules.StopMaxMin), func(lat, lon float64) string {
		return h.svc.geofenceAt(ctx, tenantID, lat, lon)
	})
	markCutStops(beh.Stops, pts, from, to)
	out.Stops, out.Overspeed = beh.Stops, []BehaviorEvent{}
	for _, e := range beh.Events {
		if e.Type == "overspeed" && rules.SpeedLimitKmh > 0 {
			out.Overspeed = append(out.Overspeed, e)
		}
	}

	out.SpeedLine = speedLine(pts, rules.SpeedLimitKmh)
	h.setRoad(ctx, out, tracePoints(pts))
	if out.DistanceKm != nil && *out.DistanceKm > 0 && out.FuelUsedLiters != nil && *out.FuelUsedLiters > 0 {
		out.KmPerLiter = ptrF(round1(*out.DistanceKm / *out.FuelUsedLiters))
	}
	if out.FuelUsedLiters == nil && fuel.FuelReadings == 0 && ratio != nil && *ratio > 0 && out.DistanceKm != nil && *out.DistanceKm > 0 {
		out.FuelUsedLiters, out.FuelBasis = ptrF(round1(*out.DistanceKm / *ratio)), "estimate"
	}
	return out, ctx.Err()
}

// readTrip reads every GPS point once, holding one of the slots the bulk
// behaviour report also uses.
func (h *Handler) readTrip(ctx context.Context, imei string, from, to time.Time) ([]telemetry.Position, error) {
	release, err := h.tripSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	all, err := h.svc.tel.HistoryHot(ctx, imei, from, to, tripFields)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errTelemetry, err)
	}
	return all, nil
}

func (h *Handler) tripSlot(ctx context.Context) (release func(), err error) {
	sem := h.bulkSem
	if sem == nil {
		sem = make(chan struct{}, 1)
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *Trip) setFuel(f *FuelTrip) {
	hasTank := f.TankLiters != nil && *f.TankLiters > 0
	if f.UsedLiters != nil && !f.balanceFailed {
		t.FuelUsedLiters, t.FuelBasis = f.UsedLiters, "sensor"
		if f.CostBasis == "obd_rate" {
			t.FuelBasis = f.CostBasis
		}
	}
	if f.FuelStartPct == nil {
		return
	}
	event := func(at time.Time, lat, lon *float64, address string, pct, liters float64) TripFuelEvent {
		e := TripFuelEvent{Time: at, Lat: lat, Lon: lon, Address: address, Pct: pct}
		if hasTank {
			e.Liters = &liters
		}
		return e
	}
	t.Refuels, t.Thefts = []TripFuelEvent{}, []TripFuelEvent{}
	for _, e := range f.Refuels {
		re := event(e.Time, e.Lat, e.Lon, e.Address, e.Pct, e.Liters)
		re.LevelBeforePct, re.LevelAfterPct = ptrF(e.LevelBeforePct), ptrF(e.LevelAfterPct)
		t.Refuels = append(t.Refuels, re)
	}
	for _, e := range f.Thefts {
		te := event(e.Time, e.Lat, e.Lon, e.Address, e.Pct, e.Liters)
		te.EndTime = e.EndTime
		t.Thefts = append(t.Thefts, te)
	}
}

// setRoad fills the distance, the GPS silences and the line.
func (h *Handler) setRoad(ctx context.Context, t *Trip, points []routing.TracePoint) {
	total, longest := routing.GPSOff(points, t.From, t.To)
	t.GPSOffTotalS, t.GPSOffLongestS = int64(total/time.Second), int64(longest/time.Second)
	t.Line, t.PieceStarts = [][2]float64{}, []int{}
	if len(points) >= 2 {
		if v, ok := h.matcher.(*routing.Valhalla); ok {
			m, err := v.MatchFillingSilences(ctx, points, t.From, t.To)
			if err != nil {
				slog.WarnContext(ctx, "trip: roads not matched", "error", err)
			} else {
				t.Line, t.PieceStarts = m.Geometry, m.PieceStarts
				if !m.Partial {
					t.DistanceKm, t.GPSOffKm = ptrF(km(m.DistanceM)), ptrF(km(m.SilenceDistanceM))
				}
			}
		}
		if t.DistanceKm == nil {
			t.Flags = append(t.Flags, flagPartialMatch)
		}
	}
	if len(t.Line) > 0 {
		return
	}
	for i, p := range points {
		if i > 0 && p.At.Sub(points[i-1].At).Seconds() > maxTripGapSec {
			t.PieceStarts = append(t.PieceStarts, i)
		}
		t.Line = append(t.Line, [2]float64{p.Lon, p.Lat})
	}
}
