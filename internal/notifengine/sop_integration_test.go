//go:build integration

package notifengine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/store"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// road is one truck of one company, as the SOP pass sees it over time.
type road struct {
	t      *testing.T
	pool   *db.Pool
	tenant int64
	e      *Engine
	speed  float64
	fix    time.Time
}

func newRoad(t *testing.T, tmsRules bool, set string) *road {
	pool := dbtest.Open(t)
	r := &road{t: t, pool: pool, tenant: dbtest.Tenant(t, pool, "sop engine")}
	imei := fmt.Sprintf("SOP-%d", r.tenant)
	tracker := dbtest.QueryID(t, pool, r.tenant, `INSERT INTO trackers (tenant_id, imei) VALUES ($1, $2) RETURNING id`, r.tenant, imei)
	dbtest.QueryID(t, pool, r.tenant, `INSERT INTO vehicles (tenant_id, license_plate, status, tracker_id) VALUES ($1, 'B 1 SOP', 'active', $2) RETURNING id`, r.tenant, tracker)
	dbtest.Exec(t, pool, r.tenant, `INSERT INTO company_sop_settings (tenant_id, sop_enabled, tms_rules_at) VALUES ($1, true, CASE WHEN $2 THEN now() END)`, r.tenant, tmsRules)
	dbtest.Exec(t, pool, r.tenant, `UPDATE company_sop_settings SET `+set+` WHERE tenant_id = $1`, r.tenant)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"imei": imei, "time": r.fix.Format(time.RFC3339Nano), "speed": r.speed, "lat": -7, "lon": 110}})
	}))
	t.Cleanup(srv.Close)
	r.e = New(pool, telemetry.NewClient(srv.URL, "", 5*time.Second), time.Minute)
	return r
}

// restart is a deploy: a new process that knows only what the database holds.
func (r *road) restart() { r.e = New(r.pool, r.e.tel, time.Minute) }

// pass runs one SOP pass with a fresh reading at this speed and returns how
// many alerts it wrote.
func (r *road) pass(speed float64) int {
	r.t.Helper()
	r.speed, r.fix = speed, time.Now()
	return r.repeat()
}

// repeat runs one pass on the reading of the last one.
func (r *road) repeat() int {
	r.t.Helper()
	var cfg store.CompanySopSetting
	if err := db.Tx(context.Background(), r.pool, r.tenant, func(tx pgx.Tx) (err error) {
		cfg, err = store.New(tx).FindSopSettings(context.Background(), r.tenant)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	n, err := r.e.evalSOP(context.Background(), r.tenant, cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

// wait lets time pass by moving everything that already happened back.
func (r *road) wait(d time.Duration) {
	r.t.Helper()
	for k, since := range r.e.sopSince {
		r.e.sopSince[k] = since.Add(-d)
	}
	r.fix = r.fix.Add(-d)
	dbtest.Exec(r.t, r.pool, r.tenant, `UPDATE sop_runs SET since = since - make_interval(secs => $2) WHERE tenant_id = $1`, r.tenant, d.Seconds())
	dbtest.Exec(r.t, r.pool, r.tenant, `UPDATE alerts SET occurred_at = occurred_at - make_interval(secs => $2) WHERE tenant_id = $1`, r.tenant, d.Seconds())
}

func (r *road) want(got, want int, when string) {
	r.t.Helper()
	if got != want {
		r.t.Fatalf("%s: %d alert(s), want %d", when, got, want)
	}
}

func TestOverspeedOncePerRunIntegration(t *testing.T) {
	r := newRoad(t, true, `overspeed_min = 1, speed_limit_kmh = 60`)
	r.want(r.pass(75), 0, "first reading over the limit")
	r.wait(time.Minute)
	r.want(r.pass(75), 1, "a minute over the limit")

	var limit float64
	if err := db.Tx(context.Background(), r.pool, r.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT (payload->>'limit_kmh')::float8 FROM alerts`).Scan(&limit)
	}); err != nil || limit != 60 {
		t.Fatalf("limit_kmh %v (%v), want 60", limit, err)
	}
	for range 5 {
		r.wait(20 * time.Minute)
		r.want(r.pass(75), 0, "the same run")
	}
	r.restart()
	r.wait(time.Minute)
	r.want(r.pass(75), 0, "the same run after a restart")

	r.want(r.pass(50), 0, "under the limit")
	r.wait(time.Minute)
	r.want(r.pass(75), 0, "over it again")
	r.wait(time.Minute)
	r.want(r.pass(75), 1, "a second run, with no cooldown")
}

func TestOverspeedNeedsASecondReadingIntegration(t *testing.T) {
	r := newRoad(t, true, `overspeed_min = 1`)
	r.pass(140)
	for range 3 {
		r.wait(time.Minute)
		r.want(r.repeat(), 0, "the same reading seen again")
	}
	r.want(r.pass(40), 0, "a newer reading under the limit")
	r.want(r.pass(140), 0, "a new run")
	r.wait(time.Minute)
	r.want(r.pass(140), 1, "a newer reading over the limit")

	old := newRoad(t, false, `overspeed_min = 1`)
	old.pass(140)
	old.wait(time.Minute)
	old.want(old.repeat(), 1, "a company on the console's rules, same reading")
}

func TestTwoInstancesRaiseOneRunIntegration(t *testing.T) {
	r := newRoad(t, true, `overspeed_min = 1`)
	r.pass(140)
	r.wait(time.Minute)
	first := r.e
	r.restart()
	r.repeat() // the second instance loads the run before anything is raised
	second := r.e
	r.e = first
	r.want(r.pass(140), 1, "the first instance")
	r.e = second
	r.want(r.pass(140), 0, "the second instance, same run")
}

func TestLongStopOncePerRunIntegration(t *testing.T) {
	r := newRoad(t, true, `stop_max_min = 60`)
	r.want(r.pass(0), 0, "just stopped")
	r.wait(time.Hour)
	r.want(r.pass(0), 1, "stopped for the limit")
	for range 3 {
		r.wait(time.Hour)
		r.want(r.pass(0), 0, "still the same stop")
	}
	r.want(r.pass(40), 0, "moving")
	r.pass(0)
	r.wait(time.Hour)
	r.want(r.pass(0), 1, "stopped again")

	zero := newRoad(t, true, `stop_max_min = 0`)
	zero.want(zero.pass(40), 0, "moving, limit 0")
	zero.want(zero.pass(0), 1, "stopped, limit 0")
	zero.wait(time.Minute)
	zero.want(zero.pass(0), 0, "same stop, limit 0")
}

func TestConsoleCompaniesRaiseAgainIntegration(t *testing.T) {
	r := newRoad(t, false, `overspeed_min = 30, stop_max_min = 60`)
	r.pass(90)
	for i := range 3 {
		r.wait(31 * time.Minute)
		r.want(r.pass(90), 1, fmt.Sprintf("overspeed window %d", i+1))
	}
	r.pass(0)
	for i := range 2 {
		r.wait(61 * time.Minute)
		r.want(r.pass(0), 1, fmt.Sprintf("stop window %d", i+1))
	}
}
