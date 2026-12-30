-- Refuels and suspected fuel thefts, saved when a background job finds them, so
-- a list of 30 days needs no GPS read. Litres and cost are worked out on read,
-- from the tank size and the price of today, as fuel-trip does.
CREATE TABLE IF NOT EXISTS fuel_events (
  id               bigserial   PRIMARY KEY,
  tenant_id        bigint      NOT NULL REFERENCES tenants(id),
  vehicle_id       bigint      NOT NULL REFERENCES vehicles(id) ON DELETE CASCADE,
  kind             text        NOT NULL CHECK (kind IN ('refuel', 'theft')),
  at               timestamptz NOT NULL,
  last_change_at   timestamptz NOT NULL,
  lat              double precision,
  lon              double precision,
  address          text        NOT NULL DEFAULT '',
  province         text        NOT NULL DEFAULT '',
  pct              double precision NOT NULL CHECK (pct > 0),
  level_before_pct double precision,
  level_after_pct  double precision,
  UNIQUE (vehicle_id, kind, at)
);

-- How far each vehicle was read. A vehicle without a row was never read.
CREATE TABLE IF NOT EXISTS fuel_event_scans (
  vehicle_id    bigint      PRIMARY KEY REFERENCES vehicles(id) ON DELETE CASCADE,
  tenant_id     bigint      NOT NULL REFERENCES tenants(id),
  counted_since timestamptz NOT NULL,
  settled_to    timestamptz NOT NULL,
  scanned_at    timestamptz NOT NULL
);

DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['fuel_events', 'fuel_event_scans'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
    EXECUTE format(
      'CREATE POLICY tenant_isolation ON %I '
      || 'USING (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint) '
      || 'WITH CHECK (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint)',
      t);
  END LOOP;
END $$;
