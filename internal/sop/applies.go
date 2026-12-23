package sop

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/store"
)

// ScopeVehicle is what an event's scope is matched against: master-data ids,
// empty for a truck master data does not know.
type ScopeVehicle struct {
	Group, TruckType string
	CargoTypes       []string
}

// Applies reports whether the event type counts for the truck: it is switched
// on, and the truck matches every scope list that is not empty (for cargo, any
// of the truck's cargo types). The list, count and search queries in
// db/queries/alerts.sql hold the same rule in SQL.
func Applies(events []EventSetting, v ScopeVehicle, key string) bool {
	for _, e := range events {
		if e.Key != key {
			continue
		}
		return e.Active &&
			(len(e.Scope.Groups) == 0 || slices.Contains(e.Scope.Groups, v.Group)) &&
			(len(e.Scope.TruckTypes) == 0 || slices.Contains(e.Scope.TruckTypes, v.TruckType)) &&
			(len(e.Scope.CargoTypes) == 0 || slices.ContainsFunc(v.CargoTypes, func(c string) bool {
				return slices.Contains(e.Scope.CargoTypes, c)
			}))
	}
	return false
}

// LoadScope returns the company's event settings and the scope values of the
// given vehicles, the two inputs of Applies.
func LoadScope(ctx context.Context, tx pgx.Tx, tenantID int64, vehicleIDs []int64) ([]EventSetting, map[int64]ScopeVehicle, error) {
	q := store.New(tx)
	events, err := loadEvents(ctx, q, tenantID)
	if err != nil {
		return nil, nil, err
	}
	rows, err := q.ListScopeVehicles(ctx, vehicleIDs)
	if err != nil {
		return nil, nil, err
	}
	vehicles := make(map[int64]ScopeVehicle, len(rows))
	for _, r := range rows {
		vehicles[r.ID] = ScopeVehicle{Group: r.GroupID, TruckType: r.TruckTypeID, CargoTypes: r.CargoTypeIds}
	}
	return events, vehicles, nil
}
