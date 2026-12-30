//go:build integration

package notifengine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/alert"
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
	engine *bool // ignition, nil = the tracker does not report it
	fix    time.Time
	lat    float64
}

func newRoad(t *testing.T, tmsRules bool, set string) *road {
	pool := dbtest.Open(t)
	r := &road{t: t, pool: pool, tenant: dbtest.Tenant(t, pool, "sop engine"), lat: -7}
	imei := fmt.Sprintf("SOP-%d", r.tenant)
	tracker := dbtest.QueryID(t, pool, r.tenant, `INSERT INTO trackers (tenant_id, imei) VALUES ($1, $2) RETURNING id`, r.tenant, imei)
	dbtest.QueryID(t, pool, r.tenant, `INSERT INTO vehicles (tenant_id, license_plate, status, tracker_id) VALUES ($1, 'B 1 SOP', 'active', $2) RETURNING id`, r.tenant, tracker)
	dbtest.Exec(t, pool, r.tenant, `INSERT INTO company_sop_settings (tenant_id, sop_enabled, tms_rules_at) VALUES ($1, true, CASE WHEN $2 THEN now() END)`, r.tenant, tmsRules)
	dbtest.Exec(t, pool, r.tenant, `UPDATE company_sop_settings SET `+set+` WHERE tenant_id = $1`, r.tenant)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := map[string]any{"imei": imei, "time": r.fix.Format(time.RFC3339Nano), "speed": r.speed, "ignition": r.engine, "lat": r.lat, "lon": 110}
		for _, f := range strings.Split(req.URL.Query().Get("fields"), ",") {
			if v, ok := map[string]string{"jalan": "Jl. Kaligawe", "kecamatan": "Genuk", "kota": "Semarang"}[f]; ok {
				p[f] = v
			}
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{p})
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
	dbtest.Exec(r.t, r.pool, r.tenant, `UPDATE alerts SET occurred_at = occurred_at - make_interval(secs => $2),
		payload = jsonb_set(payload, '{started_at}', to_jsonb((payload->>'started_at')::timestamptz - make_interval(secs => $2)))
		WHERE tenant_id = $1`, r.tenant, d.Seconds())
}

