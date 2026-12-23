package auth

import (
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/karlo/fms-backend/internal/platform/httpx"
)

// ServiceToken lets through a request whose bearer token is one of accepted:
// the platform service tokens other Karlo services present. An empty list lets
// nothing through.
func ServiceToken(accepted []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			for _, t := range accepted {
				if got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(t)) == 1 {
					next.ServeHTTP(w, r)
					return
				}
			}
			httpx.Error(w, http.StatusUnauthorized, "missing or unknown service token")
		})
	}
}
