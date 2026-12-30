package drivingscore

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/karlo/fms-backend/internal/alert"
	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/store"
)

// Score is the driving score of one driver.
type Score struct {
	VehicleID    int64  `json:"vehicle_id"`
	LicensePlate string `json:"license_plate"`
	// Driver is nil when the truck has none and none was asked for; there is no score then.
	Driver    *Driver   `json:"driver" extensions:"x-nullable"`
	Period    string    `json:"period" enums:"daily,weekly,monthly"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Score     *float64  `json:"score" extensions:"x-nullable"`
	Deduction *float64  `json:"deduction" extensions:"x-nullable"`
	Band      *string   `json:"band" enums:"good,warning,bad" extensions:"x-nullable"`
	// Events always holds the ten event types, in a fixed order.
	Events []Event `json:"events"`
	// Groups are the totals of the events, always driving and then dashcam.
	Groups []Group `json:"groups"`
	// Daily is left out unless days is sent, and empty without a driver.
	Daily []Day `json:"daily,omitzero" validate:"optional"`
	// Trend sums up Daily; left out unless days is sent, and without a driver.
	Trend *Trend `json:"trend,omitempty" validate:"optional"`
	// Incidents are the driver's alerts in the period, newest first. Only in the POST answer.
	Incidents []Incident `json:"incidents,omitzero" validate:"optional"`
	// VehicleIDs are the trucks with an alert saved with this driver in the time
	// read, also when another driver drove for an order. Only in the POST answer.
	VehicleIDs []int64 `json:"vehicle_ids,omitzero" validate:"optional"`
}

// Incident is one alert and the points it cost: 0 for a repeat of an event that
// already counts, or a type that is not scored.
type Incident struct {
	alert.DTO
	Points float64 `json:"points"`
}

// Driver is the driver who is scored.
type Driver struct {
	ID           int64   `json:"id"`
	MasterDataID *string `json:"master_data_id" extensions:"x-nullable"`
	Name         string  `json:"name"`
}

// Event is what one event type cost the driver in the period.
type Event struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Group string `json:"group" enums:"driving,dashcam"`
	// Applies: the type is switched on and the asked truck is in its scope.
	Applies bool    `json:"applies"`
	Scored  bool    `json:"scored"`
	Weight  float64 `json:"weight"`
	Count   int     `json:"count"`
	Points  float64 `json:"points"`
}

// Group is what the event types of one group cost the driver in the period.
type Group struct {
	Key    string  `json:"key" enums:"driving,dashcam"`
	Count  int     `json:"count"`
	Points float64 `json:"points"`
}

// Trend sums up the daily scores.
type Trend struct {
	// Average is rounded to one decimal.
	Average float64  `json:"average"`
	Lowest  TrendDay `json:"lowest"`
	Highest TrendDay `json:"highest"`
	// Change is the average of the second half of the days minus the average of
	// the first half, rounded to one decimal. Of 7 days the first 3 are the first half.
	Change  float64 `json:"change"`
	Driving int     `json:"driving"`
	Dashcam int     `json:"dashcam"`
}

// TrendDay is the lowest or the highest daily score.
type TrendDay struct {
	Score float64 `json:"score"`
	// Date is the last day with this score.
	Date string `json:"date"`
	// Days is how many days have this score.
	Days int `json:"days"`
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

// Routes mounts the endpoints for any signed-in user.
func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/driving-score", h.get)
	r.Post("/v1/driving-score", h.post)
}

const (
	maxOrders = 5000
	maxBody   = 1 << 20
)

// Request asks for the score of a driver while trucks drive with the driver of
// their order, who can differ from the driver paired with the truck.
type Request struct {
	VehicleID int64 `json:"vehicle_id"`
	// Driver is the master data id of the driver to score; left out = the truck's current driver.
	Driver string `json:"driver_master_data_id" validate:"optional"`
	Days   int    `json:"days" validate:"optional" enums:"7,30"`
	// Orders say who drove which truck for an order, at most 5000. A truck can be
	// sent many times; of two orders at one time the later start counts.
	Orders []Order `json:"orders" validate:"optional"`
}

// Order says who drove a truck for an order, from when to when.
type Order struct {
	VehicleID int64     `json:"vehicle_id"`
	Driver    string    `json:"driver_master_data_id"`
	From      time.Time `json:"from"`
	// To is left out while the order runs.
	To *time.Time `json:"to" validate:"optional" extensions:"x-nullable"`
}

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

	h.answer(w, r, Request{VehicleID: *vehicleID, Days: days}, false)
}

// post godoc
//
//	@Summary		Driving score of the driver of an order
//	@Description	Reads only; a POST because the list of orders is too long for a query string. Scores as the GET does, but from the start to the end of an order an alert on its truck belongs to the driver of that order, not to the driver paired with the truck. Every other alert keeps the driver it was saved with. Saved alerts do not change.
//	@Tags			drivers
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		drivingscore.Request	true	"truck, driver and who drove for which order"
//	@Success		200		{object}	drivingscore.Score
//	@Failure		400		{object}	map[string]string
//	@Failure		404		{object}	map[string]string
//	@Failure		500		{object}	map[string]string
//	@Router			/v1/driving-score [post]
func (h *Handler) post(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	var req Request
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_BODY", "", "invalid body")
		return
	}
	if req.Days != 0 && req.Days != 7 && req.Days != 30 {
		httpx.ErrorCode(w, http.StatusBadRequest, "SCORE_INVALID_DAYS", "days", "days must be 7 or 30")
		return
	}
	for _, o := range req.Orders {
		if len(req.Orders) > maxOrders || o.Driver == "" || o.From.IsZero() || o.To != nil && !o.To.After(o.From) {
			httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_BODY", "orders", "send at most 5000 orders, each with a driver, a start and no end before it")
			return
		}
	}
	h.answer(w, r, req, true)
}

var errNoDriver = errors.New("driver not found")

func (h *Handler) answer(w http.ResponseWriter, r *http.Request, req Request, list bool) {
	vehicleID, days := req.VehicleID, req.Days
	var err error
	ctx, tid := r.Context(), auth.EffectiveTenant(r)
	var out Score
	err = db.Tx(ctx, h.pool, tid, func(tx pgx.Tx) error {
		q := store.New(tx)
		truck, err := q.GetVehicleDriver(ctx, vehicleID)
		if err != nil {
			return err
		}
		if req.Driver != "" {
			d, err := q.GetDriverByMasterID(ctx, req.Driver)
			if errors.Is(err, pgx.ErrNoRows) {
				return errNoDriver
			}
			if err != nil {
				return err
			}
			truck.DriverID, truck.DriverMasterDataID, truck.DriverName = &d.DriverID, d.DriverMasterDataID, &d.DriverName
		}
		cfg, err := sop.Load(ctx, tx, tid)
		if err != nil {
			return err
		}
		now := h.now()
		out = Score{VehicleID: vehicleID, LicensePlate: truck.LicensePlate, Period: cfg.ScorePeriod}
		from, to := period(cfg.ScorePeriod, now)
		out.From, out.To = from.UTC(), to.UTC()

		var rows []store.DriverAlertsForScoreRow
		firstDay := httpx.Midnight(now).AddDate(0, 0, 1-days)
		if truck.DriverID != nil {
			since := from
			if days > 0 && firstDay.Before(since) {
				since = firstDay
			}
			codes, _ := sop.CodeKeys()
			var vehicles []int64
			var froms, tos []pgtype.Timestamptz
			var drivers []string
			for _, o := range req.Orders {
				vehicles, drivers = append(vehicles, o.VehicleID), append(drivers, o.Driver)
				froms = append(froms, pgtype.Timestamptz{Time: o.From, Valid: true})
				until := pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}
				if o.To != nil {
					until = pgtype.Timestamptz{Time: *o.To, Valid: true}
				}
				tos = append(tos, until)
			}
			if rows, err = q.DriverAlertsForScore(ctx, store.DriverAlertsForScoreParams{
				OrderVehicleIds: vehicles, OrderFroms: froms, OrderTos: tos, OrderDrivers: drivers,
				DriverID: *truck.DriverID, Codes: codes,
				From: pgtype.Timestamptz{Time: since, Valid: true}, To: pgtype.Timestamptz{Time: to, Valid: true},
			}); err != nil {
				return err
			}
			if list {
				if out.VehicleIDs, err = q.VehiclesOfDriverAlerts(ctx, store.VehiclesOfDriverAlertsParams{
					DriverID: *truck.DriverID,
					From:     pgtype.Timestamptz{Time: since, Valid: true}, To: pgtype.Timestamptz{Time: to, Valid: true},
				}); err != nil {
					return err
				}
			}
		}
		ids := []int64{vehicleID}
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
				Key: s.Key, Name: s.Name, Group: s.Group, Applies: sop.Applies(settings, trucks[vehicleID], s.Key),
				Scored: s.Scored, Weight: s.Weight, Count: counts[s.Key], Points: points(s, counts[s.Key]),
			})
		}
		out.Groups = groups(out.Events)
		if days > 0 {
			out.Daily = []Day{}
		}
		if list {
			out.Incidents = incidents(rows, events, settings, from)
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
		out.Trend = trend(out.Daily)
		return nil
	})
	if errors.Is(err, errNoDriver) {
		httpx.ErrorCode(w, http.StatusNotFound, "DRIVER_NOT_FOUND", "driver_master_data_id", "driver not found")
		return
	}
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
		if key := sop.EventKey(a.AlertCode); key != nil && sop.Applies(settings, truck, *key) {
			out = append(out, event{a.ID, *key, a.OccurredAt.Time})
		}
	}
	return out
}

// incidents lists the events since from, newest first, each with its points.
func incidents(rows []store.DriverAlertsForScoreRow, events []event, settings []sop.EventSetting, from time.Time) []Incident {
	cost := map[int64]float64{}
	for _, e := range events {
		cost[e.id] = 0
	}
	for _, e := range counted(events, from, from.AddDate(1, 0, 0)) {
		for _, s := range settings {
			if s.Key == e.key {
				cost[e.id] = points(s, 1)
			}
		}
	}
	out := []Incident{}
	for _, a := range slices.Backward(rows) {
		if p, ok := cost[a.ID]; ok && !a.OccurredAt.Time.Before(from) {
			out = append(out, Incident{alert.FromList(store.ListAlertsRow(a)), p})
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
