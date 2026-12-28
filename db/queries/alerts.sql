-- name: ListAlerts :many
SELECT
  a.*,
  v.license_plate,
  e.full_name AS driver_name
FROM alerts a
LEFT JOIN vehicles v  ON v.id = a.vehicle_id
LEFT JOIN employees e ON e.id = a.driver_id
LEFT JOIN fleet_groups g ON g.id = v.fleet_group_id AND v.master_data_id IS NOT NULL
WHERE (sqlc.narg('q')::text IS NULL OR a.alert_name ILIKE '%' || sqlc.narg('q') || '%' OR v.license_plate ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('check_status')::text IS NULL
       OR a.check_status = sqlc.narg('check_status')
       OR (sqlc.narg('check_status') = 'open' AND a.check_status IN ('unchecked', 'followed_up')))
  AND (sqlc.narg('device_source')::text IS NULL OR a.device_source = sqlc.narg('device_source'))
  AND (sqlc.narg('severity')::text IS NULL OR a.severity = sqlc.narg('severity'))
  AND (sqlc.narg('alert_code')::text IS NULL OR a.alert_code = sqlc.narg('alert_code'))
  AND (sqlc.narg('vehicle_id')::bigint IS NULL OR a.vehicle_id = sqlc.narg('vehicle_id'))
  AND (sqlc.narg('driver_id')::bigint IS NULL OR a.driver_id = sqlc.narg('driver_id'))
  AND (sqlc.narg('from')::timestamptz IS NULL OR a.occurred_at >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR a.occurred_at <= sqlc.narg('to'))
  -- The same rule as sop.Applies; TestSopFilterMatchesApplies holds the two together.
  AND (NOT @sop::boolean OR EXISTS (
    SELECT 1 FROM unnest(@event_codes::text[]) WITH ORDINALITY AS c(code, n)
    LEFT JOIN company_event_settings s
           ON s.tenant_id = a.tenant_id AND s.event_key = (@event_keys::text[])[c.n]
    WHERE c.code = a.alert_code
      AND COALESCE(s.active, true)
      AND (COALESCE(cardinality(s.scope_groups), 0) = 0 OR g.master_data_id = ANY(s.scope_groups))
      AND (COALESCE(cardinality(s.scope_truck_types), 0) = 0 OR v.md_truck_type_id = ANY(s.scope_truck_types))
      AND (COALESCE(cardinality(s.scope_cargo_types), 0) = 0 OR v.md_cargo_type_ids && s.scope_cargo_types)))
ORDER BY a.occurred_at DESC, a.id DESC
LIMIT sqlc.arg('lim') OFFSET sqlc.arg('off');

-- name: CountAlerts :one
SELECT count(*) FROM alerts a
LEFT JOIN vehicles v ON v.id = a.vehicle_id
LEFT JOIN fleet_groups g ON g.id = v.fleet_group_id AND v.master_data_id IS NOT NULL
WHERE (sqlc.narg('q')::text IS NULL OR a.alert_name ILIKE '%' || sqlc.narg('q') || '%' OR v.license_plate ILIKE '%' || sqlc.narg('q') || '%')
  AND (sqlc.narg('check_status')::text IS NULL
       OR a.check_status = sqlc.narg('check_status')
       OR (sqlc.narg('check_status') = 'open' AND a.check_status IN ('unchecked', 'followed_up')))
  AND (sqlc.narg('device_source')::text IS NULL OR a.device_source = sqlc.narg('device_source'))
  AND (sqlc.narg('severity')::text IS NULL OR a.severity = sqlc.narg('severity'))
  AND (sqlc.narg('alert_code')::text IS NULL OR a.alert_code = sqlc.narg('alert_code'))
  AND (sqlc.narg('vehicle_id')::bigint IS NULL OR a.vehicle_id = sqlc.narg('vehicle_id'))
  AND (sqlc.narg('driver_id')::bigint IS NULL OR a.driver_id = sqlc.narg('driver_id'))
  AND (sqlc.narg('from')::timestamptz IS NULL OR a.occurred_at >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR a.occurred_at <= sqlc.narg('to'))
  -- The same rule as sop.Applies; TestSopFilterMatchesApplies holds the two together.
  AND (NOT @sop::boolean OR EXISTS (
    SELECT 1 FROM unnest(@event_codes::text[]) WITH ORDINALITY AS c(code, n)
    LEFT JOIN company_event_settings s
           ON s.tenant_id = a.tenant_id AND s.event_key = (@event_keys::text[])[c.n]
    WHERE c.code = a.alert_code
      AND COALESCE(s.active, true)
      AND (COALESCE(cardinality(s.scope_groups), 0) = 0 OR g.master_data_id = ANY(s.scope_groups))
      AND (COALESCE(cardinality(s.scope_truck_types), 0) = 0 OR v.md_truck_type_id = ANY(s.scope_truck_types))
      AND (COALESCE(cardinality(s.scope_cargo_types), 0) = 0 OR v.md_cargo_type_ids && s.scope_cargo_types)));

