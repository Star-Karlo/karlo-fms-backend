package alert

import (
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/store"
)

const openMaxDetails = 100

// OpenResult is every alert nobody followed up, per vehicle.
type OpenResult struct {
	Vehicles []OpenVehicle `json:"vehicles"` // only vehicles with an open alert, by vehicle id
}

// OpenVehicle is one vehicle and its open alerts.
type OpenVehicle struct {
	VehicleID    int64       `json:"vehicle_id"`
	LicensePlate string      `json:"license_plate"`
	MasterDataID string      `json:"master_data_id"` // the truck id in master data
	Alerts       []OpenAlert `json:"alerts"`         // newest first
}

// OpenAlert is when an alert happened and what it was.
type OpenAlert struct {
	ID         int64     `json:"id"`
	EventKey   string    `json:"event_key"`
	OccurredAt time.Time `json:"occurred_at"`
}

// open godoc
//
//	@Summary		All alerts nobody followed up, per vehicle
//	@Description	For matching alerts with orders: only id, event type and time, and no pages. Leaves out what `followed_up` marks as true, what the company's SOP does not count, alerts of a vehicle that is not in master data, and archived alerts.
//	@Tags			alerts
//	@Security		BearerAuth
//	@Produce		json
//	@Param			since		query		string		true	"RFC3339, included"
//	@Param			event_key	query		[]string	false	"SOP event types; left out = all of them"	collectionFormat(multi)
//	@Success		200			{object}	alert.OpenResult
//	@Failure		400			{object}	map[string]string
//	@Failure		401			{object}	map[string]string
//	@Failure		403			{object}	map[string]string
//	@Failure		500			{object}	map[string]string
//	@Router			/v1/alerts/open [get]
func (h *Handler) open(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := time.Parse(time.RFC3339, q.Get("since"))
	if err != nil {
		httpx.InvalidQuery(w, &httpx.ParamError{Param: "since", Msg: "since: not an RFC3339 time"})
		return
	}
	p := store.OpenAlertsParams{Since: pgtype.Timestamptz{Time: since, Valid: true}}
	codes, keys := sop.CodeKeys()
	asked := q["event_key"]
	for _, k := range asked {
		if !slices.Contains(keys, k) {
			httpx.InvalidQuery(w, &httpx.ParamError{Param: "event_key", Msg: fmt.Sprintf("event_key: unknown event %q", k)})
			return
		}
	}
	for i, k := range keys {
		if len(asked) == 0 || slices.Contains(asked, k) {
			p.EventCodes, p.EventKeys = append(p.EventCodes, codes[i]), append(p.EventKeys, k)
		}
	}
	out := OpenResult{Vehicles: []OpenVehicle{}}
	err = db.Tx(r.Context(), h.pool, auth.EffectiveTenant(r), func(tx pgx.Tx) error {
		rows, err := store.New(tx).OpenAlerts(r.Context(), p)
		if err != nil {
			return err
		}
		for _, a := range rows { // ordered by vehicle, so each one's rows are together
			if n := len(out.Vehicles); n == 0 || out.Vehicles[n-1].VehicleID != a.VehicleID {
				out.Vehicles = append(out.Vehicles, OpenVehicle{VehicleID: a.VehicleID, LicensePlate: a.LicensePlate, MasterDataID: *a.MasterDataID})
			}
			v := &out.Vehicles[len(out.Vehicles)-1]
			v.Alerts = append(v.Alerts, OpenAlert{ID: a.ID, EventKey: *sop.EventKey(a.AlertCode), OccurredAt: a.OccurredAt.Time})
		}
		return nil
	})
	if err != nil {
		log.Printf("open alerts: %v", err)
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "open alerts could not be read")
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

// openDetails godoc
//
//	@Summary		The full form of some open alerts
//	@Description	Newest first. An alert that is not the company's, or that was followed up, is left out.
//	@Tags			alerts
//	@Security		BearerAuth
//	@Produce		json
//	@Param			id	query		[]int	true	"1 to 100 alert ids"	collectionFormat(multi)
//	@Success		200	{array}		alert.DTO
//	@Failure		400	{object}	map[string]string
//	@Failure		401	{object}	map[string]string
//	@Failure		403	{object}	map[string]string
//	@Failure		500	{object}	map[string]string
//	@Router			/v1/alerts/open/details [get]
func (h *Handler) openDetails(w http.ResponseWriter, r *http.Request) {
	asked := r.URL.Query()["id"]
	ids := make([]int64, 0, len(asked))
	for _, v := range asked {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			httpx.InvalidQuery(w, &httpx.ParamError{Param: "id", Msg: "id: not an alert id"})
			return
		}
		ids = append(ids, id)
	}
	if n := len(ids); n < 1 || n > openMaxDetails {
		httpx.InvalidQuery(w, &httpx.ParamError{Param: "id", Msg: fmt.Sprintf("id: send 1 to %d", openMaxDetails)})
		return
	}
	out := []DTO{}
	err := db.Tx(r.Context(), h.pool, auth.EffectiveTenant(r), func(tx pgx.Tx) error {
		rows, err := store.New(tx).OpenAlertsByID(r.Context(), ids)
		for _, a := range rows {
			out = append(out, FromList(store.ListAlertsRow(a)))
		}
		if err != nil {
			return err
		}
		return addGforce(r.Context(), tx, out)
	})
	if err != nil {
		log.Printf("open alert details: %v", err)
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "open alerts could not be read")
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}
