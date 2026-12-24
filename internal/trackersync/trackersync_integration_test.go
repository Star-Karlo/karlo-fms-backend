//go:build integration

package trackersync

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/platform/tenantdir"
)

func TestSharedDeviceOwnerIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	type company struct {
		tenantdir.Tenant
		demo bool // the flag on its rows before the pass
	}
	link := func(name string, demo bool) company {
		tid := dbtest.Tenant(t, pool, name)
		dbtest.QueryID(t, pool, tid, `INSERT INTO dashcams (tenant_id, vss_device_id, is_demo) VALUES ($1, 'CAM', $2) RETURNING id`, tid, demo)
		dbtest.QueryID(t, pool, tid, `INSERT INTO trackers (tenant_id, imei, is_demo) VALUES ($1, 'GPS', $2) RETURNING id`, tid, demo)
		return company{tenantdir.Tenant{ID: tid, CompanyID: name, Name: name}, demo}
	}
	// Wrong on both, as a pass that took the last company read for the owner left it.
	owner, demo := link("owner", true), link("demo", false)
	entries := func(primary bool) []mdclient.Tracker {
		return []mdclient.Tracker{{ID: "c", Kind: "dashcam", DeviceID: "CAM", Status: "active", IsPrimary: primary},
			{ID: "g", Kind: "gps", DeviceID: "GPS", Status: "active", IsPrimary: primary}}
	}
	s := &Syncer{pool: pool}
	pass := func(lists map[string][]mdclient.Tracker) {
		t.Helper()
		for _, c := range []company{owner, demo} {
			if _, err := s.company(context.Background(), c.Tenant, nil, owners(lists)); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := func(c company, demo bool, when string) {
		t.Helper()
		var cam, gps bool
		if err := db.Tx(context.Background(), pool, c.ID, func(tx pgx.Tx) error {
			return tx.QueryRow(context.Background(), `SELECT (SELECT is_demo FROM dashcams), (SELECT is_demo FROM trackers)`).Scan(&cam, &gps)
		}); err != nil || cam != demo || gps != demo {
			t.Errorf("%s: %s has demo camera %v, tracker %v (%v), want %v", when, c.Name, cam, gps, err, demo)
		}
	}

	pass(map[string][]mdclient.Tracker{"owner": entries(false), "demo": entries(false)})
	want(owner, owner.demo, "master data names no owner")
	want(demo, demo.demo, "master data names no owner")

	pass(map[string][]mdclient.Tracker{"owner": entries(true), "demo": entries(false)})
	want(owner, false, "master data names the owner")
	want(demo, true, "master data names the owner")
}
