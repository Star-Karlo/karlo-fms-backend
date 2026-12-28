//go:build integration

package vehiclesync_test

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/karlo/fms-backend/internal/platform/dbtest"
	mdv1 "github.com/karlo/fms-backend/internal/platform/genproto/karlo/masterdata/v1"
)

func TestDeletedTruckIsArchivedIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "deleted truck")
	kept := &mdv1.Truck{Id: "md-del-kept", PoliceNumber: "A 1"}
	gone := &mdv1.Truck{Id: "md-del-gone", PoliceNumber: "B 1"}
	fake := &fakeMasterData{truck: kept, others: []*mdv1.Truck{gone}}
	once := passes(t, pool, tid, fake)
	once()
	dbtest.Exec(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate) VALUES ($1, 'C 1')`, tid)

	fake.others = nil
	for range 2 {
		once()
		wantLive(t, pool, tid, "A 1|active|-|md-del-kept", "B 1|archive|-|-", "C 1|active|-|-")
	}

	fake.others = []*mdv1.Truck{{Id: "md-del-again", PoliceNumber: "B1"}}
	once()
	wantLive(t, pool, tid, "A 1|active|-|md-del-kept", "B1|active|-|md-del-again", "C 1|active|-|-")
}

func TestReloadedMasterDataArchivesNothingIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "reloaded master data")
	fake := &fakeMasterData{
		truck:  &mdv1.Truck{Id: "md-old-1", PoliceNumber: "A 1"},
		others: []*mdv1.Truck{{Id: "md-old-2", PoliceNumber: "B 1"}},
	}
	once := passes(t, pool, tid, fake)
	once()

	fake.truck = &mdv1.Truck{Id: "md-new-1", PoliceNumber: "A 1"}
	fake.others = []*mdv1.Truck{{Id: "md-new-2", PoliceNumber: "B1", LengthM: proto.Float64(123)}}
	for range 2 {
		once()
		wantLive(t, pool, tid, "A 1|active|-|md-new-1", "B 1|active|-|-")
	}
}

func TestTruckMissingFromOneReadStaysActiveIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "truck missing from one read")
	fake := &fakeMasterData{
		truck:  &mdv1.Truck{Id: "md-miss-1", PoliceNumber: "A 1"},
		others: []*mdv1.Truck{{Id: "md-miss-2", PoliceNumber: "B 1"}},
	}
	once := passes(t, pool, tid, fake)
	once()

	fake.unread = "md-miss-2"
	once()
	wantLive(t, pool, tid, "A 1|active|-|md-miss-1", "B 1|active|-|-")
	once()
	wantLive(t, pool, tid, "A 1|active|-|md-miss-1", "B 1|active|-|md-miss-2")
}

func TestPlateOfADeletedTruckGivenToAnotherIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "plate given to another truck")
	fake := &fakeMasterData{
		truck:  &mdv1.Truck{Id: "md-reuse-1", PoliceNumber: "A 1"},
		others: []*mdv1.Truck{{Id: "md-reuse-2", PoliceNumber: "B 1"}},
	}
	once := passes(t, pool, tid, fake)
	once()

	fake.truck = &mdv1.Truck{Id: "md-reuse-1", PoliceNumber: "B 1"}
	fake.others = nil
	for range 2 {
		once()
		got := liveRows(t, pool, tid)
		slices.Sort(got)
		if want := []string{"B 1|active|-|md-reuse-1", "B 1|archive|-|-"}; !slices.Equal(got, want) {
			t.Fatalf("live view rows\n got %q\nwant %q", got, want)
		}
	}
}
