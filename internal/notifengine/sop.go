package notifengine

// The SOP pass (feedback epic 1.1): "out of procedure" conditions that hold
// for a DURATION, against the company's own thresholds (internal/sop).
//
//   SOP_OVERSPEED   speed > limit for at least overspeed_min
//   SOP_LONG_STOP   not moving for at least stop_max_min (ignition on or off)
//   SOP_OFFLINE     no position for at least offline_min
//   SOP_SENSOR      a vehicle configured with a fuel sensor whose fixes have
//                   carried no fuel reading for at least sensor_timeout_min
//
// Only for a company that sets its SOP from TMS (tms_rules_at), because the
// console has no field for these limits:
//
//   EXCEEDED_IDLE         ignition on and below 5 km/h for at least idle_min;
//                         a long stop is then only counted with the engine off
//   SOP_OVERTIME_DRIVING  driving for at least driving_limit_min without one
//                         stop of rest_reset_min
//
// Unlike the threshold rules, which fire on one fix, these need memory: the
// engine keeps the moment each condition was FIRST seen per vehicle and
// raises the alert once the run is long enough; a raised alert resets the
// run so the next one needs another full window (plus the usual cooldown).
// State lives in sop_runs and is loaded per tenant on the first tick after a
// start, then written back after every tick, so a deploy no longer resets a
// run in progress.
//
// Such a company also gets one alert per continuous run instead of one per
// window; sopRaised remembers it, so a deploy does not raise the run again.
// While the run goes on, every pass brings that alert up to date (growAlerts):
// how long the run lasts, up to the last position that shows it, and the highest
// speed of an overspeed. The alert's name keeps the figures it was raised with.
//
// Runs for every active vehicle of a tenant that switched sop_enabled on.
// No rule attachment needed: an SOP is fleet-wide by definition. Alerts name
// the driver as well as the truck, because the follow-up is a phone call.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/alert"
	"github.com/karlo/fms-backend/internal/platform/conv"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/store"
	"github.com/karlo/fms-backend/internal/telemetry"
)

const (
	codeSopOverspeed = "SOP_OVERSPEED"
	codeSopLongStop  = "SOP_LONG_STOP"
	codeSopOffline   = "SOP_OFFLINE"
	codeSopSensor    = "SOP_SENSOR"
	codeSopIdle      = "EXCEEDED_IDLE"
	codeSopOvertime  = "SOP_OVERTIME_DRIVING"
	// Not alerts: what the overtime run needs to remember, kept in sop_runs too.
	runDriveStop = "DRIVE_STOP" // since when the truck stands still, engine on or off
	runDriveSeen = "DRIVE_SEEN" // time of the truck's last fresh position

	movingKmh    = 3.0 // below this the truck is "not moving"
	tmsMovingKmh = 5.0 // the same, for a company that sets its SOP from TMS

	staleAfter  = 10 * time.Minute // an older position says nothing about right now
	samePlaceKm = 0.06             // two positions this close are one stop, as on the trip
)

// sopRuns are the sop_runs codes a vehicle can hold.
var sopRuns = []string{codeSopOverspeed, codeSopLongStop, codeSopOffline, codeSopSensor, codeSopIdle, codeSopOvertime, runDriveStop, runDriveSeen}

type sopKey struct {
	vehicle int64
	code    string
}

