// Package sop holds a company's operating-procedure parameters — the
// thresholds behind "kendaraan bergerak > X km/h selama > 30 menit",
// "berhenti > 5 jam", "offline > 30 menit" (feedback epic 1.1). They are the
// customer's numbers: FMS ships defaults and never decides them.
//
// GET /v1/company/sop    any authenticated user (the numbers explain the alerts)
// PUT /v1/company/sop    administrators, or the TMS permission for the part sent
// GET /v1/company/sop/recording-status    any authenticated user
//
// The notification engine's SOP pass reads Settings each tick; fuel & cost
// reads fuel_price_per_litre and idle_lph.
package sop

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/conv"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/store"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// Settings is the wire shape.
type Settings struct {
	SopEnabled       bool    `json:"sop_enabled"`
	SpeedLimitKmh    float64 `json:"speed_limit_kmh"`
	OverspeedMin     int     `json:"overspeed_min"`
	StopMaxMin       int     `json:"stop_max_min"`
	OfflineMin       int     `json:"offline_min"`
	SensorTimeoutMin int     `json:"sensor_timeout_min"`
	IdleMin          int     `json:"idle_min"`
	// FuelPricePerLitre is the price in force for this company: its own
	// fixed price when set, otherwise the national price for FuelType.
	FuelPricePerLitre float64 `json:"fuel_price_per_litre"`
	// CustomFuelPrice is the company's own price, or nil = follow the
	// national price. On PUT, send null to follow, a number to fix it.
	CustomFuelPrice *float64 `json:"custom_fuel_price" extensions:"x-nullable"`
	FuelType        string   `json:"fuel_type"`
	// FuelPriceSource explains where FuelPricePerLitre came from.
	FuelPriceSource string  `json:"fuel_price_source"` // national | custom
	FuelPriceSince  string  `json:"fuel_price_since,omitempty" validate:"optional"`
	FuelPriceRef    string  `json:"fuel_price_ref,omitempty" validate:"optional"`
	IdleLph         float64 `json:"idle_lph"`

	DrivingLimitMin int     `json:"driving_limit_min"`
	RestResetMin    int     `json:"rest_reset_min"`
	FuelTheftMinL   float64 `json:"fuel_theft_min_l"`
	DoorMinMin      int     `json:"door_min_min"`
	TempMaxC        float64 `json:"temp_max_c"`
	// Sensors are display switches: detection ignores them.
	Sensors Sensors `json:"sensors"`
	// Events always holds the ten event types, in a fixed order.
	Events      []EventSetting `json:"events"`
	ScorePeriod string         `json:"score_period" enums:"daily,weekly,monthly"`

	// UpdatedAt is the last save, to the microsecond; nil = never saved.
	UpdatedAt     *string `json:"updated_at" extensions:"x-nullable"`
	UpdatedByName *string `json:"updated_by_name" extensions:"x-nullable"`
}

// Sensors are the sensor switches.
type Sensors struct {
	Refuel    bool `json:"refuel"`
	FuelTheft bool `json:"fuel_theft"`
	Door      bool `json:"door"`
	Temp      bool `json:"temp"`
}

// EventSetting is how one event type counts for the company.
type EventSetting struct {
	Key    string  `json:"key"`
	Name   string  `json:"name" readonly:"true"`
	Group  string  `json:"group"` // driving | dashcam
	Active bool    `json:"active"`
	Scored bool    `json:"scored"`
	Weight float64 `json:"weight"`
	// RecordingS is the evidence clip's length; nil for a driving event.
	RecordingS *int32 `json:"recording_s" extensions:"x-nullable"`
	Scope      Scope  `json:"scope"`
}

// Scope is the trucks an event applies to, as master-data ids. An empty list
// does not narrow it.
type Scope struct {
	Groups     []string `json:"groups"`
	TruckTypes []string `json:"truck_types"`
	CargoTypes []string `json:"cargo_types"`
}

// orEmpty replaces nil lists, which the database and the wire format refuse.
func (s Scope) orEmpty() Scope {
	for _, l := range []*[]string{&s.Groups, &s.TruckTypes, &s.CargoTypes} {
		if *l == nil {
			*l = []string{}
		}
	}
	return s
}

// NationalPrice is one line of the platform's fuel-price catalogue.
type NationalPrice struct {
	FuelType      string  `json:"fuel_type"`
	Price         float64 `json:"price"`
	EffectiveFrom string  `json:"effective_from"`
	Source        string  `json:"source,omitempty" validate:"optional"`
	Note          string  `json:"note,omitempty" validate:"optional"`
}

// fallbackPrice: only when the catalogue has no row for the fuel type at all.
const fallbackPrice = 6800.0

