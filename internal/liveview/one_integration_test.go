//go:build integration

package liveview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

func TestOneTruckHasTheStoredReadingsOfTheListIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	a, b := dbtest.Tenant(t, pool, "readings A"), dbtest.Tenant(t, pool, "readings B")
	t.Cleanup(func() {
		for _, tid := range []int64{a, b} {
			for _, table := range []string{"service_schedules", "vehicle_telemetry_state", "vehicles", "trackers"} {
				dbtest.Exec(t, pool, tid, `DELETE FROM `+table)
			}
		}
	})
	state := func(tenant, vehicle int64, mv, gsm any) {
		dbtest.Exec(t, pool, tenant, `INSERT INTO vehicle_telemetry_state (tenant_id, vehicle_id, last_voltage_mv, last_gsm_signal) VALUES ($1, $2, $3::numeric, $4::numeric)`, tenant, vehicle, mv, gsm)
	}
	full, noBattery, silent, foreign := truck(t, pool, a, 1, "active", true), truck(t, pool, a, 2, "active", true), truck(t, pool, a, 3, "active", true), truck(t, pool, b, 1, "active", true)
	state(a, full, "27140", "4")
	state(a, noBattery, nil, "0")
	state(b, foreign, "12000", "1")

	// The stored readings do not depend on the telemetry service.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer down.Close()
	svc := NewService(pool, telemetry.NewClient(down.URL, "", time.Second))
	list, err := svc.List(context.Background(), a, nil)
	if err != nil || len(list) != 3 {
		t.Fatalf("list: %d trucks, %v", len(list), err)
	}
	num := func(v float64) *float64 { return &v }
	want := map[int64][2]*float64{full: {num(27.1), num(4)}, noBattery: {nil, num(0)}, silent: {}}
	for _, l := range list {
		one, err := svc.One(context.Background(), a, l.VehicleID)
		if err != nil {
			t.Fatal(err)
		}
		for name, v := range map[string]*VehicleLive{"list": &l, "one": one} {
			if got := [2]*float64{v.BatteryV, v.GsmSignal}; !reflect.DeepEqual(got, want[l.VehicleID]) {
				t.Errorf("%s, truck %s: battery and signal %v, want %v", name, l.LicensePlate, got, want[l.VehicleID])
			}
		}
	}
	if _, err := svc.One(context.Background(), a, foreign); err == nil {
		t.Error("a truck of another company was found")
	}
}
