package trackinglink

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/liveview"
	"github.com/karlo/fms-backend/internal/platform/conv"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
)

const maxUnlockBody = 1 << 10

// Handler exposes tracking-link endpoints (authenticated CRUD + a public view).
type Handler struct {
	svc      *Service
	tenantOf func(context.Context) int64
}

// NewHandler builds the handler.
func NewHandler(pool *db.Pool, live *liveview.Service) *Handler {
	return &Handler{svc: newService(&pgStore{pool: pool}, live), tenantOf: auth.TenantID}
}

// Routes mounts the authenticated CRUD endpoints.
func (h *Handler) Routes(r chi.Router) {
	r.Get("/v1/tracking-links", h.list)
	r.Get("/v1/tracking-links/{id}", h.get)
	r.Get("/v1/tracking-links/{id}/access-log", h.accessLog)
	r.Post("/v1/tracking-links", h.create)
	r.Put("/v1/tracking-links/{id}", h.update)
	r.Delete("/v1/tracking-links/{id}", h.del)
}

// PublicRoutes mounts the unauthenticated share view.
func (h *Handler) PublicRoutes(r chi.Router) {
	r.Get("/public/track/{token}", h.public)
}

// UnlockRoutes mounts the unauthenticated code check, which takes a stricter rate limit.
func (h *Handler) UnlockRoutes(r chi.Router) {
	r.Post("/public/track/{token}/unlock", h.unlock)
}

func id64(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id, err == nil
}

func cookieName(linkID int64) string { return "fms_track_" + strconv.FormatInt(linkID, 10) }

// fail writes the error envelope for a service error. Unknown errors are logged
// and answered without their text, which may carry database detail.
func fail(w http.ResponseWriter, err error) {
	var ve *validationError
	var wrong *wrongCodeError
	var locked *lockedError
	switch {
	case errors.As(err, &ve):
		httpx.Error(w, http.StatusBadRequest, ve.msg)
	case errors.As(err, &wrong):
		httpx.JSON(w, http.StatusUnauthorized, map[string]any{"error": err.Error(), "attempts_left": wrong.attemptsLeft})
	case errors.As(err, &locked):
		httpx.JSON(w, http.StatusTooManyRequests, map[string]any{"error": err.Error(), "retry_after": locked.retryAfter, "attempts_left": 0})
	case errors.Is(err, errCodeRequired):
		httpx.JSON(w, http.StatusUnauthorized, map[string]any{"error": err.Error(), "code_required": true})
	case errors.Is(err, errNotFound):
		httpx.Error(w, http.StatusNotFound, "not found")
	case errors.Is(err, errGone):
		httpx.Error(w, http.StatusGone, err.Error())
	case errors.Is(err, errNoCode):
		httpx.Error(w, http.StatusBadRequest, err.Error())
	default:
		log.Printf("trackinglink: %v", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}

// list godoc
//
//	@Summary	List tracking links
//	@Tags		tracking-links
//	@Security	BearerAuth
//	@Produce	json
//	@Success	200	{object}	httpx.List[trackinglink.DTO]
//	@Router		/v1/tracking-links [get]
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	p := httpx.ParseList(r)
	items, total, err := h.svc.List(r.Context(), h.tenantOf(r.Context()), conv.StrPtr(p.Q), p.Limit, p.Offset)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, httpx.List[DTO]{Items: items, Total: total})
}

// get godoc
//
//	@Summary	Get a tracking link
//	@Tags		tracking-links
//	@Security	BearerAuth
//	@Produce	json
//	@Param		id	path		int	true	"id"
//	@Success	200	{object}	trackinglink.DTO
//	@Failure	404	{object}	map[string]string
//	@Router		/v1/tracking-links/{id} [get]
func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := id64(r)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "invalid id")
		return
	}
	dto, err := h.svc.Get(r.Context(), h.tenantOf(r.Context()), id)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, dto)
}

// create godoc
//
//	@Summary		Create a tracking link
//	@Description	Generates the token and a 6-character access code. Needs a name and 1 to 50 vehicles.
//	@Tags			tracking-links
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			body	body		trackinglink.WriteRequest	true	"link"
//	@Success		201		{object}	trackinglink.DTO
//	@Failure		400		{object}	map[string]string
//	@Router			/v1/tracking-links [post]
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var req WriteRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid body")
		return
	}
	dto, err := h.svc.Create(r.Context(), h.tenantOf(r.Context()), req)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, dto)
}