// eventsFrom fills in the defaults of the event types the company never saved.
func eventsFrom(rows []store.CompanyEventSetting) []EventSetting {
	out := make([]EventSetting, 0, len(eventTypes))
	for _, t := range eventTypes {
		e := EventSetting{Key: t.key, Name: t.name, Group: t.group, Active: true, Scored: t.scored, Weight: t.weight}
		for _, r := range rows {
			if r.EventKey == t.key {
				e.Active, e.Scored, e.Weight, e.RecordingS = r.Active, r.Scored, numF(r.Weight), r.RecordingS
				e.Scope = Scope{Groups: r.ScopeGroups, TruckTypes: r.ScopeTruckTypes, CargoTypes: r.ScopeCargoTypes}
			}
		}
		if t.group == groupDashcam && e.RecordingS == nil {
			n := int32(defaultRecordingS)
			e.RecordingS = &n
		}
		e.Scope = e.Scope.orEmpty()
		out = append(out, e)
	}
	return out
}

func loadEvents(ctx context.Context, q *store.Queries, tenantID int64) ([]EventSetting, error) {
	rows, err := q.ListEventSettings(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return eventsFrom(rows), nil
}

func savedAt(r store.CompanySopSetting) *string {
	if !r.SavedAt.Valid {
		return nil
	}
	s := r.SavedAt.Time.UTC().Format("2006-01-02T15:04:05.000000Z07:00")
	return &s
}

func fromRow(ctx context.Context, q *store.Queries, r store.CompanySopSetting, events []EventSetting) Settings {
	out := Settings{
		SopEnabled: r.SopEnabled, SpeedLimitKmh: numF(r.SpeedLimitKmh), OverspeedMin: int(r.OverspeedMin),
		StopMaxMin: int(r.StopMaxMin), OfflineMin: int(r.OfflineMin), SensorTimeoutMin: int(r.SensorTimeoutMin),
		IdleMin: int(r.IdleMin), FuelType: r.FuelType, IdleLph: numF(r.IdleLph),
		DrivingLimitMin: int(r.DrivingLimitMin), RestResetMin: int(r.RestResetMin), FuelTheftMinL: numF(r.FuelTheftMinL),
		DoorMinMin: int(r.DoorMinMin), TempMaxC: numF(r.TempMaxC),
		Sensors: Sensors{Refuel: r.RefuelOn, FuelTheft: r.FuelTheftOn, Door: r.DoorOn, Temp: r.TempOn},
		Events:  events, ScorePeriod: r.ScorePeriod,
		UpdatedAt: savedAt(r), UpdatedByName: r.UpdatedByName,
	}
	if custom := conv.NumF(r.FuelPricePerLitre); custom != nil && *custom > 0 {
		out.CustomFuelPrice = custom
		out.FuelPricePerLitre = *custom
		out.FuelPriceSource = "custom"
		return out
	}
	out.FuelPriceSource = "national"
	if np, err := q.LatestFuelPrice(ctx, r.FuelType); err == nil {
		out.FuelPricePerLitre = numF(np.Price)
		out.FuelPriceSince = np.EffectiveFrom.Time.Format("2006-01-02")
		if np.Source != nil {
			out.FuelPriceRef = *np.Source
		}
	} else {
		out.FuelPricePerLitre = fallbackPrice
	}
	return out
}

const defaultIdleLph = 2.5

// IdleRate is the fuel an idling engine burns in litres per hour.
func (s Settings) IdleRate() float64 {
	if s.IdleLph > 0 {
		return s.IdleLph
	}
	return defaultIdleLph
}

func numF(n pgtype.Numeric) float64 {
	if f := conv.NumF(n); f != nil {
		return *f
	}
	return 0
}

// Load returns the company's settings (defaults on first call). Used by the
// engine and by fuel analysis; both run inside their own tenant transaction.
func Load(ctx context.Context, tx pgx.Tx, tenantID int64) (Settings, error) {
	q := store.New(tx)
	row, err := findRow(ctx, q, tenantID)
	if err != nil {
		return Settings{}, err
	}
	events, err := loadEvents(ctx, q, tenantID)
	if err != nil {
		return Settings{}, err
	}
	return fromRow(ctx, q, row, events), nil
}

// findRow creates the row only when it is missing: creating is a write that
// locks it, and every open Control Tower reads it once a minute.
func findRow(ctx context.Context, q *store.Queries, tenantID int64) (store.CompanySopSetting, error) {
	row, err := q.FindSopSettings(ctx, tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return q.GetSopSettings(ctx, tenantID)
	}
	return row, err
}

type Handler struct {
	pool     *db.Pool
	recorder Recorder
	names    auth.Names
}

func NewHandler(pool *db.Pool, tel *telemetry.Client) *Handler {
	return &Handler{pool: pool, recorder: NewRecorder(pool, tel)}
}

// WithNames stores the name of whoever saves the settings.
func (h *Handler) WithNames(n auth.Names) *Handler { h.names = n; return h }

func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/company/sop", h.get)
	r.Get("/v1/company/sop/recording-status", h.recordingStatus)
	r.Get("/v1/fuel/prices", h.prices)
	r.Put("/v1/company/sop", h.update)
	// The catalogue is platform-wide: Karlo staff record a national price
	// change once and every company that follows it picks it up.
	r.Group(func(pr chi.Router) {
		pr.Use(auth.RequireRole(auth.RolePlatformAdmin))
		pr.Post("/v1/platform/fuel-prices", h.addPrice)
	})
}

