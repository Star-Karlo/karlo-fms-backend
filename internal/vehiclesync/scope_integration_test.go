//go:build integration

package vehiclesync

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/karlo/fms-backend/internal/platform/catalog"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	authv1 "github.com/karlo/fms-backend/internal/platform/genproto/karlo/auth/v1"
	mdv1 "github.com/karlo/fms-backend/internal/platform/genproto/karlo/masterdata/v1"
	"github.com/karlo/fms-backend/internal/platform/iamclient"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/platform/tenantdir"
)

type fakeAuth struct {
	authv1.UnimplementedAuthServiceServer
	tenant int64
}

func (f *fakeAuth) ListCompanies(context.Context, *authv1.ListCompaniesRequest) (*authv1.ListCompaniesResponse, error) {
	return &authv1.ListCompaniesResponse{Total: 1, Companies: []*authv1.Company{{Id: "company", Name: "sync", FmsTenantId: f.tenant}}}, nil
}

type fakeMasterData struct {
	mdv1.UnimplementedMasterDataServiceServer
	truck  *mdv1.Truck
	others []*mdv1.Truck
	bodies []*mdv1.CatalogItem
	down   bool
}

func (f *fakeMasterData) ListTrucks(context.Context, *mdv1.ListTrucksRequest) (*mdv1.ListTrucksResponse, error) {
	return &mdv1.ListTrucksResponse{Trucks: append([]*mdv1.Truck{f.truck}, f.others...)}, nil
}

func (f *fakeMasterData) ListCatalogItems(_ context.Context, r *mdv1.ListCatalogItemsRequest) (*mdv1.ListCatalogItemsResponse, error) {
	if f.down {
		return nil, errors.New("catalogue is down")
	}
	if r.GetKind() != mdv1.CatalogKind_CATALOG_KIND_TRUCK_BODY {
		return &mdv1.ListCatalogItemsResponse{}, nil
	}
	return &mdv1.ListCatalogItemsResponse{Items: f.bodies}, nil
}

func serve(t *testing.T, register func(*grpc.Server)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	register(s)
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	return l.Addr().String()
}

// passes returns a function that runs one pass for the tenant against the fake.
func passes(t *testing.T, pool *db.Pool, tid int64, fake *fakeMasterData) func() {
	t.Helper()
	return passesWith(t, pool, tid, fake, false)
}

// passesWith also says whether group membership is projected.
func passesWith(t *testing.T, pool *db.Pool, tid int64, fake *fakeMasterData, membership bool) func() {
	t.Helper()
	iam, err := iamclient.New(serve(t, func(s *grpc.Server) { authv1.RegisterAuthServiceServer(s, &fakeAuth{tenant: tid}) }), "test", "t")
	if err != nil {
		t.Fatal(err)
	}
	md, err := mdclient.New(serve(t, func(s *grpc.Server) { mdv1.RegisterMasterDataServiceServer(s, fake) }), "test", "t")
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		// A new catalogue each time: the cache would hide a change.
		s := New(pool, tenantdir.New(iam, time.Minute), md).WithCatalog(catalog.New(md)).WithGroupMembership(membership)
		if err := s.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScopeColumnsIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "scope sync")
	attrs, err := structpb.NewStruct(map[string]any{"cargoTypeIds": []any{"cargo-1", "cargo-2"}})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeMasterData{
		// No brand, body or head yet: the truck type must not depend on those.
		truck:  &mdv1.Truck{Id: "md-scope-truck", PoliceNumber: "B 77 SC", TruckTypeId: "type-1"},
		bodies: []*mdv1.CatalogItem{{Id: "body-1", Name: "Box", Active: true, Attributes: attrs}, {Id: "body-2", Name: "Bak", Active: true}},
	}
	once := passes(t, pool, tid, fake)

	sync := func(when, wantType string, wantCargo ...string) {
		t.Helper()
		once()
		var truckType *string
		var cargo []string
		if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
			return tx.QueryRow(context.Background(), `SELECT md_truck_type_id, md_cargo_type_ids FROM vehicles`).Scan(&truckType, &cargo)
		}); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if truckType == nil || *truckType != wantType || !slices.Equal(cargo, wantCargo) {
			t.Fatalf("%s: type %v cargo %v, want %s %v", when, truckType, cargo, wantType, wantCargo)
		}
	}
	sync("type only", "type-1")
	fake.truck.TruckBodyId = "body-1"
	sync("with a body", "type-1", "cargo-1", "cargo-2")
	fake.down = true
	sync("catalogue down", "type-1", "cargo-1", "cargo-2")
	fake.down = false
	fake.truck.TruckTypeId = ""
	sync("type no longer sent", "type-1", "cargo-1", "cargo-2")
	fake.truck.TruckBodyId = "body-2"
	sync("a body that lists none", "type-1")

	fake.truck.CargoTypeIds = []string{"own-1"}
	sync("own, on a body that lists none", "type-1", "own-1")
	fake.truck.TruckBodyId = "body-1"
	sync("own win over the body's", "type-1", "own-1")
	fake.down = true
	fake.truck.CargoTypeIds = []string{"own-1", "own-2"}
	sync("own, catalogue down", "type-1", "own-1", "own-2")
	fake.down = false
	// Also what an older master data looks like: the field never arrives.
	fake.truck.CargoTypeIds = nil
	sync("own removed, back to the body's", "type-1", "cargo-1", "cargo-2")
	fake.truck.TruckBodyId = ""
	fake.truck.CargoTypeIds = []string{"own-1"}
	sync("own without a body", "type-1", "own-1")
	fake.truck.CargoTypeIds = nil
	sync("own removed, no body", "type-1")
}