// evalSOP evaluates the conditions for one tenant. Returns alerts written.
func (e *Engine) evalSOP(ctx context.Context, tenantID int64, cfg store.CompanySopSetting) (int, error) {
	var vehicles []store.ListTenantVehiclesWithTrackerRow
	var drivers map[int64]string
	if err := db.Tx(ctx, e.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		vehicles, err = store.New(tx).ListTenantVehiclesWithTracker(ctx, tenantID)
		if err != nil {
			return err
		}
		drivers, err = driverNames(ctx, tx)
		return err
	}); err != nil {
		return 0, err
	}
	if len(vehicles) == 0 {
		return 0, nil
	}
	e.loadSOP(ctx, tenantID)
	defer e.saveSOP(ctx, tenantID)
	imeis := make([]string, 0, len(vehicles))
	for _, v := range vehicles {
		imeis = append(imeis, v.Imei)
	}
	positions, err := e.tel.LiveMany(ctx, imeis, append([]string{"lat", "lon", "speed", "ignition", "time", "metadata"}, telemetry.AddressFields...))
	if err != nil {
		return 0, fmt.Errorf("telemetry: %w", err)
	}
	byIMEI := make(map[string]telemetry.Position, len(positions))
	for _, p := range positions {
		byIMEI[p.IMEI] = p
	}

	limit := 80.0
	if f := conv.NumF(cfg.SpeedLimitKmh); f != nil && *f > 0 {
		limit = *f
	}
	tmsRules := cfg.TmsRulesAt.Valid
	stoppedKmh := movingKmh
	if tmsRules {
		stoppedKmh = tmsMovingKmh
	}
	now := time.Now()
	created := 0
	var grown []runGrowth
	for _, v := range vehicles {
		pos, ok := byIMEI[v.Imei]
		if !ok {
			continue // never reported; nothing to measure a run against
		}
		age := now.Sub(pos.Time)
		for _, c := range sopRuns {
			e.tagTenant(sopKey{v.VehicleID, c}, tenantID)
		}
		driver := drivers[v.VehicleID]
		who := v.LicensePlate
		if driver != "" {
			who = v.LicensePlate + " · " + driver
		}

		// OFFLINE is the fix's own age — no run-tracking needed.
		if age >= time.Duration(cfg.OfflineMin)*time.Minute {
			n := fmt.Sprintf("%s offline for %s (SOP limit %d min)", who, humanDur(age), cfg.OfflineMin)
			if wrote, _ := e.raise(ctx, tenantID, v.VehicleID, codeSopOffline, n, alert.SevImportant, age.Minutes(), float64(cfg.OfflineMin), pos, cooldownMin, nil); wrote {
				created++
			}
		} else {
			e.sopSince[sopKey{v.VehicleID, codeSopOffline}] = time.Time{}
		}
		last, seen := e.sopLast[v.VehicleID]
		e.sopLast[v.VehicleID] = pos
		if age > staleAfter {
			// A stale fix says nothing about speed or stop right now. Idling is
			// not assumed to go on either: a tracker silent overnight would
			// otherwise come back as hours of it. The same goes for speeding.
			e.track(sopKey{v.VehicleID, codeSopIdle}, false, now)
			if tmsRules {
				e.track(sopKey{v.VehicleID, codeSopOverspeed}, false, now)
			}
			continue
		}
		grow := func(k sopKey, kmh *float64) {
			if tmsRules && e.sopRaised[k] {
				grown = append(grown, runGrowth{k, e.sopSince[k], pos.Time.Sub(e.sopSince[k]).Minutes(), kmh})
			}
		}

		speed := 0.0
		if pos.Speed != nil {
			speed = *pos.Speed
		}
		// OVERSPEED run.
		over := sopKey{v.VehicleID, codeSopOverspeed}
		// Passes are about a minute apart, often a little less.
		run := e.track(over, speed > limit, now).Round(time.Minute)
		if speed > limit {
			e.sopTop[over] = max(e.sopTop[over], speed)
		}
		top := e.sopTop[over]
		grow(over, &top)
		// With a one-minute window a single bad reading, seen again by the next
		// pass, would be enough; a newer one has to agree.
		confirmed := !tmsRules || pos.Time.After(e.sopSince[over])
		if run >= time.Duration(cfg.OverspeedMin)*time.Minute && confirmed {
			n := fmt.Sprintf("%s over %d km/h for %s (now %d km/h; SOP limit %d min)", who, int(limit), humanDur(run), int(math.Round(speed)), cfg.OverspeedMin)
			if e.raiseRun(ctx, tenantID, over, tmsRules, run, now, n, alert.SevUrgent, float64(cfg.OverspeedMin), pos, alert.Payload{LimitKmh: &limit, SpeedKmh: &top}) {
				created++
			}
		}
		stopped := speed < stoppedKmh
		engineOn := pos.Ignition != nil && *pos.Ignition
		place := strings.TrimSpace(strings.Join(nonEmpty(pos.Jalan, pos.Kecamatan, pos.Kota, pos.Kabupaten), ", "))
		if place != "" {
			place = " at " + place
		}
		// LONG STOP run. With TMS rules, standing still with the engine on is idling.
		stop, stopping := sopKey{v.VehicleID, codeSopLongStop}, stopped && !(tmsRules && engineOn)
		if tmsRules && seen && pos.Time.Sub(last.Time) > staleAfter && located(last) && located(pos) {
			if telemetry.DistKm(*last.Lat, *last.Lon, *pos.Lat, *pos.Lon) <= samePlaceKm {
				grow(stop, nil) // it stood there all through the silence
			} else {
				e.track(stop, false, now)
			}
		}
		if run := e.track(stop, stopping, now); stopping && run >= time.Duration(cfg.StopMaxMin)*time.Minute {
			grow(stop, nil)
			ign := ""
			if pos.Ignition != nil {
				if engineOn {
					ign = ", engine on"
				} else {
					ign = ", engine off"
				}
			}
			n := fmt.Sprintf("%s stopped for %s%s%s (SOP limit %s)", who, humanDur(run), ign, place, humanDur(time.Duration(cfg.StopMaxMin)*time.Minute))
			if e.raiseRun(ctx, tenantID, stop, tmsRules, run, now, n, alert.SevImportant, float64(cfg.StopMaxMin), pos, alert.Payload{}) {
				created++
			}
		}
		if tmsRules {
			idle, idling := sopKey{v.VehicleID, codeSopIdle}, stopped && engineOn
			if run := e.track(idle, idling, now); idling && run >= time.Duration(cfg.IdleMin)*time.Minute {
				grow(idle, nil)
				n := fmt.Sprintf("%s idling for %s%s (SOP limit %d min)", who, humanDur(run), place, cfg.IdleMin)
				if e.raiseRun(ctx, tenantID, idle, true, run, now, n, alert.SevImportant, float64(cfg.IdleMin), pos, alert.Payload{}) {
					created++
				}
			}
			run := e.driving(v.VehicleID, stopped, pos.Time, time.Duration(cfg.RestResetMin)*time.Minute)
			// Only while driving: the driver may be resting right now.
			if limit := time.Duration(cfg.DrivingLimitMin) * time.Minute; !stopped && run >= limit {
				grow(sopKey{v.VehicleID, codeSopOvertime}, nil)
				n := fmt.Sprintf("%s driving for %s without a %d min rest (SOP limit %s)", who, humanDur(run), cfg.RestResetMin, humanDur(limit))
				if e.raiseRun(ctx, tenantID, sopKey{v.VehicleID, codeSopOvertime}, true, run, now, n, alert.SevImportant, float64(cfg.DrivingLimitMin), pos, alert.Payload{}) {
					created++
				}
			}
		}
		// SENSOR run: configured with a fuel sensor, but the fix carries none.
		if v.HasFuelSensor {
			sensor := sopKey{v.VehicleID, codeSopSensor}
			if run := e.track(sensor, !hasFuelReading(pos.Metadata), now); run >= time.Duration(cfg.SensorTimeoutMin)*time.Minute {
				n := fmt.Sprintf("%s fuel sensor not reporting for %s (SOP limit %d min)", who, humanDur(run), cfg.SensorTimeoutMin)
				if e.raiseRun(ctx, tenantID, sensor, false, run, now, n, alert.SevImportant, float64(cfg.SensorTimeoutMin), pos, alert.Payload{}) {
					created++
				}
			}
		}
	}
	e.growAlerts(ctx, tenantID, grown)
	return created, nil
}

