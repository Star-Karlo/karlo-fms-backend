-- 0070_dashcam_voice_messages.sql — recorded voice messages on their way to a
-- camera, from upload until they have played.
--
-- Every statement can run again: `make migrate` replays all files.

CREATE TABLE IF NOT EXISTS dashcam_voice_messages (
  id              bigserial PRIMARY KEY,
  tenant_id       bigint NOT NULL REFERENCES tenants(id),
  dashcam_id      bigint NOT NULL REFERENCES dashcams(id) ON DELETE CASCADE,
  vss_device_id   text NOT NULL,
  slot            smallint NOT NULL CHECK (slot BETWEEN 1 AND 35),
  package_no      text,
  issue_job_id    text,
  play_job_id     text,
  status          text NOT NULL DEFAULT 'delivering',
  created_by      bigint REFERENCES users(id),
  created_by_name text,
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS ix_dashcam_voice_messages_dashcam
  ON dashcam_voice_messages (dashcam_id, created_at DESC);

-- Per camera, not per company: several companies can link one camera, and a
-- second message in a busy slot would replace the one still to be played. A
-- unique index also counts the rows tenant isolation hides from the sender.
CREATE UNIQUE INDEX IF NOT EXISTS ux_dashcam_voice_messages_busy_slot
  ON dashcam_voice_messages (vss_device_id, slot) WHERE status IN ('delivering', 'playing');

DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['dashcam_voice_messages'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
    EXECUTE format(
      'CREATE POLICY tenant_isolation ON %I '
      || 'USING (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint) '
      || 'WITH CHECK (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint)',
      t);
  END LOOP;
END $$;
