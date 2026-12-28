package platformadmin

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/platform/catalog"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/platform/mdwrite"
	"github.com/karlo/fms-backend/internal/store"
)

// The groups backfill: FMS's fleet groups and memberships into master data.
//
// Master data owns vehicle groups now, but it started with none for the ~2,000
// trucks that are grouped here. Projecting membership before they are copied
// would ungroup the fleet, which is why GROUPSYNC_MEMBERSHIP is off until this
// has run. Neither side records when a group was changed, so where the two
// disagree a person decides: those trucks are listed, never written.

// GroupsBackfillCounts are the totals: what was written, or in a preview what
// would be.
type GroupsBackfillCounts struct {
	// Accounts counts the accounts that have a fleet group here; the others have nothing to copy.
	Accounts       int `json:"accounts"`
	AccountsFailed int `json:"accounts_failed"`
	GroupsAdopted  int `json:"groups_adopted"`
	GroupsCreated  int `json:"groups_created"`
	GroupsFailed   int `json:"groups_failed"`
	VehiclesSet    int `json:"vehicles_set"`
	VehiclesFailed int `json:"vehicles_failed"`
	// VehiclesDifferent are in another group in master data, and left there.
	VehiclesDifferent int `json:"vehicles_different"`
	// VehiclesUnpaired: grouped here but with no master_data_id — nothing to
	// set upstream until vehiclesync pairs them.
	VehiclesUnpaired int `json:"vehicles_unpaired"`
}

// GroupsBackfillResult says what the backfill did, or in a preview would do.
type GroupsBackfillResult struct {
	// Applied is false for a preview, which writes nothing.
	Applied bool `json:"applied"`
	GroupsBackfillCounts
	// Companies are the accounts with something to do or to report.
	Companies []GroupsBackfillCompany `json:"companies"`
}

// GroupsBackfillCompany is one account's part of the result.
type GroupsBackfillCompany struct {
	AccountID      int64    `json:"account_id"`
	Name           string   `json:"name"`
	GroupsToCreate []string `json:"groups_to_create"`
	// GroupsSameName are told apart only by case or punctuation. The group sync
	// would give them one master-data id, so one has to be renamed first.
	GroupsSameName    []string                `json:"groups_same_name"`
	VehiclesToSet     []GroupsBackfillVehicle `json:"vehicles_to_set"`
	VehiclesDifferent []GroupsBackfillVehicle `json:"vehicles_different"`
	Errors            []string                `json:"errors"`
}

// GroupsBackfillVehicle is a vehicle and its group on each side.
type GroupsBackfillVehicle struct {
	LicensePlate string `json:"license_plate"`
	TMSGroup     string `json:"tms_group"` // empty = none
	FMSGroup     string `json:"fms_group"`
}

type groupsBackfiller struct {
	pool *db.Pool
	md   *mdwrite.Client
	read *mdclient.Client
	dir  mdwrite.CompanyResolver
}

// groupPairing is a fleet group to link to master data.
type groupPairing struct {
	group store.FleetGroup
	mdID  string // empty = create it
}

// membership is a vehicle to put in a group upstream.
type membership struct {
	plate, vehicleMD string
	groupID          int64 // the local group, whose master-data id may not exist yet
}

// groupsPlan is what one account needs, decided without writing anything.
type groupsPlan struct {
	report GroupsBackfillCompany
	counts GroupsBackfillCounts
	pair   []groupPairing
	set    []membership
	mdID   map[int64]string // local group id -> live master-data id
}

func (p *groupsPlan) fail(count *int, format string, args ...any) {
	*count++
	p.report.Errors = append(p.report.Errors, fmt.Sprintf(format, args...))
}

