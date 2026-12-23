//go:build integration

package driversync

import (
	"context"
	"net"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	mdv1 "github.com/karlo/fms-backend/internal/platform/genproto/karlo/masterdata/v1"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/platform/tenantdir"
)

type fakeMasterData struct {
	mdv1.UnimplementedMasterDataServiceServer
	drivers []*mdv1.Driver
}

func (f *fakeMasterData) ListDrivers(context.Context, *mdv1.ListDriversRequest) (*mdv1.ListDriversResponse, error) {
	return &mdv1.ListDriversResponse{Total: int64(len(f.drivers)), Drivers: f.drivers}, nil
}

// company returns a function that runs one pass for the tenant against the fake.
func company(t *testing.T, pool *db.Pool, tid int64, drivers ...*mdv1.Driver) (*fakeMasterData, func() (Result, error)) {
	t.Helper()
	fake := &fakeMasterData{drivers: drivers}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	mdv1.RegisterMasterDataServiceServer(srv, fake)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	md, err := mdclient.New(l.Addr().String(), "test", "t")
	if err != nil {
		t.Fatal(err)
	}
	s := &Syncer{pool: pool, md: md}
	return fake, func() (Result, error) {
		return s.company(context.Background(), tenantdir.Tenant{ID: tid, CompanyID: "company", Name: "sync"})
	}
}

func mustSync(t *testing.T, once func() (Result, error)) Result {
	t.Helper()
	r, err := once()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func driver(id, name, no string) *mdv1.Driver {
	return &mdv1.Driver{Id: id, FullName: name, EmployeeNo: no, Status: "active"}
}

// wantStaff compares the tenant's employees, by name then id, as
// "name|number|phone|role|status|master data id".
func wantStaff(t *testing.T, pool *db.Pool, tid int64, want ...string) {
	t.Helper()
	var got []string
	if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `
			SELECT COALESCE(array_agg(concat_ws('|', full_name, COALESCE(employee_no, '-'), COALESCE(phone, '-'),
			                                    role, status, COALESCE(master_data_id, '-')) ORDER BY full_name, id), '{}')
			  FROM employees`).Scan(&got)
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("employees\n got %q\nwant %q", got, want)
	}
}

func TestReusedNumberMovesIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "number reused")
	old, other := driver("md-reuse-old", "A Old", "001"), driver("md-reuse-other", "C Other", "003")
	fake, once := company(t, pool, tid, old, other)
	mustSync(t, once)

	old.Deleted = true
	other.Phone = "0812"
	fake.drivers = append(fake.drivers, driver("md-reuse-new", "B New", "001"))
	if r := mustSync(t, once); r.Skipped != 0 || r.Inserted != 1 || r.Retired != 1 || r.Updated != 2 {
		t.Fatalf("result %+v, want 1 inserted, 1 retired, 2 updated (number cleared, phone)", r)
	}
	want := []string{
		"A Old|-|-|driver|inactive|md-reuse-old",
		"B New|001|-|driver|active|md-reuse-new",
		"C Other|003|0812|driver|active|md-reuse-other",
	}
	wantStaff(t, pool, tid, want...)

	if r := mustSync(t, once); r != (Result{Seen: 3}) {
		t.Fatalf("a pass with nothing new changed something: %+v", r)
	}
	wantStaff(t, pool, tid, want...)
}

func TestNumbersSwappedIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "numbers swapped")
	a, b := driver("md-swap-a", "A", "001"), driver("md-swap-b", "B", "002")
	_, once := company(t, pool, tid, a, b)
	mustSync(t, once)

	a.EmployeeNo, b.EmployeeNo = "002", "001"
	mustSync(t, once)
	wantStaff(t, pool, tid, "A|002|-|driver|active|md-swap-a", "B|001|-|driver|active|md-swap-b")

	// Taken off one live driver and given to the other.
	a.EmployeeNo, b.EmployeeNo = "", "002"
	mustSync(t, once)
	wantStaff(t, pool, tid, "A|-|-|driver|active|md-swap-a", "B|002|-|driver|active|md-swap-b")
}

