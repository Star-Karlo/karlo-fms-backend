package liveview

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/routing"
)

// Snapping a travelled path to the road network.
//
// The history polyline joins raw GPS fixes with straight lines, which is
// honest but ugly: it cuts corners at junctions, wanders through buildings
// where the signal bounced, and scatters into a starburst wherever the vehicle
// sat still. Map matching replaces it with the roads the vehicle most probably
// used.
//
// WHY THIS IS A SEPARATE ENDPOINT rather than being folded into the history
// response. Matching costs a provider request and a second or two, while the
// raw history is free and instant. Most views of a trip never need it, so it is
// requested only when someone actually turns it on — and the raw trace stays
// available, because the matched line is an INTERPRETATION and there are times
// (an accident, a dispute, an unmapped yard) when the fixes themselves are what
// matters.

// WithMatcher attaches a map-matching provider. Optional: without one the snap
// endpoint answers 503 and history keeps working exactly as before.
func (h *Handler) WithMatcher(m routing.Matcher) *Handler {
	h.matcher = m
	return h
}

// SnappedHistory is a trip's path aligned to the road network.
type SnappedHistory struct {
	VehicleID int64        `json:"vehicle_id,omitempty" validate:"optional"`
	Geometry  [][2]float64 `json:"geometry"`
	// DistanceKm is measured along roads. Verified against a day whose distance
	// was known independently from the daily rollup: 489 km matched vs 461.5 km
	// recorded, i.e. ~6% over, which is what following real road geometry
	// instead of straight lines between fixes should produce.
	DistanceKm float64 `json:"distance_km"`
	PointsIn   int     `json:"points_in"`
	// ChunksMatched below ChunksTotal means part of the journey could not be
	// matched — typically an unmapped yard or plantation track. Surfaced so the
	// UI can say the line is incomplete rather than presenting a gap as fact.
	ChunksTotal   int    `json:"chunks_total"`
	ChunksMatched int    `json:"chunks_matched"`
	Provider      string `json:"provider"`

	// StraightLineKm is the great-circle distance through the raw fixes: the
	// shortest the journey could possibly have been.
	//
	// It exists because ChunksMatched == ChunksTotal does NOT mean the whole
	// path was found. A chunk can come back SHORT and still report complete
	// success: no error, one plausible line, a distance that is simply too
	// small. This number is the floor that makes that detectable.
	//
	// It earned its place by catching a real one. trace_route reports a
	// discontinuous match as several trips, and this client read only the
	// first — so a 99 km stretch that matched as 37,7 + 10,3 + 46,5 km was
	// reported as 37,7 km with every appearance of success. Figures once
	// quoted here about matching degrading with fix spacing came from the same
	// blind spot and should not be reused.
	StraightLineKm float64 `json:"straight_line_km"`
	// Partial is set when the matched path is implausibly short against
	// StraightLineKm. Roads cannot be shorter than the straight lines between
	// their own points, so a matched distance well below it is arithmetically
	// impossible for a complete path — which makes this detectable rather than
	// something a reader has to notice.
	//
	// When true the line is a fragment: show it as incomplete, and do not use
	// DistanceKm as a distance.
	Partial bool `json:"partial"`

	// GapsBridged counts holes in the match that were closed by routing between
	// two matched segments.
	//
	// The matcher restarts wherever it cannot join two consecutive fixes,
	// leaving a short hole — usually a couple of kilometres around an
	// interchange. Both ends are already snapped to the road network, so
	// routing across is reliable, but it is an inference about a stretch that
	// was never observed. Surfaced so the caption can say so.
	GapsBridged int `json:"gaps_bridged"`
}

// snapHistory godoc
//
//	@Summary		A vehicle's travelled path, snapped to the road network
//	@Description	Map-matches the raw GPS trace so the line follows roads instead of cutting corners and wandering through buildings. Where the matcher cannot join two consecutive fixes it ends one match and begins another, leaving a short hole — usually a couple of kilometres at an interchange; those holes are closed by routing between the two matched ends, and `gaps_bridged` counts them, because a bridged stretch is inferred rather than observed. `chunks_matched` below `chunks_total` means a whole section failed, typically an unmapped yard or plantation track. Costs several provider requests (the trace is split into chunks of 200 fixes and matched in parallel), so it is requested explicitly rather than being folded into the history response — and the raw trace remains available, because the matched line is an interpretation and the fixes themselves are what matter in a dispute. `distance_km` is measured along roads. `chunks_matched` below `chunks_total` means part of the journey was unmatchable — typically an unmapped yard or plantation track.
//	@Tags			live-view
//	@Security		BearerAuth
//	@Produce		json
//	@Param			vehicle_id	path		int		true	"vehicle id"
//	@Param			from		query		string	true	"RFC3339 start; no timezone is read as WIB"
//	@Param			to			query		string	true	"RFC3339 end; no timezone is read as WIB"
//	@Success		200			{object}	liveview.SnappedHistory
//	@Failure		400			{object}	map[string]string
//	@Failure		502			{object}	map[string]string
//	@Failure		503			{object}	map[string]string
//	@Failure		504			{object}	map[string]string
//	@Router			/v1/vehicles/{vehicle_id}/history/snapped [get]
func (h *Handler) snapHistory(w http.ResponseWriter, r *http.Request) {
	if h.matcher == nil {
		httpx.Error(w, http.StatusServiceUnavailable,
			"road snapping is not configured on this deployment")
		return
	}
	vehicleID, err := strconv.ParseInt(chi.URLParam(r, "vehicle_id"), 10, 64)
	if err != nil || vehicleID <= 0 {
		httpx.Error(w, http.StatusBadRequest, "invalid vehicle id")
		return
	}
	from, to, err := httpx.ParseRange(r.URL.Query())
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if !to.After(from) {
		httpx.Error(w, http.StatusBadRequest, "to must be after from")
		return
	}

	// maxPoints 0: take EVERY fix, and do not thin them here or anywhere.
	// Matching quality depends on fixes staying at their recorded spacing —
	// thinning a long journey spreads them kilometres apart and the matcher
	// then joins them by the shortest path rather than the travelled one. The
	// matcher splits the trace into consecutive chunks instead.
	points, err := h.svc.History(r.Context(), auth.EffectiveTenant(r), vehicleID, from, to, 0)
	if err != nil {
		httpx.Error(w, historyStatus(err, http.StatusGatewayTimeout), err.Error())
		return
	}

	trace := tracePoints(points)
	if len(trace) < 2 {
		httpx.Error(w, http.StatusBadRequest,
			"this period has fewer than two positions, so there is no path to snap")
		return
	}

	matched, err := h.matcher.Match(r.Context(), trace)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, snapped(vehicleID, matched))
}

