package alert

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/store"
)

const (
	searchMaxVehicles  = 5000
	searchDefaultLimit = 50
	searchMaxLimit     = 500
	searchMaxBody      = 1 << 20
)

// SearchRequest asks for the alerts of many vehicles, each from its own start
// or from 00:00 WIB today. An alert nobody followed up counts from 00:00 WIB
// today at the latest.
type SearchRequest struct {
	Vehicles  []SearchVehicle `json:"vehicles"`                                          // 1-5000, each vehicle once
	EventKeys []string        `json:"event_keys" validate:"optional"`                    // SOP event types; left out = all of them
	Limit     *int32          `json:"limit" validate:"optional" extensions:"x-nullable"` // 1-500, default 50
	Offset    int32           `json:"offset" validate:"optional"`
}

// SearchVehicle is one vehicle and the time its alerts count from.
type SearchVehicle struct {
	VehicleID int64  `json:"vehicle_id"`
	From      string `json:"from" validate:"optional"` // RFC3339; left out = 00:00 WIB today
	// OpenFrom is the earlier start of the alerts nobody followed up, RFC3339.
	// They count from the earliest of from, open_from and 00:00 WIB today.
	OpenFrom string `json:"open_from" validate:"optional"`
}

// SearchResult is one page of alerts, newest first, and the counts over all pages.
type SearchResult struct {
	Items      []DTO                `json:"items"`
	Total      int64                `json:"total"`
	ByEventKey map[string]int64     `json:"by_event_key"`
	ByVehicle  []VehicleEventCounts `json:"by_vehicle"` // only vehicles with an alert, by vehicle id
}

// VehicleEventCounts is one vehicle's tally by SOP event type.
type VehicleEventCounts struct {
	VehicleID    int64            `json:"vehicle_id"`
	LicensePlate string           `json:"license_plate"`
	Total        int64            `json:"total"`
	EventCounts  map[string]int64 `json:"event_counts"`
}

// params checks the request and turns it into the query's input. A refused
// request returns the path of the field that is wrong.
func (req SearchRequest) params(now time.Time) (store.SearchAlertsParams, *httpx.ParamError) {
	p := store.SearchAlertsParams{Lim: searchDefaultLimit, Off: req.Offset}
	bad := func(field, msg string) (store.SearchAlertsParams, *httpx.ParamError) {
		return p, &httpx.ParamError{Param: field, Msg: field + ": " + msg}
	}
	if n := len(req.Vehicles); n < 1 || n > searchMaxVehicles {
		return bad("vehicles", fmt.Sprintf("send 1 to %d vehicles", searchMaxVehicles))
	}
	seen := make(map[int64]bool, len(req.Vehicles))
	for i, v := range req.Vehicles {
		path := fmt.Sprintf("vehicles.%d.", i)
		if v.VehicleID < 1 {
			return bad(path+"vehicle_id", "not a vehicle id")
		}
		if seen[v.VehicleID] {
			return bad(path+"vehicle_id", "sent twice")
		}
		seen[v.VehicleID] = true
		from := httpx.Midnight(now)
		openFrom := from
		if v.From != "" {
			var err error
			if from, err = time.Parse(time.RFC3339, v.From); err != nil {
				return bad(path+"from", "not an RFC3339 time")
			}
		}
		if v.OpenFrom != "" {
			sent, err := time.Parse(time.RFC3339, v.OpenFrom)
			if err != nil {
				return bad(path+"open_from", "not an RFC3339 time")
			}
			if sent.Before(openFrom) {
				openFrom = sent
			}
		}
		if from.Before(openFrom) {
			openFrom = from
		}
		p.VehicleIds = append(p.VehicleIds, v.VehicleID)
		p.Froms = append(p.Froms, pgtype.Timestamptz{Time: from, Valid: true})
		p.OpenFroms = append(p.OpenFroms, pgtype.Timestamptz{Time: openFrom, Valid: true})
	}
	codes, keys := sop.CodeKeys()
	if req.EventKeys != nil && len(req.EventKeys) == 0 {
		return bad("event_keys", "must not be empty")
	}
	for _, k := range req.EventKeys {
		if !slices.Contains(keys, k) {
			return bad("event_keys", fmt.Sprintf("unknown event %q", k))
		}
	}
	for i, k := range keys {
		if req.EventKeys == nil || slices.Contains(req.EventKeys, k) {
			p.EventCodes, p.EventKeys = append(p.EventCodes, codes[i]), append(p.EventKeys, k)
		}
	}
	if req.Limit != nil {
		if *req.Limit < 1 || *req.Limit > searchMaxLimit {
			return bad("limit", fmt.Sprintf("must be 1 to %d", searchMaxLimit))
		}
		p.Lim = *req.Limit
	}
	if req.Offset < 0 {
		return bad("offset", "must not be negative")
	}
	return p, nil
}