func TestNumberHeldByFMSOnlyEmployeeIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "number held")
	dbtest.Exec(t, pool, tid, `INSERT INTO employees (tenant_id, full_name, employee_no, role) VALUES ($1, 'M Mechanic', '001', 'mechanic')`, tid)
	synced := driver("md-held-synced", "B Synced", "002")
	fake, once := company(t, pool, tid, synced)
	mustSync(t, once)

	// Refused twice over: a new driver, and a synced one whose number changes.
	synced.EmployeeNo, synced.Phone = "001", "0812"
	fake.drivers = append(fake.drivers, driver("md-held-good", "C Good", "003"))
	if r := mustSync(t, once); r != (Result{Seen: 2, Inserted: 1, Skipped: 1}) {
		t.Fatalf("result %+v, want 1 inserted and 1 skipped", r)
	}
	synced.EmployeeNo = "002"
	fake.drivers = append(fake.drivers, driver("md-held-new", "A New", "001"))
	if r := mustSync(t, once); r != (Result{Seen: 3, Updated: 1, Skipped: 1}) {
		t.Fatalf("result %+v, want 1 updated and 1 skipped", r)
	}
	wantStaff(t, pool, tid,
		"B Synced|002|0812|driver|active|md-held-synced",
		"C Good|003|-|driver|active|md-held-good",
		"M Mechanic|001|-|mechanic|active|-")

	dbtest.Exec(t, pool, tid, `UPDATE employees SET employee_no = '009' WHERE full_name = 'M Mechanic'`)
	mustSync(t, once)
	wantStaff(t, pool, tid,
		"A New|001|-|driver|active|md-held-new",
		"B Synced|002|0812|driver|active|md-held-synced",
		"C Good|003|-|driver|active|md-held-good",
		"M Mechanic|009|-|mechanic|active|-")
}

func TestLinkedDriverIsNotLinkedAgainIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	for name, byFMSID := range map[string]bool{"same name": false, "FMS id of another row": true} {
		t.Run(name, func(t *testing.T) {
			tid := dbtest.Tenant(t, pool, "linked twice")
			linked, other := driver("md-twin-linked", "A Twin", "001"), driver("md-twin-other", "B Other", "002")
			_, once := company(t, pool, tid, linked, other)
			mustSync(t, once)

			dbtest.Exec(t, pool, tid, `INSERT INTO employees (tenant_id, full_name, role) VALUES ($1, 'A Twin', 'staff')`, tid)
			if byFMSID {
				if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
					return tx.QueryRow(context.Background(), `SELECT id FROM employees WHERE role = 'staff'`).Scan(&linked.FmsEmployeeId)
				}); err != nil {
					t.Fatal(err)
				}
			}
			linked.Phone, other.Phone = "0811", "0812"
			if r := mustSync(t, once); r != (Result{Seen: 2, Updated: 2}) {
				t.Fatalf("result %+v, want only 2 updated", r)
			}
			wantStaff(t, pool, tid,
				"A Twin|001|0811|driver|active|md-twin-linked",
				"A Twin|-|-|staff|active|-",
				"B Other|002|0812|driver|active|md-twin-other")
		})
	}
}

func TestUnlinkedRowIsStillAdoptedIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid := dbtest.Tenant(t, pool, "adopted")
	dbtest.Exec(t, pool, tid, `INSERT INTO employees (tenant_id, full_name, employee_no) VALUES ($1, 'A By Name', '001'), ($1, 'B Old Name', '002')`, tid)
	byID := driver("md-adopt-id", "B New Name", "002")
	if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT id FROM employees WHERE employee_no = '002'`).Scan(&byID.FmsEmployeeId)
	}); err != nil {
		t.Fatal(err)
	}
	_, once := company(t, pool, tid, driver("md-adopt-name", "a by name", "001"), byID)
	if r := mustSync(t, once); r.Linked != 2 || r.Inserted != 0 || r.Skipped != 0 {
		t.Fatalf("result %+v, want 2 linked", r)
	}
	wantStaff(t, pool, tid, "a by name|001|-|driver|active|md-adopt-name", "B New Name|002|-|driver|active|md-adopt-id")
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
	first, locked := driver("md-lock-first", "A", "001"), driver("md-lock-locked", "B", "002")
	_, once := company(t, pool, tid, first, locked)
	mustSync(t, once)

	first.Phone, locked.Phone = "0811", "0812"
	if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
		if _, err := tx.Exec(context.Background(), `SELECT 1 FROM employees WHERE full_name = 'B' FOR UPDATE`); err != nil {
			return err
		}
		if _, err := once(); err == nil {
			t.Error("a lock timeout did not fail the company's pass")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantStaff(t, pool, tid, "A|001|-|driver|active|md-lock-first", "B|002|-|driver|active|md-lock-locked")
}
