//go:build integration

package liveview

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/routing"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// traceMatcher answers with the points it was given.
type traceMatcher struct{}

func (traceMatcher) Match(_ context.Context, points []routing.TracePoint) (*routing.MatchedTrace, error) {
	m := &routing.MatchedTrace{}
	for _, p := range points {
		m.Geometry = append(m.Geometry, [2]float64{p.Lon, p.Lat})
	}
	return m, nil
}

// An archived period gives the same answers as a read per route, with one read.
func TestArchivedPeriodIsReadOnceIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid, other := dbtest.Tenant(t, pool, "archive"), dbtest.Tenant(t, pool, "archive other")
	id := truck(t, pool, tid, 1, "active", true)

	var points []telemetry.Position
	var reads atomic.Int32
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/history/") {
			_, _ = w.Write([]byte("[]"))
			return
		}
		reads.Add(1)
		q := r.URL.Query()
		from, _ := time.Parse(time.RFC3339, q.Get("from"))
		to, _ := time.Parse(time.RFC3339, q.Get("to"))
		page := []map[string]any{}
		for _, p := range points {
			if p.Time.Before(from) || p.Time.After(to) {
				continue
			}
			b, _ := json.Marshal(p)
			var all map[string]any
			_ = json.Unmarshal(b, &all)
			row := map[string]any{}
			for _, f := range strings.Split(q.Get("fields"), ",") {
				row[f] = all[f]
			}
			page = append(page, row)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"points": page})
	}))
	defer tel.Close()

	server := func(hotDays int) http.Handler {
		r := chi.NewRouter()
		NewHandler(NewService(pool, telemetry.NewClient(tel.URL, "", 5*time.Second).WithHotDays(hotDays))).WithMatcher(traceMatcher{}).Routes(r)
		return r
	}
	routes := []string{"fuel-trip", "behavior", "history/snapped"}
	get := func(srv http.Handler, tenant int64, c tripCase, route string) string {
		q := url.Values{"from": {c.from.Format(time.RFC3339)}, "to": {c.to.Format(time.RFC3339)}}
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/vehicles/%d/%s?%s", id, route, q.Encode()), nil)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tenant, Role: auth.RoleOperator})))
		return fmt.Sprint(w.Code, " ", w.Body)
	}

	early := 0
	for _, c := range tripCases(t) {
		if periodPoints(c.from, c.to) != 0 {
			continue
		}
		points = c.points
		for _, p := range points {
			if p.Time.Before(c.from) {
				early++
			}
		}
		dbtest.Exec(t, pool, tid, `UPDATE vehicles SET fuel_tank_liters = $2, fuel_ratio_kmpl = $3 WHERE id = $1`, id, c.tank, c.ratio)
		own := server(10000)
		want := map[string]string{}
		for _, route := range routes {
			want[route] = get(own, tid, c, route)
		}

		reads.Store(0)
		srv := server(7)
		for _, route := range routes {
			if got := get(srv, tid, c, route); got != want[route] {
				t.Errorf("%s, %s:\n got %.400s\nwant %.400s", c.name, route, got, want[route])
			}
		}
		for _, route := range routes {
			if got, before := get(srv, other, c, route), get(own, other, c, route); got != before || strings.HasPrefix(got, "200") {
				t.Errorf("%s, %s, another company: %.300s, before %.300s", c.name, route, got, before)
			}
		}
		if n := reads.Load(); n != 1 {
			t.Errorf("%s: %d reads one after the other, want 1", c.name, n)
		}

		reads.Store(0)
		srv = server(7)
		var wg sync.WaitGroup
		for _, route := range routes {
			wg.Go(func() {
				if got := get(srv, tid, c, route); got != want[route] {
					t.Errorf("%s, %s at the same moment: %.400s", c.name, route, got)
				}
			})
		}
		wg.Wait()
		if n := reads.Load(); n != 1 {
			t.Errorf("%s: %d reads at the same moment, want 1", c.name, n)
		}
	}
	if early == 0 {
		t.Error("no case has points in the hours before the period")
	}
}
