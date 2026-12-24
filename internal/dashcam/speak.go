package dashcam

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
)

// WithNames names the person behind a message in the camera's history.
func (h *Handler) WithNames(n auth.Names) *Handler { h.names = n; return h }

// SpeakResult says whether the camera took the message.
type SpeakResult struct {
	Sent bool `json:"sent"`
	// Offline: the camera was offline, so nothing was sent or queued.
	Offline bool `json:"offline"`
	// CommandID is the message's id in the history; nil because the telemetry
	// service does not return it.
	CommandID *int64 `json:"command_id" extensions:"x-nullable"`
}

// IntercomURL is the page of a live call.
type IntercomURL struct {
	URL string `json:"url"`
}

// CommandDTO is one voice message or call sent to a camera.
type CommandDTO struct {
	ID        int64   `json:"id"`
	Kind      string  `json:"kind" enums:"text,intercom"`
	Text      *string `json:"text" extensions:"x-nullable"`
	Speak     *bool   `json:"speak" extensions:"x-nullable"`
	At        string  `json:"at"`
	Outcome   string  `json:"outcome" enums:"ok,offline,failed"`
	Error     *string `json:"error" extensions:"x-nullable"`
	ActorName *string `json:"actor_name" extensions:"x-nullable"`
}

// camera returns the platform id of the caller's own dashcam. It is resolve with
// the error codes the TMS screens choose their message by.
func (h *Handler) camera(w http.ResponseWriter, r *http.Request) (string, bool) {
	var deviceID string
	// An id that is no number is 0, which no dashcam has.
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	err := db.Tx(r.Context(), h.pool, auth.EffectiveTenant(r), func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), `SELECT vss_device_id FROM dashcams WHERE id = $1`, id).Scan(&deviceID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.ErrorCode(w, http.StatusNotFound, "DASHCAM_NOT_FOUND", "", "dashcam not found")
		return "", false
	}
	if err != nil {
		internalError(w, err)
		return "", false
	}
	return deviceID, true
}

func telemetryError(w http.ResponseWriter, err error) {
	log.Printf("dashcam: telemetry call: %v", err)
	httpx.ErrorCode(w, http.StatusBadGateway, "TELEMETRY_UNAVAILABLE", "", "camera platform unreachable")
}

// maxActorName leaves room for the prefix and the id in the 200 bytes the
// telemetry service takes.
const maxActorName = 150

// actor names the caller in the telemetry service's command log. The name goes
// with it because a TMS user has no FMS user to look up when the log is read.
func (h *Handler) actor(ctx context.Context) string {
	id := strconv.FormatInt(auth.UserID(ctx), 10)
	if c, ok := auth.FromContext(ctx); ok && c.PlatformUserID != "" {
		id = c.PlatformUserID
	}
	name := auth.CallerName(ctx, h.names)
	if name == nil {
		return fmt.Sprintf("fms:(%s)", id)
	}
	n := *name
	if len(n) > maxActorName {
		n = strings.ToValidUTF8(n[:maxActorName], "")
	}
	return fmt.Sprintf("fms:%s (%s)", n, id)
}

// The telemetry service puts the calling key's name in front, e.g. "staging:".
var actorPattern = regexp.MustCompile(`(?:^|:)fms:(.+) \([^()]*\)$`)

// actorName reads the name back out of actor's result, nil for any other form.
func actorName(actor string) *string {
	if m := actorPattern.FindStringSubmatch(actor); m != nil {
		return &m[1]
	}
	return nil
}

