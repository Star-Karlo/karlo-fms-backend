// Package liveview joins the vehicle registry with live positions from the
// telemetry service. It degrades gracefully: if telemetry is unreachable the
// registry still renders (vehicles come back offline, not a 500).
package liveview

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/routing"
	"github.com/karlo/fms-backend/internal/store"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// liveFields trims the upstream payload to what the map needs (drops metadata).
var liveFields = []string{"lat", "lon", "speed", "bearing", "ignition", "kecamatan", "kabupaten", "kota", "provinsi", "jalan", "state_since"}

// historyFields trims the trip-history payload to what TripPoint needs. Without
// this the upstream returns the full per-point metadata blob (~2.5x larger and
// slower), which pushed the request past the telemetry client timeout.
var historyFields = []string{"lat", "lon", "speed", "bearing", "ignition", "time", "jalan", "kecamatan", "kota", "provinsi"}

// leanHistoryFields is historyFields without the address, for reads that do
// not need it. Telemetry's idx_tel_imei_cover holds exactly these columns, so
// it answers from the index alone: about 10 disk pages per truck-day against
// about 700 when the address must be read from the table.
var leanHistoryFields = []string{"lat", "lon", "speed", "bearing", "ignition", "time"}

// Service composes the registry store with the telemetry client.
type Service struct {
	pool *db.Pool
	tel  *telemetry.Client
}

// NewService builds the live-view service.
func NewService(pool *db.Pool, tel *telemetry.Client) *Service {
	return &Service{pool: pool, tel: tel}
}

// List returns every active, tracked vehicle enriched with its live fix.
func (s *Service) List(ctx context.Context, tenantID int64, fleetGroupID *int64) ([]VehicleLive, error) {
	var rows []store.ListLiveViewVehiclesRow
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		rows, err = store.New(tx).ListLiveViewVehicles(ctx, fleetGroupID)
		return err
	})
	if err != nil {
		return nil, err
	}

	out := make([]VehicleLive, 0, len(rows))
	imeis := make([]string, 0, len(rows))
	for _, r := range rows {
		var tid int64
		if r.TrackerID != nil {
			tid = *r.TrackerID
		}
		imei := ""
		if r.TrackerImei != nil {
			imei = *r.TrackerImei
		}
		out = append(out, VehicleLive{
			VehicleID: r.VehicleID, MasterDataID: r.MasterDataID,
			LicensePlate: r.LicensePlate, VehicleType: r.VehicleType, RegistryStatus: r.Status,
			FleetGroupName: r.FleetGroupName,
			Driver:         Driver{ID: r.DriverID, Name: r.DriverName, Phone: r.DriverPhone, MasterDataID: r.DriverMasterDataID},
			Tracker:        Tracker{ID: tid, IMEI: imei},
			CameraDeviceID: r.CameraDeviceID,
			TankLitres:     r.FuelTankLiters,
			DriveState:     StateOffline,
		})
		if imei != "" {
			imeis = append(imeis, imei)
		}
	}

	// Collector state (battery / GSM / odometer + latest service odometer) is a
	// local DB query that only needs the vehicle IDs, so run it CONCURRENTLY with
	// the telemetry fetch below instead of after it — the two independent round
	// trips overlap, so the response returns in max(telemetry, state) not the sum.
	type localRows struct {
		states     map[int64]telState
		dispatches map[int64]*DispatchTarget
	}
	statesCh := make(chan localRows, 1)
	go func() {
		local := localRows{
			states:     map[int64]telState{},
			dispatches: map[int64]*DispatchTarget{},
		}
		if err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
			var err error
			if local.states, err = telStates(ctx, tx, nil); err != nil {
				return err
			}

			// Vehicles currently on their way to a hangar.
			//
			// A SEPARATE QUERY rather than another join above, because that one
			// starts FROM vehicle_telemetry_state and a vehicle with no state
			// row would drop out of it. A dispatch must not disappear from the
			// map because a tracker has never reported. The result set is one
			// row per vehicle under service, so it is small by nature.
			//
			// RLS scopes both to the caller's tenant (0055), so this cannot
			// surface another company's maintenance plan.
			ds, err := tx.Query(ctx, `
				SELECT sc.vehicle_id, sc.id, sc.hangar_id, h.name, h.lat, h.lon,
				       sc.component, sc.dispatched_at,
				       sc.dispatch_distance_km::float8, sc.dispatch_eta_min::float8
				FROM service_schedules sc
				JOIN hangars h ON h.id = sc.hangar_id
				WHERE sc.status = 'in_service' AND sc.vehicle_id IS NOT NULL`)
			if err != nil {
				return err
			}
			defer ds.Close()
			for ds.Next() {
				var vid int64
				var d DispatchTarget
				if err := ds.Scan(&vid, &d.ScheduleID, &d.HangarID, &d.HangarName,
					&d.HangarLat, &d.HangarLon, &d.Component, &d.DispatchedAt,
					&d.DistanceKm, &d.EtaMin); err != nil {
					return err
				}
				local.dispatches[vid] = &d
			}
			return ds.Err()
		}); err != nil {
			log.Printf("liveview: telemetry state join failed: %v", err) // non-fatal
		}
		statesCh <- local
	}()

	// Fetch live fixes; on telemetry failure, log and return offline vehicles.
	byIMEI := map[string]*telemetry.Position{}
	if len(imeis) > 0 {
		positions, err := s.tel.LiveMany(ctx, imeis, liveFields)
		if err != nil {
			log.Printf("liveview: telemetry unavailable, returning offline set: %v", err)
		} else {
			for i := range positions {
				byIMEI[positions[i].IMEI] = &positions[i]
			}
		}
	}

	now := time.Now()
	for i := range out {
		enrich(&out[i], byIMEI[out[i].Tracker.IMEI], now)
	}

	// Camera fallback: for a vehicle with a linked dashcam but no live tracker
	// fix, stand its position in from the camera's own GPS. One telemetry call,
	// only when at least one such vehicle exists. The camera is authoritative for
	// per-axis behaviour elsewhere; here it is simply the location of last resort.
	needCam := false
	for i := range out {
		if out[i].Position == nil && out[i].CameraDeviceID != "" {
			needCam = true
			break
		}
	}
	if needCam {
		if cams, err := s.tel.Dashcams(ctx, ""); err != nil {
			log.Printf("liveview: camera positions unavailable: %v", err)
		} else {
			byDevice := make(map[string]*telemetry.Dashcam, len(cams))
			for i := range cams {
				byDevice[cams[i].DeviceID] = &cams[i]
			}
			for i := range out {
				if out[i].Position != nil || out[i].CameraDeviceID == "" {
					continue
				}
				if d := byDevice[out[i].CameraDeviceID]; d != nil {
					enrichCamera(&out[i], d.Lat, d.Lon, d.Online, now)
				}
			}
		}
	}

	// Still no fix but an assigned driver with a phone — the driver's K-Trip
	// position stands in. One call, only for the drivers actually needed.
	var drivers []string
	for i := range out {
		if out[i].Position == nil && out[i].Driver.MasterDataID != "" {
			drivers = append(drivers, out[i].Driver.MasterDataID)
		}
	}
	if len(drivers) > 0 {
		if phones, err := s.tel.MobileLiveMany(ctx, drivers); err != nil {
			log.Printf("liveview: phone positions unavailable: %v", err)
		} else {
			byDriver := make(map[string]*telemetry.MobilePosition, len(phones))
			for i := range phones {
				byDriver[phones[i].Driver] = &phones[i]
			}
			for i := range out {
				if out[i].Position != nil || out[i].Driver.MasterDataID == "" {
					continue
				}
				enrichPhone(&out[i], byDriver[out[i].Driver.MasterDataID], now)
			}
		}
	}

	// Attach collector state (battery / GSM / odometer + latest service odometer),
	// fetched concurrently above; powers the list filters.
	local := <-statesCh
	for i := range out {
		// Where it is headed for service, when it is headed anywhere.
		out[i].Dispatch = local.dispatches[out[i].VehicleID]
		local.states[out[i].VehicleID].attach(&out[i])
	}
	return out, nil
}

// telState is what the telemetry collector last stored for one vehicle.
type telState struct{ mv, gsm, odo, svcKm *float64 }

