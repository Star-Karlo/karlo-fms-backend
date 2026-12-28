//go:build integration

package vehiclesync_test

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	mdv1 "github.com/karlo/fms-backend/internal/platform/genproto/karlo/masterdata/v1"
	"github.com/karlo/fms-backend/internal/store"
)

// liveRows lists what the live view reads for each of the tenant's trucks, by
// plate, as "plate|status|driver|master data id".
func liveRows(t *testing.T, pool *db.Pool, tid int64) []string {
	t.Helper()
	ctx := context.Background()
	var got []string
	if err := db.Tx(ctx, pool, tid, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM vehicles ORDER BY license_plate COLLATE "C", master_data_id NULLS FIRST`)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		str := func(s *string) string {
			if s == nil {
				return "-"
			}
			return *s
		}
		for _, id := range ids {
			v, err := store.New(tx).GetLiveViewVehicle(ctx, id)
			if err != nil {
				return err
			}
			got = append(got, fmt.Sprintf("%s|%s|%s|%s", v.LicensePlate, v.Status, str(v.DriverName), str(v.MasterDataID)))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

func wantLive(t *testing.T, pool *db.Pool, tid int64, want ...string) {
	t.Helper()
	if got := liveRows(t, pool, tid); !slices.Equal(got, want) {
		t.Fatalf("live view rows\n got %q\nwant %q", got, want)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

func TestDoublePlateNextToGoodTrucksIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "double plate")
	dbtest.Exec(t, pool, tid, `INSERT INTO employees (tenant_id, full_name, master_data_id) VALUES ($1, 'Ani', 'md-ani'), ($1, 'Budi', 'md-budi')`, tid)
	ani, budi := []string{"md-ani"}, []string{"md-budi"}

	linked := &mdv1.Truck{Id: "md-dbl-linked", PoliceNumber: "A 1", DriverIds: ani}
	size := &mdv1.Truck{Id: "md-dbl-size", PoliceNumber: "B 1", DriverIds: ani}
	paired := &mdv1.Truck{Id: "md-dbl-paired", PoliceNumber: "C 1", DriverIds: ani}
	unpaired := &mdv1.Truck{Id: "md-dbl-unpaired", PoliceNumber: "D 1", DriverIds: budi}
	fake := &fakeMasterData{truck: linked, others: []*mdv1.Truck{size, paired, unpaired}}
	once := passes(t, pool, tid, fake)
	once()

	dbtest.Exec(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate) VALUES ($1, 'A1'), ($1, 'F 1'), ($1, 'F1')`, tid)
	linked.DriverIds, paired.DriverIds, unpaired.DriverIds = budi, budi, nil
	size.DriverIds, size.LengthM = budi, proto.Float64(123)
	fake.others = append(fake.others,
		&mdv1.Truck{Id: "md-dbl-new", PoliceNumber: "E 1", DriverIds: ani},
		&mdv1.Truck{Id: "md-dbl-unlinked", PoliceNumber: "F 1", DriverIds: ani})
	logged := captureLog(t)
	once()

	wantLive(t, pool, tid,
		"A 1|active|Budi|md-dbl-linked",
		"A1|active|-|-",
		"B 1|active|Ani|md-dbl-size",
		"C 1|active|Budi|md-dbl-paired",
		"D 1|active|-|md-dbl-unpaired",
		"E 1|active|Ani|md-dbl-new",
		"F 1|active|Ani|md-dbl-unlinked",
		"F1|active|-|-")
	if !strings.Contains(logged.String(), "truck md-dbl-size skipped: update dimensions") {
		t.Errorf("no log line for the truck with a bad size in:\n%s", logged)
	}
	if strings.Contains(logged.String(), "truck md-dbl-unlinked skipped") {
		t.Errorf("the truck with two unlinked rows was skipped:\n%s", logged)
	}
}

func TestOneOfTwoUnlinkedRowsIsLinkedIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "two unlinked rows")
	dbtest.Exec(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate, status) VALUES ($1, 'A-1', 'archive'), ($1, 'A1', 'active'), ($1, 'A 1', 'active')`, tid)
	dbtest.Exec(t, pool, tid, `INSERT INTO trackers (tenant_id, imei) VALUES ($1, '860000000009901')`, tid)
	t.Cleanup(func() {
		dbtest.Exec(t, pool, tid, `UPDATE vehicles SET tracker_id = NULL WHERE tenant_id = $1`, tid)
		dbtest.Exec(t, pool, tid, `DELETE FROM trackers WHERE tenant_id = $1`, tid)
	})
	dbtest.Exec(t, pool, tid, `UPDATE vehicles SET tracker_id = (SELECT id FROM trackers WHERE tenant_id = $1) WHERE tenant_id = $1 AND license_plate = 'A 1'`, tid)

	once := passes(t, pool, tid, &fakeMasterData{truck: &mdv1.Truck{Id: "md-one-of-two", PoliceNumber: "A 1"}})
	for range 2 {
		once()
		wantLive(t, pool, tid, "A 1|active|-|md-one-of-two", "A-1|archive|-|-", "A1|active|-|-")
	}
}

func TestLinkedTruckIsNotLinkedAgainIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	for name, plate := range map[string]string{"same spelling": "B 1", "other spelling": "B1"} {
		t.Run(name, func(t *testing.T) {
			tid := dbtest.Tenant(t, pool, "linked twice")
			truck := &mdv1.Truck{Id: "md-twice", PoliceNumber: "A 1"}
			once := passes(t, pool, tid, &fakeMasterData{truck: truck})
			once()
			dbtest.Exec(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate, length_m) VALUES ($1, 'B 1', 8)`, tid)

			truck.PoliceNumber, truck.LengthM = plate, proto.Float64(12)
			for range 2 {
				once()
				wantLive(t, pool, tid, "B 1|active|-|-", plate+"|active|-|md-twice")
			}
			if got := fleet(t, pool, tid); !slices.Contains(got, "B 1 active 8") || !slices.Contains(got, plate+" active 12") {
				t.Fatalf("fleet %q, want the unlinked row left alone and the linked one 12 m long", got)
			}
		})
	}
}
