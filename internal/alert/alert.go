package alert

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/coldstore"
	"github.com/karlo/fms-backend/internal/platform/conv"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
	"github.com/karlo/fms-backend/internal/store"
)

// DTO is the JSON shape of an alert (with joined plate/driver + taxonomy label).
type DTO struct {
	ID           int64   `json:"id"`
	VehicleID    *int64  `json:"vehicle_id" extensions:"x-nullable"`
	LicensePlate *string `json:"license_plate" extensions:"x-nullable"`
	DriverID     *int64  `json:"driver_id" extensions:"x-nullable"`
	DriverName   *string `json:"driver_name" extensions:"x-nullable"`
	Source       *string `json:"source" extensions:"x-nullable"`
	DeviceSource *string `json:"device_source" extensions:"x-nullable"`
	AlertCode    *string `json:"alert_code" extensions:"x-nullable"`
	AlertName    *string `json:"alert_name" extensions:"x-nullable"`
	NameEN       string  `json:"name_en"`
	// Name is alert_name in Indonesian; alert_name itself when the code is unknown.
	Name       string     `json:"name"`
	Severity   *string    `json:"severity" extensions:"x-nullable"`
	OccurredAt *time.Time `json:"occurred_at" extensions:"x-nullable"`
	// ActualValue of an SOP event is minutes. It grows until the event ends when
	// the company sets its SOP from TMS.
	ActualValue *float64 `json:"actual_value" extensions:"x-nullable"`
	LimitValue  *float64 `json:"limit_value" extensions:"x-nullable"`
	Lat         *float64 `json:"lat" extensions:"x-nullable"`
	Lon         *float64 `json:"lon" extensions:"x-nullable"`
	MediaURL    *string  `json:"media_url" extensions:"x-nullable"`
	Address     *string  `json:"address" extensions:"x-nullable"`
	CheckStatus string   `json:"check_status" enums:"unchecked,followed_up,checked,false_alert"`
	Note        *string  `json:"note" extensions:"x-nullable"`
	// FollowedUp is false for an alert that was only marked as read.
	FollowedUp bool       `json:"followed_up"`
	CheckedAt  *time.Time `json:"checked_at" extensions:"x-nullable"`
	// Who last changed check_status: the FMS user id, nil for a TMS user, who has none.
	CheckedBy *int64 `json:"checked_by" extensions:"x-nullable"`
	// CheckedByName is their name when they did it; nil when it was not known then.
	CheckedByName *string `json:"checked_by_name" extensions:"x-nullable"`
	// EventKey is the SOP event type of alert_code; nil for a code that has none.
	EventKey *string `json:"event_key" extensions:"x-nullable"`
	// EventName is the name of event_key on the screen; nil without a key.
	EventName *string `json:"event_name" extensions:"x-nullable"`
	// AlarmID is the camera alarm behind the alert; its clips carry the same id.
	AlarmID *string `json:"alarm_id" extensions:"x-nullable"`
	// LimitKmh is the speed limit in force when an SOP overspeed was raised
	// (its limit_value holds minutes).
	LimitKmh *float64 `json:"limit_kmh" extensions:"x-nullable"`
	// SpeedKmh is the highest speed of an SOP overspeed so far, from one reading
	// a minute. Nil for an alert from before this was stored.
	SpeedKmh *float64 `json:"speed_kmh" extensions:"x-nullable"`
	// StartedAt and EndedAt are the period of an SOP event. While the event goes
	// on, EndedAt is the last reading that shows it. Nil for an alert without a
	// length and for one from before the start was stored.
	StartedAt *time.Time `json:"started_at" extensions:"x-nullable"`
	EndedAt   *time.Time `json:"ended_at" extensions:"x-nullable"`
	// Gforce is the peak of a harsh driving event in g. Nil when the device sent
	// none, for an archived alert, and in an answer about one alert.
	Gforce *float64 `json:"gforce" extensions:"x-nullable"`
}

