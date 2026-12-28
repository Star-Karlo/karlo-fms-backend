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
		rows, err := tx.Query(ctx, `SELECT id FROM vehicles ORDER BY license_plate COLLATE "C"`)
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
		"A 1|active|Ani|md-dbl-linked",
		"A1|active|-|-",
		"B 1|active|Ani|md-dbl-size",
		"C 1|active|Budi|md-dbl-paired",
		"D 1|active|-|md-dbl-unpaired",
		"E 1|active|Ani|md-dbl-new",
		"F 1|active|-|-",
		"F1|active|-|-")
	for id, step := range map[string]string{"md-dbl-size": "update dimensions", "md-dbl-unlinked": "link by plate"} {
		if !strings.Contains(logged.String(), "truck "+id+" skipped: "+step) {
			t.Errorf("no log line for %s at %q in:\n%s", id, step, logged)
		}
	}
}
