package auth_test

import (
	"context"
	"errors"
	"testing"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/authctx"
)

func TestAllowed(t *testing.T) {
	priv, pub := keypair(t)
	sso, err := auth.NewSSO(pub)
	if err != nil {
		t.Fatal(err)
	}
	const key = "dispatch.incident.followUp"
	access := func(fms authctx.ProductAccess, tms *authctx.ProductAccess) authctx.Principal {
		a := map[authctx.Product]authctx.ProductAccess{authctx.ProductFMS: fms}
		if tms != nil {
			a[authctx.ProductTMS] = *tms
		}
		return authctx.Principal{UserID: "tms-user", FMSTenantID: 7, Access: a}
	}
	planner := func(perms ...string) *authctx.ProductAccess {
		return &authctx.ProductAccess{Role: "planner", Permissions: perms, Features: []string{"dispatch"}}
	}
	persona := authctx.ProductAccess{Role: "planner"}

	for name, c := range map[string]struct {
		p        authctx.Principal
		operator bool // Allowed(operator, key)
		admin    bool // Allowed(admin, key)
	}{
		"TMS persona without the key":            {access(persona, planner("order.read")), false, false},
		"TMS persona with the key":               {access(persona, planner(key)), true, true},
		"the company is not entitled to it":      {access(persona, &authctx.ProductAccess{Permissions: []string{key}}), false, false},
		"TMS admin role, everything granted":     {access(persona, &authctx.ProductAccess{GrantsAll: true, Features: []string{"dispatch"}}), true, true},
		"FMS operator":                           {access(authctx.ProductAccess{Role: "operator"}, nil), true, false},
		"FMS role of its own name, with a right": {access(authctx.ProductAccess{Role: "Dispatcher", Permissions: []string{"live.view"}}, nil), true, false},
		"FMS admin":                              {access(authctx.ProductAccess{Role: "Boss", GrantsAll: true}, nil), true, true},
		"Karlo staff":                            {authctx.Principal{UserID: "staff", IsPlatformStaff: true}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			claims, err := sso.Claims(issue(t, priv, c.p))
			if err != nil {
				t.Fatal(err)
			}
			ctx := auth.WithClaims(context.Background(), claims)
			if got := auth.Allowed(ctx, auth.RoleOperator, key); got != c.operator {
				t.Errorf("as operator: %v, want %v", got, c.operator)
			}
			if got := auth.Allowed(ctx, auth.RoleAdmin, key); got != c.admin {
				t.Errorf("as admin: %v, want %v", got, c.admin)
			}
		})
	}

	// Tokens FMS makes itself (console logins, API tokens) carry no fallback mark.
	own := auth.WithClaims(context.Background(), &auth.Claims{TenantID: 7, Role: auth.RoleOperator})
	if !auth.Allowed(own, auth.RoleOperator, key) || auth.Allowed(own, auth.RoleAdmin, key) {
		t.Error("an FMS operator token should pass operator and not admin")
	}
	if auth.Allowed(context.Background(), auth.RoleOperator, key) {
		t.Error("no claims should be refused")
	}
}

type namesFunc func(string) (string, error)

func (f namesFunc) UserName(_ context.Context, id string) (string, error) { return f(id) }

func TestCallerName(t *testing.T) {
	ctx := auth.WithClaims(context.Background(), &auth.Claims{PlatformUserID: "u1"})
	found := namesFunc(func(id string) (string, error) { return "Rina " + id, nil })
	down := namesFunc(func(string) (string, error) { return "", errors.New("unavailable") })
	if n := auth.CallerName(ctx, found); n == nil || *n != "Rina u1" {
		t.Errorf("name = %v", n)
	}
	local := auth.WithClaims(context.Background(), &auth.Claims{})
	if auth.CallerName(ctx, down) != nil || auth.CallerName(ctx, nil) != nil || auth.CallerName(local, found) != nil {
		t.Error("an unknown name must be nil")
	}
}