// telStates reads the stored state of one vehicle, or of all when vehicleID is nil.
func telStates(ctx context.Context, tx pgx.Tx, vehicleID *int64) (map[int64]telState, error) {
	rows, err := tx.Query(ctx, `
		SELECT s.vehicle_id, s.last_voltage_mv::float8, s.last_gsm_signal::float8,
		       s.last_odometer_km::float8, sv.last_service_km
		FROM vehicle_telemetry_state s
		LEFT JOIN (
			SELECT vehicle_id, max(last_odometer)::float8 AS last_service_km
			FROM service_schedules WHERE last_odometer IS NOT NULL GROUP BY vehicle_id
		) sv ON sv.vehicle_id = s.vehicle_id
		WHERE $1::bigint IS NULL OR s.vehicle_id = $1`, vehicleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[int64]telState{}
	for rows.Next() {
		var id int64
		var st telState
		if err := rows.Scan(&id, &st.mv, &st.gsm, &st.odo, &st.svcKm); err != nil {
			return nil, err
		}
		states[id] = st
	}
	return states, rows.Err()
}

func (st telState) attach(v *VehicleLive) {
	if st.mv != nil {
		volts := math.Round(*st.mv/100) / 10
		v.BatteryV = &volts
	}
	v.GsmSignal = st.gsm
	if st.svcKm != nil {
		v.HasServiceRecord = true
		if st.odo != nil && *st.odo > *st.svcKm {
			d := math.Round((*st.odo - *st.svcKm))
			v.KmSinceService = &d
		}
	}
}

// One returns a single vehicle enriched with its live fix.
// ListAcross aggregates live vehicles across EVERY tenant, tagging each with its
// owning account — the platform-admin cross-tenant Live View. Each account is
// read inside its own scope (s.List uses db.Tx per tenant), never SystemTx on
// the RLS-strict vehicle tables. only, when set, restricts to one account.
func (s *Service) ListAcross(ctx context.Context, only *int64) ([]VehicleLive, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name FROM tenants ORDER BY id`)
	if err != nil {
		return nil, err
	}
	type tref struct {
		id   int64
		name string
	}
	var tenants []tref
	for rows.Next() {
		var t tref
		if err := rows.Scan(&t.id, &t.name); err != nil {
			rows.Close()
			return nil, err
		}
		tenants = append(tenants, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := []VehicleLive{}
	for _, t := range tenants {
		if only != nil && *only != t.id {
			continue
		}
		vs, err := s.List(ctx, t.id, nil)
		if err != nil {
			continue // one unreadable account shouldn't blank the whole map
		}
		tid, name := t.id, t.name
		for i := range vs {
			vs[i].TenantID = &tid
			vs[i].TenantName = &name
		}
		out = append(out, vs...)
	}
	return out, nil
}

func (s *Service) One(ctx context.Context, tenantID, vehicleID int64) (*VehicleLive, error) {
	var row store.GetLiveViewVehicleRow
	var dispatch *DispatchTarget
	var states map[int64]telState
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		row, err = store.New(tx).GetLiveViewVehicle(ctx, vehicleID)
		if err != nil {
			return err
		}
		// In the same transaction as the vehicle, so the panel cannot show a
		// vehicle's state from one instant and its dispatch from another.
		var d DispatchTarget
		qerr := tx.QueryRow(ctx, `
			SELECT sc.id, sc.hangar_id, h.name, h.lat, h.lon, sc.component,
			       sc.dispatched_at, sc.dispatch_distance_km::float8,
			       sc.dispatch_eta_min::float8
			FROM service_schedules sc
			JOIN hangars h ON h.id = sc.hangar_id
			WHERE sc.status = 'in_service' AND sc.vehicle_id = $1
			ORDER BY sc.dispatched_at DESC NULLS LAST
			LIMIT 1`, vehicleID).Scan(&d.ScheduleID, &d.HangarID, &d.HangarName,
			&d.HangarLat, &d.HangarLon, &d.Component, &d.DispatchedAt,
			&d.DistanceKm, &d.EtaMin)
		switch {
		case qerr == nil:
			dispatch = &d
		case errors.Is(qerr, pgx.ErrNoRows):
			// Not under service. The common case.
		default:
			// Non-fatal: a vehicle's live position matters more than knowing
			// where it was sent, so the panel still opens.
			log.Printf("liveview: dispatch lookup failed for vehicle %d: %v", vehicleID, qerr)
		}
		states, err = telStates(ctx, tx, &vehicleID)
		return err
	})
	if err != nil {
		return nil, err
	}
	var tid int64
	if row.TrackerID != nil {
		tid = *row.TrackerID
	}
	imei := ""
	if row.TrackerImei != nil {
		imei = *row.TrackerImei
	}
	v := VehicleLive{
		VehicleID: row.VehicleID, MasterDataID: row.MasterDataID,
		LicensePlate: row.LicensePlate, VehicleType: row.VehicleType, RegistryStatus: row.Status,
		FleetGroupName: row.FleetGroupName,
		Driver:         Driver{ID: row.DriverID, Name: row.DriverName, Phone: row.DriverPhone, MasterDataID: row.DriverMasterDataID},
		Tracker:        Tracker{ID: tid, IMEI: imei},
		CameraDeviceID: row.CameraDeviceID,
		TankLitres:     row.FuelTankLiters,
		DriveState:     StateOffline,
		Dispatch:       dispatch,
	}
	states[vehicleID].attach(&v)
	now := time.Now()
	var pos *telemetry.Position
	if imei != "" {
		if p, err := s.tel.LiveOne(ctx, imei); err != nil {
			log.Printf("liveview: telemetry unavailable for %s: %v", imei, err)
		} else {
			pos = p
		}
	}
	enrich(&v, pos, now)

	// No tracker fix but a linked camera — stand the position in from its GPS.
	if v.Position == nil && v.CameraDeviceID != "" {
		if cams, err := s.tel.Dashcams(ctx, ""); err == nil {
			for i := range cams {
				if cams[i].DeviceID == v.CameraDeviceID {
					enrichCamera(&v, cams[i].Lat, cams[i].Lon, cams[i].Online, now)
					break
				}
			}
		}
	}
	// Neither device has a fix — the assigned driver's phone, if any.
	if v.Position == nil && v.Driver.MasterDataID != "" {
		if phones, err := s.tel.MobileLiveMany(ctx, []string{v.Driver.MasterDataID}); err != nil {
			log.Printf("liveview: phone position unavailable for %s: %v", v.LicensePlate, err)
		} else if len(phones) > 0 {
			enrichPhone(&v, &phones[0], now)
		}
	}
	return &v, nil
}

// Handler exposes the live-view endpoints.
type Handler struct {
	svc *Service
	// matcher is optional; nil means road snapping is unavailable and its
	// endpoint answers 503 while everything else keeps working.
	matcher routing.Matcher
	// bulkSem bounds how many trucks every bulk behaviour request together
	// computes at once; hotDays is telemetry's hot-tier length (see bulk.go).
	bulkSem chan struct{}
	hotDays int
}

// NewHandler builds the live-view HTTP handler.
func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

// WithBulk configures the bulk behaviour endpoint: concurrency bounds how many
// telemetry history fetches all its requests together run at once, and
// hotDays must equal telemetry's RETENTION_DAYS.
func (h *Handler) WithBulk(concurrency, hotDays int) *Handler {
	h.bulkSem, h.hotDays = make(chan struct{}, max(concurrency, 1)), hotDays
	return h
}

// Routes mounts the live-view endpoints (any authenticated user).
func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/live-view", h.list)
	r.Get("/v1/live-view/{vehicle_id}", h.one)
	r.Get("/v1/vehicles/{vehicle_id}/history", h.history)
	r.Get("/v1/vehicles/{vehicle_id}/history/snapped", h.snapHistory)
	r.Get("/v1/analytics/history", h.fleetHistory)
	r.Get("/v1/analytics/fleet", h.fleetAnalytics)
	r.Get("/v1/vehicles/{vehicle_id}/behavior", h.behavior)
	r.Get("/v1/vehicles/{vehicle_id}/fuel-trip", h.fuelTrip)
	r.Get("/v1/vehicles/{vehicle_id}/fuel-events", h.fuelEvents)
	r.Get("/v1/vehicles/{vehicle_id}/driving-events", h.drivingEvents)
	r.Get("/v1/coverage", h.coverage)
}

// coverage godoc
//
//	@Summary	Signal / terrain coverage grid (proxied GeoJSON from the telemetry service)
//	@Tags		live-view
//	@Security	BearerAuth
//	@Produce	json
//	@Param		metric		query	string	false	"signal | terrain | altitude"
//	@Param		provider	query	string	false	"comma-separated: telkomsel,indosat,xl (omit for all)"
//	@Param		bbox		query	string	false	"minLon,minLat,maxLon,maxLat"
//	@Success	200	{object}	map[string]interface{}
//	@Router		/v1/coverage [get]
func (h *Handler) coverage(w http.ResponseWriter, r *http.Request) {
	raw, err := h.svc.tel.Coverage(r.Context(), r.URL.RawQuery)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, "coverage unavailable: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// The grid only moves when the nightly rollup runs, and the payload is a few
	// MB — worth caching hard. "private" because this rides an authenticated
	// request: the browser may reuse it, shared proxies must not.
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = w.Write(raw)
}

// VehSpeed pairs a vehicle with a speed value.
type VehSpeed struct {
	VehicleID int64   `json:"vehicle_id"`
	Plate     string  `json:"license_plate"`
	Speed     float64 `json:"speed"`
}

// Bucket is a labeled count.
type Bucket struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

// FleetAnalytics is the live speed/behavior summary derived from GPS telemetry.
type FleetAnalytics struct {
	Total          int            `json:"total"`
	Online         int            `json:"online"`
	States         map[string]int `json:"states"`
	SpeedBuckets   []Bucket       `json:"speed_buckets"`
	OverspeedLimit float64        `json:"overspeed_limit"`
	OverspeedCount int            `json:"overspeed_count"`
	Overspeeders   []VehSpeed     `json:"overspeeders"`
	AvgMovingSpeed float64        `json:"avg_moving_speed"`
	TopSpeeds      []VehSpeed     `json:"top_speeds"`
	Provinces      []Bucket       `json:"provinces"`
}

// fleetAnalytics serves the live fleet speed/behavior summary.
//
// @Summary     Fleet speed & behavior analytics (live, from GPS)
// @Description Live fleet-wide speed distribution, overspeeder + top-speed lists, average moving speed and province spread, derived from the latest GPS positions.
// @Tags        analytics
// @Produce     json
// @Param       limit query number false "overspeed threshold km/h (default 60)"
// @Success     200 {object} FleetAnalytics
// @Failure     500 {object} map[string]string
// @Security    BearerAuth
// @Router      /v1/analytics/fleet [get]
func (h *Handler) fleetAnalytics(w http.ResponseWriter, r *http.Request) {
	limit := 60.0
	if v := r.URL.Query().Get("limit"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			limit = f
		}
	}
	vehicles, err := h.svc.List(r.Context(), auth.TenantID(r.Context()), nil)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := FleetAnalytics{
		States:         map[string]int{"moving": 0, "idle": 0, "parking": 0, "offline": 0},
		OverspeedLimit: limit,
		SpeedBuckets: []Bucket{
			{Label: "0", Count: 0}, {Label: "1-20", Count: 0}, {Label: "21-40", Count: 0},
			{Label: "41-60", Count: 0}, {Label: "61-80", Count: 0}, {Label: "80+", Count: 0},
		},
	}
	provCount := map[string]int{}
	var movingSum float64
	var movingN int
	var all []VehSpeed

	for _, v := range vehicles {
		out.Total++
		out.States[v.DriveState]++
		if v.Online {
			out.Online++
		}
		if v.Position == nil || v.Position.Speed == nil {
			continue
		}
		sp := *v.Position.Speed
		vs := VehSpeed{VehicleID: v.VehicleID, Plate: v.LicensePlate, Speed: sp}
		all = append(all, vs)
		switch {
		case sp <= 0:
			out.SpeedBuckets[0].Count++
		case sp <= 20:
			out.SpeedBuckets[1].Count++
		case sp <= 40:
			out.SpeedBuckets[2].Count++
		case sp <= 60:
			out.SpeedBuckets[3].Count++
		case sp <= 80:
			out.SpeedBuckets[4].Count++
		default:
			out.SpeedBuckets[5].Count++
		}
		if sp > 0 {
			movingSum += sp
			movingN++
		}
		if sp > limit {
			out.OverspeedCount++
		}
		if v.Position.Provinsi != "" {
			provCount[v.Position.Provinsi]++
		}
	}
	if movingN > 0 {
		out.AvgMovingSpeed = movingSum / float64(movingN)
	}
	// Top speeds + overspeeders (sorted desc).
	sort.Slice(all, func(i, j int) bool { return all[i].Speed > all[j].Speed })
	for i := 0; i < len(all) && i < 10; i++ {
		out.TopSpeeds = append(out.TopSpeeds, all[i])
	}
	for _, v := range all {
		if v.Speed > limit {
			out.Overspeeders = append(out.Overspeeders, v)
			if len(out.Overspeeders) >= 20 {
				break
			}
		}
	}
	// Province distribution (top 8).
	type pc struct {
		name string
		n    int
	}
	var provs []pc
	for k, n := range provCount {
		provs = append(provs, pc{k, n})
	}
	sort.Slice(provs, func(i, j int) bool { return provs[i].n > provs[j].n })
	for i := 0; i < len(provs) && i < 8; i++ {
		out.Provinces = append(out.Provinces, Bucket{Label: provs[i].name, Count: provs[i].n})
	}
	if out.Overspeeders == nil {
		out.Overspeeders = []VehSpeed{}
	}
	if out.TopSpeeds == nil {
		out.TopSpeeds = []VehSpeed{}
	}
	if out.Provinces == nil {
		out.Provinces = []Bucket{}
	}
	httpx.JSON(w, http.StatusOK, out)
}

// BehaviorEvent is one GPS point that broke a driving rule. Overspeed is
// reported per point, not per episode: ten minutes above the limit at one
// point every 45 s is about thirteen events.
type BehaviorEvent struct {
	// Type is overspeed (speed above the request's limit), harsh_accel (speed
	// rose 10 km/h or more per second since the previous point) or harsh_brake
	// (fell 12 km/h or more per second). Harsh events are only looked for
	// between points under 30 s apart; see summary.events_sampled.
	Type string `json:"type"`
	// Time is when the GPS point was recorded.
	Time time.Time `json:"time"`
	// Lat and Lon are where the point was recorded.
	Lat *float64 `json:"lat" extensions:"x-nullable"`
	Lon *float64 `json:"lon" extensions:"x-nullable"`
	// Speed is the point's speed in km/h.
	Speed float64 `json:"speed"`
	// Value is km/h over the limit for overspeed, or the rate of change in
	// km/h per second for harsh events (negative when braking).
	Value float64 `json:"value"`
	// Address is the street and area stored with the point; empty when none.
	Address string `json:"address"`
}

// BehaviorSummary aggregates a track's driving behavior.
type BehaviorSummary struct {
	// Points is how many GPS points the figures were computed from; 0 means
	// no GPS in the window (tracker offline), not an error.
	Points int `json:"points"`
	// DistanceKm is the distance driven; see distance_source for how it was
	// measured.
	DistanceKm float64 `json:"distance_km"`
	// MaxSpeed is the highest speed in km/h.
	MaxSpeed float64 `json:"max_speed"`
	// AvgMovingSpeed is the average km/h of the points with speed above 0.
	AvgMovingSpeed float64 `json:"avg_moving_speed"`
	// OverspeedCount, HarshAccel and HarshBrake count the events of each type.
	OverspeedCount int `json:"overspeed_count"`
	HarshAccel     int `json:"harsh_accel"`
	HarshBrake     int `json:"harsh_brake"`
	// IdleCount is the number of stops, TotalIdleMin their summed minutes and
	// LongestStopMin the longest one.
	IdleCount      int     `json:"idle_count"`
	TotalIdleMin   float64 `json:"total_idle_min"`
	LongestStopMin float64 `json:"longest_stop_min"`
	// IdleByReason splits TotalIdleMin by why the truck stood still (see
	// classifyStop). "loading" and "traffic" are the job; "rest" and "unknown"
	// are what a fleet manager can actually act on.
	IdleByReason map[string]float64 `json:"idle_by_reason"`

	// How much of the track these figures were actually derived from.
	//
	// Up to 7 days every GPS point is read and everything below is exact. A
	// longer window is capped at 5,000 points; over 52 days that is one point
	// every 15 minutes, and walking THAT recovers about a quarter of the real
	// distance while counting almost no harsh events — silently, with the
	// same confident tiles. These fields are what let the answer say so.
	//
	// DistanceSource is "rollup" when distance and max speed came from the
	// telemetry service's per-sample daily aggregate instead of the sampled
	// track, which is the only way those two can be right over a long window.
	DistanceSource string `json:"distance_source"`
	// SampleGapS is the median seconds between the points the event counts
	// were derived from.
	SampleGapS float64 `json:"sample_gap_s"`
	// EventsSampled says the overspeed and harsh counts are a LOWER BOUND:
	// harsh detection needs consecutive samples within 30s, and at this gap
	// most pairs were skipped.
	EventsSampled bool `json:"events_sampled"`
}

// IdleStop is a place the vehicle stood still for at least the request's
// idle threshold: consecutive GPS points staying within 60 m of where the
// stop began. Two such runs at the same place at most 5 minutes apart are one
// stop. Shorter stops are not listed.
type IdleStop struct {
	// Lat and Lon are the average position of the stop's points.
	Lat *float64 `json:"lat" extensions:"x-nullable"`
	Lon *float64 `json:"lon" extensions:"x-nullable"`
	// Start and End are the first and last GPS point of the stop.
	Start time.Time `json:"start_time"`
	End   time.Time `json:"end_time"`
	// DwellMin is how long the vehicle stood there, in minutes.
	DwellMin float64 `json:"dwell_min"`
	// Reason says why the truck stood still, so idle time is not judged
	// subjectively (feedback epic 2.2): loading inside one of the company's
	// geofences; traffic for 20 minutes or less with the engine mostly on, on
	// a named road; rest for 60 minutes or more, or with the engine mostly
	// off; unknown otherwise.
	Reason string `json:"reason"`
	// Place is the geofence's name for a loading stop.
	Place string `json:"place,omitempty" validate:"optional"`
	// Address is the street and district most GPS points of the stop carry.
	// Left out when none carries one.
	Address string `json:"address,omitempty" validate:"optional"`
	// CutStart and CutEnd say that the truck already stood there at the first
	// GPS point of the period, or still at the last one. StartTime, EndTime and
	// DwellMin stay inside the period.
	CutStart bool `json:"cut_start,omitempty" validate:"optional"`
	CutEnd   bool `json:"cut_end,omitempty" validate:"optional"`
	// RealStart and RealEnd are when a cut stop really began and ended. Only
	// with stop_edges, and left out when that is not known.
	RealStart *time.Time `json:"real_start_time,omitempty" validate:"optional"`
	RealEnd   *time.Time `json:"real_end_time,omitempty" validate:"optional"`
}

// classifyStop decides why a stop happened, from what the data can say:
//   - inside one of the company's geofences (a warehouse, depot, customer
//     site)                                       -> loading   (place = its name)
//   - short, engine running, on a named road      -> traffic
//   - long, or engine off for most of the stop     -> rest
//   - otherwise                                   -> unknown
//
// Deliberately simple and explainable; a reason a dispatcher cannot argue
// with is worth more than a cleverer one they cannot check.
//
// The address is read only for traffic, so a stop longer than
// trafficMaxDwellMin is classified the same without it.
func classifyStop(c stopCluster, pts []TripPoint, insideGeofence string) (string, string) {
	if insideGeofence != "" {
		return "loading", insideGeofence
	}
	ignOn, ignN, road := 0, 0, false
	for i := c.StartIdx; i <= c.EndIdx && i < len(pts); i++ {
		if pts[i].Ignition != nil {
			ignN++
			if *pts[i].Ignition {
				ignOn++
			}
		}
		if pts[i].Address != "" {
			road = true
		}
	}
	engineMostlyOn := ignN == 0 || float64(ignOn)/float64(ignN) >= 0.7
	switch {
	case c.DwellMin <= trafficMaxDwellMin && engineMostlyOn && road:
		return "traffic", ""
	case c.DwellMin >= 60 || !engineMostlyOn:
		return "rest", ""
	}
	return "unknown", ""
}

// trafficMaxDwellMin is the longest stop, in minutes, classifyStop can call
// traffic.
const trafficMaxDwellMin = 20.0

// geofenceAt names the first company geofence containing the point, or "".
func (s *Service) geofenceAt(ctx context.Context, tenantID int64, lat, lon float64) string {
	var name string
	_ = db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
SELECT name FROM geofences
WHERE (geom IS NOT NULL AND ST_Covers(geom, ST_SetSRID(ST_MakePoint($2, $1), 4326)::geography))
   OR (center IS NOT NULL AND radius_m IS NOT NULL AND ST_DWithin(center, ST_SetSRID(ST_MakePoint($2, $1), 4326)::geography, radius_m))
ORDER BY id LIMIT 1`, lat, lon).Scan(&name)
	})
	return name
}

