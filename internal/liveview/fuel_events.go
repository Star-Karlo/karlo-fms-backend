package liveview

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/telemetry"
)

const (
	fuelScanTick = time.Hour
	// About four reads a day for each vehicle with a fuel sensor, each of 1.5 to 2 days of GPS.
	fuelScanEvery = 6 * time.Hour
	// Where the list of a vehicle starts the first time it is read.
	fuelScanFirst = 24 * time.Hour

	defaultFuelEventDays = 30
	maxFuelEventDays     = 35
)

// FuelEventSaver finds refuels and fuel thefts in the background and saves
// them. It reads one vehicle at a time and never the archive of old GPS.
type FuelEventSaver struct {
	svc     *Service
	hotDays int
}

// NewFuelEventSaver builds it. hotDays must equal telemetry's RETENTION_DAYS.
func NewFuelEventSaver(svc *Service, hotDays int) *FuelEventSaver {
	return &FuelEventSaver{svc: svc, hotDays: hotDays}
}

// Run looks every hour for the vehicles that are due, until ctx ends.
func (s *FuelEventSaver) Run(ctx context.Context) {
	t := time.NewTicker(fuelScanTick)
	defer t.Stop()
	for {
		s.pass(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type fuelScan struct {
	vehicleID                 int64
	imei                      string
	tank                      *float64
	since, settled, scannedAt *time.Time
	// When the tracker was fitted to this vehicle. Its GPS before that is of
	// another vehicle, maybe of another company.
	fitted *time.Time
}

func (s *FuelEventSaver) pass(ctx context.Context, now time.Time) {
	var tenants []int64
	if err := db.SystemTx(ctx, s.svc.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM tenants ORDER BY id`)
		if err != nil {
			return err
		}
		tenants, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	}); err != nil {
		slog.ErrorContext(ctx, "fuel events: tenants not listed", "error", err)
		return
	}
	for _, id := range tenants {
		if err := s.tenant(ctx, id, now); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "fuel events: tenant not read", "tenant", id, "error", err)
		}
	}
}

func (s *FuelEventSaver) tenant(ctx context.Context, tenantID int64, now time.Time) error {
	var due []fuelScan
	var rules sop.Settings
	if err := db.Tx(ctx, s.svc.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT v.id, t.imei, v.fuel_tank_liters, s.counted_since, s.settled_to, s.scanned_at, a.fitted_at
			FROM vehicles v
			JOIN trackers t ON t.id = v.tracker_id AND NOT t.is_demo
			LEFT JOIN tracker_assignments a ON a.tracker_id = t.id AND a.vehicle_id = v.id AND a.unfitted_at IS NULL
			LEFT JOIN fuel_event_scans s ON s.vehicle_id = v.id
			WHERE v.tenant_id = $1 AND v.status <> 'archive' AND (s.scanned_at IS NULL OR s.scanned_at <= $2)
			ORDER BY v.id`, tenantID, now.Add(-fuelScanEvery))
		if err != nil {
			return err
		}
		due, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (f fuelScan, err error) {
			err = r.Scan(&f.vehicleID, &f.imei, &f.tank, &f.since, &f.settled, &f.scannedAt, &f.fitted)
			return f, err
		})
		if err != nil || len(due) == 0 {
			return err
		}
		rules, err = sop.Load(ctx, tx, tenantID)
		return err
	}); err != nil || len(due) == 0 {
		return err
	}

	imeis := make([]string, len(due))
	for i, v := range due {
		imeis[i] = v.imei
	}
	live, err := s.svc.tel.LiveMany(ctx, imeis, []string{"time", "metadata"})
	if err != nil {
		return fmt.Errorf("%w: %w", errTelemetry, err)
	}
	hasSensor := map[string]bool{}
	for _, p := range live {
		_, hasSensor[p.IMEI] = fuelLevelPct(p.Metadata)
	}
	for _, v := range due {
		if !hasSensor[v.imei] {
			continue
		}
		if err := s.vehicle(ctx, tenantID, v, rules, now); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.WarnContext(ctx, "fuel events: vehicle not read", "vehicle", v.vehicleID, "error", err)
		}
	}
	return nil
}