-- name: SearchAlerts :many
-- Alerts of many vehicles, vehicle_ids[i] from froms[i] on, and from the earlier
-- open_froms[i] on the ones nobody followed up. The lists are
-- paired in a subquery because sqlc cannot type unnest(a, b), and reading froms
-- by position keeps the start out of the index under row-level security.
SELECT
  a.*,
  v.license_plate,
  e.full_name AS driver_name
FROM (SELECT unnest(@vehicle_ids::bigint[]) AS vehicle_id, unnest(@froms::timestamptz[]) AS since, unnest(@open_froms::timestamptz[]) AS open_since, unnest(@order_periods::text[])::tstzmultirange AS order_periods) t
JOIN alerts a ON a.vehicle_id = t.vehicle_id AND a.occurred_at >= t.open_since
  -- Implied by the line above, but it stops a plan that walks the company's alerts
  -- newest first from reading them all when fewer than a page match.
  AND a.occurred_at >= (SELECT min(f.since) FROM unnest(@open_froms::timestamptz[]) AS f(since))
LEFT JOIN vehicles v  ON v.id = a.vehicle_id
LEFT JOIN employees e ON e.id = a.driver_id
LEFT JOIN fleet_groups g ON g.id = v.fleet_group_id AND v.master_data_id IS NOT NULL
WHERE a.alert_code = ANY(@event_codes::text[]) -- lets the index narrow by code; the rule below is checked row by row
  -- The same rule as followedUp in the alert package.
  AND (a.occurred_at >= t.since OR a.check_status = 'unchecked'
    OR a.check_status = 'checked' AND btrim(COALESCE(a.note, ''), E' \t\n\r') = '')
  AND (sqlc.narg('on_order')::boolean IS NULL OR a.occurred_at <@ t.order_periods = sqlc.narg('on_order')::boolean)
  -- The same rule as sop.Applies; TestSopFilterMatchesApplies holds the two together.
  AND EXISTS (
    SELECT 1 FROM unnest(@event_codes::text[]) WITH ORDINALITY AS c(code, n)
    LEFT JOIN company_event_settings s
           ON s.tenant_id = a.tenant_id AND s.event_key = (@event_keys::text[])[c.n]
    WHERE c.code = a.alert_code
      AND COALESCE(s.active, true)
      AND (COALESCE(cardinality(s.scope_groups), 0) = 0 OR g.master_data_id = ANY(s.scope_groups))
      AND (COALESCE(cardinality(s.scope_truck_types), 0) = 0 OR v.md_truck_type_id = ANY(s.scope_truck_types))
      AND (COALESCE(cardinality(s.scope_cargo_types), 0) = 0 OR v.md_cargo_type_ids && s.scope_cargo_types))
ORDER BY a.occurred_at DESC, a.id DESC
LIMIT sqlc.arg('lim') OFFSET sqlc.arg('off');

-- name: CountSearchAlerts :many
-- How many alerts SearchAlerts finds over all its pages, per vehicle and code.
SELECT v.id AS vehicle_id, v.license_plate, a.alert_code, count(*)::bigint AS count,
  count(*) FILTER (WHERE a.occurred_at <@ t.order_periods)::bigint AS on_order
