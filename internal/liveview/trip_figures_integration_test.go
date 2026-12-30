//go:build integration

package liveview

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// The answers of fuel-trip, behavior and history, and what they ask telemetry
// for, are compared with the saved ones. TRIP_FIGURES_UPDATE=1 saves them again.
func TestTripFiguresIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "trip figures")
	id := truck(t, pool, tid, 1, "active", true)
	imei, plate := fmt.Sprintf("TEST-%d-1", tid), fmt.Sprintf("B %d 1 T", tid)
	t.Cleanup(func() { dbtest.Exec(t, pool, tid, `DELETE FROM geofences WHERE tenant_id = $1`, tid) })
	dbtest.Exec(t, pool, tid, `INSERT INTO geofences (tenant_id, name, center, radius_m)
		VALUES ($1, $2, ST_SetSRID(ST_MakePoint($3, $4), 4326)::geography, 200)`, tid, tripDepot.Name, tripDepot.Lon, tripDepot.Lat)

	dailyCache = &dailyStatsCache{} // it holds the days of the previous run

	var points []telemetry.Position
	var reads []string
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, _ := url.QueryUnescape(r.URL.RawQuery)
		reads = append(reads, strings.ReplaceAll(r.URL.Path, imei, "IMEI")+"?"+query)
		if strings.HasPrefix(r.URL.Path, "/v1/stats/daily") {
			_ = json.NewEncoder(w).Encode([]telemetry.VehicleDay{{IMEI: imei, DistanceKm: 512.34, MaxSpeed: ptrF(91)}})
			return
		}
		from, _ := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		to, _ := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
		page := []telemetry.Position{}
		for _, p := range points {
			if !p.Time.Before(from) && !p.Time.After(to) {
				page = append(page, p)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"points": page})
	}))
	defer tel.Close()
	h := NewHandler(NewService(pool, telemetry.NewClient(tel.URL, "", 5*time.Second).WithHotDays(10000)))
	r := chi.NewRouter()
	h.Routes(r)

	got := map[string]tripFigures{}
	for _, c := range tripCases(t) {
		dbtest.Exec(t, pool, tid, `UPDATE vehicles SET fuel_tank_liters = $2, fuel_ratio_kmpl = $3 WHERE id = $1`, id, c.tank, c.ratio)
		points, reads = c.points, nil
		get := func(route string) []byte {
			q := url.Values{"from": {c.from.Format(time.RFC3339)}, "to": {c.to.Format(time.RFC3339)},
				"limit": {fmt.Sprint(tripLimit)}, "idle_threshold": {fmt.Sprint(tripIdleMin)}}
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/vehicles/%d/%s?%s", id, route, q.Encode()), nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tid, Role: auth.RoleOperator})))
			if w.Code != http.StatusOK {
				t.Fatalf("%s, %s: %d %s", c.name, route, w.Code, w.Body)
			}
			return []byte(strings.ReplaceAll(strings.TrimSpace(w.Body.String()), plate, "PLATE"))
		}
		f := tripFigures{Fuel: get("fuel-trip"), Behavior: get("behavior")}
		f.HistorySHA256 = fmt.Sprintf("%x", sha256.Sum256(get("history")))
		f.Reads = slices.Clone(reads)
		got[c.name] = f
	}

	if os.Getenv("TRIP_FIGURES_UPDATE") != "" {
		b, err := json.MarshalIndent(got, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tripFiguresFile, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := loadTripFigures(t)
	if len(want) != len(got) {
		t.Errorf("%d cases, %d saved", len(got), len(want))
	}
	for name, f := range got {
		sameJSON(t, name, f, want[name])
	}
}
