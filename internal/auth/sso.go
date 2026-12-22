package auth

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/karlo/fms-backend/internal/platform/authctx"
	"github.com/karlo/fms-backend/internal/platform/httpx"
)

// Single sign-on: accepting access tokens minted by authentication-api.karlo.id.
//
// THE DESIGN, because the obvious alternative is much worse.
//
// There are ~160 call sites reading auth.TenantID(ctx), auth.EffectiveTenant(r),
// auth.FromContext(ctx) and auth.RequireRole(...). Rewriting them to speak
// authctx.Principal would be a 160-file change landing in one commit, touching
// every handler in the service, with the tenant-isolation boundary in the
// middle of it. Nobody can review that, and RLS only protects the rows — a
// handler that reads the WRONG tenant id still gets a coherent, wrong answer.
//
// So the translation happens once, here. A verified Principal becomes the same
// *Claims the local login has always produced, and every call site downstream
// is unchanged and untouched. What moves is where Claims comes from, not what
// anything does with it.
//
// The two token formats run side by side deliberately. FMS keeps minting its
// own HS256 tokens until the frontend has moved, so a deploy of this code
// changes nothing on its own: an RS256 token from the auth service is accepted
// IF one arrives, and everything else carries on. That is what makes the
// cutover reversible — and reversible one client at a time rather than all at
// once.

// SSO verifies tokens from the shared IAM and adapts them to this service.
type SSO struct {
	verifier *authctx.Verifier
	// revoked, when set, rejects tokens the platform has revoked since issue
	// (logout in TMS, suspension, entitlement change). Nil = signature and
	// expiry only.
	revoked *authctx.Revocations
	// live, when set, replaces the token's FMS access (role, permissions,
	// features) with what the IAM computes NOW from the company's
	// entitlements — so a change on Company Access reaches the sidebar and
	// the module gates on the next request, not at the next token refresh
	// (15 min). One gRPC call per user per liveTTL; the token's own copy is
	// the fallback when the IAM cannot be reached.
	live    AccessResolver
	liveTTL time.Duration
	liveMu  sync.Mutex
	liveC   map[string]liveEntry // user id -> cached access
}

// AccessResolver answers with the live principal for a token the IAM issued.
type AccessResolver interface {
	ValidateToken(ctx context.Context, token string) (authctx.Principal, error)
}

type liveEntry struct {
	access authctx.ProductAccess
	until  time.Time
}

// WithRevocations attaches the platform revocation list.
func (s *SSO) WithRevocations(r *authctx.Revocations) *SSO { s.revoked = r; return s }

// WithLiveAccess makes Claims read the company's current FMS entitlement
// from the IAM (cached per user for ttl) rather than from the token.
func (s *SSO) WithLiveAccess(r AccessResolver, ttl time.Duration) *SSO {
	if r == nil {
		return s
	}
	s.live, s.liveTTL, s.liveC = r, ttl, map[string]liveEntry{}
	return s
}

// liveAccess returns the IAM's current FMS access for the token's user, or
// the token's own copy when the IAM is unreachable or answers without FMS.
func (s *SSO) liveAccess(token string, p authctx.Principal, fromToken authctx.ProductAccess) authctx.ProductAccess {
	if s.live == nil || p.UserID == "" {
		return fromToken
	}
	now := time.Now()
	s.liveMu.Lock()
	if e, ok := s.liveC[p.UserID]; ok && now.Before(e.until) {
		s.liveMu.Unlock()
		return e.access
	}
	s.liveMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lp, err := s.live.ValidateToken(ctx, token)
	if err != nil {
		log.Printf("sso: live access for %s unavailable, using the token's: %v", p.UserID, err)
		return fromToken
	}
	access, ok := lp.Access[authctx.ProductFMS]
	if !ok {
		return fromToken
	}
	s.liveMu.Lock()
	s.liveC[p.UserID] = liveEntry{access: access, until: now.Add(s.liveTTL)}
	// Keep the cache bounded to the users seen in the last window.
	if len(s.liveC) > 4096 {
		for id, e := range s.liveC {
			if now.After(e.until) {
				delete(s.liveC, id)
			}
		}
	}
	s.liveMu.Unlock()
	return access
}

// ErrRevoked is a verified token the platform has since revoked.
var ErrRevoked = errors.New("session revoked")

// NewSSO returns nil, nil when no public key is configured, which is the
// supported "not cut over yet" state rather than an error — a deployment that
// has not been pointed at the auth service must keep working.
func NewSSO(pemBytes []byte) (*SSO, error) {
	if len(pemBytes) == 0 {
		return nil, nil
	}
	v, err := authctx.NewVerifier(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("auth service public key: %w", err)
	}
	return &SSO{verifier: v}, nil
}