// Payload is what an alert stores beside its columns.
type Payload struct {
	AlarmID   *string    `json:"alarm_id,omitempty" validate:"optional"`
	LimitKmh  *float64   `json:"limit_kmh,omitempty" validate:"optional"`
	SpeedKmh  *float64   `json:"speed_kmh,omitempty" validate:"optional"`
	StartedAt *time.Time `json:"started_at,omitempty" validate:"optional"`
}

// period is nil without a stored start or a length in minutes.
func (p Payload) period(minutes *float64) (start, end *time.Time) {
	if p.StartedAt == nil || minutes == nil {
		return nil, nil
	}
	to := p.StartedAt.Add(time.Duration(*minutes * float64(time.Minute)))
	return p.StartedAt, &to
}

// JSON is the stored form.
func (p Payload) JSON() []byte {
	b, _ := json.Marshal(p) // a string and a finite number cannot fail
	return b
}

// readPayload reads a stored payload; one that does not parse reads as empty,
// so a bad row never breaks a list.
func readPayload(b []byte) Payload {
	var p Payload
	if json.Unmarshal(b, &p) != nil {
		return Payload{}
	}
	return p
}

// HistoryItem is a compact alert entry for the detail timeline.
type HistoryItem struct {
	ID         int64      `json:"id"`
	AlertCode  *string    `json:"alert_code" extensions:"x-nullable"`
	AlertName  *string    `json:"alert_name" extensions:"x-nullable"`
	Severity   *string    `json:"severity" extensions:"x-nullable"`
	OccurredAt *time.Time `json:"occurred_at" extensions:"x-nullable"`
	Lat        *float64   `json:"lat" extensions:"x-nullable"`
	Lon        *float64   `json:"lon" extensions:"x-nullable"`
}

// Detail is the notification-detail payload: the alert plus its surrounding
// same-vehicle history (one hour on each side).
type Detail struct {
	Alert   DTO           `json:"alert"`
	History []HistoryItem `json:"history"`
}

// CheckRequest updates an alert's check status.
type CheckRequest struct {
	CheckStatus string  `json:"check_status" enums:"unchecked,followed_up,checked,false_alert"` // unchecked (open) | followed_up | checked (resolved) | false_alert
	Note        *string `json:"note" validate:"optional" extensions:"x-nullable"`
	// Seen is the follow-up the caller had on the screen. Left out = save over any other.
	Seen *SeenCheck `json:"seen" validate:"optional" extensions:"x-nullable"`
}

// SeenCheck names a follow-up by its time, nil for none.
type SeenCheck struct {
	CheckedAt *time.Time `json:"checked_at" validate:"optional" extensions:"x-nullable"`
}

// ChangedError refuses a follow-up because another one was saved first.
type ChangedError struct {
	Error string `json:"error"`
	Code  string `json:"code" enums:"ALERT_CHANGED"`
	Alert DTO    `json:"alert"`
}

func eventName(code *string) *string {
	key := sop.EventKey(code)
	if key == nil {
		return nil
	}
	name := sop.EventName(*key)
	return &name
}

// nameID keeps what follows the type in the stored name, such as "(0.55 g)".
func nameID(code, stored *string) string {
	s := ""
	if stored != nil {
		s = *stored
	}
	if code == nil {
		return s
	}
	t, ok := Lookup(*code)
	if !ok {
		return s
	}
	if value, ok := strings.CutPrefix(s, t.NameEN); ok {
		return t.Name + value
	}
	return t.Name
}

func followedUp(status string, note *string) bool {
	switch status {
	case "unchecked":
		return false
	case "checked":
		return note != nil && strings.TrimSpace(*note) != ""
	}
	return true
}

func nameEN(code *string) string {
	if code == nil {
		return ""
	}
	if t, ok := Lookup(*code); ok {
		return t.NameEN
	}
	return ""
}

