-- 0068_sop_events_and_sensors.sql — per-event SOP settings, sensor limits and
-- switches, and the name of whoever saved the SOP or followed up an alert.
--
-- Every default equals what FMS did before, so nothing changes for a company
-- until it saves. Every statement can run again: `make migrate` replays all files.

ALTER TABLE company_sop_settings
  ADD COLUMN IF NOT EXISTS driving_limit_min int     NOT NULL DEFAULT 240,
  ADD COLUMN IF NOT EXISTS rest_reset_min    int     NOT NULL DEFAULT 30,
  ADD COLUMN IF NOT EXISTS fuel_theft_min_l  numeric NOT NULL DEFAULT 5,
  ADD COLUMN IF NOT EXISTS door_min_min      int     NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS temp_max_c        numeric NOT NULL DEFAULT 8,
  ADD COLUMN IF NOT EXISTS refuel_on         boolean NOT NULL DEFAULT true,
  ADD COLUMN IF NOT EXISTS fuel_theft_on     boolean NOT NULL DEFAULT true,
  ADD COLUMN IF NOT EXISTS door_on           boolean NOT NULL DEFAULT true,
  ADD COLUMN IF NOT EXISTS temp_on           boolean NOT NULL DEFAULT true,
  ADD COLUMN IF NOT EXISTS score_period      text    NOT NULL DEFAULT 'daily'
    CHECK (score_period IN ('daily', 'weekly', 'monthly')),
  -- Telemetry jobs that carry the recording lengths to the cameras.
  ADD COLUMN IF NOT EXISTS recording_job_ids text[]  NOT NULL DEFAULT '{}',
  -- Set by the first save made from TMS: SOP alerts are then raised once per run.
  ADD COLUMN IF NOT EXISTS tms_rules_at      timestamptz,
  ADD COLUMN IF NOT EXISTS updated_by_name   text,
  -- NULL = never saved. updated_at cannot say so: the first read creates the row.
  ADD COLUMN IF NOT EXISTS saved_at          timestamptz;

-- A save by Karlo staff left updated_by NULL, so a row that differs from the
-- column defaults counts as saved too.
UPDATE company_sop_settings SET saved_at = updated_at
 WHERE saved_at IS NULL
   AND (updated_by IS NOT NULL OR sop_enabled OR fuel_price_per_litre IS NOT NULL
        OR (speed_limit_kmh, overspeed_min, stop_max_min, offline_min, sensor_timeout_min, idle_min, idle_lph, fuel_type)
           IS DISTINCT FROM (80, 30, 300, 30, 60, 15, 2.5, 'biosolar'));

-- One row per event type a company has saved; a missing row means the defaults
-- in internal/sop. The scope lists hold master-data ids; empty = every truck.
CREATE TABLE IF NOT EXISTS company_event_settings (
  tenant_id         bigint  NOT NULL REFERENCES tenants(id),
  event_key         text    NOT NULL CHECK (event_key IN
                      ('overspeed', 'harsh', 'stop', 'idle', 'overtime', 'drowsy', 'phone', 'distraction', 'seatbelt', 'smoking')),
  active            boolean NOT NULL DEFAULT true,
  scored            boolean NOT NULL DEFAULT true,
  weight            numeric NOT NULL DEFAULT 1 CHECK (weight >= 0 AND weight <= 100),
  recording_s       int     CHECK (recording_s BETWEEN 8 AND 35),
  scope_groups      text[]  NOT NULL DEFAULT '{}',
  scope_truck_types text[]  NOT NULL DEFAULT '{}',
  scope_cargo_types text[]  NOT NULL DEFAULT '{}',
  updated_by        bigint  REFERENCES users(id),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, event_key)
);

ALTER TABLE sop_runs ADD COLUMN IF NOT EXISTS raised boolean NOT NULL DEFAULT false;
ALTER TABLE alerts   ADD COLUMN IF NOT EXISTS checked_by_name text;
ALTER TABLE vehicles
  ADD COLUMN IF NOT EXISTS md_truck_type_id  text,
  ADD COLUMN IF NOT EXISTS md_cargo_type_ids text[] NOT NULL DEFAULT '{}';

DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['company_event_settings'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
    EXECUTE format(
      'CREATE POLICY tenant_isolation ON %I '
      || 'USING (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint) '
      || 'WITH CHECK (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint)',
      t);
  END LOOP;
END $$;
