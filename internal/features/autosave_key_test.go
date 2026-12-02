package features

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/karlo/fms-backend/internal/auth"
)

func TestAutoSaveOn(t *testing.T) {
	cases := []struct {
		name    string
		tenant  int64
		admin   bool
		tenants []int64
		want    bool
	}{
		{"customer in the list", 1000, false, []int64{1, 1000}, true},
		{"customer not in the list", 2, false, []int64{1, 1000}, false},
		{"customer, empty list", 1, false, nil, false},
		{"admin, empty list", 0, true, nil, false},
		{"admin, non-empty list", 0, true, []int64{1000}, true},
		{"admin with a tenant not in the list", 5, true, []int64{1000}, true},
		{"tenant 0 non-admin never matches", 0, false, []int64{1000}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := autoSaveOn(tc.tenant, tc.admin, tc.tenants); got != tc.want {
				t.Errorf("autoSaveOn(%d, %v, %v) = %v, want %v", tc.tenant, tc.admin, tc.tenants, got, tc.want)
			}
		})
	}
}

// The shared-IAM branch of getMine is the one every real login takes; it needs
// no database, so the key is checked end to end through the handler.
func TestGetMineAddsAutoSaveKey(t *testing.T) {
	h := NewHandler(nil).WithAutosaveTenants([]int64{1000})
	cases := []struct {
		name   string
		claims *auth.Claims
		want   bool
	}{
		{"listed customer", &auth.Claims{TenantID: 1000, Role: auth.RoleAdmin, GrantsAll: true, Features: []string{"camera"}}, true},
		{"other customer", &auth.Claims{TenantID: 7, Role: auth.RoleAdmin, GrantsAll: true, Features: []string{"camera"}}, false},
		{"platform admin", &auth.Claims{Role: auth.RolePlatformAdmin, GrantsAll: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/me/features", nil)
			req = req.WithContext(auth.WithClaims(req.Context(), tc.claims))
			rec := httptest.NewRecorder()
			h.getMine(rec, req)

			var got map[string]bool
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v (body %s)", err, rec.Body)
			}
			v, ok := got[autoSaveKey]
			if !ok || v != tc.want {
				t.Errorf("%s = %v (present %v), want %v", autoSaveKey, v, ok, tc.want)
			}
			if got["camera"] != slices.Contains(tc.claims.Features, "camera") {
				t.Errorf("camera module changed: %v", got["camera"])
			}
		})
	}
}