// BehaviorResult is the per-vehicle behavior analysis.
type BehaviorResult struct {
	// HullNo is the truck's hull number (nomor lambung) as set on the vehicle. Null when none is set.
	HullNo *string `json:"hull_no" extensions:"x-nullable"`
	// The truck's nomor polisi, so a caller that asked by hull number can
	// tell which truck answered.
	LicensePlate   string          `json:"license_plate"`
	OverspeedLimit float64         `json:"overspeed_limit"`
	IdleThreshold  float64         `json:"idle_threshold_min"`
	Summary        BehaviorSummary `json:"summary"`
	Events         []BehaviorEvent `json:"events"`
	Stops          []IdleStop      `json:"stops"`
	// StoodStill is true when all GPS points of the period are one stop, however
	// short. Drift of the GPS around a parked truck does not count as moving:
	// distance_km is then 0, unless distance_source is "rollup".
	StoodStill bool `json:"stood_still"`
	// GPSGaps are the times without a GPS point for over 10 minutes, except
	// where the truck stood at one place. Left out for a period over 7 days,
	// whose points are sampled.
	GPSGaps []GPSGap `json:"gps_gaps,omitzero" validate:"optional"`
	// Vehicle fuel config, echoed so the client can turn distance into an
	// estimated litres consumed for this trip. Null when the vehicle has no
	// figures set — the estimate is then simply not shown.
	FuelRatioKmpl  *float64 `json:"fuel_ratio_kmpl" extensions:"x-nullable"`
	FuelTankLiters *float64 `json:"fuel_tank_liters" extensions:"x-nullable"`
}

