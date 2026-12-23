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
	"google.golang.org/grpc"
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
	bodies []*mdv1.CatalogItem
	down   bool
}

func (f *fakeMasterData) ListTrucks(context.Context, *mdv1.ListTrucksRequest) (*mdv1.ListTrucksResponse, error) {
	return &mdv1.ListTrucksResponse{Trucks: []*mdv1.Truck{f.truck}}, nil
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
	iam, err := iamclient.New(serve(t, func(s *grpc.Server) { authv1.RegisterAuthServiceServer(s, &fakeAuth{tenant: tid}) }), "test", "t")
	if err != nil {
		t.Fatal(err)
	}
	md, err := mdclient.New(serve(t, func(s *grpc.Server) { mdv1.RegisterMasterDataServiceServer(s, fake) }), "test", "t")
	if err != nil {
		t.Fatal(err)
	}

	sync := func(when, wantType string, wantCargo ...string) {
		t.Helper()
		// A new catalogue each time: the cache would hide a change.
		s := New(pool, tenantdir.New(iam, time.Minute), md).WithCatalog(catalog.New(md))
		if err := s.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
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