// FromList is the JSON form of a row with its plate and driver name.
func FromList(a store.ListAlertsRow) DTO {
	p := readPayload(a.Payload)
	start, end := p.period(conv.NumF(a.ActualValue))
	return DTO{
		ID: a.ID, VehicleID: a.VehicleID, LicensePlate: a.LicensePlate,
		DriverID: a.DriverID, DriverName: a.DriverName, Source: a.Source, DeviceSource: a.DeviceSource,
		AlertCode: a.AlertCode, AlertName: a.AlertName, NameEN: nameEN(a.AlertCode), Name: nameID(a.AlertCode, a.AlertName), Severity: a.Severity,
		OccurredAt: conv.Time(a.OccurredAt), ActualValue: conv.NumF(a.ActualValue), LimitValue: conv.NumF(a.LimitValue),
		Lat: a.Lat, Lon: a.Lon, MediaURL: a.MediaUrl, Address: a.Address,
		CheckStatus: a.CheckStatus, Note: a.Note, FollowedUp: followedUp(a.CheckStatus, a.Note), CheckedAt: conv.Time(a.CheckedAt), CheckedBy: a.CheckedBy,
		CheckedByName: a.CheckedByName, EventKey: sop.EventKey(a.AlertCode), EventName: eventName(a.AlertCode), AlarmID: p.AlarmID, LimitKmh: p.LimitKmh, SpeedKmh: p.SpeedKmh,
		StartedAt: start, EndedAt: end,
	}
}

func fromGet(a store.GetAlertRow) DTO {
	p := readPayload(a.Payload)
	start, end := p.period(conv.NumF(a.ActualValue))
	return DTO{
		ID: a.ID, VehicleID: a.VehicleID, LicensePlate: a.LicensePlate,
		DriverID: a.DriverID, DriverName: a.DriverName, Source: a.Source, DeviceSource: a.DeviceSource,
		AlertCode: a.AlertCode, AlertName: a.AlertName, NameEN: nameEN(a.AlertCode), Name: nameID(a.AlertCode, a.AlertName), Severity: a.Severity,
		OccurredAt: conv.Time(a.OccurredAt), ActualValue: conv.NumF(a.ActualValue), LimitValue: conv.NumF(a.LimitValue),
		Lat: a.Lat, Lon: a.Lon, MediaURL: a.MediaUrl, Address: a.Address,
		CheckStatus: a.CheckStatus, Note: a.Note, FollowedUp: followedUp(a.CheckStatus, a.Note), CheckedAt: conv.Time(a.CheckedAt), CheckedBy: a.CheckedBy,
		CheckedByName: a.CheckedByName, EventKey: sop.EventKey(a.AlertCode), EventName: eventName(a.AlertCode), AlarmID: p.AlarmID, LimitKmh: p.LimitKmh, SpeedKmh: p.SpeedKmh,
		StartedAt: start, EndedAt: end,
	}
}

// Handler exposes alert + taxonomy endpoints. When cold is set (and alertDays
// > 0), list and get transparently merge archived alerts from cold storage for
// queries that reach older than the boundary (now − alertDays).
type Handler struct {
	pool      *db.Pool
	cold      *coldstore.Store
	alertDays int
	names     auth.Names
}

// NewHandler builds the alert handler. Pass a nil cold store to disable the
// hot+cold merge (alerts then behave hot-only, as before).
func NewHandler(pool *db.Pool, cold *coldstore.Store, alertDays int) *Handler {
	return &Handler{pool: pool, cold: cold, alertDays: alertDays}
}

// WithNames stores the name of whoever changes an alert's check status.
func (h *Handler) WithNames(n auth.Names) *Handler { h.names = n; return h }

// PermFollowUp is the TMS permission to follow up an alert, by a note or by
// talking to the driver through the dashcam.
const PermFollowUp = "dispatch.incident.followUp"