// behaviorConfig reads what the behaviour report echoes about the vehicle,
// tenant-scoped. Returns the zero row when the lookup fails: a missing figure
// never fails the report, so a failure is logged instead of returned.
func (s *Service) behaviorConfig(ctx context.Context, tenantID, vehicleID int64) store.GetVehicleBehaviorConfigRow {
	var c store.GetVehicleBehaviorConfigRow
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		c, err = store.New(tx).GetVehicleBehaviorConfig(ctx, vehicleID)
		return err
	})
	if err != nil {
		// No rows is an unknown id from the caller, not a failure worth a log line.
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.WarnContext(ctx, "vehicle config lookup failed; plate, hull_no and fuel figures returned empty",
				"error", err, "vehicle_id", vehicleID)
		}
		return store.GetVehicleBehaviorConfigRow{}
	}
	return c
}

// haversine returns the great-circle distance in km between two lat/lon points.
func haversine(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180
	dLon := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return R * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// stopRadiusM: points within this many meters of a cluster anchor are "the same
// place". Mirrors the frontend (tripAnalysis.ts) so the API and UI agree.
const stopRadiusM = 60.0

// stopJoinGap: two stops at the same place this close in time are one, the truck
// only shifted in the yard.
const stopJoinGap = 5 * time.Minute

// stopCluster is a run of consecutive co-located points (the vehicle sat still);
// DwellMin is the time span across the cluster.
type stopCluster struct {
	StartIdx, EndIdx int
	Lat, Lon         float64
	Start, End       time.Time
	DwellMin         float64
}

func oneStop(clusters []stopCluster) bool {
	return len(clusters) == 1 && clusters[0].EndIdx > clusters[0].StartIdx
}

// stopClusters groups consecutive fixes that stay within stopRadiusM of the
// cluster anchor. Points without a fix are skipped (never in a cluster).
func stopClusters(pts []TripPoint) []stopCluster {
	var out []stopCluster
	i := 0
	for i < len(pts) {
		if pts[i].Lat == nil || pts[i].Lon == nil {
			i++
			continue
		}
		j := i
		sumLat, sumLon, n := *pts[i].Lat, *pts[i].Lon, 1
		for j+1 < len(pts) && pts[j+1].Lat != nil && pts[j+1].Lon != nil &&
			haversine(*pts[i].Lat, *pts[i].Lon, *pts[j+1].Lat, *pts[j+1].Lon)*1000 <= stopRadiusM {
			j++
			sumLat += *pts[j].Lat
			sumLon += *pts[j].Lon
			n++
		}
		out = joinStop(out, stopCluster{
			StartIdx: i, EndIdx: j, Lat: sumLat / float64(n), Lon: sumLon / float64(n),
			Start: pts[i].Time, End: pts[j].Time, DwellMin: pts[j].Time.Sub(pts[i].Time).Minutes(),
		})
		i = j + 1
	}
	return out
}

func stopAddress(pts []TripPoint) string {
	best, seen := "", map[string]int{}
	for _, p := range pts {
		if p.Address == "" {
			continue
		}
		if seen[p.Address]++; seen[p.Address] > seen[best] {
			best = p.Address
		}
	}
	return best
}

func joinStop(out []stopCluster, c stopCluster) []stopCluster {
	if c.EndIdx > c.StartIdx {
		for k := len(out) - 1; k >= 0 && c.Start.Sub(out[k].End) <= stopJoinGap; k-- {
			prev := out[k]
			if prev.EndIdx == prev.StartIdx || haversine(prev.Lat, prev.Lon, c.Lat, c.Lon)*1000 > stopRadiusM {
				continue
			}
			if prev.DwellMin > c.DwellMin {
				c.Lat, c.Lon = prev.Lat, prev.Lon
			}
			c.StartIdx, c.Start = prev.StartIdx, prev.Start
			c.DwellMin = c.End.Sub(c.Start).Minutes()
			return append(out[:k], c)
		}
	}
	return append(out, c)
}

// behavior godoc
//
//	@Summary	Per-vehicle driving behavior (overspeed + harsh accel/brake) from GPS
//	@Tags		live-view
//	@Security	BearerAuth
//	@Produce	json
//	@Param		vehicle_id	path		int		true	"vehicle id"
//	@Param		from		query		string	true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param		to			query		string	true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param		limit			query	number	false	"overspeed limit km/h (default 60)"
//	@Param		idle_threshold	query	number	false	"minutes a stop must exceed to count as idle (default 120)"
//	@Param		stop_edges		query	bool	false	"also look up to 12 hours outside the period: when a stop cut by it really began and ended, and whether a GPS gap at its start or end was only parking; costs at most 2 short GPS reads and never reads the archive"
//	@Success	200	{object}	liveview.BehaviorResult
//	@Failure	502	{object}	map[string]string	"the tracking service did not answer"
//	@Failure	504	{object}	map[string]string	"the GPS read took longer than 55 seconds, as an old period can"
//	@Router		/v1/vehicles/{vehicle_id}/behavior [get]
func (h *Handler) behavior(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "vehicle_id"), 10, 64)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid vehicle_id")
		return
	}
	h.behaviorFor(w, r, id, http.StatusGatewayTimeout)
}

