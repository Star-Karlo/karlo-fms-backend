-- name: GetSopSettings :one
-- Always answers: the row is created with the defaults on first read.
INSERT INTO company_sop_settings (tenant_id) VALUES (@tenant_id)
ON CONFLICT (tenant_id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id
RETURNING *;

-- name: FindSopSettings :one
SELECT * FROM company_sop_settings WHERE tenant_id = @tenant_id;

-- name: UpdateSopSettings :one
UPDATE company_sop_settings SET
  sop_enabled = @sop_enabled, speed_limit_kmh = @speed_limit_kmh, overspeed_min = @overspeed_min,
  stop_max_min = @stop_max_min, offline_min = @offline_min, sensor_timeout_min = @sensor_timeout_min,
  idle_min = @idle_min, fuel_price_per_litre = sqlc.narg('fuel_price_per_litre'), fuel_type = @fuel_type, idle_lph = @idle_lph,
  driving_limit_min = @driving_limit_min, rest_reset_min = @rest_reset_min, fuel_theft_min_l = @fuel_theft_min_l,
  door_min_min = @door_min_min, temp_max_c = @temp_max_c, refuel_on = @refuel_on, fuel_theft_on = @fuel_theft_on,
  door_on = @door_on, temp_on = @temp_on, score_period = @score_period,
  tms_rules_at = CASE WHEN @from_tms::boolean THEN COALESCE(tms_rules_at, now()) ELSE tms_rules_at END,
  updated_by = sqlc.narg('updated_by'), updated_by_name = sqlc.narg('updated_by_name'), updated_at = now(), saved_at = now()
WHERE tenant_id = @tenant_id
RETURNING *;

-- name: ListEventSettings :many
SELECT * FROM company_event_settings WHERE tenant_id = @tenant_id;

-- name: UpsertEventSetting :exec
INSERT INTO company_event_settings (tenant_id, event_key, active, scored, weight, recording_s,
                                    scope_groups, scope_truck_types, scope_cargo_types, updated_by)
VALUES (@tenant_id, @event_key, @active, @scored, @weight, sqlc.narg('recording_s'),
        @scope_groups, @scope_truck_types, @scope_cargo_types, sqlc.narg('updated_by'))
ON CONFLICT (tenant_id, event_key) DO UPDATE SET
  active = EXCLUDED.active, scored = EXCLUDED.scored, weight = EXCLUDED.weight, recording_s = EXCLUDED.recording_s,
  scope_groups = EXCLUDED.scope_groups, scope_truck_types = EXCLUDED.scope_truck_types,
  scope_cargo_types = EXCLUDED.scope_cargo_types, updated_by = EXCLUDED.updated_by, updated_at = now();

-- name: ListScopeVehicles :many
-- What an event's scope is matched against. A truck never linked to
-- master data has none of the three, so only events without a scope apply to it.
SELECT v.id, COALESCE(g.master_data_id, '')::text AS group_id,
       COALESCE(v.md_truck_type_id, '')::text AS truck_type_id, v.md_cargo_type_ids AS cargo_type_ids
FROM vehicles v
LEFT JOIN fleet_groups g ON g.id = v.fleet_group_id AND v.master_data_id IS NOT NULL
WHERE v.id = ANY(@ids::bigint[]);

-- name: SetRecordingJobs :exec
-- updated_at stays: it is the version a save is checked against.
UPDATE company_sop_settings SET recording_job_ids = @job_ids::text[] WHERE tenant_id = @tenant_id;

-- name: ListOwnCameras :many
-- The company's dashcams on a truck. A demo copy is another company's camera,
-- which only its owner may change.
SELECT d.vss_device_id, v.id AS vehicle_id, v.license_plate
FROM dashcams d JOIN vehicles v ON v.id = d.vehicle_id
WHERE d.tenant_id = @tenant_id AND NOT d.is_demo
ORDER BY v.license_plate, d.vss_device_id;

-- name: ListSopEnabledTenants :many
SELECT * FROM company_sop_settings WHERE sop_enabled;

-- name: ListTenantVehiclesWithTracker :many
-- Every active vehicle of the tenant with a tracker, for the SOP pass.
SELECT v.id AS vehicle_id, v.license_plate, t.imei, (v.fuel_tank_liters IS NOT NULL)::boolean AS has_fuel_sensor
FROM vehicles v JOIN trackers t ON t.id = v.tracker_id
WHERE v.tenant_id = @tenant_id AND v.status = 'active';

-- name: LatestFuelPrice :one
-- The national price in force today for a fuel type.
SELECT * FROM fuel_prices WHERE fuel_type = @fuel_type AND effective_from <= CURRENT_DATE
ORDER BY effective_from DESC LIMIT 1;

-- name: ListFuelPrices :many
SELECT * FROM fuel_prices ORDER BY fuel_type, effective_from DESC;

-- name: InsertFuelPrice :one
INSERT INTO fuel_prices (fuel_type, price, effective_from, source, note, created_by)
VALUES (@fuel_type, @price, @effective_from, sqlc.narg('source'), sqlc.narg('note'), sqlc.narg('created_by'))
ON CONFLICT (fuel_type, effective_from) DO UPDATE SET price = EXCLUDED.price, source = EXCLUDED.source, note = EXCLUDED.note
RETURNING *;