// ErrNotFMS is returned for a valid token belonging to somebody with no access
// to this product — a TMS-only account. It is a 403, not a 401: the credential
// is genuine, it just does not reach here, and telling the holder to log in
// again would send them round a loop that cannot succeed.
var ErrNotFMS = errors.New("this account has no FMS access")

// Claims translates a verified Principal into this service's claims.
func (s *SSO) Claims(token string) (*Claims, error) {
	p, iat, err := s.verifier.VerifyWithIssuedAt(token)
	if err != nil {
		return nil, err
	}
	if s.revoked.Revoked(p, iat) {
		return nil, ErrRevoked
	}

	// Platform staff administer across tenants and legitimately have no FMS
	// tenant of their own; everyone else needs the alias, because it is what
	// app.current_tenant is set to and every RLS policy compares against.
	if p.FMSTenantID == 0 && !p.IsPlatformStaff {
		return nil, ErrNotFMS
	}
	access, hasFMS := p.Access[authctx.ProductFMS]
	if !hasFMS && !p.IsPlatformStaff {
		return nil, ErrNotFMS
	}
	// What the company is entitled to right now, not at issue time.
	access = s.liveAccess(token, p, access)

	var tms *authctx.ProductAccess
	if a, ok := p.Access[authctx.ProductTMS]; ok {
		tms = &a
	}
	role, known := roleFor(p, access)

	return &Claims{
		TenantID:       p.FMSTenantID,
		Role:           role,
		PlatformUserID: p.UserID,
		TMS:            tms,
		FallbackRank:   !known && len(access.Permissions) == 0,
		// Email is not in the token. Nothing in this service authorises on it —
		// it is display and audit only — so it stays empty rather than being
		// fetched per request to fill a field nobody checks.
		Email: "",
		// The two-tier platform admin is gone: the shared IAM has one staff bit
		// by design, and only bootstrap creates staff. Root therefore tracks
		// staff exactly, which keeps IsRoot() answering the same question it
		// always did rather than silently always-false.
		IsRoot: p.IsPlatformStaff,
		// Both bigint aliases travel in the token, so nothing here translates an
		// identifier at runtime: FMSTenantID is what app.current_tenant is set
		// to, and FMSUserID is what this service's own rows are keyed by
		// (dashboard_layouts.user_id, api_tokens.created_by, report owners).
		// Zero for somebody with no row here — a Karlo employee, typically, who
		// administers across tenants and owns no such rows.
		RegisteredClaims: jwt.RegisteredClaims{Subject: strconv.FormatInt(p.FMSUserID, 10)},

		// The shared IAM's own resolution — role permissions unioned with any
		// per-person extras, intersected with the company's entitlement.
		//
		// Carried so the permission middleware and the feature list answer from
		// the token rather than from fms_app.roles and fms_app.tenant_features,
		// neither of which decides anything any more. Perms is a non-nil empty
		// slice when there are none, so "resolved to nothing" stays
		// distinguishable from "this is a locally minted token".
		Perms:     append([]string{}, access.Permissions...),
		GrantsAll: access.GrantsAll || p.IsPlatformStaff,
		Features:  append([]string{}, access.Features...),
	}, nil
}

// roleFor maps shared-IAM access onto this service's rank hierarchy.
//
// The ranks survive the migration because RequireRole guards 18 routes and the
// hierarchy is what they mean. What changes is where the rank comes from: a
// role that grants everything its company holds IS this service's `admin`, and
// a Karlo employee is platform_admin regardless of any company's roles.
//
// known is false when the role name means nothing here and the rank is only
// the floor.
func roleFor(p authctx.Principal, access authctx.ProductAccess) (role string, known bool) {
	switch {
	case p.IsPlatformStaff:
		return RolePlatformAdmin, true
	case access.GrantsAll:
		return RoleAdmin, true
	}
	// The shared IAM keeps each product's own vocabulary, so an imported role
	// still says operator/manager/admin. Anything unrecognised is the safe
	// floor rather than a guess — a role nobody mapped must not silently
	// out-rank one that was.
	if _, ok := roleRank[access.Role]; ok {
		return access.Role, true
	}
	return RoleOperator, false
}

