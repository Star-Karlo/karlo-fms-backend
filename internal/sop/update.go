package sop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/conv"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/store"
)

const (
	permSensor  = "sop.sensor.update"
	permDriving = "sop.driving.update"
	// The permission that saves the fuel price of the trip allowance in TMS.
	permFuelPrice = "order.allowance.configure"

	// What the first save from TMS stores when the SOP was off and the save did
	// not send them, so the SOP never goes live with limits nobody chose there.
	firstSpeedLimitKmh = 50
	firstStopMaxMin    = 120

	defaultRecordingS = 10
	maxBody           = 1 << 20
)

// UpdateRequest is the PUT body: any subset of Settings. A field left out keeps
// its stored value. Settings' read-only fields are accepted and ignored, so a
// client may send back what it read.
type UpdateRequest struct {
	SpeedLimitKmh   *float64        `json:"speed_limit_kmh" validate:"optional"`
	OverspeedMin    *int32          `json:"overspeed_min" validate:"optional"`
	StopMaxMin      *int32          `json:"stop_max_min" validate:"optional"`
	IdleMin         *int32          `json:"idle_min" validate:"optional"`
	DrivingLimitMin *int32          `json:"driving_limit_min" validate:"optional"`
	RestResetMin    *int32          `json:"rest_reset_min" validate:"optional"`
	ScorePeriod     *string         `json:"score_period" enums:"daily,weekly,monthly" validate:"optional"`
	Events          []EventUpdate   `json:"events" validate:"optional"`
	Sensors         *SensorsUpdate  `json:"sensors" validate:"optional"`
	FuelTheftMinL   *float64        `json:"fuel_theft_min_l" validate:"optional"`
	DoorMinMin      *int32          `json:"door_min_min" validate:"optional"`
	TempMaxC        *float64        `json:"temp_max_c" validate:"optional"`
	SopEnabled      *bool           `json:"sop_enabled" validate:"optional"`
	OfflineMin      *int32          `json:"offline_min" validate:"optional"`
	SensorTimeout   *int32          `json:"sensor_timeout_min" validate:"optional"`
	FuelType        *string         `json:"fuel_type" validate:"optional"`
	IdleLph         *float64        `json:"idle_lph" validate:"optional"`
	CustomFuelPrice json.RawMessage `json:"custom_fuel_price" swaggertype:"number" validate:"optional" extensions:"x-nullable"` // null = follow the national price
	// UpdatedAt is the version the caller loaded, checked when If-Match is absent.
	UpdatedAt json.RawMessage `json:"updated_at" swaggertype:"string" validate:"optional" extensions:"x-nullable"`

	UpdatedByName     json.RawMessage `json:"updated_by_name" swaggerignore:"true"`
	FuelPricePerLitre json.RawMessage `json:"fuel_price_per_litre" swaggerignore:"true"`
	FuelPriceSource   json.RawMessage `json:"fuel_price_source" swaggerignore:"true"`
	FuelPriceSince    json.RawMessage `json:"fuel_price_since" swaggerignore:"true"`
	FuelPriceRef      json.RawMessage `json:"fuel_price_ref" swaggerignore:"true"`
}

// SensorsUpdate is the switches sent; one left out keeps its value.
type SensorsUpdate struct {
	Refuel    *bool `json:"refuel" validate:"optional"`
	FuelTheft *bool `json:"fuel_theft" validate:"optional"`
	Door      *bool `json:"door" validate:"optional"`
	Temp      *bool `json:"temp" validate:"optional"`
}

// EventUpdate changes one event type. Scope, when sent, replaces the whole scope.
type EventUpdate struct {
	Key    string   `json:"key"`
	Active *bool    `json:"active" validate:"optional"`
	Scored *bool    `json:"scored" validate:"optional"`
	Weight *float64 `json:"weight" validate:"optional"`
	// Name is accepted because the GET returns it, and not stored.
	Name *string `json:"name" validate:"optional"`
	// Recording may be null only for a driving event; a dashcam event refuses it.
	Recording *float64        `json:"recording_s" validate:"optional" extensions:"x-nullable"` // a float so 10.5 is reported as a bad value
	Scope     *Scope          `json:"scope" validate:"optional"`
	Group     json.RawMessage `json:"group" swaggerignore:"true"`
}