// prices godoc
//
//	@Summary	National fuel-price catalogue (newest first per fuel type)
//	@Tags		fuel
//	@Security	BearerAuth
//	@Produce	json
//	@Success	200	{array}	sop.NationalPrice
//	@Router		/v1/fuel/prices [get]
func (h *Handler) prices(w http.ResponseWriter, r *http.Request) {
	var out []NationalPrice
	err := db.SystemTx(r.Context(), h.pool, func(tx pgx.Tx) error {
		rows, err := store.New(tx).ListFuelPrices(r.Context())
		if err != nil {
			return err
		}
		out = make([]NationalPrice, 0, len(rows))
		for _, p := range rows {
			np := NationalPrice{FuelType: p.FuelType, Price: numF(p.Price), EffectiveFrom: p.EffectiveFrom.Time.Format("2006-01-02")}
			if p.Source != nil {
				np.Source = *p.Source
			}
			if p.Note != nil {
				np.Note = *p.Note
			}
			out = append(out, np)
		}
		return nil
	})
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "could not list prices")
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

// addPrice godoc
//
//	@Summary	Record a national fuel price change (platform staff)
//	@Tags		fuel
//	@Security	BearerAuth
//	@Accept		json
//	@Produce	json
//	@Param		body	body		sop.NationalPrice	true	"price"
//	@Success	200		{object}	sop.NationalPrice
//	@Router		/v1/platform/fuel-prices [post]
func (h *Handler) addPrice(w http.ResponseWriter, r *http.Request) {
	var in NationalPrice
	if err := httpx.DecodeJSON(r, &in); err != nil || in.FuelType == "" || in.Price <= 0 {
		httpx.Error(w, http.StatusBadRequest, "fuel_type and a positive price are required")
		return
	}
	eff, err := conv.Date(&in.EffectiveFrom)
	if err != nil || !eff.Valid {
		httpx.Error(w, http.StatusBadRequest, "effective_from must be YYYY-MM-DD")
		return
	}
	var by *int64
	if uid := auth.UserID(r.Context()); uid != 0 {
		by = &uid
	}
	var src, note *string
	if in.Source != "" {
		src = &in.Source
	}
	if in.Note != "" {
		note = &in.Note
	}
	err = db.SystemTx(r.Context(), h.pool, func(tx pgx.Tx) error {
		_, err := store.New(tx).InsertFuelPrice(r.Context(), store.InsertFuelPriceParams{
			FuelType: in.FuelType, Price: conv.Num(&in.Price), EffectiveFrom: eff, Source: src, Note: note, CreatedBy: by,
		})
		return err
	})
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "could not save price")
		return
	}
	httpx.JSON(w, http.StatusOK, in)
}

// get godoc
//
//	@Summary		The company's SOP settings: limits, sensor switches, event types, score period
//	@Description	The answer carries an ETag. Send it back in `If-None-Match` to get 304 while nobody has saved since, and in `If-Match` when saving. The ETag follows saves only: a new national fuel price does not change it.
//	@Tags			company
//	@Security		BearerAuth
//	@Produce		json
//	@Param			If-None-Match	header		string	false	"ETag from the last read"
//	@Success		200				{object}	sop.Settings
//	@Header			200				{string}	ETag	"version of the settings"
//	@Success		304				"unchanged"
//	@Failure		500				{object}	map[string]string
//	@Router			/v1/company/sop [get]
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.EffectiveTenant(r)
	var out Settings
	var tag string
	unchanged := false
	err := db.Tx(r.Context(), h.pool, tenantID, func(tx pgx.Tx) error {
		q := store.New(tx)
		row, err := findRow(r.Context(), q, tenantID)
		if err != nil {
			return err
		}
		tag = etag(row)
		if unchanged = sameETag(r.Header.Get("If-None-Match"), tag); unchanged {
			return nil
		}
		events, err := loadEvents(r.Context(), q, tenantID)
		if err != nil {
			return err
		}
		out = fromRow(r.Context(), q, row, events)
		return nil
	})
	if err != nil {
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "could not load settings")
		return
	}
	w.Header().Set("ETag", tag)
	if unchanged {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}