// runGrowth is a raised run that still goes on: how long it has lasted and, for
// an overspeed, its highest speed.
type runGrowth struct {
	key     sopKey
	since   time.Time
	minutes float64
	kmh     *float64
}

// growAlerts brings the alerts of raised runs up to date. A value only goes up,
// so a second instance during a deploy changes nothing. The minute before since
// is for a database clock that runs behind.
func (e *Engine) growAlerts(ctx context.Context, tenantID int64, runs []runGrowth) {
	if len(runs) == 0 {
		return
	}
	var rows pgx.Batch
	for _, r := range runs {
		rows.Queue(`
			UPDATE alerts
			SET actual_value = GREATEST(actual_value, $5::float8),
			    payload = CASE WHEN $6::float8 > (payload->>'speed_kmh')::float8
			                   THEN jsonb_set(payload, '{speed_kmh}', to_jsonb($6::float8)) ELSE payload END
			WHERE id = (
			  SELECT id FROM alerts
			  WHERE tenant_id = $1 AND vehicle_id = $2 AND alert_code = $3
			    AND occurred_at >= $4::timestamptz - interval '1 minute'
			  ORDER BY occurred_at DESC LIMIT 1)
			  AND (actual_value < $5::float8 OR $6::float8 > (payload->>'speed_kmh')::float8)`,
			tenantID, r.key.vehicle, r.key.code, r.since, r.minutes, r.kmh)
	}
	if err := db.Tx(ctx, e.pool, tenantID, func(tx pgx.Tx) error {
		return tx.SendBatch(ctx, &rows).Close()
	}); err != nil {
		log.Printf("notifengine: length of sop runs tenant %d: %v", tenantID, err)
	}
}

