//go:build integration

package fleetgroup

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/platform/mdwrite"
)

func TestGroupWritesGoToMasterDataFirstIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	const before, renamed, deleted = "Depo with 1 truck", "Depo B with 1 truck", " with 0 truck"
	for name, c := range map[string]struct {
		method, mdID string
		status       int // what master data answers
		wantCode     int
		wantCalls    int
		want         string
	}{
		"rename":           {http.MethodPut, "fg-1", 200, 200, 1, renamed},
		"rename refused":   {http.MethodPut, "fg-1", 403, 502, 1, before},
		"rename, unlinked": {http.MethodPut, "", 500, 200, 0, renamed},
		"delete":           {http.MethodDelete, "fg-1", 200, 204, 1, deleted},
		"delete refused":   {http.MethodDelete, "fg-1", 403, 502, 1, before},
		"delete, unlinked": {http.MethodDelete, "", 500, 204, 0, deleted},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls++; r.Method != c.method || r.URL.Path != "/api/v1/catalog/vehicleGroup/"+c.mdID {
					t.Errorf("master data got %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(`{"success":true}`))
			}))
			defer md.Close()
			tid := dbtest.Tenant(t, pool, "fleet group")
			id := dbtest.QueryID(t, pool, tid, `INSERT INTO fleet_groups (tenant_id, name, master_data_id) VALUES ($1, 'Depo', NULLIF($2, '')) RETURNING id`, tid, c.mdID)
			dbtest.Exec(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate, fleet_group_id) VALUES ($1, 'B 1 FG', $2)`, tid, id)
			r := chi.NewRouter()
			NewHandler(NewService(pool)).WithMasterData(mdwrite.New(md.URL, 0), nil).Routes(r)
			call := func(tenant int64) int {
				req := httptest.NewRequest(c.method, fmt.Sprintf("/v1/fleet-groups/%d", id), strings.NewReader(`{"name":"Depo B"}`))
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tenant, Role: auth.RoleManager})))
				return w.Code
			}
			state := func() (got string) {
				if err := db.Tx(context.Background(), pool, tid, func(tx pgx.Tx) error {
					return tx.QueryRow(context.Background(), `SELECT COALESCE((SELECT name FROM fleet_groups), '') || ' with ' || count(fleet_group_id) || ' truck' FROM vehicles HAVING count(*) = 1`).Scan(&got)
				}); err != nil {
					t.Fatal(err)
				}
				return got
			}

			call(dbtest.Tenant(t, pool, "another company"))
			if got := state(); got != before || calls != 0 {
				t.Fatalf("another company's call: %q, %d calls to master data", got, calls)
			}
			if code := call(tid); code != c.wantCode || calls != c.wantCalls {
				t.Errorf("answered %d after %d calls to master data, want %d after %d", code, calls, c.wantCode, c.wantCalls)
			}
			if got := state(); got != c.want {
				t.Errorf("now %q, want %q", got, c.want)
			}
		})
	}
}

// A sync pass holds its trucks' rows in its own order; taking them in another
// order at the same time is a deadlock.
func TestDeleteWaitsForTheSyncIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tid := dbtest.Tenant(t, pool, "delete during sync")
	id := dbtest.QueryID(t, pool, tid, `INSERT INTO fleet_groups (tenant_id, name) VALUES ($1, 'Depo') RETURNING id`, tid)
	dbtest.Exec(t, pool, tid, `INSERT INTO vehicles (tenant_id, license_plate, fleet_group_id) VALUES ($1, 'A', $2), ($1, 'B', $2)`, tid, id)

	deleted := make(chan error, 1)
	touch := func(tx pgx.Tx, plate string) error {
		_, err := tx.Exec(ctx, `UPDATE vehicles SET notes = 'sync' WHERE license_plate = $1`, plate)
		return err
	}
	if err := db.Tx(ctx, pool, tid, func(tx pgx.Tx) error {
		if err := db.LockFleetProjection(ctx, tx, tid); err != nil {
			return err
		}
		if err := touch(tx, "B"); err != nil {
			return err
		}
		go func() { deleted <- NewService(pool).del(ctx, tid, id, mdwrite.Caller{}) }()
		// Until the delete waits on this transaction, there is nothing to collide with.
		for waiting := false; !waiting; {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
				return err
			}
		}
		return touch(tx, "A")
	}); err != nil {
		t.Errorf("sync: %v", err)
	}
	if err := <-deleted; err != nil {
		t.Errorf("delete: %v", err)
	}
}