func (s *FuelEventSaver) vehicle(ctx context.Context, tenantID int64, v fuelScan, rules sop.Settings, now time.Time) error {
	hot := hotStart(now, s.hotDays)
	first := hot
	if v.fitted != nil && v.fitted.After(hot) {
		first = *v.fitted
	}
	notOld := func(t time.Time) time.Time {
		if t.Before(first) {
			return first
		}
		return t
	}
	from := notOld(now.Add(-fuelScanFirst))
	since := from
	if v.settled != nil {
		from, since = notOld(*v.settled), *v.since
		// Nobody looked for so long that GPS in between is only in the archive.
		if v.scannedAt.Before(hot) {
			since = hot
		}
	}
	// The hours before from give an event found again the same start as before.
	window := notOld(from.Add(-fuelLookback))
	all, err := s.svc.tel.HistoryHot(ctx, v.imei, notOld(window.Add(-fuelLookback)), now, fuelTripFields)
	if err != nil {
		return fmt.Errorf("%w: %w", errTelemetry, err)
	}
	found := &FuelTrip{TankLiters: v.tank}
	fuelFromPoints(found, "", all, window, now, rules, func(c []riseCandidate) []RefuelEvent {
		return s.svc.promoteAtStations(ctx, tenantID, c)
	})
	settled := from
	if tr := levelSeries(telemetry.FilterTeleports(all), v.tank); len(tr) > 0 {
		if t := tr[len(tr)-1].p.Time.Add(-samePlaceWindow); t.After(settled) {
			settled = t
		}
	}

	return db.Tx(ctx, s.svc.pool, tenantID, func(tx pgx.Tx) error {
		// The row lock makes a second FMS instance wait.
		if _, err := tx.Exec(ctx, `
			INSERT INTO fuel_event_scans (vehicle_id, tenant_id, counted_since, settled_to, scanned_at) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (vehicle_id) DO UPDATE SET counted_since = $3, settled_to = $4, scanned_at = $5`,
			v.vehicleID, tenantID, since, settled, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM fuel_events WHERE vehicle_id = $1 AND last_change_at >= $2`, v.vehicleID, from); err != nil {
			return err
		}
		save := func(kind string, at, seen time.Time, lat, lon *float64, address, province string, pct float64, before, after *float64) error {
			if seen.Before(from) {
				return nil
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO fuel_events (tenant_id, vehicle_id, kind, at, last_change_at, lat, lon, address, province, pct, level_before_pct, level_after_pct)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
				ON CONFLICT (vehicle_id, kind, at) DO UPDATE SET last_change_at = $5, pct = $10, level_before_pct = $11, level_after_pct = $12`,
				tenantID, v.vehicleID, kind, at, seen, lat, lon, address, province, pct, before, after)
			return err
		}
		for _, e := range found.Refuels {
			at := e.Time
			if !at.After(window) { // the stop began before the read
				at = e.seen
			}
			if err := save("refuel", at, e.seen, e.Lat, e.Lon, e.Address, e.Province, e.Pct, &e.LevelBeforePct, &e.LevelAfterPct); err != nil {
				return err
			}
		}
		for _, e := range found.Thefts {
			if err := save("theft", e.Time, e.EndTime, e.Lat, e.Lon, e.Address, "", e.Pct, nil, nil); err != nil {
				return err
			}
		}
		return nil
	})
}

// FuelEvents is the saved refuels and suspected fuel thefts of one vehicle.
type FuelEvents struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// CountedSince is where the list of this vehicle starts, CheckedAt when its
	// GPS was last read. Both null: not read yet, or it has no fuel sensor.
	CountedSince *time.Time `json:"counted_since" extensions:"x-nullable"`
	CheckedAt    *time.Time `json:"checked_at" extensions:"x-nullable"`
	// Newest first.
	Refuels []RefuelEvent `json:"refuels"`
	Thefts  []TheftEvent  `json:"thefts"`
	// Null without a tank size.
	RefuelLiters *float64 `json:"refuel_liters" extensions:"x-nullable"`
	RefuelCostRp *float64 `json:"refuel_cost_rp" extensions:"x-nullable"`
	TheftLiters  *float64 `json:"theft_liters" extensions:"x-nullable"`
	TheftCostRp  *float64 `json:"theft_cost_rp" extensions:"x-nullable"`
}

