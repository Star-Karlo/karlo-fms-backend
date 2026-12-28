package platformadmin

import (
	"slices"
	"testing"

	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/store"
)

func TestPlanGroupsWithoutAUsableGroup(t *testing.T) {
	ptr := func(s string) *string { return &s }
	truck := func(plate string, group int64) store.ListGroupedVehiclesRow {
		return store.ListGroupedVehiclesRow{LicensePlate: plate, MasterDataID: ptr("t-" + plate), FleetGroupID: &group}
	}
	for name, c := range map[string]struct {
		groups   []store.FleetGroup
		mdGroups []mdclient.TruckGroup
		mdTruck  mdclient.Vehicle
		want     GroupsBackfillCounts
		sameName []string
	}{
		"same name, none linked": {
			groups:   []store.FleetGroup{{ID: 1, Name: "Depo 1"}, {ID: 2, Name: "DEPO-1"}},
			mdGroups: []mdclient.TruckGroup{{ID: "g", Name: "Depo 1"}},
			mdTruck:  mdclient.Vehicle{ID: "t-A"},
			want:     GroupsBackfillCounts{GroupsFailed: 2, VehiclesFailed: 1},
			sameName: []string{"Depo 1", "DEPO-1"},
		},
		"same name, the truck's is linked": {
			groups:   []store.FleetGroup{{ID: 1, Name: "Depo 1", MasterDataID: ptr("g")}, {ID: 2, Name: "DEPO-1"}},
			mdGroups: []mdclient.TruckGroup{{ID: "g", Name: "Depo 1"}},
			mdTruck:  mdclient.Vehicle{ID: "t-A"},
			want:     GroupsBackfillCounts{GroupsFailed: 1},
			sameName: []string{"Depo 1", "DEPO-1"},
		},
		"same name, both linked": {
			groups:   []store.FleetGroup{{ID: 1, Name: "Depo 1", MasterDataID: ptr("g")}, {ID: 2, Name: "DEPO-1", MasterDataID: ptr("h")}},
			mdGroups: []mdclient.TruckGroup{{ID: "g", Name: "Depo 1"}, {ID: "h", Name: "DEPO-1"}},
			mdTruck:  mdclient.Vehicle{ID: "t-A"},
		},
		"linked to a deleted group": {
			groups:   []store.FleetGroup{{ID: 1, Name: "Old", MasterDataID: ptr("g")}},
			mdGroups: []mdclient.TruckGroup{{ID: "g", Name: "Old", Deleted: true}},
			mdTruck:  mdclient.Vehicle{ID: "t-A"},
			want:     GroupsBackfillCounts{GroupsFailed: 1, VehiclesFailed: 1},
		},
		"truck deleted in master data": {
			groups:   []store.FleetGroup{{ID: 1, Name: "Depo", MasterDataID: ptr("g")}},
			mdGroups: []mdclient.TruckGroup{{ID: "g", Name: "Depo"}},
			mdTruck:  mdclient.Vehicle{ID: "t-A", Deleted: true},
			want:     GroupsBackfillCounts{VehiclesFailed: 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := planGroups(c.groups, []store.ListGroupedVehiclesRow{truck("A", 1)}, c.mdGroups, []mdclient.Vehicle{c.mdTruck})
			if p.counts != c.want || !slices.Equal(p.report.GroupsSameName, c.sameName) || len(p.pair) != 0 {
				t.Errorf("counts %+v, same name %q, to link %v; want %+v, %q, none", p.counts, p.report.GroupsSameName, p.pair, c.want, c.sameName)
			}
			if fills := c.want.VehiclesFailed == 0; fills != (len(p.set) == 1) {
				t.Errorf("trucks to fill %v, want one: %v", p.set, fills)
			}
			if len(p.report.Errors) != c.want.GroupsFailed+c.want.VehiclesFailed {
				t.Errorf("errors %q", p.report.Errors)
			}
		})
	}
}
