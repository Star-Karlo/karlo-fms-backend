//go:build integration

package fuel

import (
	"context"
	"testing"

	"github.com/karlo/fms-backend/internal/platform/dbtest"
)

// fuel_station is shared by every tenant and has no RLS, so the app role's
// grant is the only thing stopping one tenant's request from changing it.
func TestAppRoleCannotWriteFuelStations(t *testing.T) {
	pool := dbtest.Open(t)
	for _, priv := range []string{"INSERT", "UPDATE", "DELETE"} {
		var ok bool
		if err := pool.QueryRow(context.Background(),
			`SELECT has_table_privilege(current_user, 'fuel_station', $1)`, priv).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		if ok {
			t.Errorf("fms_app has %s on fuel_station; it must stay read-only (see 0024, 0067)", priv)
		}
	}
}
