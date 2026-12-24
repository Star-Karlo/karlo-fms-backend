-- 0069_alert_driver_and_voice_templates.sql — alerts by driver, and the
-- company's own dashcam voice message templates.
--
-- Every statement can run again: `make migrate` replays all files.

-- Every alert now names the truck's driver, so deleting a driver must not be
-- refused because of their alerts: the alerts stay, without a driver. Skipped
-- once done, because adding the key locks alerts while it checks every row.
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'alerts'::regclass
                    AND conname = 'alerts_driver_id_fkey' AND confdeltype = 'n') THEN
    ALTER TABLE alerts DROP CONSTRAINT IF EXISTS alerts_driver_id_fkey;
    ALTER TABLE alerts ADD CONSTRAINT alerts_driver_id_fkey
      FOREIGN KEY (driver_id) REFERENCES employees(id) ON DELETE SET NULL;
  END IF;
END $$;
CREATE INDEX IF NOT EXISTS idx_alerts_driver_time
  ON alerts (driver_id, occurred_at DESC) WHERE driver_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS dashcam_voice_templates (
  id              bigserial PRIMARY KEY,
  tenant_id       bigint NOT NULL REFERENCES tenants(id),
  text            varchar(120) NOT NULL CHECK (btrim(text) <> ''),
  created_by      bigint REFERENCES users(id),
  created_by_name text,
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_dashcam_voice_templates_text
  ON dashcam_voice_templates (tenant_id, lower(btrim(text)));

DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['dashcam_voice_templates'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
    EXECUTE format(
      'CREATE POLICY tenant_isolation ON %I '
      || 'USING (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint) '
      || 'WITH CHECK (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint)',
      t);
  END LOOP;
END $$;