// update godoc
//
//	@Summary		Update a tracking link
//	@Description	The token and access code never change. With no duration and no expires_at the expiry is kept; with no vehicle_ids the vehicles are kept, and an empty list is refused. An empty note clears it.
//	@Tags			tracking-links
//	@Security		BearerAuth
//	@Accept			json
//	@Produce		json
//	@Param			id		path		int							true	"id"
//	@Param			body	body		trackinglink.WriteRequest	true	"link"
//	@Success		200		{object}	trackinglink.DTO
//	@Failure		400		{object}	map[string]string
//	@Failure		404		{object}	map[string]string
//	@Router			/v1/tracking-links/{id} [put]
func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	id, ok := id64(r)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "invalid id")
		return
	}
	var req WriteRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid body")
		return
	}
	dto, err := h.svc.Update(r.Context(), h.tenantOf(r.Context()), id, req)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, dto)
}

// del godoc
//
//	@Summary	Delete a tracking link
//	@Tags		tracking-links
//	@Security	BearerAuth
//	@Param		id	path	int	true	"id"
//	@Success	204
//	@Router		/v1/tracking-links/{id} [delete]
func (h *Handler) del(w http.ResponseWriter, r *http.Request) {
	id, ok := id64(r)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := h.svc.Delete(r.Context(), h.tenantOf(r.Context()), id); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// accessLog godoc
//
//	@Summary		Access log of a tracking link
//	@Description	The newest 500 attempts to open the link with its code; the totals count every entry.
//	@Tags			tracking-links
//	@Security		BearerAuth
//	@Produce		json
//	@Param			id	path		int	true	"id"
//	@Success		200	{object}	trackinglink.AccessLog
//	@Failure		404	{object}	map[string]string
//	@Router			/v1/tracking-links/{id}/access-log [get]
func (h *Handler) accessLog(w http.ResponseWriter, r *http.Request) {
	id, ok := id64(r)
	if !ok {
		httpx.Error(w, http.StatusBadRequest, "invalid id")
		return
	}
	out, err := h.svc.AccessLog(r.Context(), h.tenantOf(r.Context()), id)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

// UnlockRequest is the access-code body.
type UnlockRequest struct {
	Code string `json:"code"`
}

// UnlockResponse is returned with the session cookie.
type UnlockResponse struct {
	ExpiresAt time.Time `json:"expires_at"`
}

// unlock godoc
//
//	@Summary		Enter the access code of a shared tracking link (no auth)
//	@Description	The right code sets an HttpOnly session cookie for 8 hours or until the link expires. The 3rd wrong try blocks this IP on this link for 15 minutes.
//	@Tags			tracking-links
//	@Accept			json
//	@Produce		json
//	@Param			token	path		string						true	"link token"
//	@Param			body	body		trackinglink.UnlockRequest	true	"code"
//	@Success		200		{object}	trackinglink.UnlockResponse
//	@Failure		400		{object}	map[string]string
//	@Failure		401		{object}	map[string]any	"wrong code: error, attempts_left"
//	@Failure		404		{object}	map[string]string
//	@Failure		410		{object}	map[string]string
//	@Failure		429		{object}	map[string]any	"blocked: error, retry_after (seconds), attempts_left"
//	@Router			/public/track/{token}/unlock [post]
func (h *Handler) unlock(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUnlockBody)
	var req UnlockRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid body")
		return
	}
	u, err := h.svc.Unlock(r.Context(), chi.URLParam(r, "token"), req.Code, httpx.ClientIP(r), r.UserAgent())
	if err != nil {
		fail(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName(u.LinkID), Value: u.Token, Path: "/",
		Expires: u.ExpiresAt, MaxAge: int(u.ExpiresAt.Sub(h.svc.now()) / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	httpx.JSON(w, http.StatusOK, UnlockResponse{ExpiresAt: u.ExpiresAt})
}

// public godoc
//
//	@Summary		Public live view for a shared tracking link (no auth)
//	@Description	A link with an access code needs the session cookie set by unlock, else 401 with code_required.
//	@Tags			tracking-links
//	@Produce		json
//	@Param			token	path		string	true	"link token"
//	@Success		200		{object}	trackinglink.PublicResponse
//	@Failure		401		{object}	map[string]any	"error, code_required"
//	@Failure		404		{object}	map[string]string
//	@Failure		410		{object}	map[string]string
//	@Router			/public/track/{token} [get]
func (h *Handler) public(w http.ResponseWriter, r *http.Request) {
	session := func(linkID int64) string {
		c, err := r.Cookie(cookieName(linkID))
		if err != nil {
			return ""
		}
		return c.Value
	}
	resp, err := h.svc.Public(r.Context(), chi.URLParam(r, "token"), session)
	if err != nil {
		fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}