// Routes mounts alert endpoints.
func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/alert-taxonomy", h.taxonomy)
	r.Get("/v1/alerts/analytics", h.analytics)
	r.Get("/v1/alerts/summary", h.summary)
	r.Get("/v1/alerts", h.list)
	r.Post("/v1/alerts/search", h.search)
	r.Get("/v1/alerts/open", h.open)
	r.Get("/v1/alerts/open/details", h.openDetails)
	r.Get("/v1/alerts/{id}", h.get)
	r.Patch("/v1/alerts/{id}/check", h.check)
	r.Group(func(mr chi.Router) {
		mr.Use(auth.RequireRole(auth.RoleOperator))
		// Distinct prefix — "/v1/alerts/check-all" collides with the /v1/alerts/{id}
		// param route in chi and 405s.
		mr.Post("/v1/notifications/mark-all-read", h.checkAll)
	})
}

// CheckAllResult is how many alerts were marked as checked.
type CheckAllResult struct {
	Checked int64 `json:"checked"`
}

// checkAll godoc
//
//	@Summary	Mark all unchecked alerts as checked (mark all read)
//	@Tags		alerts
//	@Security	BearerAuth
//	@Produce	json
//	@Success	200	{object}	alert.CheckAllResult
//	@Router		/v1/notifications/mark-all-read [post]
func (h *Handler) checkAll(w http.ResponseWriter, r *http.Request) {
	tid := auth.TenantID(r.Context())
	by, byName := h.caller(r.Context())
	var n int64
	err := db.Tx(r.Context(), h.pool, tid, func(tx pgx.Tx) error {
		var err error
		n, err = store.New(tx).CheckAllAlerts(r.Context(), store.CheckAllAlertsParams{CheckedBy: by, CheckedByName: byName})
		return err
	})
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, CheckAllResult{Checked: n})
}

// caller is who to record as having checked an alert. The id is nil for a TMS
// user, who has no FMS user row.
func (h *Handler) caller(ctx context.Context) (id *int64, name *string) {
	if uid := auth.UserID(ctx); uid != 0 {
		id = &uid
	}
	return id, auth.CallerName(ctx, h.names)
}

// taxonomy godoc
//
//	@Summary	The master alert taxonomy
//	@Tags		alerts
//	@Security	BearerAuth
//	@Produce	json
//	@Success	200	{array}	alert.AlertType
//	@Router		/v1/alert-taxonomy [get]
func (h *Handler) taxonomy(w http.ResponseWriter, _ *http.Request) {
	httpx.JSON(w, http.StatusOK, Taxonomy)
}

// queryTime reads an optional time from the query string.
func queryTime(q url.Values, param string) (pgtype.Timestamptz, error) {
	v := q.Get(param)
	if v == "" {
		return pgtype.Timestamptz{}, nil
	}
	t, err := httpx.ParseTime(v)
	if err != nil {
		return pgtype.Timestamptz{}, &httpx.ParamError{Param: param, Msg: param + ": " + err.Error()}
	}
	return pgtype.Timestamptz{Time: t, Valid: true}, nil
}

// querySop reads sop=1, the switch that keeps only what the company's SOP counts.
func querySop(q url.Values) (bool, error) {
	switch q.Get("sop") {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	}
	return false, &httpx.ParamError{Param: "sop", Msg: "sop must be 1"}
}

func tsFromQuery(r *http.Request, key string) pgtype.Timestamptz {
	if v := r.URL.Query().Get(key); v != "" {
		if t, err := httpx.ParseTime(v); err == nil {
			return pgtype.Timestamptz{Time: t, Valid: true}
		}
	}
	return pgtype.Timestamptz{}
}

// Analytics is the Safety-tab dashboard payload (all real, from the alerts table).
type Analytics struct {
	ByType     []Bucket    `json:"by_type"`
	BySeverity []Bucket    `json:"by_severity"`
	ByHour     []HourCount `json:"by_hour"`
	ByDay      []DayCount  `json:"by_day"`
	TopVeh     []VehCount  `json:"top_vehicles"`
	Total      int64       `json:"total"`
}

