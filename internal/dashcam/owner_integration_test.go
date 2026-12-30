//go:build integration

package dashcam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/telemetry"
)

type register struct {
	devices []mdclient.Tracker
	err     error
}

func (r *register) ListTrackers(_ context.Context, company, kind string) ([]mdclient.Tracker, error) {
	if company != "" || kind != "dashcam" {
		return nil, fmt.Errorf("asked for %q %q, want every company's dashcams", company, kind)
	}
	return r.devices, r.err
}

type companies map[int64]string

func (c companies) CompanyForTenant(_ context.Context, tenant int64) (string, bool) {
	id, ok := c[tenant]
	return id, ok
}

func TestLinkingAnotherCompanysCameraIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	owner, customer := newFleet(t, pool, "camera owner"), newFleet(t, pool, "camera customer")
	name := func(s string) string { return fmt.Sprintf("%s-%d", s, owner.tenant) }
	stock, linkedOnly, demoOnly := name("STOCK"), name("LINKED"), name("DEMO")
	link := func(f fleet, cam string, demo bool) {
		v := dbtest.QueryID(t, pool, f.tenant, `INSERT INTO vehicles (tenant_id, license_plate) VALUES ($1, $2) RETURNING id`, f.tenant, "T "+cam)
		dbtest.QueryID(t, pool, f.tenant, `INSERT INTO dashcams (tenant_id, vehicle_id, vss_device_id, is_demo) VALUES ($1, $2, $3, $4) RETURNING id`, f.tenant, v, cam, demo)
	}
	link(owner, linkedOnly, false)
	link(owner, demoOnly, true)
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]telemetry.Dashcam{{DeviceID: owner.device}, {DeviceID: customer.device}, {DeviceID: stock}, {DeviceID: linkedOnly}, {DeviceID: demoOnly}})
	}))
	defer tel.Close()
	md := &register{devices: []mdclient.Tracker{
		{DeviceID: owner.device, CompanyID: "customer", Status: "active"}, // a copy
		{DeviceID: owner.device, CompanyID: "owner", Status: "active", IsPrimary: true},
		{DeviceID: stock, Status: "active", IsPrimary: true},
	}}
	h := (&Handler{pool: pool, tel: telemetry.NewClient(tel.URL, "", 5*time.Second), dir: companies{owner.tenant: "owner", customer.tenant: "customer"}}).WithDeviceRegister(md)
	r := chi.NewRouter()
	h.Routes(r)
	do := func(tenant int64, role, method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tenant, Role: role})))
		return w
	}
	available := func(tenant int64, role string) map[string]bool {
		t.Helper()
		w := do(tenant, role, http.MethodGet, "/v1/dashcams/available", "")
		var l []AvailableDevice
		if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil {
			t.Fatalf("available: %d %s", w.Code, w.Body)
		}
		out := map[string]bool{}
		for _, d := range l {
			out[d.DeviceID] = true
		}
		return out
	}
	truck := func(f fleet) int64 {
		return dbtest.QueryID(t, pool, f.tenant, `INSERT INTO vehicles (tenant_id, license_plate) VALUES ($1, 'N ' || gen_random_uuid()) RETURNING id`, f.tenant)
	}
	attach := func(f fleet, role, cam string, demo bool) int {
		return do(f.tenant, role, http.MethodPost, "/v1/dashcams", fmt.Sprintf(`{"vehicle_id":%d,"vss_device_id":%q,"is_demo":%v}`, truck(f), cam, demo)).Code
	}

	if got := available(customer.tenant, auth.RoleManager); got[owner.device] || got[linkedOnly] || !got[stock] || !got[demoOnly] || !got[customer.device] {
		t.Errorf("a customer sees %v", got)
	}
	if got := available(customer.tenant, auth.RolePlatformAdmin); len(got) != 5 {
		t.Errorf("Karlo staff see %v", got)
	}
	for _, demo := range []bool{false, true} {
		for _, cam := range []string{owner.device, linkedOnly} {
			if code := attach(customer, auth.RoleManager, cam, demo); code != http.StatusConflict {
				t.Errorf("a customer linking %s, demo %v: %d, want 409", cam, demo, code)
			}
		}
	}
	if n := dbCount(t, pool, customer.tenant, `SELECT count(*) FROM dashcams`); n != 1 {
		t.Errorf("a refused link was stored: %d cameras", n)
	}
	for _, cam := range []string{stock, demoOnly, customer.device} {
		if code := attach(customer, auth.RoleManager, cam, false); code != http.StatusCreated {
			t.Errorf("a customer linking %s: %d, want 201", cam, code)
		}
	}
	if code := attach(customer, auth.RolePlatformAdmin, owner.device, true); code != http.StatusCreated {
		t.Errorf("Karlo staff linking the owner's camera: %d", code)
	}
	if code := attach(customer, auth.RoleManager, owner.device, false); code != http.StatusCreated {
		t.Errorf("moving a camera already linked here: %d", code)
	}

	// Stock that a company runs is that company's, although master data has no owner.
	if code := attach(owner, auth.RoleManager, stock, false); code != http.StatusConflict {
		t.Errorf("linking stock another company runs: %d, want 409", code)
	}

	own := dbtest.QueryID(t, pool, owner.tenant, `SELECT id FROM dashcams WHERE vss_device_id = $1`, owner.device)
	if w := do(owner.tenant, auth.RoleManager, http.MethodDelete, fmt.Sprintf("/v1/dashcams/%d", own), ""); w.Code != http.StatusNoContent {
		t.Fatalf("the owner unlinking: %d %s", w.Code, w.Body)
	}
	if code := attach(owner, auth.RoleManager, owner.device, false); code != http.StatusCreated {
		t.Errorf("the owner linking its camera again while a demo copy exists: %d", code)
	}

	md.err = errors.New("master data is down")
	if code := attach(customer, auth.RoleManager, stock, false); code != http.StatusBadGateway {
		t.Errorf("master data down, a customer linking: %d, want 502", code)
	}
	if w := do(customer.tenant, auth.RoleManager, http.MethodGet, "/v1/dashcams/available", ""); w.Code != http.StatusBadGateway {
		t.Errorf("master data down, a customer listing: %d, want 502", w.Code)
	}
	if got := available(customer.tenant, auth.RolePlatformAdmin); len(got) != 5 {
		t.Errorf("master data down, Karlo staff see %v", got)
	}
}

