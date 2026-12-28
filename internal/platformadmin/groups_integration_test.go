//go:build integration

package platformadmin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	mdv1 "github.com/karlo/fms-backend/internal/platform/genproto/karlo/masterdata/v1"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/platform/mdwrite"
)

// fakeMD is master data's register: gRPC reads and HTTP writes over the same rows.
type fakeMD struct {
	mdv1.UnimplementedMasterDataServiceServer
	groups     []*mdv1.TruckGroup
	trucks     []*mdv1.Truck
	refuse     string // the truck or group name it refuses
	trucksDown bool
	writes     []string
}

func (f *fakeMD) ListTruckGroups(context.Context, *mdv1.ListTruckGroupsRequest) (*mdv1.ListTruckGroupsResponse, error) {
	return &mdv1.ListTruckGroupsResponse{Groups: f.groups}, nil
}

func (f *fakeMD) ListTrucks(context.Context, *mdv1.ListTrucksRequest) (*mdv1.ListTrucksResponse, error) {
	if f.trucksDown {
		return nil, errors.New("down")
	}
	return &mdv1.ListTrucksResponse{Trucks: f.trucks}, nil
}

func (f *fakeMD) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name, TruckGroupID string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	f.writes = append(f.writes, r.Header.Get("X-Acting-For")+" "+r.Method+" "+id+" "+body.Name+body.TruckGroupID)
	if f.refuse != "" && (f.refuse == id || f.refuse == body.Name) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPost {
		id = fmt.Sprintf("md-new-%s", body.Name)
		f.groups = append(f.groups, &mdv1.TruckGroup{Id: id, Name: body.Name})
	}
	for _, t := range f.trucks {
		if t.Id == id {
			t.TruckGroupId = body.TruckGroupID
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]string{"id": id}})
}

type companies map[int64]string

func (c companies) CompanyForTenant(_ context.Context, id int64) (string, bool) {
	v, ok := c[id]
	return v, ok
}

func backfillRouter(t *testing.T, pool *db.Pool, md *fakeMD, dir companies) http.Handler {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	mdv1.RegisterMasterDataServiceServer(g, md)
	go func() { _ = g.Serve(l) }()
	t.Cleanup(g.Stop)
	read, err := mdclient.New(l.Addr().String(), "test", "t")
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(md)
	t.Cleanup(web.Close)
	r := chi.NewRouter()
	NewHandler(pool, nil).WithMasterData(mdwrite.New(web.URL, 0)).WithResolver(dir).WithMasterDataClient(read).Routes(r)
	return r
}

func callBackfill(t *testing.T, h http.Handler, query string) (int, GroupsBackfillResult) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/platform/groups-backfill"+query, nil)
	req = req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{Role: auth.RolePlatformAdmin}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var res GroupsBackfillResult
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, res
}

// linkedGroups lists the tenant's groups as "name=master-data id".
func linkedGroups(t *testing.T, pool *db.Pool, tid int64) string {
	t.Helper()
	var got string
	if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT COALESCE(string_agg(name || '=' || COALESCE(master_data_id, ''), ' ' ORDER BY id), '') FROM fleet_groups`).Scan(&got)
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

// addTruck adds a truck in a group; an empty mdID leaves it unlinked.
func addTruck(t *testing.T, pool *db.Pool, tid int64, plate, mdID string, group int64) {
	t.Helper()
	dbtest.Exec(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate, master_data_id, fleet_group_id) VALUES ($1, $2, NULLIF($3, ''), $4)`, tid, plate, mdID, group)
}

func addGroup(t *testing.T, pool *db.Pool, tid int64, name, mdID string) int64 {
	t.Helper()
	return dbtest.QueryID(t, pool, tid, `INSERT INTO fleet_groups (tenant_id, name, master_data_id) VALUES ($1, $2, NULLIF($3, '')) RETURNING id`, tid, name, mdID)
}

func TestGroupsBackfillIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "groups backfill")
	other := dbtest.Tenant(t, pool, "groups backfill other")
	linked := addGroup(t, pool, tid, "Linked", "gb-linked")
	adopt := addGroup(t, pool, tid, "Depo-1", "")
	fresh := addGroup(t, pool, tid, "New", "")
	addTruck(t, pool, tid, "A SAME", "gb-same", linked)
	addTruck(t, pool, tid, "B EMPTY", "gb-empty", linked)
	addTruck(t, pool, tid, "C DIFF", "gb-diff", linked)
	addTruck(t, pool, tid, "D ADOPT", "gb-adopt", adopt)
	addTruck(t, pool, tid, "E NEW", "gb-new", fresh)
	addTruck(t, pool, tid, "F UNLINKED", "", linked)
	addGroup(t, pool, other, "Other", "")

	md := &fakeMD{
		groups: []*mdv1.TruckGroup{{Id: "gb-linked", Name: "Linked"}, {Id: "gb-depo", Name: "DEPO 1"}},
		trucks: []*mdv1.Truck{{Id: "gb-same", TruckGroupId: "gb-linked"}, {Id: "gb-empty"}, {Id: "gb-diff", TruckGroupId: "gb-depo"}, {Id: "gb-adopt"}, {Id: "gb-new"}},
	}
	h := backfillRouter(t, pool, md, companies{tid: "co-1", other: "co-2"})
	one := fmt.Sprintf("?account_id=%d", tid)

	different := []GroupsBackfillVehicle{{LicensePlate: "C DIFF", TMSGroup: "DEPO 1", FMSGroup: "Linked"}}
	want := GroupsBackfillResult{
		GroupsBackfillCounts: GroupsBackfillCounts{Accounts: 1, GroupsAdopted: 1, GroupsCreated: 1, VehiclesSet: 3, VehiclesDifferent: 1, VehiclesUnpaired: 1},
		Companies: []GroupsBackfillCompany{{
			AccountID: tid, Name: "groups backfill", GroupsToCreate: []string{"New"}, GroupsSameName: []string{}, Errors: []string{},
			VehiclesToSet:     []GroupsBackfillVehicle{{LicensePlate: "B EMPTY", FMSGroup: "Linked"}, {LicensePlate: "D ADOPT", FMSGroup: "Depo-1"}, {LicensePlate: "E NEW", FMSGroup: "New"}},
			VehiclesDifferent: different,
		}},
	}
	for _, query := range []string{one, one + "&apply=1", one + "&apply=false"} {
		if code, got := callBackfill(t, h, query); code != http.StatusOK || !reflect.DeepEqual(got, want) {
			t.Fatalf("preview %s: %d\n got %+v\nwant %+v", query, code, got, want)
		}
	}
	if groups := linkedGroups(t, pool, tid); len(md.writes) != 0 || groups != "Linked=gb-linked Depo-1= New=" {
		t.Fatalf("a preview wrote: master data %q, FMS %q", md.writes, groups)
	}

	want.Applied = true
	if _, got := callBackfill(t, h, one+"&apply=true"); !reflect.DeepEqual(got, want) {
		t.Fatalf("apply:\n got %+v\nwant %+v", got, want)
	}
	if groups := linkedGroups(t, pool, tid); groups != "Linked=gb-linked Depo-1=gb-depo New=md-new-New" {
		t.Fatalf("groups after apply: %q", groups)
	}
	if groups := linkedGroups(t, pool, other); groups != "Other=" {
		t.Fatalf("another account was changed: %q", groups)
	}
	wantWrites := []string{"co-1 POST vehicleGroup New", "co-1 PUT gb-empty gb-linked", "co-1 PUT gb-adopt gb-depo", "co-1 PUT gb-new md-new-New"}
	if !reflect.DeepEqual(md.writes, wantWrites) {
		t.Fatalf("writes %q, want %q", md.writes, wantWrites)
	}

	md.writes = nil
	_, got := callBackfill(t, h, one+"&apply=true")
	if want := (GroupsBackfillCounts{Accounts: 1, VehiclesDifferent: 1, VehiclesUnpaired: 1}); got.GroupsBackfillCounts != want || len(md.writes) != 0 {
		t.Fatalf("second run: %+v, writes %q", got.GroupsBackfillCounts, md.writes)
	}

	for query, want := range map[string]int{"?account_id=x": http.StatusBadRequest, "?account_id=-1": http.StatusNotFound} {
		if code, _ := callBackfill(t, h, query); code != want {
			t.Errorf("%s: %d, want %d", query, code, want)
		}
	}
	if _, got := callBackfill(t, h, ""); got.Accounts < 2 {
		t.Errorf("without account_id: %d accounts, want every one", got.Accounts)
	}
}

func TestGroupsBackfillFailuresIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	for name, c := range map[string]struct {
		spoil  func(*fakeMD, companies, int64)
		want   GroupsBackfillCounts
		groups string
		writes int
	}{
		"company unknown": {func(_ *fakeMD, dir companies, tid int64) { delete(dir, tid) },
			GroupsBackfillCounts{Accounts: 1, AccountsFailed: 1}, "Linked=gf-linked New=", 0},
		"trucks not readable": {func(md *fakeMD, _ companies, _ int64) { md.trucksDown = true },
			GroupsBackfillCounts{Accounts: 1, AccountsFailed: 1}, "Linked=gf-linked New=", 0},
		"its name belongs to a linked group": {func(md *fakeMD, _ companies, _ int64) { md.groups[0].Name = "New" },
			GroupsBackfillCounts{Accounts: 1, GroupsFailed: 1, VehiclesSet: 1, VehiclesFailed: 1}, "Linked=gf-linked New=", 1},
		"group refused": {func(md *fakeMD, _ companies, _ int64) { md.refuse = "New" },
			GroupsBackfillCounts{Accounts: 1, GroupsFailed: 1, VehiclesSet: 1, VehiclesFailed: 1}, "Linked=gf-linked New=", 2},
		"truck refused": {func(md *fakeMD, _ companies, _ int64) { md.refuse = "gf-a" },
			GroupsBackfillCounts{Accounts: 1, GroupsCreated: 1, VehiclesSet: 1, VehiclesFailed: 1}, "Linked=gf-linked New=md-new-New", 3},
	} {
		t.Run(name, func(t *testing.T) {
			tid := dbtest.Tenant(t, pool, "groups backfill failure")
			addTruck(t, pool, tid, "A", "gf-a", addGroup(t, pool, tid, "Linked", "gf-linked"))
			addTruck(t, pool, tid, "B", "gf-b", addGroup(t, pool, tid, "New", ""))
			md := &fakeMD{groups: []*mdv1.TruckGroup{{Id: "gf-linked", Name: "Linked"}}, trucks: []*mdv1.Truck{{Id: "gf-a"}, {Id: "gf-b"}}}
			dir := companies{tid: "co"}
			c.spoil(md, dir, tid)
			_, got := callBackfill(t, backfillRouter(t, pool, md, dir), fmt.Sprintf("?apply=true&account_id=%d", tid))
			if got.GroupsBackfillCounts != c.want || len(got.Companies) != 1 || len(got.Companies[0].Errors) == 0 {
				t.Errorf("got %+v, want %+v with an error", got, c.want)
			}
			if groups := linkedGroups(t, pool, tid); groups != c.groups || len(md.writes) != c.writes {
				t.Errorf("groups %q, writes %q", groups, md.writes)
			}
		})
	}
}

func TestGroupsBackfillSkipsAccountsWithoutGroupsIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "no groups")
	h := backfillRouter(t, pool, &fakeMD{}, companies{})
	if _, got := callBackfill(t, h, fmt.Sprintf("?account_id=%d", tid)); got.GroupsBackfillCounts != (GroupsBackfillCounts{}) || len(got.Companies) != 0 {
		t.Errorf("got %+v, want nothing to do", got)
	}
}