func planGroups(groups []store.FleetGroup, vehicles []store.ListGroupedVehiclesRow, mdGroups []mdclient.TruckGroup, mdVehicles []mdclient.Vehicle) *groupsPlan {
	p := &groupsPlan{mdID: map[int64]string{}, report: GroupsBackfillCompany{
		GroupsToCreate: []string{}, GroupsSameName: []string{}, Errors: []string{},
		VehiclesToSet: []GroupsBackfillVehicle{}, VehiclesDifferent: []GroupsBackfillVehicle{},
	}}
	live, byName, mdNames := map[string]bool{}, map[string]string{}, map[string]string{}
	for _, g := range mdGroups {
		mdNames[g.ID] = g.Name
		if !g.Deleted {
			live[g.ID] = true
			byName[catalog.Normalise(g.Name)] = g.ID
		}
	}
	names, unlinked, sameName := map[int64]string{}, map[string]bool{}, map[string]int{}
	for _, g := range groups {
		key := catalog.Normalise(g.Name)
		names[g.ID] = g.Name
		sameName[key]++
		unlinked[key] = unlinked[key] || g.MasterDataID == nil
	}

	usable := map[int64]bool{}
	for _, g := range groups {
		key := catalog.Normalise(g.Name)
		clash := sameName[key] > 1 && unlinked[key]
		if clash {
			p.report.GroupsSameName = append(p.report.GroupsSameName, g.Name)
		}
		switch {
		case g.MasterDataID != nil && live[*g.MasterDataID]:
			p.mdID[g.ID] = *g.MasterDataID
		case g.MasterDataID != nil:
			p.fail(&p.counts.GroupsFailed, "group %q: its group in master data no longer exists", g.Name)
			continue
		case clash:
			p.fail(&p.counts.GroupsFailed, "group %q: another group has the same name apart from case or punctuation; rename one and run this again", g.Name)
			continue
		default:
			p.pair = append(p.pair, groupPairing{group: g, mdID: byName[key]})
			if byName[key] == "" {
				p.report.GroupsToCreate = append(p.report.GroupsToCreate, g.Name)
			} else {
				p.mdID[g.ID] = byName[key]
			}
		}
		usable[g.ID] = true
	}

	upstream := map[string]mdclient.Vehicle{}
	for _, v := range mdVehicles {
		if !v.Deleted {
			upstream[v.ID] = v
		}
	}
	for _, v := range vehicles {
		if v.MasterDataID == nil {
			p.counts.VehiclesUnpaired++
			continue
		}
		group := *v.FleetGroupID
		line := GroupsBackfillVehicle{LicensePlate: v.LicensePlate, FMSGroup: names[group]}
		up, found := upstream[*v.MasterDataID]
		switch {
		case !found:
			p.fail(&p.counts.VehiclesFailed, "vehicle %s: master data does not list it", v.LicensePlate)
		case up.TruckGroupID != "" && up.TruckGroupID == p.mdID[group]:
		case up.TruckGroupID != "":
			if line.TMSGroup = mdNames[up.TruckGroupID]; line.TMSGroup == "" {
				line.TMSGroup = up.TruckGroupID
			}
			p.counts.VehiclesDifferent++
			p.report.VehiclesDifferent = append(p.report.VehiclesDifferent, line)
		case !usable[group]:
			p.fail(&p.counts.VehiclesFailed, "vehicle %s: its group %q could not be linked", v.LicensePlate, names[group])
		default:
			p.report.VehiclesToSet = append(p.report.VehiclesToSet, line)
			p.set = append(p.set, membership{plate: v.LicensePlate, vehicleMD: *v.MasterDataID, groupID: group})
		}
	}
	return p
}

// run previews the backfill for the accounts, or writes it when apply is true.
// It acts as the operator (bearer) for each account's company.
func (s groupsBackfiller) run(ctx context.Context, tenants []tenantRef, bearer string, apply bool) GroupsBackfillResult {
	res := GroupsBackfillResult{Applied: apply, Companies: []GroupsBackfillCompany{}}
	for _, t := range tenants {
		if ctx.Err() != nil {
			break // the caller is gone; the next run does the rest
		}
		p := s.account(ctx, t, bearer, apply)
		if p == nil {
			continue
		}
		c := &res.GroupsBackfillCounts
		c.Accounts++
		c.AccountsFailed += p.counts.AccountsFailed
		c.GroupsAdopted += p.counts.GroupsAdopted
		c.GroupsCreated += p.counts.GroupsCreated
		c.GroupsFailed += p.counts.GroupsFailed
		c.VehiclesSet += p.counts.VehiclesSet
		c.VehiclesFailed += p.counts.VehiclesFailed
		c.VehiclesDifferent += p.counts.VehiclesDifferent
		c.VehiclesUnpaired += p.counts.VehiclesUnpaired
		if len(p.report.GroupsToCreate)+len(p.report.GroupsSameName)+len(p.report.VehiclesToSet)+len(p.report.VehiclesDifferent)+len(p.report.Errors) > 0 {
			p.report.AccountID, p.report.Name = t.id, t.name
			res.Companies = append(res.Companies, p.report)
		}
	}
	return res
}