// behaviorFor is the body of the behaviour endpoint, shared with the by-plate
// route so the two cannot drift apart in their parameters or their output.
func (h *Handler) behaviorFor(w http.ResponseWriter, r *http.Request, id int64, slow int) {
	q := r.URL.Query()
	from, to, err := httpx.ParseRange(q)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, idleThreshold := behaviorThresholds(q)

	var res *BehaviorResult
	err = h.inPeriodSlot(r.Context(), from, to, func() (err error) {
		res, err = h.svc.Behavior(r.Context(), auth.EffectiveTenant(r), id, from, to, limit, idleThreshold)
		return err
	})
	if err != nil {
		httpx.Error(w, historyStatus(err, slow), "history unavailable: "+err.Error())
		return
	}
	if q.Get("stop_edges") == "true" {
		h.svc.findStopEdges(r.Context(), auth.EffectiveTenant(r), id, res, from, to, time.Now(), h.hotDays)
	}
	httpx.JSON(w, http.StatusOK, res)
}

// historyStatus tells a read that ran out of time, usually one of the archive,
// from a tracking service that is down. The routes for API keys pass 502 as slow.
func historyStatus(err error, slow int) int {
	if errors.Is(err, context.DeadlineExceeded) {
		return slow
	}
	return http.StatusBadGateway
}

// behaviorThresholds reads the overspeed limit (km/h, default 60) and the idle
// threshold (minutes, default 120). Shared by the single and bulk behaviour
// endpoints so one truck reports the same figures through either.
func behaviorThresholds(q url.Values) (limit, idleThreshold float64) {
	limit, idleThreshold = 60, 120
	if f, err := strconv.ParseFloat(q.Get("limit"), 64); err == nil && f > 0 {
		limit = f
	}
	if f, err := strconv.ParseFloat(q.Get("idle_threshold"), 64); err == nil && f > 0 {
		idleThreshold = f
	}
	return limit, idleThreshold
}

// Behavior computes the GPS-derived driving behaviour (overspeed, harsh
// accel/brake, idle stops, distance) for a vehicle over [from,to]. Extracted
// from the handler so the consolidated analytics endpoint can reuse it.
func (s *Service) Behavior(ctx context.Context, tenantID, vehicleID int64, from, to time.Time, limit, idleThreshold float64) (*BehaviorResult, error) {
	return s.behavior(ctx, tenantID, vehicleID, from, to, limit, idleThreshold, historyFields)
}

// behavior is Behavior reading the track with the given telemetry fields.
// Without the address fields, events carry no address and a short stop on a
// road is never traffic.
func (s *Service) behavior(ctx context.Context, tenantID, vehicleID int64, from, to time.Time, limit, idleThreshold float64, fields []string) (*BehaviorResult, error) {
	pts, err := s.historyFrom(ctx, tenantID, vehicleID, from, to, periodPoints(from, to), SourceAuto, fields)
	if err != nil {
		return nil, err
	}

	res := behaviorFromPoints(pts, limit, idleThreshold, func(lat, lon float64) string {
		return s.geofenceAt(ctx, tenantID, lat, lon)
	})
	cfg := s.behaviorConfig(ctx, tenantID, vehicleID)
	markCutStops(res.Stops, pts, from, to)
	if periodPoints(from, to) == 0 {
		res.GPSGaps = gpsGaps(pts, from, to, time.Now())
	}
	res.HullNo, res.LicensePlate = cfg.HullNo, cfg.LicensePlate
	res.FuelRatioKmpl, res.FuelTankLiters = cfg.FuelRatioKmpl, cfg.FuelTankLiters
	s.trueUpFromRollup(ctx, tenantID, vehicleID, from, to, pts, &res)
	return &res, nil
}

