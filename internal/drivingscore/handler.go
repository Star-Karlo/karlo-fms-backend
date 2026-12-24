package drivingscore

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/store"
)

// Score is the driving score of a truck's current driver.
type Score struct {
	VehicleID    int64  `json:"vehicle_id"`
	LicensePlate string `json:"license_plate"`
	// Driver is nil when the truck has none; there is no score then.
	Driver    *Driver   `json:"driver" extensions:"x-nullable"`
	Period    string    `json:"period" enums:"daily,weekly,monthly"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Score     *float64  `json:"score" extensions:"x-nullable"`
	Deduction *float64  `json:"deduction" extensions:"x-nullable"`
	Band      *string   `json:"band" enums:"good,warning,bad" extensions:"x-nullable"`
	// Events always holds the ten event types, in a fixed order.
	Events []Event `json:"events"`
	// Daily is left out unless days is sent, and empty without a driver.
	Daily []Day `json:"daily,omitzero" validate:"optional"`
}

// Driver is the truck's current driver.
type Driver struct {
	ID           int64   `json:"id"`
	MasterDataID *string `json:"master_data_id" extensions:"x-nullable"`
	Name         string  `json:"name"`
}

// Event is what one event type cost the driver in the period.
type Event struct {
	Key   string `json:"key"`
	Group string `json:"group" enums:"driving,dashcam"`
	// Applies: the type is switched on and the asked truck is in its scope.
	Applies bool    `json:"applies"`
	Scored  bool    `json:"scored"`
	Weight  float64 `json:"weight"`
	Count   int     `json:"count"`
	Points  float64 `json:"points"`
}

// Day is one day of the trend. Every day starts at 100.
type Day struct {
	Date    string  `json:"date"`
	Score   float64 `json:"score"`
	Driving int     `json:"driving"`
	Dashcam int     `json:"dashcam"`
}

// Handler serves the driving score.
type Handler struct {
	pool *db.Pool
	now  func() time.Time
}

// NewHandler builds the handler.
func NewHandler(pool *db.Pool) *Handler { return &Handler{pool: pool, now: time.Now} }

// Routes mounts the endpoint for any signed-in user.
func (h *Handler) Routes(r chi.Router) { r.Get("/v1/driving-score", h.get) }

// get godoc
//
//	@Summary		Driving score of a truck's current driver
//	@Description	100 minus the weights of the driver's SOP events in the company's current score period, on any truck, never below 0. An event counts when its type is switched on and its own truck is in the type's scope; alerts marked as a false alarm still count. Alerts of one type within 5 minutes of the last one counted are the same event.
//	@Tags			drivers
//	@Security		BearerAuth
//	@Produce		json
//	@Param			vehicle_id	query		int	true	"the truck whose current driver is scored"
//	@Param			days		query		int	false	"add one score per day for the last N days, today included"	Enums(7, 30)
//	@Success		200			{object}	drivingscore.Score
//	@Failure		400			{object}	map[string]string
//	@Failure		404			{object}	map[string]string
//	@Failure		500			{object}	map[string]string
//	@Router			/v1/driving-score [get]
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	vehicleID, err := httpx.QueryID(q, "vehicle_id")
	if err != nil || vehicleID == nil {
		httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_QUERY", "vehicle_id", "vehicle_id is required and must be a whole number")
		return
	}
	days := 0
	switch q.Get("days") {
	case "":
	case "7":
		days = 7
	case "30":
		days = 30
	default:
		httpx.ErrorCode(w, http.StatusBadRequest, "SCORE_INVALID_DAYS", "days", "days must be 7 or 30")
		return
	}

	ctx, tid := r.Context(), auth.EffectiveTenant(r)
	var out Score
	err = db.Tx(ctx, h.pool, tid, func(tx pgx.Tx) error {
		q := store.New(tx)
		truck, err := q.GetVehicleDriver(ctx, *vehicleID)
		if err != nil {
			return err
		}
		cfg, err := sop.Load(ctx, tx, tid)
		if err != nil {
			return err
		}
		now := h.now()
		out = Score{VehicleID: *vehicleID, LicensePlate: truck.LicensePlate, Period: cfg.ScorePeriod}
		from, to := period(cfg.ScorePeriod, now)
		out.From, out.To = from.UTC(), to.UTC()

		var rows []store.DriverAlertsForScoreRow
		firstDay := midnight(now).AddDate(0, 0, 1-days)
		if truck.DriverID != nil {
			since := from
			if days > 0 && firstDay.Before(since) {
				since = firstDay
			}
			codes, _ := sop.CodeKeys()
			if rows, err = q.DriverAlertsForScore(ctx, store.DriverAlertsForScoreParams{
				DriverID: *truck.DriverID, Codes: codes,
				From: pgtype.Timestamptz{Time: since, Valid: true}, To: pgtype.Timestamptz{Time: to, Valid: true},
			}); err != nil {
				return err
			}
		}
		ids := []int64{*vehicleID}
		for _, a := range rows {
			if a.VehicleID != nil {
				ids = append(ids, *a.VehicleID)
			}
		}
		settings, trucks, err := sop.LoadScope(ctx, tx, tid, ids)
		if err != nil {
			return err
		}
		events := applying(rows, settings, trucks)

		counts := count(events, from, to)
		for _, s := range settings {
			out.Events = append(out.Events, Event{
				Key: s.Key, Group: s.Group, Applies: sop.Applies(settings, trucks[*vehicleID], s.Key),
				Scored: s.Scored, Weight: s.Weight, Count: counts[s.Key], Points: points(s, counts[s.Key]),
			})
		}
		if days > 0 {
			out.Daily = []Day{}
		}
		if truck.DriverID == nil {
			return nil
		}
		out.Driver = &Driver{ID: *truck.DriverID, MasterDataID: truck.DriverMasterDataID, Name: *truck.DriverName}
		lost := deduction(settings, counts)
		score := max(0, 100-lost)
		b := band(score)
		out.Deduction, out.Score, out.Band = &lost, &score, &b
		for i := range days {
			out.Daily = append(out.Daily, dayOf(firstDay.AddDate(0, 0, i), events, settings))
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.ErrorCode(w, http.StatusNotFound, "VEHICLE_NOT_FOUND", "", "vehicle not found")
		return
	}
	if err != nil {
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

// applying keeps the alerts whose event type applies to the truck they were
// raised on, which need not be the truck the driver has now.
func applying(rows []store.DriverAlertsForScoreRow, settings []sop.EventSetting, trucks map[int64]sop.ScopeVehicle) []event {
	var out []event
	for _, a := range rows {
		var truck sop.ScopeVehicle
		if a.VehicleID != nil {
			truck = trucks[*a.VehicleID]
		}
		if key := sop.EventKey(&a.AlertCode); key != nil && sop.Applies(settings, truck, *key) {
			out = append(out, event{*key, a.OccurredAt.Time})
		}
	}
	return out
}

func dayOf(start time.Time, events []event, settings []sop.EventSetting) Day {
	counts := count(events, start, start.AddDate(0, 0, 1))
	d := Day{Date: start.Format("2006-01-02"), Score: max(0, 100-deduction(settings, counts))}
	for _, s := range settings {
		if s.Group == "driving" {
			d.Driving += counts[s.Key]
		} else {
			d.Dashcam += counts[s.Key]
		}
	}
	return d
}
