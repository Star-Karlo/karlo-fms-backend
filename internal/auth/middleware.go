package auth

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/karlo/fms-backend/internal/platform/httpx"
)

type ctxKey struct{}

// WithClaims returns a copy of ctx carrying the authenticated claims.
func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, ctxKey{}, c)
}

// FromContext extracts the authenticated claims, if present.
func FromContext(ctx context.Context) (*Claims, bool) {
	c, ok := ctx.Value(ctxKey{}).(*Claims)
	return c, ok
}

// UserID returns the authenticated user id (0 if unauthenticated).
func UserID(ctx context.Context) int64 {
	if c, ok := FromContext(ctx); ok {
		if id, err := strconv.ParseInt(c.Subject, 10, 64); err == nil {
			return id
		}
	}
	return 0
}

// IsRoot reports whether the caller is a root platform_admin ("the platform
// admin admin") — the only tier that may manage other platform_admin accounts.
func IsRoot(ctx context.Context) bool {
	if c, ok := FromContext(ctx); ok {
		return c.IsRoot && c.Role == RolePlatformAdmin
	}
	return false
}

// TenantID returns the authenticated tenant id (0 if unauthenticated).
func TenantID(ctx context.Context) int64 {
	if c, ok := FromContext(ctx); ok {
		return c.TenantID
	}
	return 0
}

// EffectiveTenant is the tenant a request operates on. Normally the caller's own
// tenant — but a platform_admin may target ANOTHER account by passing
// ?account_id=N (carried from the cross-tenant lists). Ignored for everyone else,
// so a normal user can never reach outside their own tenant. RLS still applies to
// whatever tenant this returns, so a bad id simply sees nothing.
func EffectiveTenant(r *http.Request) int64 {
	tid := TenantID(r.Context())
	v := r.URL.Query().Get("account_id")
	if v == "" {
		return tid
	}
	c, ok := FromContext(r.Context())
	if !ok || c.Role != RolePlatformAdmin {
		return tid
	}
	if aid, err := strconv.ParseInt(v, 10, 64); err == nil && aid > 0 {
		return aid
	}
	return tid
}

// Allowed reports whether the caller has an FMS role at minRole or above, or
// holds the TMS permission tmsKey.
func Allowed(ctx context.Context, minRole, tmsKey string) bool {
	c, ok := FromContext(ctx)
	if !ok {
		return false
	}
	return (!c.FallbackRank && AtLeast(c.Role, minRole)) || c.HasTMSPerm(tmsKey)
}

// Names looks up a person's display name in the shared IAM.
type Names interface {
	UserName(ctx context.Context, platformUserID string) (string, error)
}

const nameTimeout = 2 * time.Second

// CallerName is the caller's display name, to be stored beside what they
// change. Nil when it cannot be known: names is not configured, the token was
// minted locally, or the shared IAM did not answer. A write never fails for it.
func CallerName(ctx context.Context, names Names) *string {
	c, ok := FromContext(ctx)
	if !ok || names == nil || c.PlatformUserID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, nameTimeout)
	defer cancel()
	name, err := names.UserName(ctx, c.PlatformUserID)
	if err != nil {
		log.Printf("auth: name of user %s unavailable, stored empty: %v", c.PlatformUserID, err)
		return nil
	}
	if name == "" {
		return nil
	}
	return &name
}

// maxActorName leaves room for the prefix and the id in the 200 bytes the
// telemetry service takes.
const maxActorName = 120

// TelemetryActor names the caller in the telemetry service's command log. The
// name goes with it because a TMS user has no FMS user to look up when the log
// is read, and the company because several can link one camera.
func TelemetryActor(ctx context.Context, tenantID int64, names Names) string {
	id := strconv.FormatInt(UserID(ctx), 10)
	if c, ok := FromContext(ctx); ok && c.PlatformUserID != "" {
		id = c.PlatformUserID
	}
	who := fmt.Sprintf("(company %d, %s)", tenantID, id)
	name := CallerName(ctx, names)
	if name == nil {
		return "fms:" + who
	}
	n := *name
	if len(n) > maxActorName {
		n = strings.ToValidUTF8(n[:maxActorName], "")
	}
	return "fms:" + n + " " + who
}

// RequireRole rejects requests whose user does not meet the minimum role.
func RequireRole(min string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, ok := FromContext(r.Context())
			if !ok {
				httpx.Error(w, http.StatusUnauthorized, "unauthenticated")
				return
			}
			if !AtLeast(c.Role, min) {
				httpx.Error(w, http.StatusForbidden, "insufficient role")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