// fuelEvents godoc
//
//	@Summary		Refuels and suspected fuel thefts of the last days
//	@Description	Read from the database, no GPS is read. A background job saves them about every 6 hours, so the newest can be missing until checked_at moves. The list starts at counted_since, also when more days are asked. Costs use the fuel price in force for the company today.
//	@Tags			live-view
//	@Security		BearerAuth
//	@Produce		json
//	@Param			vehicle_id	path		int	true	"vehicle id"
//	@Param			days		query		int	false	"1 to 35, default 30"
//	@Success		200	{object}	liveview.FuelEvents
//	@Failure		400	{object}	map[string]string
//	@Failure		404	{object}	map[string]string
//	@Failure		500	{object}	map[string]string
//	@Router			/v1/vehicles/{vehicle_id}/fuel-events [get]
func (h *Handler) fuelEvents(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "vehicle_id"), 10, 64)
	if err != nil {
		httpx.InvalidQuery(w, &httpx.ParamError{Param: "vehicle_id", Msg: "invalid vehicle_id"})
		return
	}
	days := defaultFuelEventDays
	if q := r.URL.Query().Get("days"); q != "" {
		if days, err = strconv.Atoi(q); err != nil || days < 1 || days > maxFuelEventDays {
			httpx.InvalidQuery(w, &httpx.ParamError{Param: "days", Msg: "days must be 1 to 35"})
			return
		}
	}
	now := time.Now().UTC()
	out, err := h.svc.savedFuelEvents(r.Context(), auth.EffectiveTenant(r), id, now.AddDate(0, 0, -days), now)
	switch {
	case err == nil:
		httpx.JSON(w, http.StatusOK, out)
	case errors.Is(err, errVehicleNotFound):
		httpx.ErrorCode(w, http.StatusNotFound, "VEHICLE_NOT_FOUND", "", err.Error())
	default:
		slog.ErrorContext(r.Context(), "fuel events failed", "error", err)
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "the fuel events could not be read")
	}
}

func (s *Service) savedFuelEvents(ctx context.Context, tenantID, vehicleID int64, from, to time.Time) (*FuelEvents, error) {
	out := &FuelEvents{From: from, To: to, Refuels: []RefuelEvent{}, Thefts: []TheftEvent{}}
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var tank *float64
		err := tx.QueryRow(ctx, `
			SELECT v.fuel_tank_liters, s.counted_since, s.scanned_at
			FROM vehicles v LEFT JOIN fuel_event_scans s ON s.vehicle_id = v.id
			WHERE v.id = $1`, vehicleID).Scan(&tank, &out.CountedSince, &out.CheckedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return errVehicleNotFound
		}
		if err != nil {
			return err
		}
		rules, err := sop.Load(ctx, tx, tenantID)
		if err != nil {
			return err
		}
		price, hasTank := rules.FuelPricePerLitre, tank != nil && *tank > 0
		var refuelPct, theftPct float64
		rows, err := tx.Query(ctx, `
			SELECT kind, at, last_change_at, lat, lon, address, province, pct, coalesce(level_before_pct, 0), coalesce(level_after_pct, 0)
			FROM fuel_events WHERE vehicle_id = $1 AND at >= $2 AND at <= $3 ORDER BY at DESC`, vehicleID, from, to)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind string
			var e RefuelEvent
			var end time.Time
			if err := rows.Scan(&kind, &e.Time, &end, &e.Lat, &e.Lon, &e.Address, &e.Province, &e.Pct, &e.LevelBeforePct, &e.LevelAfterPct); err != nil {
				return err
			}
			if hasTank {
				litres := *tank * e.Pct / 100
				e.Liters, e.PriceRp, e.CostRp = round1(litres), price, round0(litres*price)
			}
			if kind == "refuel" {
				refuelPct += e.Pct
				out.Refuels = append(out.Refuels, e)
				continue
			}
			theftPct += e.Pct
			out.Thefts = append(out.Thefts, TheftEvent{Time: e.Time, EndTime: end, Lat: e.Lat, Lon: e.Lon, Address: e.Address, Pct: e.Pct, Liters: e.Liters, CostRp: e.CostRp})
		}
		if hasTank {
			total := func(pct float64) (litres, cost *float64) {
				return ptrF(round1(*tank * pct / 100)), ptrF(round0(*tank * pct / 100 * price))
			}
			out.RefuelLiters, out.RefuelCostRp = total(refuelPct)
			out.TheftLiters, out.TheftCostRp = total(theftPct)
		}
		return rows.Err()
	})
	return out, err
}
