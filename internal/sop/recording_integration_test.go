//go:build integration

package sop

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// queue stands in for the telemetry service's control jobs.
type queue struct {
	sync.Mutex
	jobs   []queued
	states map[string]string // "job/device" -> state; pending when missing
	reads  int
	down   bool
	refuse int // refuse the nth job from now with 403; 0 = none
}

type queued struct {
	ID      string
	Kind    string         `json:"kind"`
	Actor   string         `json:"actor"`
	Devices []string       `json:"device_ids"`
	Minutes int            `json:"expires_in_minutes"`
	Values  map[string]int `json:"values"`
}

func (q *queue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q.Lock()
	defer q.Unlock()
	if q.down {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	const path = "/v1/dashcams/control-jobs"
	if r.Method == http.MethodPost && r.URL.Path == path {
		if q.refuse--; q.refuse == 0 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		j := queued{ID: fmt.Sprintf("cj_%d", len(q.jobs)+1)}
		_ = json.NewDecoder(r.Body).Decode(&j)
		q.jobs = append(q.jobs, j)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{"job_id": j.ID})
		return
	}
	q.reads++
	id := strings.TrimPrefix(r.URL.Path, path+"/")
	for _, j := range q.jobs {
		if j.ID != id {
			continue
		}
		targets := []map[string]string{}
		for _, d := range j.Devices {
			s := q.states[id+"/"+d]
			if s == "" {
				s = "pending"
			}
			targets = append(targets, map[string]string{"device_id": d, "status": s})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"targets": targets})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func recordingFixture(t *testing.T) (fixture, *queue) {
	f := newFixture(t)
	q := &queue{states: map[string]string{}}
	srv := httptest.NewServer(q)
	t.Cleanup(srv.Close)
	f.h = NewHandler(f.pool, telemetry.NewClient(srv.URL, "", 5*time.Second)).WithNames(names{"rina": "Rina Admin"})
	return f, q
}

// camera links a dashcam to a new truck and returns its device id.
func (f fixture) camera(tenant int64, name, truckType string, demo bool) string {
	f.t.Helper()
	device := fmt.Sprintf("%s-%d", name, f.tenant)
	v := dbtest.QueryID(f.t, f.pool, tenant, `INSERT INTO vehicles (tenant_id, license_plate, md_truck_type_id) VALUES ($1, $2, $3) RETURNING id`, tenant, "B "+name, truckType)
	dbtest.QueryID(f.t, f.pool, tenant, `INSERT INTO dashcams (tenant_id, vehicle_id, vss_device_id, is_demo) VALUES ($1, $2, $3, $4) RETURNING id`, tenant, v, device, demo)
	return device
}

func (f fixture) status(c int) RecordingStatus {
	f.t.Helper()
	w := f.request(f.tms(), http.MethodGet, "/v1/company/sop/recording-status", "")
	var s RecordingStatus
	if err := json.Unmarshal(w.Body.Bytes(), &s); w.Code != c || err != nil {
		f.t.Fatalf("recording status: %d %s, want %d", w.Code, w.Body, c)
	}
	return s
}

func TestRecordingLengthReachesTheCamerasIntegration(t *testing.T) {
	f, q := recordingFixture(t)
	a, b, c := f.camera(f.tenant, "A", "cdd", false), f.camera(f.tenant, "B", "cdd", false), f.camera(f.tenant, "C", "tronton", false)
	f.camera(f.tenant, "DEMO", "cdd", true)
	rina := f.tms(permDriving, permSensor)
	const weight = `{"events":[{"key":"phone","weight":4}]}`

	if s := f.status(200); s.Cameras != 3 || len(s.NotReceived) != 3 || s.NotReceived[0] != (NotReceived{"B A", "not_sent"}) || q.reads != 0 {
		t.Fatalf("before any save: %+v", s)
	}
	f.save(rina, `{"sensors":{"door":false}}`)
	if len(q.jobs) != 0 {
		t.Fatalf("a save without events sent %+v", q.jobs)
	}

	_, tag, _ := f.get()
	w := f.do(rina, http.MethodPut, `{"events":[{"key":"phone","recording_s":15,"scope":{"truck_types":["cdd"]}}]}`, "If-Match", tag)
	if w.Code != 200 || len(q.jobs) != 2 {
		t.Fatalf("save: %d %s, jobs %+v", w.Code, w.Body, q.jobs)
	}
	in, out := q.jobs[0], q.jobs[1]
	if !reflect.DeepEqual(in.Devices, []string{a, b}) || !reflect.DeepEqual(out.Devices, []string{c}) ||
		in.Values["dms.phone.pre_record_s"] != 10 || out.Values["dms.phone.pre_record_s"] != 5 || len(in.Values) != 6 ||
		in.Kind != "setting_values" || in.Minutes != 10080 || in.Actor != fmt.Sprintf("fms:Rina Admin (company %d, rina)", f.tenant) {
		t.Fatalf("jobs %+v", q.jobs)
	}
	if _, now, _ := f.get(); now != w.Header().Get("ETag") {
		t.Error("sending changed the version the save returned")
	}
	if s := f.status(200); s.Pending != 3 || len(s.NotReceived) != 0 {
		t.Errorf("queued: %+v", s)
	}
	f.save(rina, weight)
	if len(q.jobs) != 2 {
		t.Errorf("a weight was saved while every camera waits, sent %+v", q.jobs[2:])
	}

	q.states = map[string]string{"cj_1/" + a: "done", "cj_1/" + b: "failed", "cj_2/" + c: "expired"}
	want := RecordingStatus{Cameras: 3, Received: 1, Failed: 1, Expired: 1, NotReceived: []NotReceived{{"B B", "failed"}, {"B C", "expired"}}}
	if s := f.status(200); !reflect.DeepEqual(s, want) {
		t.Errorf("got %+v, want %+v", s, want)
	}
	f.save(rina, `{"sensors":{"door":true}}`)
	if len(q.jobs) != 2 {
		t.Errorf("a save without events sent again: %+v", q.jobs[2:])
	}
	f.save(rina, weight)
	if len(q.jobs) != 4 || !reflect.DeepEqual(q.jobs[2].Devices, []string{b}) || !reflect.DeepEqual(q.jobs[3].Devices, []string{c}) || q.jobs[2].Values["dms.phone.pre_record_s"] != 10 {
		t.Fatalf("saved again: %+v", q.jobs[2:])
	}
	// cj_2 held only the camera that is now in cj_4.
	if ids := f.jobIDs(); !reflect.DeepEqual(ids, []string{"cj_1", "cj_3", "cj_4"}) {
		t.Errorf("stored jobs %v", ids)
	}
	if s := f.status(200); s.Received != 1 || s.Pending != 2 || s.Cameras != 3 || len(s.NotReceived) != 0 {
		t.Errorf("a camera in two jobs counts by the newest: %+v", s)
	}

	dbtest.Exec(t, f.pool, f.tenant, `DELETE FROM dashcams WHERE vss_device_id = $1`, b)
	if s := f.status(200); s.Cameras != 2 || s.Received+s.Pending != 2 {
		t.Errorf("a removed camera is still counted: %+v", s)
	}
}

func (f fixture) jobIDs() []string {
	f.t.Helper()
	var ids []string
	row, err := f.pool.Begin(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = row.Rollback(context.Background()) }()
	if _, err := row.Exec(context.Background(), `SELECT set_config('app.current_tenant', $1, true)`, fmt.Sprint(f.tenant)); err != nil {
		f.t.Fatal(err)
	}
	if err := row.QueryRow(context.Background(), `SELECT recording_job_ids FROM company_sop_settings WHERE tenant_id = $1`, f.tenant).Scan(&ids); err != nil {
		f.t.Fatal(err)
	}
	return ids
}

func TestRecordingLengthTelemetryDownIntegration(t *testing.T) {
	f, q := recordingFixture(t)
	a, b := f.camera(f.tenant, "A", "cdd", false), f.camera(f.tenant, "B", "tronton", false)
	rina := f.tms(permDriving)
	const save = `{"events":[{"key":"phone","recording_s":20,"scope":{"truck_types":["cdd"]}}]}`

	f.save(rina, `{"events":[{"key":"phone","recording_s":12}]}`)
	q.states["cj_1/"+a], q.states["cj_1/"+b] = "done", "done"
	q.down = true
	f.save(rina, save)
	if ids := f.jobIDs(); len(ids) != 0 {
		t.Errorf("the old jobs still say the cameras are up to date: %v", ids)
	}
	if s := f.status(200); len(s.NotReceived) != 2 || s.Received != 0 {
		t.Errorf("after a failed send: %+v", s)
	}

	// Saving the same again sends; a job refused halfway keeps the one before it.
	q.down, q.refuse = false, 2
	f.save(rina, save)
	if s := f.status(200); s.Pending != 1 || !reflect.DeepEqual(s.NotReceived, []NotReceived{{"B B", "not_sent"}}) {
		t.Errorf("one of two jobs refused: %+v", s)
	}
	f.save(rina, save)
	if s := f.status(200); s.Pending != 2 {
		t.Errorf("saved once more: %+v", s)
	}

	q.down = true
	f.refused(f.request(rina, http.MethodGet, "/v1/company/sop/recording-status", ""), http.StatusBadGateway, "TELEMETRY_UNAVAILABLE", "")
	f.save(rina, save)
	q.down = false
	if s := f.status(200); s.Pending != 2 {
		t.Errorf("a failed check lost the jobs: %+v", s)
	}
	// Jobs the telemetry service no longer knows.
	q.jobs = nil
	if s := f.status(200); len(s.NotReceived) != 2 {
		t.Errorf("jobs gone: %+v", s)
	}

	reads := q.reads
	off := []string{}
	for k := range eventAlerts {
		off = append(off, fmt.Sprintf(`{"key":%q,"active":false}`, k))
	}
	f.save(rina, `{"events":[`+strings.Join(off, ",")+`]}`)
	if s := f.status(200); s.Cameras != 0 || len(s.NotReceived) != 0 || len(q.jobs) != 0 || q.reads != reads {
		t.Errorf("every dashcam event off: %+v, jobs %+v", s, q.jobs)
	}
}

func TestRecordingLengthOfASharedCameraIntegration(t *testing.T) {
	f, q := recordingFixture(t)
	other := f
	other.tenant = dbtest.Tenant(t, f.pool, "sop demo account")
	cam := f.camera(f.tenant, "SHARED", "cdd", false)
	v := dbtest.QueryID(t, f.pool, other.tenant, `INSERT INTO vehicles (tenant_id, license_plate) VALUES ($1, 'DEMO') RETURNING id`, other.tenant)
	dbtest.QueryID(t, f.pool, other.tenant, `INSERT INTO dashcams (tenant_id, vehicle_id, vss_device_id, is_demo) VALUES ($1, $2, $3, true) RETURNING id`, other.tenant, v, cam)

	const save = `{"events":[{"key":"phone","recording_s":30}]}`
	other.save(other.tms(permDriving), save)
	if s := other.status(200); len(q.jobs) != 0 || s.Cameras != 0 {
		t.Fatalf("the demo account changed the owner's camera: %+v, %+v", q.jobs, s)
	}
	f.save(f.tms(permDriving), save)
	if len(q.jobs) != 1 || !reflect.DeepEqual(q.jobs[0].Devices, []string{cam}) {
		t.Fatalf("the owner: %+v", q.jobs)
	}
	if s := other.status(200); s.Cameras != 0 || s.Pending != 0 {
		t.Errorf("another company sees %+v", s)
	}
}

func TestSavesReachTheCamerasInOrderIntegration(t *testing.T) {
	f, q := recordingFixture(t)
	f.camera(f.tenant, "A", "cdd", false)
	var wg sync.WaitGroup
	for n := 8; n <= 35; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.do(f.tms(permDriving), http.MethodPut, fmt.Sprintf(`{"events":[{"key":"phone","recording_s":%d}]}`, n))
		}()
	}
	wg.Wait()
	s, _, _ := f.get()
	i := slices.IndexFunc(s.Events, func(e EventSetting) bool { return e.Key == "phone" })
	last := q.jobs[len(q.jobs)-1]
	if last.Values["dms.phone.pre_record_s"] != int(*s.Events[i].RecordingS)-5 {
		t.Errorf("stored %d s, the camera ends with %v", *s.Events[i].RecordingS, last.Values)
	}
	if ids := f.jobIDs(); !reflect.DeepEqual(ids, []string{last.ID}) {
		t.Errorf("stored jobs %v, last sent %s", ids, last.ID)
	}
}