// Bucket is a labeled count.
type Bucket struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Count int64  `json:"count"`
}

// HourCount is an hour-of-day count.
type HourCount struct {
	Hour  int32 `json:"hour"`
	Count int64 `json:"count"`
}

// DayCount is a per-day count.
type DayCount struct {
	Day   string `json:"day"`
	Count int64  `json:"count"`
}

// VehCount is a per-vehicle count.
type VehCount struct {
	VehicleID *int64 `json:"vehicle_id" extensions:"x-nullable"`
	Plate     string `json:"license_plate"`
	Count     int64  `json:"count"`
}

// analytics godoc
//
//	@Summary	Alert analytics for the Safety dashboard
//	@Tags		alerts
//	@Security	BearerAuth
//	@Produce	json
//	@Param		from	query		string	false	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param		to		query		string	false	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Success	200	{object}	alert.Analytics
//	@Router		/v1/alerts/analytics [get]
func (h *Handler) analytics(w http.ResponseWriter, r *http.Request) {
	from, to := tsFromQuery(r, "from"), tsFromQuery(r, "to")
	tid := auth.TenantID(r.Context())
	var out Analytics
	out.ByType, out.BySeverity, out.ByHour, out.ByDay, out.TopVeh = []Bucket{}, []Bucket{}, []HourCount{}, []DayCount{}, []VehCount{}
	err := db.Tx(r.Context(), h.pool, tid, func(tx pgx.Tx) error {
		st := store.New(tx)
		types, err := st.AlertCountByType(r.Context(), store.AlertCountByTypeParams{From: from, To: to})
		if err != nil {
			return err
		}
		for _, t := range types {
			code := deref(t.AlertCode)
			out.ByType = append(out.ByType, Bucket{Key: code, Label: LabelFor(code), Count: t.Count})
			out.Total += t.Count
		}
		sev, err := st.AlertCountBySeverity(r.Context(), store.AlertCountBySeverityParams{From: from, To: to})
		if err != nil {
			return err
		}
		for _, s := range sev {
			out.BySeverity = append(out.BySeverity, Bucket{Key: deref(s.Severity), Label: deref(s.Severity), Count: s.Count})
		}
		hours, err := st.AlertCountByHour(r.Context(), store.AlertCountByHourParams{From: from, To: to})
		if err != nil {
			return err
		}
		for _, hc := range hours {
			out.ByHour = append(out.ByHour, HourCount{Hour: hc.Hour, Count: hc.Count})
		}
		days, err := st.AlertCountByDay(r.Context(), store.AlertCountByDayParams{From: from, To: to})
		if err != nil {
			return err
		}
		for _, d := range days {
			out.ByDay = append(out.ByDay, DayCount{Day: d.Day.Time.Format("2006-01-02"), Count: d.Count})
		}
		top, err := st.AlertTopVehicles(r.Context(), store.AlertTopVehiclesParams{From: from, To: to})
		if err != nil {
			return err
		}
		for _, v := range top {
			out.TopVeh = append(out.TopVeh, VehCount{VehicleID: v.VehicleID, Plate: deref(v.LicensePlate), Count: v.Count})
		}
		return nil
	})
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// list godoc
//
//	@Summary		List alerts (Notification feed)
//	@Description	Newest first. With `sop=1`, only alerts of the ten SOP event types whose type is switched on and whose scope includes the alert's truck; `total` counts the same.
//	@Tags			alerts
//	@Security		BearerAuth
//	@Produce		json
//	@Param			q				query		string	false	"search"
//	@Param			check_status	query		string	false	"unchecked|followed_up|checked|false_alert (or 'open' = unchecked+followed_up)"
//	@Param			device_source	query		string	false	"gps|camera"
//	@Param			severity		query		string	false	"urgent|important|info"
//	@Param			alert_code		query		string	false	"taxonomy code"
//	@Param			vehicle_id		query		int		false	"vehicle filter"
//	@Param			driver_id		query		int		false	"only alerts of this driver, on any truck: whoever was assigned to the truck when the alert was raised"
//	@Param			from			query		string	false	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param			to				query		string	false	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param			sop				query		int		false	"1 = only what the company's SOP counts"	Enums(1)
//	@Param			limit			query		int		false	"page size (default 50, max 500)"
//	@Param			offset			query		int		false	"rows to skip"
//	@Success		200				{object}	httpx.List[alert.DTO]
//	@Failure		400				{object}	map[string]string
//	@Failure		500				{object}	map[string]string
//	@Router			/v1/alerts [get]
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	p := httpx.ParseList(r)
	q := r.URL.Query()
	vehicleID, err := httpx.QueryID(q, "vehicle_id")
	if err != nil {
		httpx.InvalidQuery(w, err)
		return
	}
	driverID, err := httpx.QueryID(q, "driver_id")
	if err != nil {
		httpx.InvalidQuery(w, err)
		return
	}
	from, err := queryTime(q, "from")
	if err != nil {
		httpx.InvalidQuery(w, err)
		return
	}
	to, err := queryTime(q, "to")
	if err != nil {
		httpx.InvalidQuery(w, err)
		return
	}
	sopOnly, err := querySop(q)
	if err != nil {
		httpx.InvalidQuery(w, err)
		return
	}
	codes, eventKeys := sop.CodeKeys()
	tid := auth.EffectiveTenant(r) // platform_admin may pass ?account_id to read another account

	// Hot query bounds. When the range reaches into cold storage, the hot side is
	// clamped to the boundary so hot ([boundary,to]) and cold ([from,boundary))
	// are disjoint — no dedup needed, and pagination is a simple concatenation
	// (hot rows are strictly newer than cold rows).
	useCold := h.coldEnabled(from)
	hotFrom := from
	if useCold {
		hotFrom = pgtype.Timestamptz{Time: h.boundary(), Valid: true}
	}

	listParams := store.ListAlertsParams{
		Q: conv.StrPtr(p.Q), CheckStatus: conv.StrPtr(q.Get("check_status")),
		DeviceSource: conv.StrPtr(q.Get("device_source")), Severity: conv.StrPtr(q.Get("severity")),
		AlertCode: conv.StrPtr(q.Get("alert_code")), VehicleID: vehicleID, DriverID: driverID,
		From: hotFrom, To: to, Sop: sopOnly, EventCodes: codes, EventKeys: eventKeys,
		Lim: int32(p.Limit), Off: int32(p.Offset),
	}
	countParams := store.CountAlertsParams{
		Q: conv.StrPtr(p.Q), CheckStatus: conv.StrPtr(q.Get("check_status")),
		DeviceSource: conv.StrPtr(q.Get("device_source")), Severity: conv.StrPtr(q.Get("severity")),
		AlertCode: conv.StrPtr(q.Get("alert_code")), VehicleID: vehicleID, DriverID: driverID, From: hotFrom, To: to,
		Sop: sopOnly, EventCodes: codes, EventKeys: eventKeys,
	}

	if !useCold {
		var items []DTO
		var total int64
		err := db.Tx(r.Context(), h.pool, tid, func(tx pgx.Tx) error {
			st := store.New(tx)
			rows, err := st.ListAlerts(r.Context(), listParams)
			if err != nil {
				return err
			}
			items = make([]DTO, 0, len(rows))
			for _, a := range rows {
				items = append(items, FromList(a))
			}
			if err := addGforce(r.Context(), tx, items); err != nil {
				return err
			}
			total, err = st.CountAlerts(r.Context(), countParams)
			return err
		})
		if err != nil {
			httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", err.Error())
			return
		}
		httpx.JSON(w, http.StatusOK, httpx.List[DTO]{Items: items, Total: total})
		return
	}

	// Merged hot + cold. Cold rows are fetched, filtered and sorted once; the
	// page is then sliced across the two tiers.
	filter := alertFilter{
		q: p.Q, checkStatus: q.Get("check_status"), deviceSource: q.Get("device_source"),
		severity: q.Get("severity"), alertCode: q.Get("alert_code"), vehicleID: vehicleID, driverID: driverID, sop: sopOnly,
	}
	coldRows, err := h.coldAlerts(r.Context(), tid, from.Time, to, filter)
	if err != nil {
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "cold read: "+err.Error())
		return
	}
	var hotTotal int64
	if err := db.Tx(r.Context(), h.pool, tid, func(tx pgx.Tx) error {
		var e error
		hotTotal, e = store.New(tx).CountAlerts(r.Context(), countParams)
		return e
	}); err != nil {
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", err.Error())
		return
	}
	total := hotTotal + int64(len(coldRows))

	items := make([]DTO, 0, p.Limit)
	// Hot slice: [offset, offset+limit) intersected with [0, hotTotal).
	if int64(p.Offset) < hotTotal {
		hotLim := p.Limit
		if rem := hotTotal - int64(p.Offset); rem < int64(hotLim) {
			hotLim = int(rem)
		}
		hp := listParams
		hp.Off, hp.Lim = int32(p.Offset), int32(hotLim)
		if err := db.Tx(r.Context(), h.pool, tid, func(tx pgx.Tx) error {
			rows, e := store.New(tx).ListAlerts(r.Context(), hp)
			if e != nil {
				return e
			}
			for _, a := range rows {
				items = append(items, FromList(a))
			}
			return addGforce(r.Context(), tx, items)
		}); err != nil {
			httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", err.Error())
			return
		}
	}
	// Cold slice fills the remainder of the page.
	if remaining := p.Limit - len(items); remaining > 0 {
		coldStart := int64(p.Offset) - hotTotal
		if coldStart < 0 {
			coldStart = 0
		}
		if coldStart < int64(len(coldRows)) {
			end := coldStart + int64(remaining)
			if end > int64(len(coldRows)) {
				end = int64(len(coldRows))
			}
			items = append(items, coldRows[coldStart:end]...)
		}
	}
	httpx.JSON(w, http.StatusOK, httpx.List[DTO]{Items: items, Total: total})
}