func located(p telemetry.Position) bool { return p.Lat != nil && p.Lon != nil }

// loadSOP pulls a tenant's persisted runs into memory once per process.
func (e *Engine) loadSOP(ctx context.Context, tenantID int64) {
	if e.sopLoaded[tenantID] {
		return
	}
	_ = db.Tx(ctx, e.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT vehicle_id, code, since, raised FROM sop_runs WHERE tenant_id = $1`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k sopKey
			var since time.Time
			var raised bool
			if err := rows.Scan(&k.vehicle, &k.code, &since, &raised); err != nil {
				return err
			}
			e.sopSince[k] = since
			if raised {
				e.sopRaised[k] = true
			}
			e.sopTenant[k] = tenantID
		}
		return rows.Err()
	})
	e.sopLoaded[tenantID] = true
}

// saveSOP rewrites the tenant's runs from memory (a few rows per vehicle at
// most; a delete + insert is simpler than diffing and just as cheap).
func (e *Engine) saveSOP(ctx context.Context, tenantID int64) {
	err := db.Tx(ctx, e.pool, tenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM sop_runs WHERE tenant_id = $1`, tenantID); err != nil {
			return err
		}
		var rows pgx.Batch
		for k, since := range e.sopSince {
			if e.sopTenant[k] != tenantID || since.IsZero() {
				continue
			}
			rows.Queue(`INSERT INTO sop_runs (tenant_id, vehicle_id, code, since, raised) VALUES ($1, $2, $3, $4, $5)`, tenantID, k.vehicle, k.code, since, e.sopRaised[k])
		}
		return tx.SendBatch(ctx, &rows).Close()
	})
	if err != nil {
		log.Printf("notifengine: save sop runs tenant %d: %v", tenantID, err)
	}
}

// track records when `cond` was first seen true for key and returns how long
// it has held; a false observation clears the run.
func (e *Engine) track(k sopKey, cond bool, now time.Time) time.Duration {
	if !cond {
		delete(e.sopSince, k)
		delete(e.sopRaised, k)
		delete(e.sopTop, k)
		return 0
	}
	since, ok := e.sopSince[k]
	if !ok || since.IsZero() {
		e.sopSince[k] = now
		return 0
	}
	return now.Sub(since)
}

