//go:build integration

package vehicle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/platform/mdwrite"
)

// fakeMD answers master data's vehicle writes and keeps them as "METHOD group".
type fakeMD struct {
	refuseGroup bool
	calls       []string
}

func (f *fakeMD) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct{ TruckGroupID string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.calls = append(f.calls, r.Method+" "+body.TruckGroupID)
	if f.refuseGroup && body.TruckGroupID != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	_, _ = w.Write([]byte(`{"success":true,"data":{"id":"vg-new"}}`))
}

func ptr[T any](v T) *T { return &v }

func TestTruckGroupGoesToMasterDataFirstIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	for name, c := range map[string]struct {
		truck, status string // master-data id and FMS status
		group         string // the new group's master-data id
		refuse        bool
		req           UpdateRequest
		wantErr       bool
		wantMoved     bool
		wantStatus    string
		wantCalls     []string
	}{
		"moved":              {truck: "vg-t", status: "active", group: "vg-b", wantMoved: true, wantStatus: "active", wantCalls: []string{"PUT vg-b"}},
		"refused":            {truck: "vg-t", status: "active", group: "vg-b", refuse: true, req: UpdateRequest{Notes: ptr("x")}, wantErr: true, wantStatus: "active", wantCalls: []string{"PUT vg-b"}},
		"refused, archiving": {truck: "vg-t", status: "active", group: "vg-b", refuse: true, req: UpdateRequest{Status: ptr("archive")}, wantErr: true, wantStatus: "active", wantCalls: []string{"PUT vg-b"}},
		"with other fields":  {truck: "vg-t", status: "active", group: "vg-b", req: UpdateRequest{Notes: ptr("x")}, wantMoved: true, wantStatus: "active", wantCalls: []string{"PUT vg-b", "PUT "}},
		"truck not linked":   {status: "active", group: "vg-b", refuse: true, wantMoved: true, wantStatus: "active"},
		"group not linked":   {truck: "vg-t", status: "active", refuse: true, wantMoved: true, wantStatus: "active"},
		"already archived":   {truck: "vg-t", status: "archive", group: "vg-b", refuse: true, wantMoved: true, wantStatus: "archive"},
	} {
		t.Run(name, func(t *testing.T) {
			md := &fakeMD{refuseGroup: c.refuse}
			web := httptest.NewServer(md)
			defer web.Close()
			svc := NewService(pool).WithMasterData(mdwrite.New(web.URL, 0))
			tid := dbtest.Tenant(t, pool, "truck group")
			group := func(name, mdID string) int64 {
				return dbtest.QueryID(t, pool, tid, `INSERT INTO fleet_groups (tenant_id, name, master_data_id) VALUES ($1, $2, NULLIF($3, '')) RETURNING id`, tid, name, mdID)
			}
			from, to := group("A", "vg-a"), group("B", c.group)
			id := dbtest.QueryID(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate, master_data_id, status, fleet_group_id) VALUES ($1, 'B 1 VG', NULLIF($2, ''), $3, $4) RETURNING id`, tid, c.truck, c.status, from)

			c.req.FleetGroupID = &to
			_, err := svc.Update(context.Background(), tid, id, mdwrite.Caller{}, c.req)
			got, getErr := svc.Get(context.Background(), tid, id)
			if getErr != nil {
				t.Fatal(getErr)
			}
			want := from
			if c.wantMoved {
				want = to
			}
			if (err != nil) != c.wantErr || *got.FleetGroupID != want || got.Status != c.wantStatus || (c.wantErr && got.Notes != nil) {
				t.Errorf("err %v, group %d, status %s, notes %v; want error %v, group %d, status %s", err, *got.FleetGroupID, got.Status, got.Notes, c.wantErr, want, c.wantStatus)
			}
			if !reflect.DeepEqual(md.calls, c.wantCalls) {
				t.Errorf("calls %q, want %q", md.calls, c.wantCalls)
			}

			md.calls = nil
			if _, err := svc.Update(context.Background(), tid, id, mdwrite.Caller{}, UpdateRequest{FleetGroupID: &want}); err != nil || md.calls != nil {
				t.Errorf("saving the same group: err %v, calls %q", err, md.calls)
			}
		})
	}
}

func TestNewTruckIsCreatedInItsGroupIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	md := &fakeMD{}
	web := httptest.NewServer(md)
	defer web.Close()
	svc := NewService(pool).WithMasterData(mdwrite.New(web.URL, 0))
	tid, other := dbtest.Tenant(t, pool, "new truck"), dbtest.Tenant(t, pool, "new truck other")
	insert := `INSERT INTO fleet_groups (tenant_id, name, master_data_id) VALUES ($1, 'A', $2) RETURNING id`
	group := dbtest.QueryID(t, pool, tid, insert, tid, "vg-create")
	foreign := dbtest.QueryID(t, pool, other, insert, other, "vg-foreign")

	if _, err := svc.Create(context.Background(), tid, mdwrite.Caller{}, CreateRequest{LicensePlate: "B 2 VG", FleetGroupID: &foreign}); err == nil || md.calls != nil {
		t.Errorf("another company's group: err %v, calls %q; want an error and none", err, md.calls)
	}
	md.refuseGroup = true
	if _, err := svc.Create(context.Background(), tid, mdwrite.Caller{}, CreateRequest{LicensePlate: "B 2 VG", FleetGroupID: &group}); err == nil {
		t.Error("a refused truck was created")
	}
	md.refuseGroup, md.calls = false, nil
	got, err := svc.Create(context.Background(), tid, mdwrite.Caller{}, CreateRequest{LicensePlate: "B 2 VG", FleetGroupID: &group})
	if err != nil || *got.FleetGroupID != group {
		t.Fatalf("created %+v, err %v", got, err)
	}
	// The second call only stamps the FMS id.
	if want := []string{"POST vg-create", "PUT "}; !reflect.DeepEqual(md.calls, want) {
		t.Errorf("calls %q, want %q", md.calls, want)
	}
}

func TestTruckNotSavedHereAfterMasterDataMovedItIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	md := &fakeMD{}
	web := httptest.NewServer(md)
	defer web.Close()
	svc := NewService(pool).WithMasterData(mdwrite.New(web.URL, 0))
	tid := dbtest.Tenant(t, pool, "local save fails")
	group := dbtest.QueryID(t, pool, tid, `INSERT INTO fleet_groups (tenant_id, name, master_data_id) VALUES ($1, 'A', 'vg-local') RETURNING id`, tid)
	id := dbtest.QueryID(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate, master_data_id) VALUES ($1, 'MINE', 'vg-local-truck') RETURNING id`, tid)

	_, err := svc.Update(context.Background(), tid, id, mdwrite.Caller{}, UpdateRequest{Status: ptr("not a status"), FleetGroupID: &group})
	got, getErr := svc.Get(context.Background(), tid, id)
	if getErr != nil {
		t.Fatal(getErr)
	}
	// Only the group reached master data; the sync brings it here.
	if want := []string{"PUT vg-local"}; err == nil || got.FleetGroupID != nil || !reflect.DeepEqual(md.calls, want) {
		t.Errorf("err %v, truck %+v, calls %q; want an error, nothing saved, %q", err, got, md.calls, want)
	}
}
