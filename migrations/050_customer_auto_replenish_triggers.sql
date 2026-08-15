-- Independent auto-replenish trigger settings.
--
-- The legacy replenish_on_eta flag used a low-watermark interpretation. Keep
-- it for compatibility, but seed the new projected-interruption trigger from
-- existing opt-ins so a migration does not silently disable a live policy.

ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS replenish_minimum INTEGER NOT NULL DEFAULT 1;
ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS projected_interruption_enabled BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS interruption_lead_minutes INTEGER NOT NULL DEFAULT 10;
ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS utilization_trigger_enabled BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS utilization_threshold_percent INTEGER NOT NULL DEFAULT 80;

UPDATE customer_auto_replenish_settings
SET projected_interruption_enabled = TRUE,
    interruption_lead_minutes = GREATEST(1, LEAST(forecast_lead_minutes, 1440))
WHERE replenish_on_eta = TRUE
  AND projected_interruption_enabled = FALSE;

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_replenish_minimum_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_replenish_minimum_check
    CHECK (replenish_minimum >= 1 AND replenish_minimum <= 3000 AND replenish_minimum <= replenish_limit);

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_interruption_lead_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_interruption_lead_check
    CHECK (interruption_lead_minutes >= 1 AND interruption_lead_minutes <= 1440);

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_utilization_threshold_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_utilization_threshold_check
    CHECK (utilization_threshold_percent >= 1 AND utilization_threshold_percent <= 100);

-- Per-Hub import and monitoring controls. These values are intentionally kept
-- on the Hub connection: they govern the target adapter and must not be
-- inferred from a customer-wide replenishment policy.
ALTER TABLE customer_hub_connections
    ADD COLUMN IF NOT EXISTS account_load_factor INTEGER NOT NULL DEFAULT 10;
ALTER TABLE customer_hub_connections
    ADD COLUMN IF NOT EXISTS import_models_json JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE customer_hub_connections
    ADD COLUMN IF NOT EXISTS openai_passthrough BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE customer_hub_connections
    ADD COLUMN IF NOT EXISTS monitor_interval_seconds INTEGER NOT NULL DEFAULT 5;

ALTER TABLE customer_hub_connections
    DROP CONSTRAINT IF EXISTS customer_hub_connections_account_load_factor_check;
ALTER TABLE customer_hub_connections
    ADD CONSTRAINT customer_hub_connections_account_load_factor_check
    CHECK (account_load_factor >= 1 AND account_load_factor <= 10000);

ALTER TABLE customer_hub_connections
    DROP CONSTRAINT IF EXISTS customer_hub_connections_import_models_json_check;
ALTER TABLE customer_hub_connections
    ADD CONSTRAINT customer_hub_connections_import_models_json_check
    CHECK (jsonb_typeof(import_models_json) = 'array');

ALTER TABLE customer_hub_connections
    DROP CONSTRAINT IF EXISTS customer_hub_connections_monitor_interval_check;
ALTER TABLE customer_hub_connections
    ADD CONSTRAINT customer_hub_connections_monitor_interval_check
    CHECK (monitor_interval_seconds >= 5 AND monitor_interval_seconds <= 3600);
