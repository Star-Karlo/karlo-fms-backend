//go:build integration

package trackinglink

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
)

type pgFleet struct {
	tenant  int64
	vehicle int64
}

func newPgFleet(t *testing.T, pool *db.Pool, name string) pgFleet {
	t.Helper()
	tid := dbtest.Tenant(t, pool, name)
	vid := dbtest.QueryID(t, pool, tid,
		`INSERT INTO vehicles (tenant_id, license_plate) VALUES ($1, $2) RETURNING id`, tid, fmt.Sprintf("B %d TL", tid))
	return pgFleet{tenant: tid, vehicle: vid}
}

func pgService(pool *db.Pool) (*Service, *pgStore) {
	st := &pgStore{pool: pool}
	return newService(st, fakeLive{}), st
}

func countRows(t *testing.T, pool *db.Pool, tenant int64, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Tx(context.Background(), pool, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), sql, args...).Scan(&n)
	}); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func TestStoreTenantIsolation(t *testing.T) {
	pool := dbtest.Open(t)
	ctx := context.Background()
	a, b := newPgFleet(t, pool, "tl-a"), newPgFleet(t, pool, "tl-b")
	svc, st := pgService(pool)

	link, err := svc.Create(ctx, a.tenant, WriteRequest{Name: "A link", VehicleIDs: []int64{a.vehicle}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Unlock(ctx, link.Token, *link.AccessCode, "203.0.113.9", "ua"); err != nil {
		t.Fatal(err)
	}

	if _, err := st.Get(ctx, b.tenant, link.ID); !errors.Is(err, errNotFound) {
		t.Errorf("B read A's link: %v", err)
	}
	if items, total, _ := st.List(ctx, b.tenant, nil, 50, 0); len(items) != 0 || total != 0 {
		t.Errorf("B listed A's links: %d", total)
	}
	if _, err := st.Update(ctx, b.tenant, link.ID, linkWrite{Name: ptr("hijack")}); !errors.Is(err, errNotFound) {
		t.Errorf("B updated A's link: %v", err)
	}
	if _, err := st.AccessLog(ctx, b.tenant, link.ID); !errors.Is(err, errNotFound) {
		t.Errorf("B read A's access log: %v", err)
	}
	if err := st.WithLinkLock(ctx, b.tenant, link.ID, func(unlockTx) error { return nil }); !errors.Is(err, errNotFound) {
		t.Errorf("B locked A's link: %v", err)
	}
	if p, _ := st.Plates(ctx, b.tenant, []int64{a.vehicle}); len(p) != 0 {
		t.Errorf("B read A's plates: %v", p)
	}
	if _, err := svc.Create(ctx, b.tenant, WriteRequest{Name: "x", VehicleIDs: []int64{a.vehicle}}); !isValidation(err) {
		t.Errorf("B linked A's vehicle: %v", err)
	}
	if n := countRows(t, pool, b.tenant, `SELECT count(*) FROM tracking_link_sessions`); n != 0 {
		t.Errorf("B sees %d of A's sessions", n)
	}
	if n := countRows(t, pool, b.tenant, `SELECT count(*) FROM tracking_link_access_logs`); n != 0 {
		t.Errorf("B sees %d of A's log entries", n)
	}
	if err := st.Delete(ctx, b.tenant, link.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, a.tenant, link.ID); err != nil {
		t.Errorf("B deleted A's link: %v", err)
	}
}

func TestUnlockEndToEnd(t *testing.T) {
	pool := dbtest.Open(t)
	ctx := context.Background()
	f := newPgFleet(t, pool, "tl-e2e")
	svc, st := pgService(pool)

	link, err := svc.Create(ctx, f.tenant, WriteRequest{Name: "E2E", Note: ptr(""), VehicleIDs: []int64{f.vehicle}})
	if err != nil {
		t.Fatal(err)
	}
	if link.Note != nil {
		t.Errorf("empty note stored as %q", *link.Note)
	}
	_, err = svc.Unlock(ctx, link.Token, "WRONG1", "203.0.113.9", "ua")
	var w *wrongCodeError
	if !errors.As(err, &w) || w.attemptsLeft != 2 {
		t.Fatalf("wrong code: %v", err)
	}
	u, err := svc.Unlock(ctx, link.Token, *link.AccessCode, "203.0.113.9", "Mozilla/5.0")
	if err != nil {
		t.Fatal(err)
	}
	cookie := func(id int64) string {
		if id == link.ID {
			return u.Token
		}
		return ""
	}
	resp, err := svc.Public(ctx, link.Token, cookie)
	if err != nil || resp.SessionExpiresAt == nil {
		t.Fatalf("public with session: %+v, %v", resp, err)
	}

	log, err := st.AccessLog(ctx, f.tenant, link.ID)
	if err != nil {
		t.Fatal(err)
	}
	if log.Total != 2 || log.Opened != 1 || log.UniqueIPs != 1 || log.Items[0].Result != resultOpened || log.Items[1].Result != resultWrong {
		t.Errorf("access log = %+v", log)
	}

	updated, err := svc.Update(ctx, f.tenant, link.ID, WriteRequest{Note: ptr("again")})
	if err != nil || *updated.Note != "again" || *updated.AccessCode != *link.AccessCode || updated.Token != link.Token || !updated.ExpiresAt.Equal(*link.ExpiresAt) {
		t.Fatalf("update: %+v, %v", updated, err)
	}
	updated, _ = svc.Update(ctx, f.tenant, link.ID, WriteRequest{Note: ptr("")})
	if updated.Note != nil {
		t.Errorf("note not cleared: %q", *updated.Note)
	}

	if err := svc.Delete(ctx, f.tenant, link.ID); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, pool, f.tenant, `SELECT count(*) FROM tracking_link_sessions WHERE link_id = $1`, link.ID); n != 0 {
		t.Errorf("%d sessions outlived their link", n)
	}
	if n := countRows(t, pool, f.tenant, `SELECT count(*) FROM tracking_link_access_logs WHERE link_id = $1`, link.ID); n != 2 {
		t.Errorf("log entries after delete = %d, want 2 kept", n)
	}
	if _, err := st.AccessLog(ctx, f.tenant, link.ID); !errors.Is(err, errNotFound) {
		t.Errorf("deleted link's log is still readable: %v", err)
	}
}

// Parallel guesses on one link are counted one at a time: of ten, two are
// counted wrong, the third starts the block and the rest hit it.
func TestParallelWrongTries(t *testing.T) {
	pool := dbtest.Open(t)
	ctx := context.Background()
	f := newPgFleet(t, pool, "tl-race")
	svc, _ := pgService(pool)
	link, err := svc.Create(ctx, f.tenant, WriteRequest{Name: "race", VehicleIDs: []int64{f.vehicle}})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.Unlock(ctx, link.Token, "WRONG1", "203.0.113.50", "ua")
		}()
	}
	wg.Wait()

	q := `SELECT count(*) FROM tracking_link_access_logs WHERE link_id = $1 AND result = $2`
	if n := countRows(t, pool, f.tenant, q, link.ID, resultWrong); n != 2 {
		t.Errorf("wrong_code entries = %d, want 2", n)
	}
	if n := countRows(t, pool, f.tenant, q, link.ID, resultLocked); n != 8 {
		t.Errorf("locked entries = %d, want 8", n)
	}
	if n := countRows(t, pool, f.tenant, `SELECT count(*) FROM tracking_link_access_logs WHERE link_id = $1 AND blocked_until IS NOT NULL`, link.ID); n != 1 {
		t.Errorf("entries that started a block = %d, want 1", n)
	}
	if _, err := svc.Unlock(ctx, link.Token, *link.AccessCode, "203.0.113.50", "ua"); err == nil {
		t.Error("right code opened the link while blocked")
	}
	if _, err := svc.Unlock(ctx, link.Token, *link.AccessCode, "203.0.113.51", "ua"); err != nil {
		t.Errorf("another IP is blocked too: %v", err)
	}
}