// driving updates a vehicle's drive with a fresh position taken at `at` and
// returns how long the drive has lasted. One stop of at least rest ends it, and
// so does a gap that long between two positions: a parked truck's tracker often
// goes quiet, and the drive must not carry over the night.
func (e *Engine) driving(vehicle int64, stopped bool, at time.Time, rest time.Duration) time.Duration {
	drive, stop, seen := sopKey{vehicle, codeSopOvertime}, sopKey{vehicle, runDriveStop}, sopKey{vehicle, runDriveSeen}
	atLeast := func(k sopKey) bool {
		since, ok := e.sopSince[k]
		return ok && at.Sub(since) >= rest
	}
	if atLeast(seen) || atLeast(stop) {
		e.track(drive, false, at)
	}
	e.sopSince[seen] = at
	e.track(stop, stopped, at)
	if stopped {
		return 0
	}
	return e.track(drive, true, at)
}

// tagTenant remembers which tenant a key belongs to, for saveSOP.
func (e *Engine) tagTenant(k sopKey, tenantID int64) { e.sopTenant[k] = tenantID }

// raiseRun raises the alert of a run that reached its limit. With once, the run
// is raised a single time; otherwise the run restarts, so it is raised again
// after another full window.
func (e *Engine) raiseRun(ctx context.Context, tenantID int64, k sopKey, once bool, run time.Duration, now time.Time,
	name, sev string, limit float64, pos telemetry.Position, payload alert.Payload) bool {
	since := e.sopSince[k]
	payload.StartedAt = &since
	cooldown := int32(cooldownMin)
	if once {
		if e.sopRaised[k] {
			return false
		}
		// Back to the start of this run: an alert the other instance raised for
		// it during a deploy counts, one of an earlier run does not.
		cooldown = max(1, int32(math.Ceil(run.Minutes())))
	}
	wrote, err := e.raise(ctx, tenantID, k.vehicle, k.code, name, sev, run.Minutes(), limit, pos, cooldown, payload.JSON())
	if err != nil {
		return false
	}
	if once {
		e.sopRaised[k] = true
	} else if wrote {
		e.sopSince[k] = now
	}
	return wrote
}

// raise writes one alert unless the truck got the same code within cooldown
// minutes; wrote is false then.
func (e *Engine) raise(ctx context.Context, tenantID, vehicleID int64, code, name, sev string, actual, limit float64,
	pos telemetry.Position, cooldown int32, payload []byte) (wrote bool, err error) {
	err = db.Tx(ctx, e.pool, tenantID, func(tx pgx.Tx) error {
		q := store.New(tx)
		n, err := q.CountRecentAlert(ctx, store.CountRecentAlertParams{TenantID: tenantID, VehicleID: &vehicleID, AlertCode: &code, CooldownMin: cooldown})
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		src := alert.SourceSystem
		if _, err := q.CreateAlert(ctx, store.CreateAlertParams{
			TenantID: tenantID, VehicleID: &vehicleID, AlertCode: &code, AlertName: &name, Severity: &sev, DeviceSource: &src,
			ActualValue: conv.Num(&actual), LimitValue: conv.Num(&limit), Lat: pos.Lat, Lon: pos.Lon, Address: pos.Address(), Payload: payload,
		}); err != nil {
			return err
		}
		wrote = true
		return nil
	})
	if err != nil {
		log.Printf("notifengine: sop %s veh %d: %v", code, vehicleID, err)
		return false, err
	}
	return wrote, nil
}

func driverNames(ctx context.Context, tx pgx.Tx) (map[int64]string, error) {
	rows, err := tx.Query(ctx, `SELECT v.id, e.full_name FROM vehicles v JOIN employees e ON e.id = v.current_driver_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

func hasFuelReading(md json.RawMessage) bool {
	if len(md) == 0 {
		return false
	}
	var m map[string]any
	if err := json.Unmarshal(md, &m); err != nil {
		return false
	}
	for k := range m {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "fuel") || strings.Contains(lk, "lls") {
			return true
		}
	}
	return false
}

func nonEmpty(ss ...string) []string {
	out := ss[:0:0]
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func humanDur(d time.Duration) string {
	m := int(d.Minutes())
	if m < 60 {
		return fmt.Sprintf("%d min", m)
	}
	return fmt.Sprintf("%d h %02d min", m/60, m%60)
}