// DeviceSnapped is SnappedHistory for one tracker, with each GPS silence of
// the window crossed by a route; distance_km includes gps_off_km.
type DeviceSnapped struct {
	SnappedHistory
	// PieceStarts are the indexes in geometry where a matched piece starts: the
	// line from the point before it (a GPS silence, or a stretch with no road
	// match) was not driven.
	PieceStarts    []int   `json:"piece_starts"`
	GPSOffKm       float64 `json:"gps_off_km"`
	GPSOffTotalS   int64   `json:"gps_off_total_s"`
	GPSOffLongestS int64   `json:"gps_off_longest_s"`
}

// ServiceRoutes mounts the routes other Karlo services call with a platform
// service token. The caller's route group checks the token.
func (h *Handler) ServiceRoutes(r chi.Router) {
	r.Get("/v1/devices/{imei}/history/snapped", h.snapDeviceHistory)
}

// snapDeviceHistory godoc
//
//	@Summary		A tracker's path over a window, snapped to roads, GPS silences filled
//	@Description	For business-service measuring a route leg. The GPS points of the tracker IMEI are matched as in /v1/vehicles/{vehicle_id}/history/snapped. Each silence over 10 minutes with a GPS point on both sides is crossed by a route between those two points and added to `distance_km`; `gps_off_km` is that added part. The routed road is not in `geometry`; `piece_starts` lists the indexes in it where a matched piece starts, so the line from the point before each one was not driven. `gps_off_total_s` and `gps_off_longest_s` count every silence over 10 minutes in the window, its two edges included. A window with no usable GPS point answers 200 with 0 km. Needs a platform service token as Bearer.
//	@Tags			live-view
//	@Security		BearerAuth
//	@Produce		json
//	@Param			imei	path		string	true	"tracker IMEI"
//	@Param			from	query		string	true	"RFC3339 start; no timezone is read as WIB"
//	@Param			to		query		string	true	"RFC3339 end; no timezone is read as WIB"
//	@Success		200		{object}	liveview.DeviceSnapped
//	@Failure		400		{object}	map[string]string
//	@Failure		401		{object}	map[string]string
//	@Failure		502		{object}	map[string]string
//	@Failure		503		{object}	map[string]string
//	@Router			/v1/devices/{imei}/history/snapped [get]
func (h *Handler) snapDeviceHistory(w http.ResponseWriter, r *http.Request) {
	v, ok := h.matcher.(*routing.Valhalla)
	if !ok {
		httpx.Error(w, http.StatusServiceUnavailable, "filling GPS silences needs the valhalla matcher")
		return
	}
	imei := chi.URLParam(r, "imei")
	from, to, err := httpx.ParseRange(r.URL.Query())
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if !to.After(from) {
		httpx.Error(w, http.StatusBadRequest, "to must be after from")
		return
	}
	positions, err := h.svc.tel.History(r.Context(), imei, from, to, historyFields, 0)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	m, err := v.MatchFillingSilences(r.Context(), tracePoints(trackerPoints(positions)), from, to)
	if err != nil {
		httpx.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, DeviceSnapped{
		SnappedHistory: snapped(0, &m.MatchedTrace),
		PieceStarts:    m.PieceStarts,
		GPSOffKm:       km(m.SilenceDistanceM),
		GPSOffTotalS:   int64(m.SilenceTotal / time.Second),
		GPSOffLongestS: int64(m.SilenceLongest / time.Second),
	})
}

func tracePoints(points []TripPoint) []routing.TracePoint {
	trace := make([]routing.TracePoint, 0, len(points))
	for _, p := range points {
		if p.Lat == nil || p.Lon == nil {
			continue
		}
		trace = append(trace, routing.TracePoint{Lat: *p.Lat, Lon: *p.Lon, At: p.Time})
	}
	return trace
}

func km(m float64) float64 { return float64(int(m/100+0.5)) / 10 }

func snapped(vehicleID int64, matched *routing.MatchedTrace) SnappedHistory {
	return SnappedHistory{
		VehicleID:      vehicleID,
		Geometry:       matched.Geometry,
		DistanceKm:     km(matched.DistanceM),
		PointsIn:       matched.PointsIn,
		ChunksTotal:    matched.ChunksTotal,
		ChunksMatched:  matched.ChunksMatched,
		Provider:       matched.Provider,
		StraightLineKm: km(matched.RawDistanceM),
		Partial:        matched.Partial,
		GapsBridged:    matched.GapsBridged,
	}
}