func dbCount(t *testing.T, pool *db.Pool, tenant int64, sql string) (n int) {
	t.Helper()
	if err := db.Tx(context.Background(), pool, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), sql).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSharedCameraAlertsEveryCompanyIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := newFleet(t, pool, "shared camera A"), newFleet(t, pool, "shared camera B")
	dbtest.Exec(t, pool, b.tenant, `UPDATE dashcams SET vss_device_id = $1, is_demo = true`, a.device)
	driver := dbtest.QueryID(t, pool, b.tenant, `INSERT INTO employees (tenant_id, full_name) VALUES ($1, 'B driver') RETURNING id`, b.tenant)
	dbtest.Exec(t, pool, b.tenant, `UPDATE vehicles SET current_driver_id = $1`, driver)
	at, asked, place := -7.0, 0, "Genuk, Semarang, Jawa Tengah"
	lookup := func(context.Context, float64, float64) (*string, error) { asked++; return &place, nil }
	var harsh int
	for code := range behaviours {
		harsh = code
	}
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]telemetry.DashcamAlarm{{ID: 1, DeviceID: a.device, Code: harsh, OccurredAt: "2026-12-01T01:00:00Z", Lat: &at, Lon: &at}})
	}))
	defer tel.Close()
	p := NewAlarmPoller(pool, telemetry.NewClient(tel.URL, "", 5*time.Second), lookup)
	// A company whose alert can't be written: its truck is gone.
	p.raise(context.Background(), devLink{tenantID: a.tenant, vehicleID: -1}, telemetry.DashcamAlarm{DeviceID: a.device, Code: harsh}, nil)
	p.cursor = 0
	if err := p.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, f := range []fleet{a, b} {
		if n := dbCount(t, pool, f.tenant, fmt.Sprintf(`SELECT count(*) FROM alerts WHERE vehicle_id = %d AND address = '%s'`, f.vehicle, place)); n != 1 {
			t.Errorf("tenant %d: %d alerts with the address, want 1", f.tenant, n)
		}
		if n := dbCount(t, pool, f.tenant, fmt.Sprintf(`SELECT count(*) FROM driving_events WHERE vehicle_id = %d`, f.vehicle)); n != 1 {
			t.Errorf("tenant %d: %d driving events, want 1", f.tenant, n)
		}
	}
	if asked != 1 {
		t.Errorf("asked for the address %d times, want once per event", asked)
	}
	if n := dbCount(t, pool, b.tenant, fmt.Sprintf(`SELECT count(*) FROM alerts WHERE driver_id = %d`, driver)); n != 1 {
		t.Errorf("the alert names %d of B's drivers, want 1", n)
	}
}

func TestSharedTrackerEventsEveryCompanyIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	var tenants []int64
	imei := ""
	for _, name := range []string{"shared tracker A", "shared tracker B", "shared tracker with a camera"} {
		tid := dbtest.Tenant(t, pool, name)
		if imei == "" {
			imei = fmt.Sprintf("GREEN-%d", tid)
		}
		tracker := dbtest.QueryID(t, pool, tid, `INSERT INTO trackers (tenant_id, imei) VALUES ($1, $2) RETURNING id`, tid, imei)
		v := dbtest.QueryID(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate, tracker_id) VALUES ($1, 'B 1 G', $2) RETURNING id`, tid, tracker)
		if len(tenants) == 2 {
			dbtest.QueryID(t, pool, tid, `INSERT INTO dashcams (tenant_id, vehicle_id, vss_device_id) VALUES ($1, $2, $3) RETURNING id`, tid, v, imei)
		}
		tenants = append(tenants, tid)
	}
	g, at, asked, place := 60.0, -7.0, 0, "Genuk, Semarang"
	lookup := func(context.Context, float64, float64) (*string, error) { asked++; return &place, nil }
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]telemetry.GreenDrivingEvent{{ID: 1, IMEI: imei, EventType: 2, Value: &g, Lat: &at, Lon: &at, OccurredAt: time.Now().Format(time.RFC3339)}})
	}))
	defer tel.Close()
	p := NewGreenPoller(pool, telemetry.NewClient(tel.URL, "", 5*time.Second), lookup)
	p.cursor = 0
	if err := p.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 1, 0} {
		alerts, events := dbCount(t, pool, tenants[i], `SELECT count(*) FROM alerts WHERE address = 'Genuk, Semarang'`), dbCount(t, pool, tenants[i], `SELECT count(*) FROM driving_events`)
		if alerts != want || events != want {
			t.Errorf("company %d: %d alerts and %d events, want %d", i, alerts, events, want)
		}
	}
	if asked != 1 {
		t.Errorf("asked for the address %d times, want once per event", asked)
	}
}