// fleet lists the tenant's trucks as "plate status length cargo", by plate.
func fleet(t *testing.T, pool *db.Pool, tid int64) []string {
	t.Helper()
	var got []string
	if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `
			SELECT COALESCE(array_agg(concat_ws(' ', license_plate, status, COALESCE(length_m, 0), md_cargo_type_ids) ORDER BY license_plate), '{}')
			  FROM vehicles`).Scan(&got)
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

func wantFleet(t *testing.T, pool *db.Pool, tid int64, when string, want ...string) {
	t.Helper()
	if got := fleet(t, pool, tid); !slices.Equal(got, want) {
		t.Fatalf("%s: fleet %q, want %q", when, got, want)
	}
}

func TestBadTruckIsSkippedIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	for name, bad := range map[string]*mdv1.Truck{
		"length":     {LengthM: proto.Float64(123)},
		"width":      {WidthM: proto.Float64(123)},
		"height":     {HeightM: proto.Float64(123)},
		"weight":     {MaxWeightKg: proto.Float64(123)},
		"axles":      {Axles: proto.Int32(1)},
		"fuel tank":  {FuelTankLiters: proto.Float64(0)},
		"fuel ratio": {FuelRatioKmpl: proto.Float64(0)},
	} {
		t.Run(name, func(t *testing.T) {
			tid := dbtest.Tenant(t, pool, "bad truck")
			bad.Id, bad.PoliceNumber = "md-bad-truck", "A BAD"
			once := passes(t, pool, tid, &fakeMasterData{
				truck:  bad,
				others: []*mdv1.Truck{{Id: "md-good-truck", PoliceNumber: "B GOOD", CargoTypeIds: []string{"own-1"}}},
			})
			once()
			wantFleet(t, pool, tid, "after the pass", "B GOOD active 0 {own-1}")
		})
	}
}

func TestSyncedTruckTurnsBadIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "truck turns bad")
	truck := &mdv1.Truck{Id: "md-turns-bad", PoliceNumber: "A OLD", LengthM: proto.Float64(10)}
	good := &mdv1.Truck{Id: "md-stays-good", PoliceNumber: "B OLD"}
	once := passes(t, pool, tid, &fakeMasterData{truck: truck, others: []*mdv1.Truck{good}})
	once()

	truck.PoliceNumber, truck.LengthM, good.PoliceNumber = "A NEW", proto.Float64(123), "B NEW"
	once()
	wantFleet(t, pool, tid, "turned bad", "A OLD active 10 {}", "B NEW active 0 {}")

	truck.LengthM = proto.Float64(12)
	once()
	wantFleet(t, pool, tid, "corrected", "A NEW active 12 {}", "B NEW active 0 {}")
}

func TestOtherErrorsFailTheCompanyIntegration(t *testing.T) {
	cfg := dbtest.Open(t).Config()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "200ms"
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tid := dbtest.Tenant(t, pool, "row locked")
	first := &mdv1.Truck{Id: "md-not-locked", PoliceNumber: "A OLD"}
	locked := &mdv1.Truck{Id: "md-locked", PoliceNumber: "B OLD"}
	once := passes(t, pool, tid, &fakeMasterData{truck: first, others: []*mdv1.Truck{locked}})
	once()

	first.PoliceNumber, locked.PoliceNumber = "A NEW", "B NEW"
	if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
		if _, err := tx.Exec(context.Background(), `SELECT 1 FROM vehicles WHERE license_plate = 'B OLD' FOR UPDATE`); err != nil {
			return err
		}
		once()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantFleet(t, pool, tid, "while locked", "A OLD active 0 {}", "B OLD active 0 {}")

	once()
	wantFleet(t, pool, tid, "lock released", "A NEW active 0 {}", "B NEW active 0 {}")
}

func TestGroupMembershipIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "membership")
	group := func(name string) int64 {
		return dbtest.QueryID(t, pool, tid, `INSERT INTO fleet_groups (tenant_id, name, master_data_id) VALUES ($1, $2, $3) RETURNING id`, tid, name, "ms-"+name)
	}
	a, b := group("a"), group("b")
	truck := &mdv1.Truck{Id: "ms-truck", PoliceNumber: "B 1 MS", TruckGroupId: "ms-a"}
	off, on := passesWith(t, pool, tid, &fakeMasterData{truck: truck}, false), passesWith(t, pool, tid, &fakeMasterData{truck: truck}, true)

	want := func(when string, group int64) {
		t.Helper()
		if got := dbtest.QueryID(t, pool, tid, `SELECT COALESCE(fleet_group_id, 0) FROM vehicles`); got != group {
			t.Fatalf("%s: group %d, want %d", when, got, group)
		}
	}
	off()
	want("switched off", 0)
	on()
	want("added", a)
	truck.TruckGroupId = "ms-b"
	on()
	want("moved", b)
	truck.TruckGroupId = "ms-unknown"
	on()
	want("a group FMS does not have yet", b)
	truck.TruckGroupId = ""
	off()
	want("cleared, switched off", b)
	on()
	want("cleared", 0)
}