// speak godoc
//
//	@Summary		Have a dashcam read a text aloud in the cab now
//	@Description	Trimmed, 1 to 120 characters. An offline camera gets nothing and nothing is queued: `sent` is false and `offline` true. Needs an FMS operator, or the TMS permission `dispatch.incident.followUp`.
//	@Tags			dashcams
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			id		path		int					true	"dashcam id"
//	@Param			body	body		dashcam.VoiceText	true	"the message"
//	@Success		200		{object}	dashcam.SpeakResult
//	@Failure		400		{object}	map[string]string
//	@Failure		403		{object}	map[string]string
//	@Failure		404		{object}	map[string]string
//	@Failure		500		{object}	map[string]string
//	@Failure		502		{object}	map[string]string
//	@Router			/v1/dashcams/{id}/speak [post]
func (h *Handler) speak(w http.ResponseWriter, r *http.Request) {
	if !mayTalk(w, r) {
		return
	}
	text, ok := voiceText(w, r, "SPEAK_INVALID")
	if !ok {
		return
	}
	deviceID, ok := h.camera(w, r)
	if !ok {
		return
	}
	sent, offline, err := h.tel.DashcamSpeak(r.Context(), deviceID, h.actor(r.Context()), text)
	if err != nil {
		telemetryError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, SpeakResult{Sent: sent, Offline: offline})
}

// intercom godoc
//
//	@Summary		Page of a live call with the driver
//	@Description	Open it at once in a frame that allows the microphone, and do not store it: the page starts the call as it loads. One talker per camera at a time. Needs an FMS operator, or the TMS permission `dispatch.incident.followUp`.
//	@Tags			dashcams
//	@Security		BearerAuth
//	@Produce		json
//	@Param			id	path		int	true	"dashcam id"
//	@Success		200	{object}	dashcam.IntercomURL
//	@Failure		403	{object}	map[string]string
//	@Failure		404	{object}	map[string]string
//	@Failure		500	{object}	map[string]string
//	@Failure		502	{object}	map[string]string
//	@Router			/v1/dashcams/{id}/intercom [get]
func (h *Handler) intercom(w http.ResponseWriter, r *http.Request) {
	if !mayTalk(w, r) {
		return
	}
	deviceID, ok := h.camera(w, r)
	if !ok {
		return
	}
	url, err := h.tel.DashcamIntercomURL(r.Context(), deviceID, h.actor(r.Context()))
	if err != nil {
		telemetryError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, IntercomURL{URL: url})
}

const (
	defaultCommands = 20
	maxCommands     = 100
	// commandRows is read from the telemetry service's log, which also holds
	// settings and cannot be filtered by kind.
	commandRows = 200
)

// commands godoc
//
//	@Summary		Voice messages and calls sent to a dashcam
//	@Description	Newest first, taken from the camera's last 200 commands of any kind. `outcome` is ok when the camera accepted it. `actor_name` is null for a command that was not sent from FMS or TMS.
//	@Tags			dashcams
//	@Security		BearerAuth
//	@Produce		json
//	@Param			id		path		int	true	"dashcam id"
//	@Param			limit	query		int	false	"how many (default 20, max 100)"
//	@Success		200		{object}	httpx.List[dashcam.CommandDTO]
//	@Failure		404		{object}	map[string]string
//	@Failure		500		{object}	map[string]string
//	@Failure		502		{object}	map[string]string
//	@Router			/v1/dashcams/{id}/commands [get]
func (h *Handler) commands(w http.ResponseWriter, r *http.Request) {
	deviceID, ok := h.camera(w, r)
	if !ok {
		return
	}
	limit := defaultCommands
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = min(v, maxCommands)
	}
	rows, err := h.tel.DashcamCommands(r.Context(), deviceID, commandRows)
	if err != nil {
		telemetryError(w, err)
		return
	}
	items := []CommandDTO{}
	for _, c := range rows {
		if len(items) == limit {
			break
		}
		d := CommandDTO{ID: c.ID, Kind: c.Kind, At: c.At, Outcome: c.Outcome, Error: c.Error, ActorName: actorName(c.Actor)}
		switch c.Kind {
		case "text":
			d.Text, d.Speak = &c.Request.Content, &c.Request.Speak
		case "intercom":
		default:
			continue
		}
		items = append(items, d)
	}
	httpx.JSON(w, http.StatusOK, httpx.List[CommandDTO]{Items: items, Total: int64(len(items))})
}