// inputError is a refused body: the code and field path the client is told.
type inputError struct{ code, field, msg string }

func (e *inputError) Error() string { return e.msg }

func invalid(field, format string, a ...any) error {
	return &inputError{"SOP_INVALID_VALUE", field, field + " " + fmt.Sprintf(format, a...)}
}

// decodeUpdate reads the body. It refuses unknown fields and a null where a
// value is required, which the typed decode alone would read as "left out".
func decodeUpdate(body []byte) (UpdateRequest, error) {
	var in UpdateRequest
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return in, &inputError{"INVALID_BODY", "", "the body is not a JSON object"}
	}
	if err := refuseNull(top, "", "custom_fuel_price", "updated_at", "updated_by_name", "fuel_price_since", "fuel_price_ref"); err != nil {
		return in, err
	}
	// Events are decoded one by one, so an error can name the event it is in.
	rawEvents, hasEvents := top["events"]
	delete(top, "events")
	rest, err := json.Marshal(top)
	if err != nil {
		return in, err
	}
	if err := strictDecode(rest, &in, ""); err != nil {
		return in, err
	}
	if s, ok := top["sensors"]; ok {
		var m map[string]json.RawMessage
		_ = json.Unmarshal(s, &m)
		if err := refuseNull(m, "sensors."); err != nil {
			return in, err
		}
	}
	if !hasEvents {
		return in, nil
	}
	var events []json.RawMessage
	if err := json.Unmarshal(rawEvents, &events); err != nil {
		return in, invalid("events", "must be a list")
	}
	in.Events = []EventUpdate{}
	for _, raw := range events {
		var k struct {
			Key string `json:"key"`
		}
		_ = json.Unmarshal(raw, &k)
		group, known := eventGroup(k.Key)
		if !known || slices.ContainsFunc(in.Events, func(e EventUpdate) bool { return e.Key == k.Key }) {
			return in, &inputError{"SOP_UNKNOWN_EVENT", "events." + k.Key, fmt.Sprintf("event %q is unknown or sent twice", k.Key)}
		}
		path := "events." + k.Key + "."
		var m map[string]json.RawMessage
		_ = json.Unmarshal(raw, &m)
		nullable := []string{"group"}
		if group == groupDriving {
			nullable = append(nullable, "recording_s")
		}
		if err := refuseNull(m, path, nullable...); err != nil {
			return in, err
		}
		var e EventUpdate
		if err := strictDecode(raw, &e, path); err != nil {
			return in, err
		}
		in.Events = append(in.Events, e)
	}
	return in, nil
}

func refuseNull(m map[string]json.RawMessage, path string, nullable ...string) error {
	for k, v := range m {
		if string(v) == "null" && !slices.Contains(nullable, k) {
			return invalid(path+k, "must not be null")
		}
	}
	return nil
}

func strictDecode(raw []byte, dst any, path string) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	var te *json.UnmarshalTypeError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &te):
		return invalid(path+te.Field, "cannot be a %s", te.Value)
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		return &inputError{"SOP_UNKNOWN_FIELD", "", strings.TrimPrefix(err.Error(), "json: ")}
	}
	return &inputError{"INVALID_BODY", "", err.Error()}
}

func eventGroup(key string) (string, bool) {
	for _, e := range eventTypes {
		if e.key == key {
			return e.group, true
		}
	}
	return "", false
}

func (in *UpdateRequest) hasSensorFields() bool {
	return in.Sensors != nil || in.FuelTheftMinL != nil || in.DoorMinMin != nil || in.TempMaxC != nil
}

func (in *UpdateRequest) hasDrivingFields() bool {
	return in.SpeedLimitKmh != nil || in.OverspeedMin != nil || in.StopMaxMin != nil || in.IdleMin != nil ||
		in.DrivingLimitMin != nil || in.RestResetMin != nil || in.ScorePeriod != nil || in.Events != nil
}