// account plans one account and, with apply, writes the plan. It returns nil
// for an account without fleet groups. When something cannot be read nothing is
// written: a missing answer looks like a truck without a group.
func (s groupsBackfiller) account(ctx context.Context, t tenantRef, bearer string, apply bool) *groupsPlan {
	failed := func(what string, err error) *groupsPlan {
		p := planGroups(nil, nil, nil, nil)
		p.fail(&p.counts.AccountsFailed, "%s: %v", what, err)
		return p
	}
	var groups []store.FleetGroup
	var vehicles []store.ListGroupedVehiclesRow
	if err := db.Tx(ctx, s.pool, t.id, func(tx pgx.Tx) error {
		var err error
		if groups, err = store.New(tx).ListAllFleetGroups(ctx); err != nil {
			return err
		}
		vehicles, err = store.New(tx).ListGroupedVehicles(ctx)
		return err
	}); err != nil {
		return failed("read the fleet groups", err)
	}
	if len(groups) == 0 {
		return nil
	}
	company, ok := s.dir.CompanyForTenant(ctx, t.id)
	if !ok {
		return failed("look up the company", errors.New("none found for this account in the authentication service"))
	}
	mdGroups, err := s.read.ListTruckGroups(ctx, company)
	if err != nil {
		return failed("read master data's groups", err)
	}
	mdVehicles, err := s.read.ListVehicles(ctx, company)
	if err != nil {
		return failed("read master data's trucks", err)
	}

	p := planGroups(groups, vehicles, mdGroups, mdVehicles)
	if !apply {
		p.counts.GroupsCreated = len(p.report.GroupsToCreate)
		p.counts.GroupsAdopted = len(p.pair) - p.counts.GroupsCreated
		p.counts.VehiclesSet = len(p.set)
		return p
	}
	s.write(ctx, t.id, mdwrite.Caller{Bearer: bearer, ActingFor: company}, p)
	return p
}

// write carries out a plan. One vehicle per call, so a refusal costs that
// vehicle only.
//
// shortcut: a truck grouped in master data while this runs is overwritten; have
// master data set the group only where there is none if that ever happens.
func (s groupsBackfiller) write(ctx context.Context, tenantID int64, caller mdwrite.Caller, p *groupsPlan) {
	for _, g := range p.pair {
		id, count := g.mdID, &p.counts.GroupsAdopted
		if id == "" {
			count = &p.counts.GroupsCreated
			var desc string
			if g.group.Description != nil {
				desc = *g.group.Description
			}
			var err error
			id, err = s.md.CreateVehicleGroup(ctx, caller, mdwrite.VehicleGroup{Name: g.group.Name, Description: desc})
			if err == nil && id == "" {
				err = errors.New("master data returned no id")
			}
			if err != nil {
				p.fail(&p.counts.GroupsFailed, "group %q: %v", g.group.Name, err)
				continue
			}
		}
		if err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
			return store.New(tx).PairFleetGroup(ctx, store.PairFleetGroupParams{ID: g.group.ID, MasterDataID: &id})
		}); err != nil {
			delete(p.mdID, g.group.ID)
			p.fail(&p.counts.GroupsFailed, "group %q: link it to master data's %s: %v", g.group.Name, id, err)
			continue
		}
		p.mdID[g.group.ID] = id
		*count++
	}
	for _, m := range p.set {
		if ctx.Err() != nil {
			return
		}
		id, ok := p.mdID[m.groupID]
		if !ok {
			p.fail(&p.counts.VehiclesFailed, "vehicle %s: its group could not be linked", m.plate)
			continue
		}
		if err := s.md.SetVehicleGroup(ctx, caller, m.vehicleMD, &id); err != nil {
			p.fail(&p.counts.VehiclesFailed, "vehicle %s: %v", m.plate, err)
			continue
		}
		p.counts.VehiclesSet++
	}
}
