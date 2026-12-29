package alert

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

var harshKinds = map[string]string{
	"HARSH_BRAKING": "braking", "HARSH_ACCEL": "acceleration", "SHARP_TURN": "cornering", "HARSH_BUMP": "road_shock",
}

// addGforce fills the g of the harsh events among items with one query. The
// alert and its driving event are written from the same reading, so truck, time,
// kind and device are equal.
func addGforce(ctx context.Context, tx pgx.Tx, items []DTO) error {
	var at []int32
	var vehicles []int64
	var times []time.Time
	var kinds, sources []string
	for i, a := range items {
		if a.AlertCode == nil || a.VehicleID == nil || a.OccurredAt == nil || a.DeviceSource == nil {
			continue
		}
		kind, ok := harshKinds[*a.AlertCode]
		if !ok {
			continue
		}
		source := "camera"
		if *a.DeviceSource == SourceGPS {
			source = "teltonika"
		}
		at, vehicles, times = append(at, int32(i)), append(vehicles, *a.VehicleID), append(times, *a.OccurredAt)
		kinds, sources = append(kinds, kind), append(sources, source)
	}
	if len(at) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT a.i, max(d.gforce)
		FROM unnest($1::int[], $2::bigint[], $3::timestamptz[], $4::text[], $5::text[]) AS a(i, vehicle_id, at, kind, source)
		JOIN driving_events d ON d.vehicle_id = a.vehicle_id AND d.occurred_at = a.at AND d.kind = a.kind AND d.source = a.source
		WHERE d.gforce IS NOT NULL
		GROUP BY a.i`, at, vehicles, times, kinds, sources)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var i int32
		var g float64
		if err := rows.Scan(&i, &g); err != nil {
			return err
		}
		items[i].Gforce = &g
	}
	return rows.Err()
}