func (in *UpdateRequest) hasAdminFields() bool {
	return in.SopEnabled != nil || in.OfflineMin != nil || in.SensorTimeout != nil || in.FuelType != nil ||
		in.IdleLph != nil
}

func (in *UpdateRequest) onlyFuelPrice() bool {
	return in.CustomFuelPrice != nil && !in.hasSensorFields() && !in.hasDrivingFields() && !in.hasAdminFields()
}

// permitted reports whether the caller may change every part of the body.
func (in *UpdateRequest) permitted(r *http.Request) bool {
	sensor := auth.Allowed(r.Context(), auth.RoleAdmin, permSensor)
	driving := auth.Allowed(r.Context(), auth.RoleAdmin, permDriving)
	c, _ := auth.FromContext(r.Context())
	admin := c != nil && auth.AtLeast(c.Role, auth.RoleAdmin)
	// A body with nothing to change can still switch the SOP on, so it needs
	// one of the rights too.
	price := auth.Allowed(r.Context(), auth.RoleAdmin, permFuelPrice)
	return (sensor || driving || in.onlyFuelPrice()) &&
		(price || in.CustomFuelPrice == nil) &&
		(sensor || !in.hasSensorFields()) &&
		(driving || !in.hasDrivingFields()) &&
		(admin || !in.hasAdminFields())
}

func halfStep(f float64) bool { return math.Mod(f*2, 1) == 0 }

func (in *UpdateRequest) validate() error {
	for _, c := range []struct {
		field string
		v     *int32
		min   int32
	}{
		{"overspeed_min", in.OverspeedMin, 1},
		{"stop_max_min", in.StopMaxMin, 0},
		{"idle_min", in.IdleMin, 0},
		{"driving_limit_min", in.DrivingLimitMin, 30},
		{"rest_reset_min", in.RestResetMin, 1},
		{"door_min_min", in.DoorMinMin, 0},
		{"offline_min", in.OfflineMin, 5},
		{"sensor_timeout_min", in.SensorTimeout, 5},
	} {
		if c.v != nil && *c.v < c.min {
			return invalid(c.field, "must be at least %d", c.min)
		}
	}
	switch {
	case in.DrivingLimitMin != nil && *in.DrivingLimitMin%30 != 0:
		return invalid("driving_limit_min", "must be a multiple of 30")
	case in.SpeedLimitKmh != nil && (*in.SpeedLimitKmh < 1 || *in.SpeedLimitKmh > 200):
		return invalid("speed_limit_kmh", "must be 1 to 200")
	case in.FuelTheftMinL != nil && *in.FuelTheftMinL < 1:
		return invalid("fuel_theft_min_l", "must be at least 1")
	case in.TempMaxC != nil && !halfStep(*in.TempMaxC):
		return invalid("temp_max_c", "must be in steps of 0.5")
	case in.IdleLph != nil && *in.IdleLph <= 0:
		return invalid("idle_lph", "must be above 0")
	case in.ScorePeriod != nil && !slices.Contains([]string{"daily", "weekly", "monthly"}, *in.ScorePeriod):
		return invalid("score_period", "must be daily, weekly or monthly")
	}
	if _, err := in.customPrice(); err != nil {
		return err
	}
	for _, e := range in.Events {
		path := "events." + e.Key + "."
		if e.Weight != nil && (*e.Weight < 0 || *e.Weight > 100 || !halfStep(*e.Weight)) {
			return invalid(path+"weight", "must be 0 to 100 in steps of 0.5")
		}
		if e.Recording != nil {
			if g, _ := eventGroup(e.Key); g != groupDashcam {
				return invalid(path+"recording_s", "is for dashcam events only")
			}
			if *e.Recording < 8 || *e.Recording > 35 || *e.Recording != math.Trunc(*e.Recording) {
				return invalid(path+"recording_s", "must be a whole number from 8 to 35")
			}
		}
		if e.Scope != nil {
			for _, l := range []struct {
				name string
				ids  []string
			}{{"groups", e.Scope.Groups}, {"truck_types", e.Scope.TruckTypes}, {"cargo_types", e.Scope.CargoTypes}} {
				if slices.ContainsFunc(l.ids, func(s string) bool { return strings.TrimSpace(s) == "" }) {
					return invalid(path+"scope."+l.name, "must not hold an empty id")
				}
			}
		}
	}
	return nil
}