// behaviorFromPoints works out the events and stops of a track. It reads
// nothing itself; geofenceAt names the geofence at a place, or "".
func behaviorFromPoints(pts []TripPoint, limit, idleThreshold float64, geofenceAt func(lat, lon float64) string) BehaviorResult {
	// Harsh thresholds (km/h per second). Only trusted when samples are close in
	// time — GPS history is downsampled, so far-apart points are skipped.
	const harshAccel, harshBrake, maxGapSec = 10.0, -12.0, 30.0
	res := BehaviorResult{OverspeedLimit: limit, IdleThreshold: idleThreshold, Events: []BehaviorEvent{}, Stops: []IdleStop{}}
	var movingSum float64
	var movingN int
	res.Summary.Points = len(pts)

	for i, p := range pts {
		if p.Speed == nil {
			continue
		}
		sp := *p.Speed
		if sp > res.Summary.MaxSpeed {
			res.Summary.MaxSpeed = sp
		}
		if sp > 0 {
			movingSum += sp
			movingN++
		}
		if sp > limit {
			res.Summary.OverspeedCount++
			res.Events = append(res.Events, BehaviorEvent{Type: "overspeed", Time: p.Time, Lat: p.Lat, Lon: p.Lon, Speed: sp, Value: sp - limit, Address: p.Address})
		}
		if i > 0 && pts[i-1].Speed != nil {
			prev := pts[i-1]
			dt := p.Time.Sub(prev.Time).Seconds()
			if dt > 0 && dt <= maxGapSec {
				rate := (sp - *prev.Speed) / dt // km/h per second
				if rate >= harshAccel {
					res.Summary.HarshAccel++
					res.Events = append(res.Events, BehaviorEvent{Type: "harsh_accel", Time: p.Time, Lat: p.Lat, Lon: p.Lon, Speed: sp, Value: rate, Address: p.Address})
				} else if rate <= harshBrake {
					res.Summary.HarshBrake++
					res.Events = append(res.Events, BehaviorEvent{Type: "harsh_brake", Time: p.Time, Lat: p.Lat, Lon: p.Lon, Speed: sp, Value: rate, Address: p.Address})
				}
			}
		}
	}
	if movingN > 0 {
		res.Summary.AvgMovingSpeed = movingSum / float64(movingN)
	}

	// Idle stops: clusters that sat longer than the threshold, each with a reason.
	res.Summary.IdleByReason = map[string]float64{}
	clusters := stopClusters(pts)
	res.StoodStill = oneStop(clusters)
	if !res.StoodStill {
		res.Summary.DistanceKm = trackKm(pts)
	}
	for _, c := range clusters {
		if c.EndIdx <= c.StartIdx || c.DwellMin < idleThreshold {
			continue
		}
		dwell := math.Round(c.DwellMin*10) / 10
		lat, lon := c.Lat, c.Lon
		reason, place := classifyStop(c, pts, geofenceAt(lat, lon))
		res.Stops = append(res.Stops, IdleStop{Lat: &lat, Lon: &lon, Start: c.Start, End: c.End, DwellMin: dwell, Reason: reason, Place: place, Address: stopAddress(pts[c.StartIdx : c.EndIdx+1])})
		res.Summary.IdleByReason[reason] = math.Round((res.Summary.IdleByReason[reason]+dwell)*10) / 10
		res.Summary.IdleCount++
		res.Summary.TotalIdleMin += dwell
		if dwell > res.Summary.LongestStopMin {
			res.Summary.LongestStopMin = dwell
		}
	}
	res.Summary.TotalIdleMin = math.Round(res.Summary.TotalIdleMin*10) / 10
	return res
}

// exactPeriod is the longest period whose figures use every GPS point. A longer
// one is sampled, and its km comes from the daily totals when it is whole days.
const exactPeriod = 7 * 24 * time.Hour

// periodPoints is how many points to ask for; 0 asks for all of them.
func periodPoints(from, to time.Time) int {
	if to.Sub(from) <= exactPeriod {
		return 0
	}
	return 5000
}

// inPeriodSlot runs read in one of the slots of the trip routes when it reads
// every GPS point. A period from the archive takes no slot: such a read can last
// a minute and would hold up the trips.
func (h *Handler) inPeriodSlot(ctx context.Context, from, to time.Time, read func() error) error {
	if periodPoints(from, to) == 0 && !from.Before(hotStart(time.Now(), h.hotDays)) {
		release, err := h.tripSlot(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	return read()
}

// trackKm is the distance of a period: straight lines from each GPS point to
// the next, a GPS silence included.
func trackKm(pts []TripPoint) float64 {
	var km float64
	var last *TripPoint
	for i := range pts {
		p := &pts[i]
		if p.Lat == nil || p.Lon == nil {
			continue
		}
		if last != nil {
			km += haversine(*last.Lat, *last.Lon, *p.Lat, *p.Lon)
		}
		last = p
	}
	return math.Round(km*10) / 10
}

// trueUpFromRollup replaces the two figures a sampled track cannot measure.
// A period of up to exactPeriod is not sampled and keeps its own.
//
// Distance walked over a downsampled track is a straight line between points
// that were minutes apart, so it cuts every corner and every detour: measured
// against the rollup for one truck over 52 days, the track recovered 1,504 km
// of 6,647 — 23%. The panel then contradicted itself, reporting 24 km/h
// average moving speed (taken from the speed readings, and right) beside a
// distance that implies 7. Max speed is understated the same way: the fastest
// moment is unlikely to be one of the surviving samples.
//
// The daily rollup is derived from every sample with jump filtering and
// capped durations, so it is strictly better for both — but it is per DAY,
// so it can only answer for whole days. A window that starts or ends
// mid-day keeps the track's own figures rather than mixing two bases, which
// would make the same period report differently depending on the hour it was
// asked about.
//
// Everything else stays as the track computed it. Stop clustering and harsh
// events have no rollup equivalent; they are labelled instead.
func (s *Service) trueUpFromRollup(ctx context.Context, tenantID, vehicleID int64, from, to time.Time, pts []TripPoint, res *BehaviorResult) {
	res.Summary.DistanceSource = "track"
	res.Summary.SampleGapS = medianGapS(pts)
	// Harsh detection skips pairs more than 30s apart (see maxGapSec), so
	// beyond that the counts are a floor, not a measurement.
	res.Summary.EventsSampled = res.Summary.SampleGapS > 30

	if s.tel == nil || periodPoints(from, to) == 0 {
		return
	}
	var imei string
	_ = db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		row, err := store.New(tx).GetLiveViewVehicle(ctx, vehicleID)
		if err == nil && row.TrackerImei != nil {
			imei = *row.TrackerImei
		}
		return nil
	})
	if imei == "" {
		return
	}
	km, maxSpeed, ok := s.dailyTotals(ctx, imei, from, to)
	if !ok {
		return
	}
	res.Summary.DistanceKm = km
	if maxSpeed > res.Summary.MaxSpeed {
		res.Summary.MaxSpeed = maxSpeed
	}
	res.Summary.DistanceSource = "rollup"
}

// dailyTotals adds up the daily totals of a tracker, or ok=false when the period
// is not whole days or has none.
func (s *Service) dailyTotals(ctx context.Context, imei string, from, to time.Time) (km, maxSpeed float64, ok bool) {
	first, last, ok := rollupDays(from, to, time.Now())
	if !ok {
		return 0, 0, false
	}
	days, err := s.dailyStats(ctx, first, last)
	if err != nil {
		return 0, 0, false
	}
	var found bool
	for _, d := range days {
		if d.IMEI != imei {
			continue
		}
		found = true
		km += d.DistanceKm
		if d.MaxSpeed != nil && *d.MaxSpeed > maxSpeed {
			maxSpeed = *d.MaxSpeed
		}
	}
	return math.Round(km*10) / 10, maxSpeed, found
}

// rollupDays returns the local dates whose rollup rows exactly cover
// [from, to], or ok=false when they cannot.
//
// The rollup buckets in Asia/Jakarta, and its rows cover whole local days
// — except the last, which covers midnight until now. So it answers for
// this window exactly when the window starts at a local midnight and runs
// either to the end of a day or up to now.
//
// "Midnight yesterday to midday today" is the case it must refuse: the
// rollup's row for today holds the whole day so far and would overstate.
// Refusing leaves the track's figure, which is understated — but a
// wrong-and-labelled figure beats a wrong one presented as exact.
//
// A window ending at 00:00 ends with the day before. Its own date is the
// first day outside the window; summing that row too reported two days of
// distance for a midnight-to-midnight day.
func rollupDays(from, to, now time.Time) (first, last string, ok bool) {
	wib := time.FixedZone("WIB", 7*3600)
	lo, hi := from.In(wib), to.In(wib)
	if h, m, sec := lo.Clock(); h != 0 || m != 0 || sec != 0 {
		return "", "", false
	}
	if !isEndOfDay(hi) && hi.Before(now.In(wib).Add(-5*time.Minute)) {
		return "", "", false
	}
	if h, m, sec := hi.Clock(); h == 0 && m == 0 && sec == 0 {
		hi = hi.AddDate(0, 0, -1)
	}
	if hi.Before(lo) {
		return "", "", false
	}
	return lo.Format("2006-01-02"), hi.Format("2006-01-02"), true
}

