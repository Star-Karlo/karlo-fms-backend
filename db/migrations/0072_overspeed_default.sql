-- An overspeed counts after 1 minute unless the company chose another time. A
-- company whose SOP is on keeps its time, so its alerts do not change.
ALTER TABLE company_sop_settings ALTER COLUMN overspeed_min SET DEFAULT 1;
UPDATE company_sop_settings SET overspeed_min = 1 WHERE overspeed_min = 30 AND NOT sop_enabled;
