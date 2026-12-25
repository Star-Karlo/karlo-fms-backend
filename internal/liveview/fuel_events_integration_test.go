//go:build integration

package liveview

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

func TestFuelEventsIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid, other := dbtest.Tenant(t, pool, "fuel events"), dbtest.Tenant(t, pool, "fuel events other")
	mine, noSensor, foreign := truck(t, pool, tid, 1, "active", true), truck(t, pool, tid, 2, "active", true), truck(t, pool, other, 1, "active", true)
	dbtest.Exec(t, pool, tid, `UPDATE vehicles SET fuel_tank_liters = 100 WHERE id = $1`, mine)

	const hotDays = 7
	points, start := fuelTrack(), time.Now().UTC().Truncate(time.Second).Add(-3*24*time.Hour)
	shift := start.Sub(fuelStart)
	for _, p := range points {
		at, _ := time.Parse(time.RFC3339, p["time"].(string))
		p["time"] = at.Add(shift).Format(time.RFC3339)
	}
	reads, down, now := 0, false, start.Add(3*time.Hour)
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imei := fmt.Sprintf("TEST-%d-1", tid)
		if strings.HasPrefix(r.URL.Path, "/v1/live") {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"imei": imei, "time": now, "metadata": map[string]any{"Fuel Level (CAN)": 80}},
				{"imei": fmt.Sprintf("TEST-%d-2", tid), "time": now, "metadata": map[string]any{}},
			})
			return
		}
		from, _ := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		if !strings.Contains(r.URL.Path, imei) || from.Before(hotStart(now, hotDays)) {
			t.Errorf("read %s", r.URL)
		}
		reads++
		if down {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		in := []map[string]any{}
		for _, p := range points {
			if at, _ := time.Parse(time.RFC3339, p["time"].(string)); !at.Before(from) && !at.After(now) {
				in = append(in, p)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"points": in})
	}))
	defer tel.Close()
	svc := NewService(pool, telemetry.NewClient(tel.URL, "", 5*time.Second))
	saver := NewFuelEventSaver(svc, hotDays)
	// Not pass: the test database can hold companies of other tests.
	scan := func() error { return saver.tenant(context.Background(), tid, now) }
	r := chi.NewRouter()
	NewHandler(svc).Routes(r)
	get := func(tenant, vehicle int64, query string) (int, FuelEvents) {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/vehicles/%d/fuel-events%s", vehicle, query), nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tenant, Role: auth.RoleOperator})))
		var out FuelEvents
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	want := func(when string, refuels, thefts, wantReads int) FuelEvents {
		t.Helper()
		code, got := get(tid, mine, "")
		if code != http.StatusOK || got.Refuels == nil || got.Thefts == nil || len(got.Refuels) != refuels || len(got.Thefts) != thefts || reads != wantReads {
			t.Fatalf("%s: %d, %d reads, %+v", when, code, reads, got)
		}
		return got
	}

	if got := want("never read", 0, 0, 0); got.CountedSince != nil || got.CheckedAt != nil {
		t.Errorf("never read: %+v", got)
	}
	down = true
	if err := scan(); err != nil {
		t.Error(err)
	}
	if got := want("GPS down", 0, 0, 1); got.CheckedAt != nil {
		t.Errorf("GPS down: %+v", got)
	}
	down = false
	if err := scan(); err != nil {
		t.Fatal(err)
	}
	got := want("first read", 1, 1, 2)
	if e := got.Refuels[0]; e.LevelBeforePct != 42 || e.LevelAfterPct != 80 || e.Liters != 38 || *got.RefuelLiters != 38 || *got.RefuelCostRp != 38*e.PriceRp || *got.TheftLiters != 8 {
		t.Errorf("first read: %+v", got)
	}
	since := now.Add(-fuelScanFirst)
	if !got.CountedSince.Equal(since) {
		t.Errorf("counted since %v, want %v", got.CountedSince, since)
	}
	now = now.Add(time.Hour)
	if err := scan(); err != nil {
		t.Error(err)
	}
	want("an hour later nothing is due", 1, 1, 2)
	now = now.Add(6 * time.Hour)
	if err := scan(); err != nil {
		t.Error(err)
	}
	want("the same events found again", 1, 1, 3)

	// A day later the same track again: a second theft and a second refuel.
	for _, p := range fuelTrack() {
		at, _ := time.Parse(time.RFC3339, p["time"].(string))
		p["time"] = at.Add(shift + 24*time.Hour).Format(time.RFC3339)
		points = append(points, p)
	}
	// The read falls just after the second refuel.
	now = start.Add(24*time.Hour + 52*time.Minute)
	if err := scan(); err != nil {
		t.Error(err)
	}
	now = now.Add(7 * time.Hour)
	if err := scan(); err != nil {
		t.Error(err)
	}
	if got = want("two days", 2, 2, 5); !got.CountedSince.Equal(since) || !got.Refuels[0].Time.After(got.Refuels[1].Time) {
		t.Errorf("two days: %+v", got)
	}

	// Another company sees nothing of it.
	if code, _ := get(other, mine, ""); code != http.StatusNotFound {
		t.Errorf("another company got %d", code)
	}
	if err := saver.tenant(context.Background(), other, now); err != nil {
		t.Error(err)
	}
	if code, got := get(other, foreign, ""); code != http.StatusOK || len(got.Refuels) != 0 || got.CheckedAt != nil {
		t.Errorf("the truck of the other company: %d %+v", code, got)
	}
	if code, got := get(tid, noSensor, ""); code != http.StatusOK || got.CheckedAt != nil || got.RefuelLiters != nil {
		t.Errorf("no sensor: %d %+v", code, got)
	}
	for _, q := range []string{"?days=0", "?days=36", "?days=x"} {
		if code, _ := get(tid, mine, q); code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, code)
		}
	}

	dbtest.Exec(t, pool, tid, `INSERT INTO fuel_events (tenant_id, vehicle_id, kind, at, last_change_at, pct)
		SELECT $1, $2, 'refuel', now() - n * interval '1 day', now(), 10 FROM generate_series(5, 40) n`, tid, noSensor)
	if _, got := get(tid, noSensor, ""); len(got.Refuels) != 25 {
		t.Errorf("30 days: %d refuels, want 25", len(got.Refuels))
	}
}