// dailyStats is DailyStats with a short cache, because the rollup is fetched
// per vehicle but is not per vehicle.
//
// The upstream call is deliberately unfiltered — it returns every device's
// days, ~2,000 rows a day — and the fleet summary endpoint asks for up to 50
// vehicles in one request. Without this, a 52-day summary for 50 trucks would
// pull the same ~100,000 rows fifty times over, turning a fix for a wrong
// number into an outage. One fetch serves the whole request, and the next
// one too.
func (s *Service) dailyStats(ctx context.Context, from, to string) ([]telemetry.VehicleDay, error) {
	key := from + ".." + to
	if v := dailyCache.get(key); v != nil {
		return v, nil
	}
	out, err := s.tel.DailyStats(ctx, from, to)
	if err != nil {
		return nil, err
	}
	dailyCache.put(key, out)
	return out, nil
}

type dailyEntry struct {
	at  time.Time
	val []telemetry.VehicleDay
}

type dailyStatsCache struct {
	mu sync.Mutex
	m  map[string]dailyEntry
}

func (c *dailyStatsCache) get(k string) []telemetry.VehicleDay {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	// Same window as the fleet-history cache: long enough to serve one
	// request's worth of vehicles many times over, short enough that today's
	// row keeps moving.
	if !ok || time.Since(e.at) > historyTTL {
		return nil
	}
	return e.val
}

func (c *dailyStatsCache) put(k string, v []telemetry.VehicleDay) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]dailyEntry{}
	}
	c.m[k] = dailyEntry{at: time.Now(), val: v}
}

var dailyCache = &dailyStatsCache{}

// isEndOfDay accepts the last minute of a local day, however the caller
// spelled it: the date picker sends 23:59:00, a hand-written range may send
// 23:59:59, and the next midnight means the same thing. Requiring the seconds
// made the standard range — the one the calendar produces for any past
// period — fall back to the sampled track, which is precisely the case the
// rollup exists to answer.
func isEndOfDay(t time.Time) bool {
	h, m, sec := t.Clock()
	return (h == 23 && m == 59) || (h == 0 && m == 0 && sec == 0)
}

// medianGapS is the typical spacing of the returned track, which is what
// decides whether the event counts mean anything.
func medianGapS(pts []TripPoint) float64 {
	if len(pts) < 2 {
		return 0
	}
	gaps := make([]float64, 0, len(pts)-1)
	for i := 1; i < len(pts); i++ {
		if d := pts[i].Time.Sub(pts[i-1].Time).Seconds(); d > 0 {
			gaps = append(gaps, d)
		}
	}
	if len(gaps) == 0 {
		return 0
	}
	sort.Float64s(gaps)
	return math.Round(gaps[len(gaps)/2]*10) / 10
}

// TripPoint is one point of a vehicle's historical track.
type TripPoint struct {
	// Source is "tracker" or "camera". Always set; matters when a caller asks
	// for both and gets one interleaved track to draw as two.
	Source   string    `json:"source"`
	Lat      *float64  `json:"lat" extensions:"x-nullable"`
	Lon      *float64  `json:"lon" extensions:"x-nullable"`
	Speed    *float64  `json:"speed" extensions:"x-nullable"`
	Bearing  *float64  `json:"bearing" extensions:"x-nullable"`
	Ignition *bool     `json:"ignition" extensions:"x-nullable"`
	Time     time.Time `json:"time"`
	Address  string    `json:"address"`
	// OverLimit is true when Speed exceeds the requested limit at this point.
	OverLimit bool `json:"over_limit"`
	// IdleMin is how long the vehicle sat at this point's stop (0 while moving).
	IdleMin float64 `json:"idle_min"`
}

// TrackSource selects which GPS a history is built from.
//
// A truck can carry two: the tracker (by IMEI) and the dashcam (by VSS device
// id). They are independent receivers on the same vehicle, so they should
// agree — and when they consistently do not, one of them is faulty or is
// physically on a different truck than FMS believes. Letting an operator
// look at either, or both overlaid, is how that gets noticed.
type TrackSource string

const (
	SourceAuto    TrackSource = ""        // tracker if fitted, else camera — the long-standing rule
	SourceTracker TrackSource = "tracker" // the tracker only; empty if none fitted
	SourceCamera  TrackSource = "camera"  // the dashcam only; empty if none linked
	SourceBoth    TrackSource = "both"    // both, interleaved by time, each point tagged
)

// History returns a vehicle's track over a time range (proxied from telemetry).
func (s *Service) History(ctx context.Context, tenantID, vehicleID int64, from, to time.Time, maxPoints int) ([]TripPoint, error) {
	return s.HistoryFrom(ctx, tenantID, vehicleID, from, to, maxPoints, SourceAuto)
}

// HistoryFrom is History with an explicit source.
func (s *Service) HistoryFrom(ctx context.Context, tenantID, vehicleID int64, from, to time.Time, maxPoints int, src TrackSource) ([]TripPoint, error) {
	return s.historyFrom(ctx, tenantID, vehicleID, from, to, maxPoints, src, historyFields)
}

// historyFrom is HistoryFrom asking telemetry for the given fields of a
// tracker's track. A dashcam track has no such choice.
func (s *Service) historyFrom(ctx context.Context, tenantID, vehicleID int64, from, to time.Time, maxPoints int, src TrackSource, fields []string) ([]TripPoint, error) {
	var imei, camera string
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		row, err := store.New(tx).GetLiveViewVehicle(ctx, vehicleID)
		if err != nil {
			return err
		}
		if row.TrackerImei != nil {
			imei = *row.TrackerImei
		}
		camera = row.CameraDeviceID
		return nil
	})
	if err != nil {
		return nil, err
	}
	switch src {
	case SourceCamera:
		if camera == "" {
			return []TripPoint{}, nil
		}
		return s.cameraHistory(ctx, camera, from, to, maxPoints)
	case SourceBoth:
		// Each half is fetched on its own so a failure in one (VSS throttling
		// the camera track is the usual one) does not blank the other; the
		// caller gets whatever came back, tagged.
		out := []TripPoint{}
		if imei != "" {
			if t, err := s.trackerHistory(ctx, imei, from, to, maxPoints, fields); err == nil {
				out = append(out, t...)
			} else {
				log.Printf("liveview: tracker history for %s: %v", imei, err)
			}
		}
		if camera != "" {
			if c, err := s.cameraHistory(ctx, camera, from, to, maxPoints); err == nil {
				out = append(out, c...)
			} else {
				log.Printf("liveview: camera history for %s: %v", camera, err)
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
		return out, nil
	case SourceTracker:
		if imei == "" {
			return []TripPoint{}, nil
		}
		return s.trackerHistory(ctx, imei, from, to, maxPoints, fields)
	}
	// SourceAuto — the long-standing rule: a tracker's GPS wins; a vehicle with
	// only a camera falls back to the dashcam's own GPS; a vehicle with neither
	// has no track (empty, not a 404 from an empty-IMEI proxy call).
	if imei == "" {
		if camera == "" {
			return []TripPoint{}, nil
		}
		return s.cameraHistory(ctx, camera, from, to, maxPoints)
	}
	return s.trackerHistory(ctx, imei, from, to, maxPoints, fields)
}

// trackerHistory is the tracker half of History, so "both" can call it beside
// cameraHistory.
func (s *Service) trackerHistory(ctx context.Context, imei string, from, to time.Time, maxPoints int, fields []string) ([]TripPoint, error) {
	ps, err := s.positions(ctx, imei, from, from, to, fields, maxPoints)
	if err != nil {
		return nil, err
	}
	return trackerPoints(ps), nil
}

// sharedFields are the fields of historyFields and fuelTripFields together.
var sharedFields = append(slices.Clone(historyFields), "metadata")

// positions reads the GPS points of a period from start, which is before from
// when a caller needs the hours before it. Every point of an archived period is
// read once for all routes: from fuelLookback before it, with sharedFields.
func (s *Service) positions(ctx context.Context, imei string, start, from, to time.Time, fields []string, maxPoints int) ([]telemetry.Position, error) {
	if maxPoints > 0 || to.Sub(from) > exactPeriod || !s.tel.Archived(from) {
		return s.tel.History(ctx, imei, start, to, fields, maxPoints)
	}
	ps, err := s.tel.HistoryShared(ctx, imei, from.Add(-fuelLookback), to, sharedFields)
	if err != nil {
		return nil, err
	}
	start = start.Truncate(time.Second)
	return ps[sort.Search(len(ps), func(i int) bool { return !ps[i].Time.Before(start) }):], nil
}

func trackerPoints(ps []telemetry.Position) []TripPoint {
	// GPS quality filter: drop physically impossible fixes before any analysis.
	ps = telemetry.FilterTeleports(ps)
	out := make([]TripPoint, 0, len(ps))
	for _, p := range ps {
		addr := ""
		for _, part := range []string{p.Jalan, p.Kecamatan, p.Kota, p.Provinsi} {
			if part != "" {
				if addr != "" {
					addr += ", "
				}
				addr += part
			}
		}
		out = append(out, TripPoint{Source: "tracker", Lat: p.Lat, Lon: p.Lon, Speed: p.Speed, Bearing: p.Bearing, Ignition: p.Ignition, Time: p.Time, Address: addr})
	}
	return out
}

// cameraHistory builds a trip track from a dashcam's own GPS, for a vehicle with
// no tracker. It is thinner than a tracker's: lat/lon/time only — no speed,
// bearing, ignition or reverse-geocoded address — so the speed/idle overlays
// simply have nothing to colour. Downsampled to maxPoints the same way the GPS
// history endpoint caps its output.
func (s *Service) cameraHistory(ctx context.Context, deviceID string, from, to time.Time, maxPoints int) ([]TripPoint, error) {
	pts, err := s.tel.DashcamTrack(ctx, deviceID, from, to)
	if err != nil {
		return nil, err
	}
	stride := 1
	if maxPoints > 0 && len(pts) > maxPoints {
		stride = (len(pts) + maxPoints - 1) / maxPoints
	}
	out := make([]TripPoint, 0, len(pts)/stride+1)
	for i := 0; i < len(pts); i += stride {
		lat, lon := pts[i].Lat, pts[i].Lon
		out = append(out, TripPoint{Source: "camera", Lat: &lat, Lon: &lon, Time: pts[i].Time})
	}
	return out, nil
}

// history godoc
//
//	@Summary	Vehicle historical track (trip history)
//	@Tags		live-view
//	@Security	BearerAuth
//	@Produce	json
//	@Param		vehicle_id	path		int		true	"vehicle id"
//	@Param		from		query		string	true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param		to			query		string	true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param		max_points	query		int		false	"shape-preserving downsample to about this many points (default 2000). 0 returns EVERY fix, paged internally — a month of 30-second reporting is ~87,000 points."
//	@Param		limit		query		number	false	"overspeed limit km/h for the over_limit flag (default 60)"
//	@Param		source		query		string	false	"tracker | camera | both (default: tracker if fitted, else camera)"
//	@Success	200	{object}	httpx.List[liveview.TripPoint]
//	@Failure	502	{object}	map[string]string	"the tracking service did not answer"
//	@Failure	504	{object}	map[string]string	"the GPS read took longer than 55 seconds, as an old period can"
//	@Router		/v1/vehicles/{vehicle_id}/history [get]
func (h *Handler) history(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "vehicle_id"), 10, 64)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid vehicle_id")
		return
	}
	h.historyFor(w, r, id, http.StatusGatewayTimeout)
}