// get godoc
//
//	@Summary	Alert detail with surrounding same-vehicle history
//	@Tags		alerts
//	@Security	BearerAuth
//	@Produce	json
//	@Param		id			path		int		true	"alert id"
//	@Param		occurred_at	query		string	false	"RFC3339 hint — enables cold-storage lookup for an archived alert"
//	@Success	200	{object}	alert.Detail
//	@Failure	404	{object}	map[string]string
//	@Router		/v1/alerts/{id} [get]
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid id")
		return
	}
	tid := auth.TenantID(r.Context())
	detail := Detail{History: []HistoryItem{}}
	found := false
	err = db.Tx(r.Context(), h.pool, tid, func(tx pgx.Tx) error {
		st := store.New(tx)
		a, err := st.GetAlert(r.Context(), id)
		if err != nil {
			if err == pgx.ErrNoRows {
				return nil // fall through to the cold lookup
			}
			return err
		}
		found = true
		detail.Alert = fromGet(a)
		if a.VehicleID != nil && a.OccurredAt.Valid {
			center := a.OccurredAt.Time
			hist, err := st.AlertHistoryForVehicle(r.Context(), store.AlertHistoryForVehicleParams{
				VehicleID: a.VehicleID,
				From:      pgtype.Timestamptz{Time: center.Add(-time.Hour), Valid: true},
				To:        pgtype.Timestamptz{Time: center.Add(time.Hour), Valid: true},
			})
			if err != nil {
				return err
			}
			for _, hi := range hist {
				detail.History = append(detail.History, HistoryItem{
					ID: hi.ID, AlertCode: hi.AlertCode, AlertName: hi.AlertName,
					Severity: hi.Severity, OccurredAt: conv.Time(hi.OccurredAt), Lat: hi.Lat, Lon: hi.Lon,
				})
			}
		}
		return nil
	})
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Cold fallback: an archived alert is gone from the hot table. With an
	// occurred_at hint we can read just that day's partition (surrounding history
	// isn't reconstructed for archived alerts — the row itself is what matters).
	if !found && h.cold != nil {
		if hint := tsFromQuery(r, "occurred_at"); hint.Valid {
			dto, ok, cerr := h.coldAlertByID(r.Context(), tid, id, hint.Time)
			if cerr != nil {
				httpx.Error(w, http.StatusInternalServerError, "cold read: "+cerr.Error())
				return
			}
			if ok {
				detail.Alert = dto
				found = true
			}
		}
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "alert not found")
		return
	}
	httpx.JSON(w, http.StatusOK, detail)
}

