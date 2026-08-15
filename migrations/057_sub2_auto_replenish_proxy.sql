-- Bind an optional Sub2API account proxy to automatic replenishment only.
-- The settings row stores the selected remote proxy metadata; each run snapshots
-- the remote proxy ID so retries for one order cannot switch exits mid-flight.

ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS sub2_proxy_mode TEXT NOT NULL DEFAULT 'none',
    ADD COLUMN IF NOT EXISTS sub2_proxy_id BIGINT NULL,
    ADD COLUMN IF NOT EXISTS sub2_proxy_name TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS sub2_proxy_fingerprint TEXT NOT NULL DEFAULT '';

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_sub2_proxy_mode_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_sub2_proxy_mode_check
    CHECK (sub2_proxy_mode IN ('none', 'custom', 'hub'));

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_sub2_proxy_id_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_sub2_proxy_id_check
    CHECK (
        (sub2_proxy_mode = 'none' AND sub2_proxy_id IS NULL)
        OR (sub2_proxy_mode IN ('custom', 'hub') AND sub2_proxy_id > 0)
    );

ALTER TABLE customer_auto_replenish_runs
    ADD COLUMN IF NOT EXISTS sub2_proxy_id BIGINT NULL;

ALTER TABLE customer_auto_replenish_runs
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_runs_sub2_proxy_id_check;
ALTER TABLE customer_auto_replenish_runs
    ADD CONSTRAINT customer_auto_replenish_runs_sub2_proxy_id_check
    CHECK (sub2_proxy_id IS NULL OR sub2_proxy_id > 0);