FROM (SELECT unnest(@vehicle_ids::bigint[]) AS vehicle_id, unnest(@froms::timestamptz[]) AS since, unnest(@open_froms::timestamptz[]) AS open_since, unnest(@order_periods::text[])::tstzmultirange AS order_periods) t
JOIN alerts a ON a.vehicle_id = t.vehicle_id AND a.occurred_at >= t.open_since
JOIN vehicles v ON v.id = a.vehicle_id
LEFT JOIN fleet_groups g ON g.id = v.fleet_group_id AND v.master_data_id IS NOT NULL
WHERE a.alert_code = ANY(@event_codes::text[]) -- lets the index narrow by code; the rule below is checked row by row
  -- The same rule as followedUp in the alert package.
  AND (a.occurred_at >= t.since OR a.check_status = 'unchecked'
    OR a.check_status = 'checked' AND btrim(COALESCE(a.note, ''), E' \t\n\r') = '')
  AND (sqlc.narg('on_order')::boolean IS NULL OR a.occurred_at <@ t.order_periods = sqlc.narg('on_order')::boolean)
  -- The same rule as sop.Applies; TestSopFilterMatchesApplies holds the two together.
  AND EXISTS (
    SELECT 1 FROM unnest(@event_codes::text[]) WITH ORDINALITY AS c(code, n)
    LEFT JOIN company_event_settings s
           ON s.tenant_id = a.tenant_id AND s.event_key = (@event_keys::text[])[c.n]
    WHERE c.code = a.alert_code
      AND COALESCE(s.active, true)
      AND (COALESCE(cardinality(s.scope_groups), 0) = 0 OR g.master_data_id = ANY(s.scope_groups))
      AND (COALESCE(cardinality(s.scope_truck_types), 0) = 0 OR v.md_truck_type_id = ANY(s.scope_truck_types))
      AND (COALESCE(cardinality(s.scope_cargo_types), 0) = 0 OR v.md_cargo_type_ids && s.scope_cargo_types))
GROUP BY v.id, v.license_plate, a.alert_code
ORDER BY v.id, a.alert_code;

-- name: OpenAlerts :many
-- The alerts since a time that nobody followed up, of trucks known to master data.
SELECT a.id, a.occurred_at, a.alert_code, v.id AS vehicle_id, v.license_plate, v.master_data_id
FROM alerts a
JOIN vehicles v ON v.id = a.vehicle_id AND v.master_data_id IS NOT NULL
LEFT JOIN fleet_groups g ON g.id = v.fleet_group_id
WHERE a.occurred_at >= @since::timestamptz
  AND a.alert_code = ANY(@event_codes::text[])
  -- The same rule as followedUp in the alert package.
  AND (a.check_status = 'unchecked'
    OR a.check_status = 'checked' AND btrim(COALESCE(a.note, ''), E' \t\n\r') = '')
  -- The same rule as sop.Applies; TestSopFilterMatchesApplies holds the two together.
  AND EXISTS (
    SELECT 1 FROM unnest(@event_codes::text[]) WITH ORDINALITY AS c(code, n)
    LEFT JOIN company_event_settings s
           ON s.tenant_id = a.tenant_id AND s.event_key = (@event_keys::text[])[c.n]
    WHERE c.code = a.alert_code
      AND COALESCE(s.active, true)
      AND (COALESCE(cardinality(s.scope_groups), 0) = 0 OR g.master_data_id = ANY(s.scope_groups))
      AND (COALESCE(cardinality(s.scope_truck_types), 0) = 0 OR v.md_truck_type_id = ANY(s.scope_truck_types))
      AND (COALESCE(cardinality(s.scope_cargo_types), 0) = 0 OR v.md_cargo_type_ids && s.scope_cargo_types))
ORDER BY v.id, a.occurred_at DESC, a.id DESC;

-- name: OpenAlertsByID :many
SELECT a.*, v.license_plate, e.full_name AS driver_name
FROM alerts a
LEFT JOIN vehicles v  ON v.id = a.vehicle_id
LEFT JOIN employees e ON e.id = a.driver_id
WHERE a.id = ANY(@ids::bigint[])
  -- The same rule as followedUp in the alert package.
  AND (a.check_status = 'unchecked'
    OR a.check_status = 'checked' AND btrim(COALESCE(a.note, ''), E' \t\n\r') = '')
ORDER BY a.occurred_at DESC, a.id DESC;

-- name: GetAlert :one
SELECT a.*, v.license_plate, e.full_name AS driver_name
FROM alerts a
LEFT JOIN vehicles v  ON v.id = a.vehicle_id
LEFT JOIN employees e ON e.id = a.driver_id
WHERE a.id = $1;

-- name: UpdateAlertCheck :execrows
-- The casts are needed: in a CASE with NULL, Postgres reads a bare parameter as
-- text and refuses to store it in checked_by.
UPDATE alerts
SET check_status = $2,
    note         = COALESCE(sqlc.narg('note'), note),
    checked_at   = CASE WHEN $2 = 'unchecked' THEN NULL ELSE now() END,
    checked_by   = CASE WHEN $2 = 'unchecked' THEN NULL ELSE sqlc.narg('checked_by')::bigint END,
    checked_by_name = CASE WHEN $2 = 'unchecked' THEN NULL ELSE sqlc.narg('checked_by_name')::text END
