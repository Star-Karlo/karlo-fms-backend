package liveview

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// 30 days and 12 hours with a point every 90 seconds is 29,281 points, about
// 9 MB of JSON and 0.5 MB compressed. With one every 10 seconds it is 263,521
// points, under telemetry.MaxRawPoints, but the JSON limit is reached between
// 15 and 25 days.
const (
	maxPointsWindow = 30 * 24 * time.Hour
	maxTripBody     = 8 << 20
	maxTripPoints   = 64 << 20
	// A real point has under 1 KB. The fuel rules unpack it, which takes many times its size.
	maxPointMetadata = 16 << 10
)

var errPointsTooLarge = errors.New("the points are too large")

// integrationTripOfPoints godoc
//
//	@Summary		The figures and map points of a trip, from GPS points the caller sends
//	@Description	The same answer as GET on this path, worked out from the points in the body. Reads no GPS and stores nothing, so the period may be older than the hot history and up to 30 days long. The body is a gzip JSON array of points as telemetry's /v1/history returns them, in time order, from at most 12 hours before the period (the fuel rules use those) to its end. At most 8 MB compressed, 64 MB of JSON, 400,000 points and 16 KB of metadata in one point; more is a 413. The IMEI must be a tracker of the caller's account, fitted or not, and not a demo copy. Without a vehicle or a tank size there are no litres. Accepts a per-tenant API token or a user login.
//	@Tags			integration
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			imei				path		string		true	"tracker IMEI"
//	@Param			from				query		string		true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param			to					query		string		true	"RFC3339, e.g. 2026-11-01T00:00:00+07:00; no timezone is read as WIB"
//	@Param			Content-Encoding	header		string		true	"gzip"	Enums(gzip)
//	@Param			points				body		[]object	true	"GPS points in time order, as the tracking service returns them: time, lat, lon, speed, ignition, jalan, kecamatan, kota, provinsi, metadata"
//	@Success		200					{object}	liveview.Trip
//	@Failure		400					{object}	map[string]string
//	@Failure		401					{object}	map[string]string
//	@Failure		404					{object}	map[string]string
//	@Failure		413					{object}	map[string]string
//	@Failure		415					{object}	map[string]string
//	@Failure		500					{object}	map[string]string
//	@Router			/v1/integration/vehicles/{imei}/trip [post]
func (h *Handler) integrationTripOfPoints(w http.ResponseWriter, r *http.Request) {
	from, to, err := httpx.ParseRange(r.URL.Query())
	if err != nil {
		httpx.InvalidQuery(w, err)
		return
	}
	switch {
	case !to.After(from):
		httpx.InvalidQuery(w, &httpx.ParamError{Param: "to", Msg: "to must be after from"})
		return
	case to.Sub(from) > maxPointsWindow:
		httpx.InvalidQuery(w, &httpx.ParamError{Param: "from", Msg: "the period must be 30 days or less"})
		return
	case r.Header.Get("Content-Encoding") != "gzip":
		httpx.ErrorCode(w, http.StatusUnsupportedMediaType, "GZIP_REQUIRED", "", "the body must be gzip")
		return
	}

	ctx := r.Context()
	tenantID := auth.TenantID(ctx)
	tank, ratio, rules, err := h.tripVehicle(ctx, tenantID,
		`SELECT v.fuel_tank_liters, v.fuel_ratio_kmpl FROM trackers t LEFT JOIN vehicles v ON v.tracker_id = t.id WHERE t.imei = $1 AND NOT t.is_demo`, chi.URLParam(r, "imei"))
	if err != nil {
		answerTrip(ctx, w, nil, err)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxTripBody))
	if err != nil {
		refusePoints(w, err)
		return
	}
	release, err := h.tripSlot(ctx)
	if err != nil {
		return // the caller went away
	}
	defer release()
	points, err := decodePoints(body, from.Add(-fuelLookback), to)
	if err != nil {
		refusePoints(w, err)
		return
	}
	out, err := h.tripFromPoints(ctx, tenantID, tank, ratio, rules, points, from, to)
	answerTrip(ctx, w, out, err)
}

func refusePoints(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) || errors.Is(err, errPointsTooLarge) {
		httpx.ErrorCode(w, http.StatusRequestEntityTooLarge, "POINTS_TOO_LARGE", "", errPointsTooLarge.Error())
		return
	}
	httpx.ErrorCode(w, http.StatusBadRequest, "INVALID_POINTS", "", "the body must be a gzip JSON array of GPS points in time order, inside the period and the 12 hours before it")
}

func decodePoints(body []byte, earliest, latest time.Time) ([]telemetry.Position, error) {
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(zr, maxTripPoints+1))
	if len(raw) > maxTripPoints {
		return nil, errPointsTooLarge
	}
	if err != nil {
		return nil, err
	}
	// Whole reads are linear. Token and More scan a long run of spaces again for every read.
	// An empty struct takes no memory, so this counts the points before any is kept.
	var count []struct{}
	if err := json.Unmarshal(raw, &count); err != nil {
		return nil, err
	}
	if len(count) > telemetry.MaxRawPoints {
		return nil, errPointsTooLarge
	}
	points := make([]telemetry.Position, 0, len(count))
	if err := json.Unmarshal(raw, &points); err != nil {
		return nil, err
	}
	at := earliest.Truncate(time.Second)
	for _, p := range points {
		if len(p.Metadata) > maxPointMetadata {
			return nil, errPointsTooLarge
		}
		if p.Time.Before(at) || p.Time.After(latest) {
			return nil, errors.New("points out of order or outside the period")
		}
		at = p.Time
	}
	return points, nil
}
