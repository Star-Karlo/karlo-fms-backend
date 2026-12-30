//go:build integration

package liveview

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

func TestSlowReadStatusIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "slow read")
	id := truck(t, pool, tid, 1, "active", true)
	dbtest.Exec(t, pool, tid, `UPDATE vehicles SET hull_no = 'H1' WHERE id = $1`, id)
	tel := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer tel.Close()
	h := NewHandler(NewService(pool, telemetry.NewClient(tel.URL, "", 5*time.Second).WithHotDays(10000)))
	r := chi.NewRouter()
	h.Routes(r)
	h.IntegrationRoutes(r)

	byID, byPlate := fmt.Sprintf("/v1/vehicles/%d", id), fmt.Sprintf("/v1/vehicles/by-plate/B%d1T", tid)
	for path, want := range map[string]int{
		byID + "/fuel-trip":                http.StatusGatewayTimeout,
		byID + "/behavior":                 http.StatusGatewayTimeout,
		byID + "/history":                  http.StatusGatewayTimeout,
		byPlate + "/fuel-trip":             http.StatusBadGateway,
		byPlate + "/behavior":              http.StatusBadGateway,
		byPlate + "/history":               http.StatusBadGateway,
		"/v1/vehicles/by-hull/H1/behavior": http.StatusBadGateway,
	} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		req := httptest.NewRequest(http.MethodGet, path+"?from=2026-12-01T00:00:00Z&to=2026-12-01T03:00:00Z", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(auth.WithClaims(ctx, &auth.Claims{TenantID: tid, Role: auth.RoleOperator})))
		cancel()
		if w.Code != want {
			t.Errorf("%s: %d %s, want %d", path, w.Code, w.Body, want)
		}
	}
}
