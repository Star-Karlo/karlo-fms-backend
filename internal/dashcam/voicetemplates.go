package dashcam

import (
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/alert"
	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/store"
)

// maxVoiceText is the longest message read aloud in the cab, in characters.
const maxVoiceText = 120

// VoiceText is a message to be read aloud in the cab.
type VoiceText struct {
	Text string `json:"text" minLength:"1" maxLength:"120"`
}

// VoiceTemplate is a message the company saved to send again.
type VoiceTemplate struct {
	ID            int64     `json:"id"`
	Text          string    `json:"text"`
	CreatedByName *string   `json:"created_by_name" extensions:"x-nullable"`
	CreatedAt     time.Time `json:"created_at"`
}

// VoiceRoutes mounts what talks to the driver in the cab. TMS planners use it
// without the console's dashcam permission, so each route checks its own.
func (h *Handler) VoiceRoutes(r chi.Router) {
	r.Get("/v1/dashcam-voice-templates", h.voiceTemplates)
	r.Post("/v1/dashcam-voice-templates", h.createVoiceTemplate)
	r.Delete("/v1/dashcam-voice-templates/{id}", h.deleteVoiceTemplate)
	r.Post("/v1/dashcams/{id}/speak", h.speak)
	r.Post("/v1/dashcams/{id}/voice", h.sendVoice)
	r.Get("/v1/dashcams/{id}/intercom", h.intercom)
	r.Get("/v1/dashcams/{id}/commands", h.commands)
}

// mayTalk answers 403 unless the caller may follow up an incident.
func mayTalk(w http.ResponseWriter, r *http.Request) bool {
	if auth.Allowed(r.Context(), auth.RoleOperator, alert.PermFollowUp) {
		return true
	}
	httpx.ErrorCode(w, http.StatusForbidden, "FORBIDDEN", "", "needs an FMS operator or the permission "+alert.PermFollowUp)
	return false
}

// mayReadVoice answers 403 unless the caller may see incidents or may talk to
// the driver. Whoever manages dashcams has an FMS role, so they pass too.
func mayReadVoice(w http.ResponseWriter, r *http.Request) bool {
	if auth.Allowed(r.Context(), auth.RoleOperator, "dispatch.incident.read") || auth.Allowed(r.Context(), auth.RoleOperator, alert.PermFollowUp) {
		return true
	}
	httpx.ErrorCode(w, http.StatusForbidden, "FORBIDDEN", "", "your role does not permit this")
	return false
}

// voiceText reads and trims the message, or answers 400 with the given code.
func voiceText(w http.ResponseWriter, r *http.Request, code string) (string, bool) {
	var req VoiceText
	err := httpx.DecodeJSON(r, &req)
	text := strings.TrimSpace(req.Text)
	if err != nil || text == "" || utf8.RuneCountInString(text) > maxVoiceText {
		httpx.ErrorCode(w, http.StatusBadRequest, code, "text", "text must be 1 to 120 characters")
		return "", false
	}
	return text, true
}

func internalError(w http.ResponseWriter, err error) {
	httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", err.Error())
}

// voiceTemplates godoc
//
//	@Summary		The company's voice message templates
//	@Description	Needs an FMS operator, or the TMS permission `dispatch.incident.read` or `dispatch.incident.followUp`.
//	@Tags			dashcams
//	@Security		BearerAuth
//	@Produce		json
//	@Success		200	{object}	httpx.List[dashcam.VoiceTemplate]
//	@Failure		403	{object}	map[string]string
//	@Failure		500	{object}	map[string]string
//	@Router			/v1/dashcam-voice-templates [get]
func (h *Handler) voiceTemplates(w http.ResponseWriter, r *http.Request) {
	if !mayReadVoice(w, r) {
		return
	}
	items := []VoiceTemplate{}
	if err := db.Tx(r.Context(), h.pool, auth.EffectiveTenant(r), func(tx pgx.Tx) error {
		rows, err := store.New(tx).ListVoiceTemplates(r.Context())
		for _, t := range rows {
			items = append(items, VoiceTemplate{ID: t.ID, Text: t.Text, CreatedByName: t.CreatedByName, CreatedAt: t.CreatedAt.Time})
		}
		return err
	}); err != nil {
		internalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, httpx.List[VoiceTemplate]{Items: items, Total: int64(len(items))})
}

// createVoiceTemplate godoc
//
//	@Summary		Save a voice message template
//	@Description	Trimmed, 1 to 120 characters, unique in the company ignoring case. Needs an FMS operator, or the TMS permission `dispatch.incident.followUp`.
//	@Tags			dashcams
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		dashcam.VoiceText	true	"the message"
//	@Success		201		{object}	dashcam.VoiceTemplate
//	@Failure		400		{object}	map[string]string
//	@Failure		403		{object}	map[string]string
//	@Failure		409		{object}	map[string]string
//	@Failure		500		{object}	map[string]string
//	@Router			/v1/dashcam-voice-templates [post]
func (h *Handler) createVoiceTemplate(w http.ResponseWriter, r *http.Request) {
	if !mayTalk(w, r) {
		return
	}
	text, ok := voiceText(w, r, "TEMPLATE_INVALID")
	if !ok {
		return
	}
	p := store.CreateVoiceTemplateParams{TenantID: auth.EffectiveTenant(r), Text: text, CreatedByName: auth.CallerName(r.Context(), h.names)}
	if id := auth.UserID(r.Context()); id != 0 {
		p.CreatedBy = &id
	}
	var t store.CreateVoiceTemplateRow
	err := db.Tx(r.Context(), h.pool, p.TenantID, func(tx pgx.Tx) (err error) {
		t, err = store.New(tx).CreateVoiceTemplate(r.Context(), p)
		return err
	})
	if err != nil && strings.Contains(err.Error(), "uq_dashcam_voice_templates_text") {
		httpx.ErrorCode(w, http.StatusConflict, "TEMPLATE_DUPLICATE", "text", "the company already has this template")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, VoiceTemplate{ID: t.ID, Text: t.Text, CreatedByName: t.CreatedByName, CreatedAt: t.CreatedAt.Time})
}

// deleteVoiceTemplate godoc
//
//	@Summary		Delete a voice message template
//	@Description	Needs an FMS operator, or the TMS permission `dispatch.incident.followUp`.
//	@Tags			dashcams
//	@Security		BearerAuth
//	@Param			id	path	int	true	"template id"
//	@Success		204
//	@Failure		403	{object}	map[string]string
//	@Failure		404	{object}	map[string]string
//	@Failure		500	{object}	map[string]string
//	@Router			/v1/dashcam-voice-templates/{id} [delete]
func (h *Handler) deleteVoiceTemplate(w http.ResponseWriter, r *http.Request) {
	if !mayTalk(w, r) {
		return
	}
	var deleted int64
	// An id that is no number is 0, which no template has.
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err := db.Tx(r.Context(), h.pool, auth.EffectiveTenant(r), func(tx pgx.Tx) (err error) {
		deleted, err = store.New(tx).DeleteVoiceTemplate(r.Context(), id)
		return err
	}); err != nil {
		internalError(w, err)
		return
	}
	if deleted == 0 {
		httpx.ErrorCode(w, http.StatusNotFound, "TEMPLATE_NOT_FOUND", "", "template not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
