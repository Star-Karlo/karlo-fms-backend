package dashcam

import (
	"errors"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/store"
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
	// ID is unique within one kind.
	ID int64 `json:"id"`
	// Kind: voice is a recorded message.
	Kind  string  `json:"kind" enums:"text,intercom,voice"`
	Text  *string `json:"text" extensions:"x-nullable"`
	Speak *bool   `json:"speak" extensions:"x-nullable"`
	At    string  `json:"at"`
	// Outcome: ok means that the camera platform accepted the command. Nothing
	// reports that the sound was played or heard. waiting, expired and unknown
	// are for a voice only: it expires when the camera stays offline, and it is
	// unknown while the telemetry service, which knows if it still waits, does
	// not answer.
	Outcome   string  `json:"outcome" enums:"ok,offline,failed,waiting,expired,unknown"`
	Error     *string `json:"error" extensions:"x-nullable"`
	ActorName *string `json:"actor_name" extensions:"x-nullable"`
}

// CommandList is the history of one camera.
type CommandList struct {
	Items []CommandDTO `json:"items"`
	Total int64        `json:"total"`
	// CommandsKnown is false when the telemetry service did not answer: the
	// texts and calls are then missing from items.
	CommandsKnown bool `json:"commands_known"`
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

// The telemetry service puts the calling key's name in front, e.g. "staging:".
var actorPattern = regexp.MustCompile(`(?s)(?:^|:)fms:(?:(.+) )?\(company (\d+), [^()]*\)$`)

// actorOf reads the company and the name back out of auth.TelemetryActor's
// result. Any other form has company 0, which no caller has.
func actorOf(actor string) (tenantID int64, name *string) {
	m := actorPattern.FindStringSubmatch(actor)
	if m == nil {
		return 0, nil
	}
	tenantID, _ = strconv.ParseInt(m[2], 10, 64)
	if m[1] != "" {
		name = &m[1]
	}
	return tenantID, name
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
	sent, offline, err := h.tel.DashcamSpeak(r.Context(), deviceID, auth.TelemetryActor(r.Context(), auth.EffectiveTenant(r), h.names), text)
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
	url, err := h.tel.DashcamIntercomURL(r.Context(), deviceID, auth.TelemetryActor(r.Context(), auth.EffectiveTenant(r), h.names))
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
//	@Description	Newest first. Recorded messages (`voice`) of the last 30 days; texts and calls from the camera's last 200 commands of any kind. Only those of the caller's company: a command whose company is not known is left out. `outcome` is ok when the camera accepted it. `actor_name` is null when the name was not known. When the telemetry service does not answer, `commands_known` is false and only the recorded messages are listed. Needs an FMS operator, or the TMS permission `dispatch.incident.read` or `dispatch.incident.followUp`.
//	@Tags			dashcams
//	@Security		BearerAuth
//	@Produce		json
//	@Param			id		path		int	true	"dashcam id"
//	@Param			limit	query		int	false	"how many (default 20, max 100)"
//	@Success		200		{object}	dashcam.CommandList
//	@Failure		403		{object}	map[string]string
//	@Failure		404		{object}	map[string]string
//	@Failure		500		{object}	map[string]string
//	@Router			/v1/dashcams/{id}/commands [get]
func (h *Handler) commands(w http.ResponseWriter, r *http.Request) {
	if !mayReadVoice(w, r) {
		return
	}
	deviceID, ok := h.camera(w, r)
	if !ok {
		return
	}
	limit := defaultCommands
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = min(v, maxCommands)
	}
	rows, err := h.tel.DashcamCommands(r.Context(), deviceID, commandRows)
	known := err == nil
	if !known {
		log.Printf("dashcam: history without texts and calls: %v", err)
	}
	tenant := auth.EffectiveTenant(r)
	items := []CommandDTO{}
	for _, c := range rows {
		if len(items) == limit {
			break
		}
		company, name := actorOf(c.Actor)
		if company != tenant {
			continue
		}
		d := CommandDTO{ID: c.ID, Kind: c.Kind, At: c.At, Outcome: c.Outcome, Error: c.Error, ActorName: name}
		switch c.Kind {
		case "text":
			d.Text, d.Speak = &c.Request.Content, &c.Request.Speak
		case "intercom":
		default:
			continue
		}
		items = append(items, d)
	}
	voices, err := h.voices(r, limit)
	if err != nil {
		internalError(w, err)
		return
	}
	for _, v := range voices {
		if !known && v.Outcome == "waiting" {
			v.Outcome = "unknown"
		}
		items = append(items, v)
	}
	slices.SortStableFunc(items, func(a, b CommandDTO) int { return parseTime(b.At).Compare(parseTime(a.At)) })
	items = items[:min(limit, len(items))]
	httpx.JSON(w, http.StatusOK, CommandList{Items: items, Total: int64(len(items)), CommandsKnown: known})
}

// voices are the newest recorded messages of the caller's company.
func (h *Handler) voices(r *http.Request, limit int) ([]CommandDTO, error) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	var out []CommandDTO
	err := db.Tx(r.Context(), h.pool, auth.EffectiveTenant(r), func(tx pgx.Tx) error {
		rows, err := store.New(tx).ListVoiceMessages(r.Context(), store.ListVoiceMessagesParams{DashcamID: id, MaxRows: int32(limit)})
		for _, m := range rows {
			out = append(out, CommandDTO{ID: m.ID, Kind: "voice", At: m.CreatedAt.Time.UTC().Format(time.RFC3339), Outcome: voiceOutcome(m.Status), ActorName: m.CreatedByName})
		}
		return err
	})
	return out, err
}

func voiceOutcome(status string) string {
	switch status {
	case "delivering", "playing":
		return "waiting"
	case "done":
		return "ok"
	}
	return status // failed, expired
}