// wantPeriod checks how many minutes ago the only alert says its run began and ended.
func (r *road) wantPeriod(when string, start, end int) {
	r.t.Helper()
	var got alert.DTO
	if err := db.Tx(context.Background(), r.pool, r.tenant, func(tx pgx.Tx) error {
		rows, err := store.New(tx).ListAlerts(context.Background(), store.ListAlertsParams{Lim: 2})
		if len(rows) == 1 {
			got = alert.FromList(rows[0])
		}
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	if got.StartedAt == nil || got.EndedAt == nil {
		r.t.Fatalf("%s: no period", when)
	}
	ago := func(at time.Time) int { return int(time.Since(at).Round(time.Minute).Minutes()) }
	if s, e := ago(*got.StartedAt), ago(*got.EndedAt); s != start || e != end {
		r.t.Errorf("%s: from %d to %d minutes ago, want %d to %d", when, s, e, start, end)
	}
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

func TestOverspeedCountsAPassJustUnderAMinuteIntegration(t *testing.T) {
	r := newRoad(t, true, `overspeed_min = 1`)
	r.want(r.pass(140), 0, "first reading over the limit")
	r.wait(20 * time.Second)
	r.want(r.pass(140), 0, "20 seconds over the limit")
	r.wait(35 * time.Second)
	r.want(r.pass(140), 1, "55 seconds over the limit")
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
	r.wait(time.Minute)
	r.pass(140)
	r.e = first
	r.repeat()
	r.wantMinutes("both instances", 2)
}

func TestLongStopOncePerRunIntegration(t *testing.T) {
	r := newRoad(t, true, `stop_max_min = 60`)
	r.want(r.pass(0), 0, "just stopped")
	r.wait(time.Hour)
	r.want(r.pass(0), 1, "stopped for the limit")
	if n := dbtest.QueryID(t, r.pool, r.tenant, `SELECT count(*) FROM alerts WHERE address = 'Jl. Kaligawe, Genuk, Semarang'`); n != 1 {
		t.Errorf("%d alerts with the address of the GPS point, want 1", n)
	}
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

// drive passes the time at this speed, a reading every 20 minutes at most, and
// returns how many alerts that raised.
func (r *road) drive(speed float64, d time.Duration) int {
	r.t.Helper()
	n := r.pass(speed)
	for d > 0 {
		step := min(d, 20*time.Minute)
		r.wait(step)
		d -= step
		n += r.pass(speed)
	}
	return n
}

// raised returns the codes of the alerts so far, oldest first.
func (r *road) raised() []string {
	r.t.Helper()
	var codes []string
	if err := db.Tx(context.Background(), r.pool, r.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT COALESCE(array_agg(alert_code ORDER BY occurred_at, id), '{}') FROM alerts`).Scan(&codes)
	}); err != nil {
		r.t.Fatal(err)
	}
	return codes
}

func (r *road) wantCodes(want ...string) {
	r.t.Helper()
	if got := r.raised(); !slices.Equal(got, want) {
		r.t.Fatalf("alerts %v, want %v", got, want)
	}
}

const quiet = `speed_limit_kmh = 200, stop_max_min = 100000, idle_min = 100000, offline_min = 100000, `

func TestOvertimeOncePerDriveIntegration(t *testing.T) {
	r := newRoad(t, true, quiet+`driving_limit_min = 240, rest_reset_min = 30`)
	r.want(r.drive(60, 239*time.Minute), 0, "a minute under the limit")
	r.wait(time.Minute)
	r.want(r.pass(60), 1, "at the limit")
	r.wantCodes(codeSopOvertime)
	r.want(r.drive(60, 5*time.Hour), 0, "the same drive")
	r.restart()
	r.wait(time.Minute)
	r.want(r.pass(60), 0, "the same drive after a restart")

	r.pass(0)
	r.wait(30 * time.Minute)
	r.want(r.pass(60), 0, "driving on after a rest of exactly the reset time")
	r.wait(time.Minute)
	r.want(r.drive(60, 238*time.Minute), 0, "a new drive under the limit")
	r.wait(time.Minute)
	r.want(r.pass(60), 1, "a new drive at the limit, with no cooldown")
}

func TestOvertimeOnlyWhileDrivingIntegration(t *testing.T) {
	set := quiet + `driving_limit_min = 240, rest_reset_min = 30`
	r := newRoad(t, true, set)
	r.drive(60, 230*time.Minute)
	r.want(r.drive(0, 10*time.Minute), 0, "standing still past the limit")
	r.want(r.drive(4, 5*time.Minute), 0, "crawling below 5 km/h is standing still")
	r.want(r.pass(60), 1, "driving on without a full rest")

	rested := newRoad(t, true, set)
	rested.drive(60, 230*time.Minute)
	rested.want(rested.drive(0, 40*time.Minute), 0, "the stop becomes a full rest")
	rested.want(rested.drive(60, 230*time.Minute), 0, "a new drive")

	short := newRoad(t, true, set)
	for range 3 {
		short.want(short.drive(60, time.Hour), 0, "driving")
		short.want(short.drive(0, 20*time.Minute), 0, "a short stop")
	}
	short.want(short.pass(60), 1, "short stops do not add up to a rest")
}

func TestOvertimeEndsWhenTheTrackerGoesQuietIntegration(t *testing.T) {
	r := newRoad(t, true, quiet+`driving_limit_min = 240, rest_reset_min = 30`)
	r.drive(60, 230*time.Minute)
	r.wait(40 * time.Minute)
	r.want(r.repeat(), 0, "the old position")
	r.restart()
	r.want(r.pass(60), 0, "the first position after a 40 minute gap")
	r.want(r.drive(60, 230*time.Minute), 0, "a new drive")
}

func TestIdleOncePerRunIntegration(t *testing.T) {
	on, off := true, false
	r := newRoad(t, true, `stop_max_min = 60, idle_min = 15, driving_limit_min = 100000`)
	r.engine = &on
	r.pass(0)
	r.wait(14 * time.Minute)
	r.want(r.pass(4), 0, "a minute under the limit")
	r.wait(time.Minute)
	r.want(r.pass(0), 1, "idling for the limit")
	r.wait(5 * time.Hour)
	r.want(r.pass(0), 0, "the same idle, which is no long stop either")
	r.wantCodes(codeSopIdle)

	for name, end := range map[string]func(){
		"the engine goes off":                           func() { r.engine = &off; r.pass(0); r.engine = &on },
		"the truck moves":                               func() { r.pass(20) },
		"the tracker is quiet for more than 10 minutes": func() { r.wait(11 * time.Minute); r.repeat() },
	} {
		r.wait(2 * time.Minute)
		end()
		r.want(r.pass(0), 0, name)
		r.wait(14 * time.Minute)
		r.want(r.pass(0), 0, name+", a minute under the limit again")
		r.wait(time.Minute)
		r.want(r.pass(0), 1, name+", a new idle at the limit")
	}
}

func TestLongStopNeedsTheEngineOffIntegration(t *testing.T) {
	on, off := true, false
	for name, c := range map[string]struct {
		tms    bool
		speed  float64
		engine *bool
		want   []string
	}{
		"TMS, engine off":       {true, 0, &off, []string{codeSopLongStop}},
		"TMS, engine unknown":   {true, 0, nil, []string{codeSopLongStop}},
		"TMS, 4 km/h":           {true, 4, &off, []string{codeSopLongStop}},
		"TMS, engine on":        {true, 0, &on, []string{codeSopIdle}},
		"console, engine on":    {false, 0, &on, []string{codeSopLongStop}},
		"console, 4 km/h":       {false, 4, &off, []string{}},
		"console, long driving": {false, 60, &on, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRoad(t, c.tms, `speed_limit_kmh = 200, stop_max_min = 60, idle_min = 60, driving_limit_min = 60`)
			r.engine = c.engine
			r.pass(c.speed)
			r.wait(20 * time.Minute)
			r.pass(c.speed)
			r.wait(41 * time.Minute)
			r.pass(c.speed)
			r.wantCodes(c.want...)
		})
	}
}

type grownAlert struct {
	Code    string
	Minutes int
	Kmh     *float64
}

// grown returns each alert with its length in whole minutes, oldest first.
func (r *road) grown() []grownAlert {
	r.t.Helper()
	var out []grownAlert
	if err := db.Tx(context.Background(), r.pool, r.tenant, func(tx pgx.Tx) error {
		rows, err := tx.Query(context.Background(), `SELECT alert_code, round(actual_value)::int, (payload->>'speed_kmh')::float8 FROM alerts ORDER BY occurred_at, id`)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[grownAlert])
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *road) wantMinutes(when string, want ...int) {
	r.t.Helper()
	got := []int{}
	for _, a := range r.grown() {
		got = append(got, a.Minutes)
	}
	if !slices.Equal(got, want) {
		r.t.Fatalf("%s: minutes %v, want %v", when, got, want)
	}
}

func TestStopLengthGrowsIntegration(t *testing.T) {
	r := newRoad(t, true, `stop_max_min = 120, offline_min = 100000`)
	r.pass(0)
	r.wait(2 * time.Hour)
	r.pass(0)
	r.wantMinutes("at the limit", 120)
	dbtest.Exec(t, r.pool, r.tenant, `UPDATE alerts SET check_status = 'followed_up', note = 'driver called' WHERE tenant_id = $1`, r.tenant)
	r.wait(5 * time.Minute)
	r.pass(0)
	r.wantMinutes("the stop goes on after a follow-up", 125)
	r.wait(5 * time.Minute)
	r.restart()
	r.pass(0)
	r.wantMinutes("after a restart", 130)
	r.wait(5 * time.Minute)
	r.repeat()
	r.wantMinutes("no newer position", 130)
	r.wait(time.Hour)
	r.repeat()
	r.wantMinutes("silent", 130)
	r.wait(105 * time.Minute)
	r.want(r.pass(0), 0, "back at the same place")
	r.wantMinutes("back at the same place", 300)
	r.wait(time.Minute)
	r.pass(40)
	r.wait(time.Hour)
	r.pass(40)
	r.wantMinutes("driving on", 300)

	var status string
	if err := db.Tx(context.Background(), r.pool, r.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT check_status FROM alerts`).Scan(&status)
	}); err != nil || status != "followed_up" {
		t.Fatalf("check_status %q (%v), want followed_up", status, err)
	}
}

func TestStopAfterASilenceIntegration(t *testing.T) {
	r := newRoad(t, true, `stop_max_min = 60, offline_min = 100000`)
	r.pass(0)
	r.wait(time.Hour)
	r.pass(0)
	r.wait(3 * time.Hour)
	r.repeat()
	r.want(r.pass(30), 0, "it leaves the same place")
	r.wantMinutes("it stood there through the silence", 240)

	moved := newRoad(t, true, `stop_max_min = 60, offline_min = 100000`)
	moved.pass(0)
	moved.wait(time.Hour)
	moved.pass(0)
	moved.wait(3 * time.Hour)
	moved.repeat()
	moved.lat = -7.1
	moved.want(moved.pass(0), 0, "stopped at another place")
	moved.wantMinutes("the first stop keeps what was seen", 60)
	moved.wait(time.Hour)
	moved.want(moved.pass(0), 1, "the second stop at the limit")
	moved.wantMinutes("two stops", 60, 60)
}

func TestIdleAndDriveLengthGrowIntegration(t *testing.T) {
	on := true
	r := newRoad(t, true, `idle_min = 15, driving_limit_min = 100000, offline_min = 100000`)
	r.engine = &on
	r.pass(0)
	r.wait(15 * time.Minute)
	r.pass(0)
	r.wait(9 * time.Minute)
	r.pass(0)
	r.wantMinutes("idling on", 24)
	r.wantPeriod("idling on", 24, 0)
	r.wait(20 * time.Minute)
	r.repeat()
	r.pass(0)
	r.wantMinutes("a silence is not idling", 24)
	r.wantPeriod("a silence is not idling", 44, 20)

	d := newRoad(t, true, quiet+`driving_limit_min = 60, rest_reset_min = 30`)
	d.drive(60, time.Hour)
	d.drive(60, 40*time.Minute)
	d.drive(0, 10*time.Minute)
	d.wantMinutes("until it stops", 100)
	d.wait(time.Minute)
	d.pass(60)
	d.wantMinutes("driving on without a full rest", 111)
	d.wantPeriod("driving on without a full rest", 111, 0)
}

func TestOverspeedKeepsItsHighestSpeedIntegration(t *testing.T) {
	r := newRoad(t, true, `overspeed_min = 2, speed_limit_kmh = 80`)
	step := func(speed float64) {
		r.wait(time.Minute)
		r.pass(speed)
	}
	want := func(when string, minutes int, kmh float64) {
		t.Helper()
		got := r.grown()
		if len(got) != 1 || got[0].Minutes != minutes || got[0].Kmh == nil || *got[0].Kmh != kmh {
			t.Fatalf("%s: %+v, want one of %d minutes and %v km/h", when, got, minutes, kmh)
		}
	}
	r.pass(85)
	step(101)
	step(96)
	want("raised, faster before the alert", 2, 101)
	step(110)
	want("faster after it", 3, 110)
	r.restart()
	step(90)
	want("slower after a restart", 4, 110)
	step(70)
	want("ended", 4, 110)
	step(120)
	want("a new run is not this one", 4, 110)

	r.wait(20 * time.Minute)
	r.repeat()
	r.want(r.pass(120), 0, "speeding is not assumed through a silence")
}

func TestConsoleAlertsKeepTheirLengthIntegration(t *testing.T) {
	r := newRoad(t, false, `stop_max_min = 60`)
	r.pass(0)
	r.wait(time.Hour)
	r.pass(0)
	r.wait(5 * time.Minute)
	r.pass(0)
	r.wantMinutes("a company on the console's rules", 60)
}

func TestSopAlertNamesTheDriverIntegration(t *testing.T) {
	r := newRoad(t, true, `stop_max_min = 0`)
	driver := dbtest.QueryID(t, r.pool, r.tenant, `INSERT INTO employees (tenant_id, full_name) VALUES ($1, 'Ahmad') RETURNING id`, r.tenant)
	r.pass(0) // no driver yet
	r.pass(40)
	dbtest.Exec(t, r.pool, r.tenant, `UPDATE vehicles SET current_driver_id = $2 WHERE tenant_id = $1`, r.tenant, driver)
	r.wait(time.Minute)
	r.pass(0)
	var drivers []*int64
	if err := db.Tx(context.Background(), r.pool, r.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT array_agg(driver_id ORDER BY occurred_at) FROM alerts`).Scan(&drivers)
	}); err != nil {
		t.Fatal(err)
	}
	if len(drivers) != 2 || drivers[0] != nil || drivers[1] == nil || *drivers[1] != driver {
		t.Fatalf("drivers %v, want none, then %d", drivers, driver)
	}

	dbtest.Exec(t, r.pool, r.tenant, `UPDATE vehicles SET current_driver_id = NULL WHERE tenant_id = $1`, r.tenant)
	dbtest.Exec(t, r.pool, r.tenant, `DELETE FROM employees WHERE id = $1`, driver)
	var left, named int
	if err := db.Tx(context.Background(), r.pool, r.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*), count(driver_id) FROM alerts`).Scan(&left, &named)
	}); err != nil || left != 2 || named != 0 {
		t.Fatalf("after deleting the driver: %d alerts, %d with a driver (%v), want 2 and 0", left, named, err)
	}
}
