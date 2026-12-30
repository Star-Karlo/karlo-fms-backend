package alert

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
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
	searchMaxVehicles  = 1000
	searchDefaultLimit = 50
	searchMaxLimit     = 500
	searchMaxPeriods   = 100
	searchMaxBody      = 1 << 20
)

// SearchRequest asks for the alerts of many vehicles, each from its own start
// or from 00:00 WIB today.
type SearchRequest struct {
	Vehicles  []SearchVehicle `json:"vehicles"`                                             // 1-1000, each vehicle once
	EventKeys []string        `json:"event_keys" validate:"optional"`                       // SOP event types; left out = all of them
	OnOrder   *bool           `json:"on_order" validate:"optional" extensions:"x-nullable"` // true = only alerts inside order_periods, false = only the others; left out = all
	Limit     *int32          `json:"limit" validate:"optional" extensions:"x-nullable"`    // 1-500, default 50
	Offset    int32           `json:"offset" validate:"optional"`
}

// SearchVehicle is one vehicle and the time its alerts count from.
type SearchVehicle struct {
	VehicleID int64  `json:"vehicle_id"`
	From      string `json:"from" validate:"optional"` // RFC3339; left out = 00:00 WIB today
	// OrderPeriods is when the vehicle was on an order or Empty Order. Only on_order reads it.
	OrderPeriods []SearchPeriod `json:"order_periods" validate:"optional"` // at most 100
}

// SearchPeriod is a stretch of time, from included and to left out.
type SearchPeriod struct {
	From string `json:"from"`                   // RFC3339
	To   string `json:"to" validate:"optional"` // RFC3339, after from; left out = still running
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
	p := store.SearchAlertsParams{Lim: searchDefaultLimit, Off: req.Offset, OnOrder: req.OnOrder}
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
		if v.From != "" {
			var err error
			if from, err = time.Parse(time.RFC3339, v.From); err != nil {
				return bad(path+"from", "not an RFC3339 time")
			}
		}
		if len(v.OrderPeriods) > searchMaxPeriods {
			return bad(path+"order_periods", fmt.Sprintf("send at most %d periods", searchMaxPeriods))
		}
		periods := make([]string, 0, len(v.OrderPeriods))
		for k, op := range v.OrderPeriods {
			at := fmt.Sprintf("%sorder_periods.%d.", path, k)
			start, err := time.Parse(time.RFC3339, op.From)
			if err != nil {
				return bad(at+"from", "not an RFC3339 time")
			}
			to := ""
			if op.To != "" {
				end, err := time.Parse(time.RFC3339, op.To)
				if err != nil {
					return bad(at+"to", "not an RFC3339 time")
				}
				if !end.After(start) {
					return bad(at+"to", "must be after from")
				}
				to = end.UTC().Format(time.RFC3339Nano)
			}
			periods = append(periods, "["+start.UTC().Format(time.RFC3339Nano)+","+to+")")
		}
		p.VehicleIds = append(p.VehicleIds, v.VehicleID)
		p.Froms = append(p.Froms, pgtype.Timestamptz{Time: from, Valid: true})
		p.OrderPeriods = append(p.OrderPeriods, "{"+strings.Join(periods, ",")+"}")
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
//	@Description	Reads only; a POST because the list of vehicles is too long for a query string. `items` is one page, newest first; `total`, `by_event_key` and `by_vehicle` cover all pages. The company's SOP always applies: an event type that is switched off, or whose scope leaves the vehicle out, is neither listed nor counted. An alert counts from the `from` of its vehicle on, or from 00:00 WIB today without one, also when nobody followed it up. `on_order` keeps only the alerts that happened inside `order_periods`, or only the others, in the list and in every count; a period that starts before `from` does not bring in earlier alerts. A vehicle that isn't the company's is ignored. Covers alerts still in the database, not archived ones.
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
		if err := addGforce(r.Context(), tx, out.Items); err != nil {
			return err
		}
		counts, err := st.CountSearchAlerts(r.Context(), store.CountSearchAlertsParams{
			VehicleIds: p.VehicleIds, Froms: p.Froms, OrderPeriods: p.OrderPeriods, OnOrder: p.OnOrder, EventCodes: p.EventCodes, EventKeys: p.EventKeys,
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