// historyFor is the body of the history endpoint, shared with the by-plate
// route so the two cannot drift apart in their parameters or their output.
func (h *Handler) historyFor(w http.ResponseWriter, r *http.Request, id int64, slow int) {
	q := r.URL.Query()
	from, to, err := httpx.ParseRange(q)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	// max_points=0 means EVERY fix, not "use the default". A caller checking
	// the figures, or loading a month into a spreadsheet, wants the samples
	// themselves; the default exists for drawing a line on a map.
	maxPoints := 2000
	if raw := q.Get("max_points"); raw != "" {
		if v, e := strconv.Atoi(raw); e == nil && v >= 0 {
			maxPoints = v
		}
	}
	limit := 60.0
	if v := q.Get("limit"); v != "" {
		if f, e := strconv.ParseFloat(v, 64); e == nil && f > 0 {
			limit = f
		}
	}
	src := TrackSource(q.Get("source"))
	switch src {
	case SourceAuto, SourceTracker, SourceCamera, SourceBoth:
	default:
		httpx.Error(w, http.StatusBadRequest, "source must be tracker, camera or both")
		return
	}
	points, err := h.svc.HistoryFrom(r.Context(), auth.EffectiveTenant(r), id, from, to, maxPoints, src)
	if err != nil {
		httpx.Error(w, historyStatus(err, slow), "history unavailable: "+err.Error())
		return
	}
	// Annotate each point with an overspeed flag and its stop dwell.
	//
	// Dwell is computed PER SOURCE. A "both" response interleaves two
	// receivers' fixes by time, and the few metres they disagree by would read
	// to the clusterer as the truck jittering — no stop ever settles, and the
	// dwell that should show on a thirty-minute halt vanishes.
	bySource := map[string][]int{}
	for i, p := range points {
		bySource[p.Source] = append(bySource[p.Source], i)
	}
	for _, idx := range bySource {
		sub := make([]TripPoint, len(idx))
		for k, i := range idx {
			sub[k] = points[i]
		}
		for _, c := range stopClusters(sub) {
			if c.EndIdx > c.StartIdx && c.DwellMin > 0 {
				d := math.Round(c.DwellMin*10) / 10
				for k := c.StartIdx; k <= c.EndIdx; k++ {
					points[idx[k]].IdleMin = d
				}
			}
		}
	}
	for i := range points {
		if points[i].Speed != nil && *points[i].Speed > limit {
			points[i].OverLimit = true
		}
	}
	httpx.JSON(w, http.StatusOK, httpx.List[TripPoint]{Items: points, Total: int64(len(points))})
}

// list godoc
//
//	@Summary	Live map feed: active vehicles + their latest positions
//	@Tags		live-view
//	@Security	BearerAuth
//	@Produce	json
//	@Param		fleet_group_id	query		int		false	"filter fleet group"
//	@Param		all_accounts	query		bool	false	"platform_admin: every account's vehicles"
//	@Param		account_id		query		int		false	"platform_admin: one account's vehicles"
//	@Success	200	{object}	httpx.List[liveview.VehicleLive]
//	@Router		/v1/live-view [get]
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	// Platform-admin cross-tenant view: ?all_accounts=true (every account) or
	// ?account_id=N (one account). Ignored for everyone else — a normal user
	// always stays scoped to their own tenant.
	if c, ok := auth.FromContext(r.Context()); ok && c.Role == auth.RolePlatformAdmin && (q.Get("all_accounts") == "true" || q.Get("account_id") != "") {
		var only *int64
		if v := q.Get("account_id"); v != "" {
			if id, err := strconv.ParseInt(v, 10, 64); err == nil {
				only = &id
			}
		}
		items, err := h.svc.ListAcross(r.Context(), only)
		if err != nil {
			httpx.Error(w, http.StatusInternalServerError, err.Error())
			return
		}
		httpx.JSON(w, http.StatusOK, httpx.List[VehicleLive]{Items: items, Total: int64(len(items))})
		return
	}

	var fg *int64
	if v := q.Get("fleet_group_id"); v != "" {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			fg = &id
		}
	}
	items, err := h.svc.List(r.Context(), auth.TenantID(r.Context()), fg)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, httpx.List[VehicleLive]{Items: items, Total: int64(len(items))})
}

// one godoc
//
//	@Summary	Live detail for a single vehicle
//	@Tags		live-view
//	@Security	BearerAuth
//	@Produce	json
//	@Param		vehicle_id	path		int	true	"vehicle id"
//	@Param		account_id	query		int	false	"platform_admin: the vehicle's account (cross-tenant)"
//	@Success	200	{object}	liveview.VehicleLive
//	@Failure	404	{object}	map[string]string
//	@Router		/v1/live-view/{vehicle_id} [get]
func (h *Handler) one(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "vehicle_id"), 10, 64)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid vehicle_id")
		return
	}
	tenantID := auth.TenantID(r.Context())
	// A platform admin viewing another account's vehicle passes ?account_id=N
	// (carried from the cross-tenant list) so the detail resolves in that account.
	if v := r.URL.Query().Get("account_id"); v != "" {
		if c, ok := auth.FromContext(r.Context()); ok && c.Role == auth.RolePlatformAdmin {
			if aid, e := strconv.ParseInt(v, 10, 64); e == nil {
				tenantID = aid
			}
		}
	}
	vObj, err := h.svc.One(r.Context(), tenantID, id)
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "vehicle not found")
		return
	}
	httpx.JSON(w, http.StatusOK, vObj)
}
