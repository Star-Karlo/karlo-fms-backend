//go:build integration

package retention

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/platform/config"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
)

// Share-link access logs are pruned after their own window, even when the
// link they belong to is already gone.
func TestPrunesTrackingLinkLogs(t *testing.T) {
	pool := dbtest.Open(t)
	ctx := context.Background()
	tid := dbtest.Tenant(t, pool, "retention-tl")
	for _, age := range []string{"91 days", "89 days"} {
		dbtest.Exec(t, pool, tid, `INSERT INTO tracking_link_access_logs (tenant_id, link_id, ip, result, created_at)
VALUES ($1, 424242, '203.0.113.1', 'opened', now() - $2::interval)`, tid, age)
	}

	New(pool, nil, config.RetentionConfig{}).pruneBatched(ctx, tid, "tracking_link_access_logs", delLinkLog, daysAgo(90))

	var left int
	if err := db.Tx(ctx, pool, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM tracking_link_access_logs WHERE created_at > now() - interval '90 days'`).Scan(&left)
	}); err != nil {
		t.Fatal(err)
	}
	var total int
	_ = db.Tx(ctx, pool, tid, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM tracking_link_access_logs`).Scan(&total)
	})
	if total != 1 || left != 1 {
		t.Errorf("after prune: %d rows (%d recent), want only the 89-day-old one", total, left)
	}
}