// search godoc
//
//	@Summary		Alerts and counts of many vehicles, each from its own start
//	@Description	Reads only; a POST because the list of vehicles is too long for a query string. `items` is one page, newest first; `total`, `by_event_key` and `by_vehicle` cover all pages. The company's SOP always applies: an event type that is switched off, or whose scope leaves the vehicle out, is neither listed nor counted. A vehicle without `from` counts from 00:00 WIB today. An alert nobody followed up (`followed_up` is false) also counts when it is from today, or from `open_from` on: send there the start of an order that ended today. A vehicle that isn't the company's is ignored. Covers alerts still in the database, not archived ones.
//	@Tags			alerts
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		alert.SearchRequest	true	"vehicles, event types and page"
//	@Success		200		{object}	alert.SearchResult
//	@Failure		400		{object}	map[string]string
//	@Failure		401		{object}	map[string]string
//	@Failure		500		{object}	map[string]string
//	@Router			/v1/alerts/search [post]
func (h *Handler) search(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, searchMaxBody)
	var req SearchRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		field := ""
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			field = te.Field
		}
		httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_BODY", field, "invalid body")
		return
	}
	p, bad := req.params(time.Now())
	if bad != nil {
		httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_BODY", bad.Param, bad.Msg)
		return
	}

	out := SearchResult{Items: []DTO{}, ByEventKey: map[string]int64{}, ByVehicle: []VehicleEventCounts{}}
	err := db.Tx(r.Context(), h.pool, auth.EffectiveTenant(r), func(tx pgx.Tx) error {
		st := store.New(tx)
		rows, err := st.SearchAlerts(r.Context(), p)
		if err != nil {
			return err
		}
		for _, a := range rows {
			out.Items = append(out.Items, FromList(store.ListAlertsRow(a)))
		}
		counts, err := st.CountSearchAlerts(r.Context(), store.CountSearchAlertsParams{
			VehicleIds: p.VehicleIds, Froms: p.Froms, OpenFroms: p.OpenFroms, EventCodes: p.EventCodes, EventKeys: p.EventKeys,
		})
		if err != nil {
			return err
		}
		for _, c := range counts { // ordered by vehicle, so each one's rows are together
			if n := len(out.ByVehicle); n == 0 || out.ByVehicle[n-1].VehicleID != c.VehicleID {
				out.ByVehicle = append(out.ByVehicle, VehicleEventCounts{VehicleID: c.VehicleID, LicensePlate: c.LicensePlate, EventCounts: map[string]int64{}})
			}
			v := &out.ByVehicle[len(out.ByVehicle)-1]
			key := *sop.EventKey(c.AlertCode) // the query returns only codes that have one
			v.EventCounts[key] += c.Count
			v.Total += c.Count
			out.ByEventKey[key] += c.Count
			out.Total += c.Count
		}
		return nil
	})
	if err != nil {
		log.Printf("alert search: %v", err)
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "alert search failed")
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}
