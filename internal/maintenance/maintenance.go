// Package maintenance manages per-vehicle preventive-service schedules and the
// due/overdue reminder dashboard.
package maintenance

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/liveview"
	"github.com/karlo/fms-backend/internal/platform/conv"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/routing"
	"github.com/karlo/fms-backend/internal/store"
)

// DTO is a service-schedule row with joined vehicle context.
type DTO struct {
	ID               int64    `json:"id"`
	VehicleID        *int64   `json:"vehicle_id" extensions:"x-nullable"`
	LicensePlate     *string  `json:"license_plate" extensions:"x-nullable"`
	VehicleType      *string  `json:"vehicle_type" extensions:"x-nullable"`
	Component        *string  `json:"component" extensions:"x-nullable"`
	Scheduler        *string  `json:"scheduler" extensions:"x-nullable"`
	KmInterval       *float64 `json:"km_interval" extensions:"x-nullable"`
	DayInterval      *int32   `json:"day_interval" extensions:"x-nullable"`
	NextDueAt        *string  `json:"next_due_at" extensions:"x-nullable"`
	Status           string   `json:"status"`
	CurrentOdometer  *float64 `json:"current_odometer" extensions:"x-nullable"`
	CurrentHourmeter *float64 `json:"current_hourmeter" extensions:"x-nullable"`
}

// Counts is the reminder-dashboard summary.
type Counts struct {
	Overdue   int64 `json:"overdue"`
	DueSoon   int64 `json:"due_soon"`
	InService int64 `json:"in_service"`
	Normal    int64 `json:"normal"`
}

// Response bundles a page of schedules with the status counts.
type Response struct {
	Items  []DTO  `json:"items"`
	Total  int64  `json:"total"`
	Counts Counts `json:"counts"`
}

// CreateRequest is the create-schedule body.
type CreateRequest struct {
	VehicleID   *int64   `json:"vehicle_id" validate:"optional" extensions:"x-nullable"`
	Component   *string  `json:"component" validate:"optional" extensions:"x-nullable"`
	Scheduler   *string  `json:"scheduler" validate:"optional" extensions:"x-nullable"`
	KmInterval  *float64 `json:"km_interval" validate:"optional" extensions:"x-nullable"`
	KmReminder  *float64 `json:"km_reminder" validate:"optional" extensions:"x-nullable"`
	DayInterval *int32   `json:"day_interval" validate:"optional" extensions:"x-nullable"`
	DayReminder *int32   `json:"day_reminder" validate:"optional" extensions:"x-nullable"`
	NextDueAt   *string  `json:"next_due_at" validate:"optional" extensions:"x-nullable"`
	Status      *string  `json:"status" validate:"optional" extensions:"x-nullable"`
	// When the last service happened and the odometer reading at that time —
	// this is what "km since last service" everywhere is computed from.
	LastDoneAt   *string  `json:"last_done_at" validate:"optional" extensions:"x-nullable"`
	LastOdometer *float64 `json:"last_odometer" validate:"optional" extensions:"x-nullable"`
	// HangarID books the work into a maintenance hangar. Optional: plenty of
	// service happens roadside or at a third party, and forcing a hangar would
	// make the field a lie rather than a fact. Setting it is what puts the
	// vehicle on that hangar's list and makes it routable there.
	HangarID *int64 `json:"hangar_id" validate:"optional" extensions:"x-nullable"`
}

func fromRow(s store.ListServiceSchedulesRow) DTO {
	return DTO{
		ID: s.ID, VehicleID: s.VehicleID, LicensePlate: s.LicensePlate, VehicleType: s.VehicleType,
		Component: s.Component, Scheduler: s.Scheduler, KmInterval: conv.NumF(s.KmInterval),
		DayInterval: s.DayInterval, NextDueAt: conv.DateStr(s.NextDueAt), Status: s.Status,
		CurrentOdometer: conv.NumF(s.CurrentOdometer), CurrentHourmeter: conv.NumF(s.CurrentHourmeter),
	}
}

// Handler exposes maintenance endpoints.
type Handler struct {
	pool *db.Pool
	// Both optional, and both only used by dispatch: without them a schedule
	// can still be sent to a hangar, it just cannot say how far away it is.
	live   *liveview.Service
	router routing.Router
	// toll prices the trip to the workshop. Separate from router because the
	// two are different providers: routing is Karlo's own Valhalla, while toll
	// tariffs are only available upstream.
	toll routing.TollPricer
	// tollQuoter prices from the route geometry, which is what the in-house
	// tariff tables need. Preferred over toll where both are set.
	tollQuoter routing.TollQuoter
}

// NewHandler builds the handler.
func NewHandler(pool *db.Pool) *Handler { return &Handler{pool: pool} }