// customPrice reads custom_fuel_price when it was sent; nil = follow the
// national price.
func (in *UpdateRequest) customPrice() (*float64, error) {
	var p *float64
	if in.CustomFuelPrice == nil {
		return nil, nil
	}
	if err := json.Unmarshal(in.CustomFuelPrice, &p); err != nil || (p != nil && *p <= 0) {
		return nil, invalid("custom_fuel_price", "must be above 0, or null")
	}
	return p, nil
}

// loadedAt reads updated_at. sent is false when it was left out; a null comes
// back as sent with an invalid time.
func (in *UpdateRequest) loadedAt() (at pgtype.Timestamptz, sent bool, err error) {
	if in.UpdatedAt == nil {
		return at, false, nil
	}
	var s *string
	if err := json.Unmarshal(in.UpdatedAt, &s); err != nil {
		return at, true, invalid("updated_at", "must be an RFC3339 time or null")
	}
	if s == nil {
		return at, true, nil
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	if err != nil {
		return at, true, invalid("updated_at", "must be an RFC3339 time or null")
	}
	return pgtype.Timestamptz{Time: t, Valid: true}, true, nil
}

// etag is the version of a stored row.
func etag(row store.CompanySopSetting) string {
	return `"` + strconv.FormatInt(row.UpdatedAt.Time.UnixMicro(), 10) + `"`
}

// sameETag compares a request's version with the current one. A proxy that
// compresses an answer may mark its ETag weak.
func sameETag(header, current string) bool {
	return strings.TrimPrefix(strings.TrimSpace(header), "W/") == current
}

func sameTime(a, b pgtype.Timestamptz) bool {
	return a.Valid == b.Valid && (!a.Valid || a.Time.UnixMicro() == b.Time.UnixMicro())
}

// conflict is the 412 body. Error is written to be shown as it is: the FMS
// console has no text of its own for it.
type conflict struct {
	Error         string  `json:"error"`
	Code          string  `json:"code"`
	UpdatedByName *string `json:"updated_by_name" extensions:"x-nullable"`
	UpdatedAt     *string `json:"updated_at" extensions:"x-nullable"`
}

func conflictFor(row store.CompanySopSetting) *conflict {
	msg := "SOP changed"
	if row.UpdatedByName != nil {
		msg += " by " + *row.UpdatedByName
	}
	if row.SavedAt.Valid {
		msg += " at " + row.SavedAt.Time.In(httpx.WIB).Format("15:04") + " WIB"
	}
	return &conflict{
		Error: msg + " since you loaded it; reload the page", Code: "SOP_VERSION_CONFLICT",
		UpdatedByName: row.UpdatedByName, UpdatedAt: savedAt(row),
	}
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

func setNum(dst *pgtype.Numeric, v *float64) {
	if v != nil {
		*dst = conv.Num(v)
	}
}

// apply merges the body into the stored row. fromTMS marks a save from TMS; the
// first one switches the SOP on.
func (in *UpdateRequest) apply(row store.CompanySopSetting, fromTMS bool) store.CompanySopSetting {
	wasOff := !row.SopEnabled
	setNum(&row.SpeedLimitKmh, in.SpeedLimitKmh)
	set(&row.OverspeedMin, in.OverspeedMin)
	set(&row.StopMaxMin, in.StopMaxMin)
	set(&row.IdleMin, in.IdleMin)
	set(&row.DrivingLimitMin, in.DrivingLimitMin)
	set(&row.RestResetMin, in.RestResetMin)
	set(&row.ScorePeriod, in.ScorePeriod)
	setNum(&row.FuelTheftMinL, in.FuelTheftMinL)
	set(&row.DoorMinMin, in.DoorMinMin)
	setNum(&row.TempMaxC, in.TempMaxC)
	if s := in.Sensors; s != nil {
		set(&row.RefuelOn, s.Refuel)
		set(&row.FuelTheftOn, s.FuelTheft)
		set(&row.DoorOn, s.Door)
		set(&row.TempOn, s.Temp)
	}
	set(&row.SopEnabled, in.SopEnabled)
	set(&row.OfflineMin, in.OfflineMin)
	set(&row.SensorTimeoutMin, in.SensorTimeout)
	setNum(&row.IdleLph, in.IdleLph)
	set(&row.FuelType, in.FuelType)
	if row.FuelType == "" {
		row.FuelType = "biosolar"
	}
	if in.CustomFuelPrice != nil {
		p, _ := in.customPrice()
		row.FuelPricePerLitre = conv.Num(p)
	}
	if fromTMS && !row.TmsRulesAt.Valid {
		row.SopEnabled = true
		row.OverspeedMin = 1
		if wasOff && in.SpeedLimitKmh == nil {
			v := float64(firstSpeedLimitKmh)
			row.SpeedLimitKmh = conv.Num(&v)
		}
		if wasOff && in.StopMaxMin == nil {
			row.StopMaxMin = firstStopMaxMin
		}
	}
	return row
}

func (u EventUpdate) apply(e EventSetting) EventSetting {
	set(&e.Active, u.Active)
	set(&e.Scored, u.Scored)
	set(&e.Weight, u.Weight)
	if u.Recording != nil {
		n := int32(*u.Recording)
		e.RecordingS = &n
	}
	if u.Scope != nil {
		e.Scope = u.Scope.orEmpty()
	}
	return e
}

// update godoc
//
//	@Summary		Change the company's SOP settings
//	@Description	Saves only the fields sent and answers with the full settings. Needs an FMS admin, or the TMS permission for each part sent: `sop.sensor.update` for `sensors`, `fuel_theft_min_l`, `door_min_min` and `temp_max_c`; `sop.driving.update` for the driving limits, `events` and `score_period`. `order.allowance.configure` for `custom_fuel_price`. The other fields are for FMS admins only. A save carries the version it was loaded with, in `If-Match` or else in the body's `updated_at`; when someone saved in between it answers 412 and nothing is saved. The first save with `If-Match` switches the SOP on, except one with only `custom_fuel_price`. A save with `events` also sends the recording lengths to the dashcams: to all of them when a dashcam event's `recording_s`, `active` or `scope` changed, otherwise only to those `recording-status` lists in `not_received`. The save succeeds when the dashcam service cannot be reached.
//	@Tags			company
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			If-Match	header		string				false	"ETag from the last read"
//	@Param			body		body		sop.UpdateRequest	true	"the fields to change"
//	@Success		200			{object}	sop.Settings
//	@Header			200			{string}	ETag	"version of the settings"
//	@Failure		400			{object}	map[string]string
//	@Failure		403			{object}	map[string]string
//	@Failure		412			{object}	sop.conflict
//	@Failure		500			{object}	map[string]string
//	@Router			/v1/company/sop [put]
func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_BODY", "", "cannot read the body")
		return
	}
	in, err := decodeUpdate(body)
	var loadedAt pgtype.Timestamptz
	var hasLoadedAt bool
	if err == nil {
		if !in.permitted(r) {
			httpx.ErrorCode(w, http.StatusForbidden, "SOP_FORBIDDEN", "", "you may not change this part of the SOP")
			return
		}
		err = in.validate()
	}
	ifMatch := r.Header.Get("If-Match")
	fromTMS := ifMatch != "" // only the TMS pages send it; the FMS console never does
	setsRules := fromTMS && !in.onlyFuelPrice()
	if err == nil && !fromTMS {
		loadedAt, hasLoadedAt, err = in.loadedAt()
	}
	if err != nil {
		var ie *inputError
		if !errors.As(err, &ie) {
			ie = &inputError{"INVALID_BODY", "", err.Error()}
		}
		httpx.ErrorCode(w, http.StatusBadRequest, ie.code, ie.field, ie.msg)
		return
	}

	var by *int64
	if uid := auth.UserID(r.Context()); uid != 0 {
		by = &uid
	}
	byName := auth.CallerName(r.Context(), h.names)
	tenantID := auth.EffectiveTenant(r)
	var out Settings
	var tag string
	var stale *conflict
	resend := false
	err = db.Tx(r.Context(), h.pool, tenantID, func(tx pgx.Tx) error {
		q := store.New(tx)
		// The upsert locks the row, so of two saves with the same version the
		// second one waits here and then sees the first one's version.
		row, err := q.GetSopSettings(r.Context(), tenantID)
		if err != nil {
			return err
		}
		if (fromTMS && !sameETag(ifMatch, etag(row))) || (hasLoadedAt && !sameTime(loadedAt, row.SavedAt)) {
			stale = conflictFor(row)
			return nil
		}
		row = in.apply(row, setsRules)
		row, err = q.UpdateSopSettings(r.Context(), store.UpdateSopSettingsParams{
			TenantID: tenantID, SopEnabled: row.SopEnabled, SpeedLimitKmh: row.SpeedLimitKmh, OverspeedMin: row.OverspeedMin,
			StopMaxMin: row.StopMaxMin, OfflineMin: row.OfflineMin, SensorTimeoutMin: row.SensorTimeoutMin, IdleMin: row.IdleMin,
			FuelPricePerLitre: row.FuelPricePerLitre, FuelType: row.FuelType, IdleLph: row.IdleLph,
			DrivingLimitMin: row.DrivingLimitMin, RestResetMin: row.RestResetMin, FuelTheftMinL: row.FuelTheftMinL,
			DoorMinMin: row.DoorMinMin, TempMaxC: row.TempMaxC, RefuelOn: row.RefuelOn, FuelTheftOn: row.FuelTheftOn,
			DoorOn: row.DoorOn, TempOn: row.TempOn, ScorePeriod: row.ScorePeriod,
			FromTms: setsRules, UpdatedBy: by, UpdatedByName: byName,
		})
		if err != nil {
			return err
		}
		events, err := loadEvents(r.Context(), q, tenantID)
		if err != nil {
			return err
		}
		for _, u := range in.Events {
			i := slices.IndexFunc(events, func(e EventSetting) bool { return e.Key == u.Key })
			e := u.apply(events[i])
			resend = resend || changesRecording(events[i], e)
			events[i] = e
			if err := q.UpsertEventSetting(r.Context(), store.UpsertEventSettingParams{
				TenantID: tenantID, EventKey: e.Key, Active: e.Active, Scored: e.Scored, Weight: conv.Num(&e.Weight), RecordingS: e.RecordingS,
				ScopeGroups: e.Scope.Groups, ScopeTruckTypes: e.Scope.TruckTypes, ScopeCargoTypes: e.Scope.CargoTypes, UpdatedBy: by,
			}); err != nil {
				return err
			}
		}
		if resend {
			// Here and not after the save: were FMS to stop in between, the old
			// jobs would say the cameras have the new values.
			if err := q.SetRecordingJobs(r.Context(), store.SetRecordingJobsParams{TenantID: tenantID, JobIds: []string{}}); err != nil {
				return err
			}
		}
		out, tag = fromRow(r.Context(), q, row, events), etag(row)
		return nil
	})
	if err == nil && stale == nil && in.Events != nil {
		// The SOP is saved whatever happens to the cameras: recording-status
		// says which of them need another save.
		if err := h.recorder.Resend(r.Context(), tenantID, auth.TelemetryActor(r.Context(), tenantID, h.names)); err != nil {
			log.Printf("sop: recording length to the cameras (tenant %d): %v", tenantID, err)
		}
	}
	switch {
	case err != nil:
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "could not save settings")
	case stale != nil:
		httpx.JSON(w, http.StatusPreconditionFailed, stale)
	default:
		w.Header().Set("ETag", tag)
		httpx.JSON(w, http.StatusOK, out)
	}
}
