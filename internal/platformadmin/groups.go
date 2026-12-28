package platformadmin

import (
	"log"
	"net/http"
	"slices"
	"strconv"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
)

// WithMasterDataClient supplies the gRPC reads the groups backfill compares with.
func (h *Handler) WithMasterDataClient(md *mdclient.Client) *Handler { h.mdRead = md; return h }

// groupsBackfill godoc
//
//	@Summary		Copy FMS fleet groups and memberships to master data (platform admin)
//	@Description	Creates each fleet group master data lacks (or links the one with the same name) and sets the group of every linked vehicle that has none there. A vehicle in another group there is listed and left alone. Without apply=true it is a preview: nothing is written, and the answer says what would be. Safe to run again. Review it, then run it, before switching GROUPSYNC_MEMBERSHIP on.
//	@Tags			platform
//	@Security		BearerAuth
//	@Produce		json
//	@Param			account_id	query		int		false	"one account only; every account when left out"
//	@Param			apply		query		bool	false	"true writes; anything else is a preview"
//	@Success		200			{object}	platformadmin.GroupsBackfillResult
//	@Failure		400			{object}	map[string]string	"invalid account_id"
//	@Failure		404			{object}	map[string]string	"no such account"
//	@Failure		503			{object}	map[string]string	"master data not configured"
//	@Router			/v1/platform/groups-backfill [post]
func (h *Handler) groupsBackfill(w http.ResponseWriter, r *http.Request) {
	if h.md == nil || h.mdRead == nil || h.dir == nil {
		httpx.Error(w, http.StatusServiceUnavailable, "master data is not configured")
		return
	}
	tenants, err := h.tenantList(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "list accounts failed")
		return
	}
	if v := r.URL.Query().Get("account_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid account_id")
			return
		}
		tenants = slices.DeleteFunc(tenants, func(t tenantRef) bool { return t.id != id })
		if len(tenants) == 0 {
			httpx.Error(w, http.StatusNotFound, "no such account")
			return
		}
	}
	svc := groupsBackfiller{pool: h.pool, md: h.md, read: h.mdRead, dir: h.dir}
	res := svc.run(r.Context(), tenants, r.Header.Get("Authorization"), r.URL.Query().Get("apply") == "true")
	log.Printf("groups backfill by user %d: applied %v, %+v", auth.UserID(r.Context()), res.Applied, res.GroupsBackfillCounts)
	httpx.JSON(w, http.StatusOK, res)
}