// AuthenticatorWith verifies a Bearer token by either route and injects the
// resulting claims.
//
// An RS256 token from the shared IAM is tried first when SSO is configured, and
// a locally minted HS256 token still works. Both are checked because during the
// cutover both are in circulation — the web app may have moved while a mobile
// client or a saved integration has not.
func AuthenticatorWith(tm *TokenManager, sso *SSO, dir TenantResolver) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := r.Header.Get("Authorization")
			if !strings.HasPrefix(h, "Bearer ") {
				httpx.Error(w, http.StatusUnauthorized, "missing bearer token")
				return
			}
			raw := strings.TrimPrefix(h, "Bearer ")

			if sso != nil {
				switch claims, err := sso.Claims(raw); {
				case err == nil:
					claims, ok := actingFor(w, r, claims, dir)
					if !ok {
						return
					}
					next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), claims)))
					return
				case errors.Is(err, ErrRevoked):
					httpx.Error(w, http.StatusUnauthorized, "session revoked — sign in again")
					return
				case errors.Is(err, ErrNotFMS):
					// The token verified. Falling through to the local parser
					// would report "invalid or expired token", which sends the
					// holder to log in again and get the same answer.
					httpx.Error(w, http.StatusForbidden, ErrNotFMS.Error())
					return
				}
				// Anything else means this was not a token from the shared IAM
				// — wrong signing method, wrong key — so try the local one.
			}

			claims, err := tm.ParseAccess(raw)
			if err != nil {
				httpx.Error(w, http.StatusUnauthorized, "invalid or expired token")
				return
			}
			claims, ok := actingFor(w, r, claims, dir)
			if !ok {
				return
			}
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), claims)))
		})
	}
}

// ActingForHeader names the company a Karlo staff member is acting for.
//
// Absent means "myself", which is what every ordinary request sends.
const ActingForHeader = "X-Acting-For"

// TenantResolver maps a shared-IAM company UUID to this service's tenant id.
// An interface so the auth package does not depend on tenantdir, and so a test
// can supply a two-line fake instead of a live directory.
type TenantResolver interface {
	TenantForCompany(ctx context.Context, companyID string) (int64, bool)
}

// actingFor lets Karlo staff read one customer's data, and refuses everyone
// else. Returns false when it has already written the response.
//
// WHY THIS EXISTS. Platform staff legitimately have no FMS tenant of their own,
// so their token carries ftid 0 — and `app.current_tenant = 0` matches no row
// under RLS. Every per-tenant screen therefore answers an empty list. The
// cross-tenant endpoints (platform overview) work, which is what made this easy
// to miss: the admin dashboard looked fine while the vehicle list was blank.
//
// It used to work by accident. Karlo's company held fms_tenant_id = 1 only
// because Siba Surya's fleet was mislabelled as the platform's, so staff landed
// in a real customer's tenant by default. Fixing the ownership took that away
// and exposed the gap underneath — the feature had never existed.
//
// The authentication and master-data services have both honoured this header
// since acting-for was introduced, and the frontend already sends it
// (iam.actingFor / actingForCompany). fms-backend was the one service that
// ignored it, so a staff member could edit a client's catalogue and not see
// their trucks.
//
// REFUSED, NOT IGNORED, for a non-staff caller. Silently dropping the header
// would let a company send another company's id and quietly get its own data
// back — an answer that looks right and is about the wrong customer. And an
// UNKNOWN company is refused rather than falling back to the caller's own
// tenant, for the same reason.
func actingFor(w http.ResponseWriter, r *http.Request, c *Claims, dir TenantResolver) (*Claims, bool) {
	target := strings.TrimSpace(r.Header.Get(ActingForHeader))
	if target == "" {
		return c, true
	}
	if !c.IsRoot {
		httpx.Error(w, http.StatusForbidden, "only Karlo staff may act on another company's behalf")
		return nil, false
	}
	if dir == nil {
		httpx.Error(w, http.StatusServiceUnavailable,
			"acting for another company needs the authentication service, which is not configured")
		return nil, false
	}
	tenantID, ok := dir.TenantForCompany(r.Context(), target)
	if !ok {
		httpx.Error(w, http.StatusNotFound, "no FMS customer for that company")
		return nil, false
	}

	// Copied, not mutated: Claims comes from a cache in the SSO path, and
	// writing the acting tenant into it would leak one request's target into
	// every later request that reuses it.
	acting := *c
	acting.TenantID = tenantID
	return &acting, true
}

// UserFromToken renders the signed-in person in this service's shape, from a
// token this service has just verified.
//
// Used to fill the login response. The role is the one FMS's own middleware
// will enforce for the rest of the session, so what the browser shows and what
// the API allows come from the same place — rather than the browser guessing
// from a shape the auth service happens to return.
// PlatformUserID is the shared IAM's user id (uuid) inside a token, or ""
// for a token it cannot verify. It is the karlo_session marker value: stable
// across refreshes for one person, different for anyone else.
func (s *SSO) PlatformUserID(token string) string {
	if s == nil {
		return ""
	}
	p, err := s.verifier.Verify(token)
	if err != nil {
		return ""
	}
	return p.UserID
}

func (s *SSO) UserFromToken(token, email, fullName string) UserDTO {
	c, err := s.Claims(token)
	if err != nil {
		return UserDTO{Email: email}
	}
	id, _ := strconv.ParseInt(c.Subject, 10, 64)
	var name *string
	if fullName != "" {
		name = &fullName
	}
	return UserDTO{
		ID:       id,
		Email:    email,
		FullName: name,
		Role:     c.Role,
		Status:   "active",
		TenantID: c.TenantID,
		IsRoot:   c.IsRoot,
	}
}
