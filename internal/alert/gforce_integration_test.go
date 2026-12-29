//go:build integration

package alert

import (
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/platform/dbtest"
)

func TestListSendsTheGforceOfAHarshEvent(t *testing.T) {
	f := newFixture(t)
	a, b := f.truck("B 1 G", "", "", nil), f.truck("B 2 G", "", "", nil)
	at := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	n := 0
	event := func(truck int64, source, kind string, at time.Time, g any) {
		n++
		dbtest.Exec(t, f.pool, f.tenant, `INSERT INTO driving_events (tenant_id, source, vehicle_id, vss_device_id, telemetry_alarm_id, event_code, kind, gforce, occurred_at)
			VALUES ($1, $2, $3, 'x', $4, 0, $5, $6, $7)`, f.tenant, source, truck, n, kind, g, at)
	}
	want := map[int64]float64{}
	dev := func(id int64, source string) int64 {
		dbtest.Exec(t, f.pool, f.tenant, `UPDATE alerts SET device_source = $2 WHERE id = $1`, id, source)
		return id
	}
	event(a, "teltonika", "braking", at, 0.45)
	event(a, "camera", "braking", at, 0.61)
	event(a, "teltonika", "cornering", at, 0.9)
	event(b, "teltonika", "braking", at.Add(time.Second), 0.7)
	event(b, "camera", "acceleration", at, nil)
	want[dev(f.alert(a, "HARSH_BRAKING", at), "gps")] = 0.45
	want[dev(f.alert(a, "HARSH_BRAKING", at), "camera")] = 0.61
	want[dev(f.alert(b, "HARSH_BRAKING", at), "gps")] = 0
	want[dev(f.alert(b, "HARSH_ACCEL", at), "camera")] = 0
	want[dev(f.alert(a, "SOP_OVERSPEED", at), "gps")] = 0

	var list struct{ Items []DTO }
	f.read("/v1/alerts?limit=50", &list)
	if len(list.Items) != len(want) {
		t.Fatalf("%d alerts, want %d", len(list.Items), len(want))
	}
	for _, i := range list.Items {
		got := 0.0
		if i.Gforce != nil {
			got = *i.Gforce
		}
		if got != want[i.ID] {
			t.Errorf("%s of %s: %v g, want %v", *i.AlertCode, *i.LicensePlate, got, want[i.ID])
		}
	}
}