WHERE id = $1
  AND (NOT @only_seen::bool OR checked_at IS NOT DISTINCT FROM sqlc.narg('seen_at')::timestamptz
       OR check_status = 'unchecked' OR (check_status = 'checked' AND COALESCE(btrim(note), '') = ''));

-- name: CheckAllAlerts :execrows
-- Mark every currently-unchecked alert as checked (tenant-scoped via RLS). A
-- follow-up keeps who did it and when; without a note it also keeps its status,
-- because checked without a note means only read.
UPDATE alerts
SET check_status = 'checked',
    checked_at      = CASE WHEN check_status = 'followed_up' THEN checked_at ELSE now() END,
    checked_by      = CASE WHEN check_status = 'followed_up' THEN checked_by ELSE sqlc.narg('checked_by')::bigint END,
    checked_by_name = CASE WHEN check_status = 'followed_up' THEN checked_by_name ELSE sqlc.narg('checked_by_name')::text END
WHERE check_status = 'unchecked'
   OR check_status = 'followed_up' AND btrim(COALESCE(note, ''), E' \t\n\r') <> '';

-- name: AlertsInWindow :many
-- All alerts in a time window (bounded), for Control Tower aggregation in Go.
SELECT a.id, a.vehicle_id, a.alert_code, a.alert_name, a.severity, a.check_status, a.occurred_at
FROM alerts a
WHERE (sqlc.narg('from')::timestamptz IS NULL OR a.occurred_at >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR a.occurred_at <= sqlc.narg('to'))
ORDER BY a.occurred_at DESC;

-- name: AlertHistoryForVehicle :many
-- Alerts for a vehicle within +/- a window (Notification Detail timeline).
SELECT a.id, a.alert_code, a.alert_name, a.severity, a.occurred_at, a.lat, a.lon
FROM alerts a
WHERE a.vehicle_id = $1
  AND a.occurred_at BETWEEN sqlc.arg('from') AND sqlc.arg('to')
ORDER BY a.occurred_at DESC;

-- name: AlertCountByType :many
-- Group by CODE only — alert_name carries per-event values (speeds, voltages)
-- and would explode into one bucket per event.
SELECT alert_code, count(*)::bigint AS count
FROM alerts
WHERE (sqlc.narg('from')::timestamptz IS NULL OR occurred_at >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR occurred_at <= sqlc.narg('to'))
GROUP BY alert_code ORDER BY count DESC;

-- name: AlertCountBySeverity :many
SELECT severity, count(*)::bigint AS count
FROM alerts
WHERE (sqlc.narg('from')::timestamptz IS NULL OR occurred_at >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR occurred_at <= sqlc.narg('to'))
GROUP BY severity;

-- name: AlertCountByHour :many
SELECT EXTRACT(hour FROM occurred_at)::int AS hour, count(*)::bigint AS count
FROM alerts
WHERE (sqlc.narg('from')::timestamptz IS NULL OR occurred_at >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR occurred_at <= sqlc.narg('to'))
GROUP BY hour ORDER BY hour;

-- name: AlertCountByDay :many
SELECT date_trunc('day', occurred_at)::date AS day, count(*)::bigint AS count
FROM alerts
WHERE (sqlc.narg('from')::timestamptz IS NULL OR occurred_at >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR occurred_at <= sqlc.narg('to'))
GROUP BY day ORDER BY day;

-- name: AlertTopVehicles :many
SELECT a.vehicle_id, v.license_plate, count(*)::bigint AS count
FROM alerts a LEFT JOIN vehicles v ON v.id = a.vehicle_id
WHERE (sqlc.narg('from')::timestamptz IS NULL OR a.occurred_at >= sqlc.narg('from'))
  AND (sqlc.narg('to')::timestamptz IS NULL OR a.occurred_at <= sqlc.narg('to'))
GROUP BY a.vehicle_id, v.license_plate ORDER BY count DESC LIMIT 10;

-- name: CreateAlert :one
-- Insert a generated alert (from the notification-rule engine or the camera
-- alarm poller). device_source defaults to 'gps'; camera alarms pass 'camera'
-- so they can be filtered as camera events. The driver is whoever is assigned to
-- the truck now, so the alert stays theirs after they change trucks.
INSERT INTO alerts (tenant_id, vehicle_id, driver_id, alert_code, alert_name, severity,
                    device_source, occurred_at, actual_value, limit_value, lat, lon, check_status, payload)