// check godoc
//
//	@Summary		Set an alert's lifecycle status (unchecked=open / followed_up / checked=resolved / false_alert)
//	@Description	Stores who did it and when, and answers with the whole alert. With `seen`, a follow-up that another person saved since then is kept: 409 ALERT_CHANGED with the alert as it is now. Needs an FMS operator, or the TMS permission `dispatch.incident.followUp`.
//	@Tags			alerts
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			id		path		int					true	"alert id"
//	@Param			body	body		alert.CheckRequest	true	"status"
//	@Success		200		{object}	alert.DTO
//	@Failure		400		{object}	map[string]string
//	@Failure		403		{object}	map[string]string
//	@Failure		404		{object}	map[string]string
//	@Failure		409		{object}	alert.ChangedError
//	@Failure		500		{object}	map[string]string
//	@Router			/v1/alerts/{id}/check [patch]
func (h *Handler) check(w http.ResponseWriter, r *http.Request) {
	if !auth.Allowed(r.Context(), auth.RoleOperator, PermFollowUp) {
		httpx.ErrorCode(w, http.StatusForbidden, "FORBIDDEN", "", "you may not follow up alerts")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_QUERY", "id", "invalid id")
		return
	}
	var req CheckRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_BODY", "", "invalid body")
		return
	}
	switch req.CheckStatus {
	case "unchecked", "followed_up", "checked", "false_alert":
	default:
		httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_CHECK_STATUS", "check_status", "invalid check_status")
		return
	}
	by, byName := h.caller(r.Context())
	p := store.UpdateAlertCheckParams{ID: id, CheckStatus: req.CheckStatus, Note: req.Note, CheckedBy: by, CheckedByName: byName}
	if req.Seen != nil {
		p.OnlySeen = true
		if req.Seen.CheckedAt != nil {
			p.SeenAt = pgtype.Timestamptz{Time: *req.Seen.CheckedAt, Valid: true}
		}
	}
	var dto DTO
	changed := false
	err = db.Tx(r.Context(), h.pool, auth.TenantID(r.Context()), func(tx pgx.Tx) error {
		q := store.New(tx)
		n, err := q.UpdateAlertCheck(r.Context(), p)
		if err != nil {
			return err
		}
		changed = n == 0
		a, err := q.GetAlert(r.Context(), id)
		dto = fromGet(a)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.ErrorCode(w, http.StatusNotFound, "ALERT_NOT_FOUND", "", "alert not found")
		return
	}
	if err != nil {
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", err.Error())
		return
	}
	if changed {
		httpx.JSON(w, http.StatusConflict, ChangedError{"another person followed up this alert", "ALERT_CHANGED", dto})
		return
	}
	httpx.JSON(w, http.StatusOK, dto)
}
