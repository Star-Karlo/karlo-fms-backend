-- 0067_fuel_station_read_only.sql: puts back 0024's read-only grant on fuel_station.
-- 0066 granted writes ON ALL TABLES, which undid it. The table is shared by every
-- tenant and has no RLS, so this grant is its only protection.
-- Not reversible on purpose: granting writes back would bring the problem back.

REVOKE INSERT, UPDATE, DELETE ON fuel_station FROM fms_app;