VALUES (@tenant_id, @vehicle_id, (SELECT v.current_driver_id FROM vehicles v WHERE v.id = @vehicle_id),
        @alert_code, @alert_name, @severity,
        COALESCE(sqlc.narg('device_source'), 'gps'),
        COALESCE(sqlc.narg('occurred_at')::timestamptz, now()),
        @actual_value, @limit_value, @lat, @lon, 'unchecked',
        COALESCE(sqlc.narg('payload')::jsonb, '{}'))
RETURNING id;

-- name: CountRecentAlert :one
-- Dedup guard: has a same-code alert for this vehicle fired within the cooldown?
SELECT count(*) FROM alerts
WHERE tenant_id = @tenant_id AND vehicle_id = @vehicle_id
  AND alert_code = @alert_code
  AND occurred_at > now() - make_interval(mins => @cooldown_min::int);

-- name: AlertCountByVehicleAndType :many
-- Per vehicle, per code, over a window — the counts a fleet-wide incident
-- panel needs without reading every row.
--
-- Exists because the list endpoint caps at 500 rows and says nothing about
-- it, so a consumer counting rows client-side is correct on a quiet fleet
-- and silently short on a busy one. An aggregate has no such ceiling: the
-- database counts, and the answer is the same size whether the day held ten
-- incidents or ten thousand.
--
-- Every alert in the window counts, checked or not: the question is what
-- happened, not what is still outstanding.
SELECT a.vehicle_id, v.license_plate, a.alert_code, count(*)::bigint AS count
FROM alerts a
JOIN vehicles v ON v.id = a.vehicle_id
WHERE a.occurred_at >= sqlc.arg('from') AND a.occurred_at <= sqlc.arg('to')
GROUP BY a.vehicle_id, v.license_plate, a.alert_code
ORDER BY a.vehicle_id, a.alert_code;

-- name: DriverAlertsForScore :many
-- One driver's alerts of the given codes in [from, to), oldest first. The driver
-- of an order drove order_vehicle_ids[i] in [order_froms[i], order_tos[i]); of two
-- orders at one time the later start counts. Every other alert keeps the driver it
-- was saved with.
SELECT a.*, v.license_plate, d.full_name AS driver_name
FROM alerts a
LEFT JOIN vehicles v ON v.id = a.vehicle_id
LEFT JOIN employees d ON d.id = @driver_id::bigint
LEFT JOIN LATERAL (
  SELECT t.driver FROM (
    SELECT unnest(@order_vehicle_ids::bigint[]) AS vehicle_id, unnest(@order_froms::timestamptz[]) AS since,
           unnest(@order_tos::timestamptz[]) AS until, unnest(@order_drivers::text[]) AS driver
  ) t
  WHERE t.vehicle_id = a.vehicle_id AND a.occurred_at >= t.since AND a.occurred_at < t.until
  ORDER BY t.since DESC, t.driver LIMIT 1
) o ON a.vehicle_id = ANY(@order_vehicle_ids::bigint[])
LEFT JOIN employees e ON e.master_data_id = o.driver AND e.tenant_id = a.tenant_id
WHERE (a.driver_id = @driver_id::bigint OR a.vehicle_id = ANY(@order_vehicle_ids::bigint[]))
  AND CASE WHEN o.driver IS NULL THEN a.driver_id ELSE e.id END = @driver_id::bigint
  AND a.occurred_at >= sqlc.arg('from') AND a.occurred_at < sqlc.arg('to')
  AND a.alert_code = ANY(@codes::text[])
ORDER BY a.occurred_at, a.id;

-- name: VehiclesOfDriverAlerts :many
-- The trucks with an alert saved with this driver in [from, to).
SELECT DISTINCT a.vehicle_id::bigint AS vehicle_id FROM alerts a
WHERE a.driver_id = @driver_id::bigint AND a.vehicle_id IS NOT NULL
  AND a.occurred_at >= sqlc.arg('from') AND a.occurred_at < sqlc.arg('to')
ORDER BY 1;

-- name: GetDriverByMasterID :one
SELECT id AS driver_id, master_data_id AS driver_master_data_id, full_name AS driver_name
FROM employees WHERE master_data_id = @master_data_id::text;

-- name: GetVehicleDriver :one
SELECT v.license_plate, e.id AS driver_id, e.master_data_id AS driver_master_data_id, e.full_name AS driver_name
FROM vehicles v
LEFT JOIN employees e ON e.id = v.current_driver_id
WHERE v.id = $1;