// Routes mounts maintenance endpoints (reads: any user; writes: manager+).
func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/service-schedules", h.list)
	r.Group(func(mr chi.Router) {
		mr.Use(auth.RequireRole(auth.RoleManager))
		mr.Post("/v1/service-schedules", h.create)
		mr.Delete("/v1/service-schedules/{id}", h.del)
		mr.Post("/v1/service-schedules/{id}/dispatch", h.dispatch)
		mr.Post("/v1/service-schedules/{id}/complete", h.complete)
		// GET, because it records nothing: Live View polls it to redraw the
		// remaining path as the truck moves.
		mr.Get("/v1/service-schedules/{id}/route", h.routeToHangar)
	})
}

// list godoc
//
//	@Summary	List service schedules with due/overdue counts
//	@Tags		maintenance
//	@Security	BearerAuth
//	@Produce	json
//	@Param		q		query		string	false	"search plate/component"
//	@Param		status	query		string	false	"normal|due_soon|overdue|in_service"
//	@Success	200	{object}	maintenance.Response
//	@Router		/v1/service-schedules [get]
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	p := httpx.ParseList(r)
	tid := auth.EffectiveTenant(r) // platform_admin may read another account via ?account_id
	var resp Response
	err := db.Tx(r.Context(), h.pool, tid, func(tx pgx.Tx) error {
		st := store.New(tx)
		rows, err := st.ListServiceSchedules(r.Context(), store.ListServiceSchedulesParams{Q: conv.StrPtr(p.Q), Status: conv.StrPtr(p.Status), Lim: int32(p.Limit), Off: int32(p.Offset)})
		if err != nil {
			return err
		}
		resp.Items = make([]DTO, 0, len(rows))
		for _, s := range rows {
			resp.Items = append(resp.Items, fromRow(s))
		}
		resp.Total, err = st.CountServiceSchedules(r.Context(), store.CountServiceSchedulesParams{Q: conv.StrPtr(p.Q), Status: conv.StrPtr(p.Status)})
		if err != nil {
			return err
		}
		c, err := st.ServiceStatusCounts(r.Context())
		if err != nil {
			return err
		}
		resp.Counts = Counts{Overdue: c.Overdue, DueSoon: c.DueSoon, InService: c.InService, Normal: c.Normal}
		return nil
	})
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}

// CreateResponse is the new service schedule's id.
type CreateResponse struct {
	ID int64 `json:"id"`
}

// create godoc
//
//	@Summary	Create a service schedule
//	@Tags		maintenance
//	@Security	BearerAuth
//	@Accept		json
//	@Produce	json
//	@Param		body	body		maintenance.CreateRequest	true	"schedule"
//	@Success	201		{object}	maintenance.CreateResponse
//	@Router		/v1/service-schedules [post]
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var req CreateRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid body")
		return
	}
	nextDue, err := conv.Date(req.NextDueAt)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "next_due_at must be YYYY-MM-DD")
		return
	}
	lastDone, err := conv.Date(req.LastDoneAt)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "last_done_at must be YYYY-MM-DD")
		return
	}
	tid := auth.TenantID(r.Context())
	var id int64
	e := db.Tx(r.Context(), h.pool, tid, func(tx pgx.Tx) error {
		s, err := store.New(tx).CreateServiceSchedule(r.Context(), store.CreateServiceScheduleParams{
			TenantID: tid, VehicleID: req.VehicleID, Component: req.Component, Scheduler: req.Scheduler,
			KmInterval: conv.Num(req.KmInterval), KmReminder: conv.Num(req.KmReminder),
			DayInterval: req.DayInterval, DayReminder: req.DayReminder, NextDueAt: nextDue,
			LastDoneAt: lastDone, LastOdometer: conv.Num(req.LastOdometer),
			Status: ifaceStr(req.Status), HangarID: req.HangarID,
		})
		if err != nil {
			return err
		}
		id = s.ID
		return nil
	})
	if e != nil {
		httpx.Error(w, http.StatusBadRequest, e.Error())
		return
	}
	httpx.JSON(w, http.StatusCreated, CreateResponse{ID: id})
}

// del godoc
//
//	@Summary	Delete a service schedule
//	@Tags		maintenance
//	@Security	BearerAuth
//	@Param		id	path	int	true	"id"
//	@Success	204
//	@Router		/v1/service-schedules/{id} [delete]
func (h *Handler) del(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid id")
		return
	}
	e := db.Tx(r.Context(), h.pool, auth.TenantID(r.Context()), func(tx pgx.Tx) error {
		return store.New(tx).DeleteServiceSchedule(r.Context(), id)
	})
	if e != nil {
		httpx.Error(w, http.StatusInternalServerError, e.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func ifaceStr(s *string) interface{} {
	if s == nil {
		return nil
	}
	return *s
}
