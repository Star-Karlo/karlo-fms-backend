-- 0066_tracking_link_access.sql — access codes for share links.
-- Only new links get a code; a NULL code keeps an existing link open without one.
-- The code is stored readable because staff must be able to copy it again.

ALTER TABLE tracking_links ADD COLUMN IF NOT EXISTS access_code text;

-- Only the hash of the session token is stored.
CREATE TABLE IF NOT EXISTS tracking_link_sessions (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  tenant_id  bigint NOT NULL REFERENCES tenants(id),
  link_id    bigint NOT NULL REFERENCES tracking_links(id) ON DELETE CASCADE,
  token_hash bytea  NOT NULL UNIQUE,
  expires_at timestamptz NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_tracking_link_sessions_link ON tracking_link_sessions (link_id);

-- link_id has no foreign key: entries outlive the link and are pruned after 90 days.
CREATE TABLE IF NOT EXISTS tracking_link_access_logs (
  id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  tenant_id     bigint NOT NULL REFERENCES tenants(id),
  link_id       bigint NOT NULL,
  ip            text NOT NULL,
  user_agent    text NOT NULL DEFAULT '',
  result        text NOT NULL CHECK (result IN ('opened','wrong_code','locked')),
  blocked_until timestamptz,  -- set only on the try that starts a block
  created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_tracking_link_access_logs_link
  ON tracking_link_access_logs (link_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_tracking_link_access_logs_tenant
  ON tracking_link_access_logs (tenant_id, created_at);

-- Strict, unlike tracking_links: the public token lookup resolves the tenant
-- first, so these tables are only ever read inside a tenant-scoped transaction.
DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['tracking_link_sessions','tracking_link_access_logs'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('DROP POLICY IF EXISTS tenant_isolation ON %I', t);
    EXECUTE format(
      'CREATE POLICY tenant_isolation ON %I '
      || 'USING (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint) '
      || 'WITH CHECK (tenant_id = NULLIF(current_setting(''app.current_tenant'', true), '''')::bigint)',
      t);
  END LOOP;
END $$;

GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO fms_app;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO fms_app;
