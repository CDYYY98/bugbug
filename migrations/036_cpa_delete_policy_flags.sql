-- Org-level CPA cleanup policy (TTL filename delete + collapsed-WS extract complement).
-- Defaults ON; customers may uncheck in UI. Deleter usage-402 fanout stays CPA-local.

ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS delete_cpa_on_ttl BOOLEAN NOT NULL DEFAULT TRUE;

ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS delete_cpa_ws_on_402 BOOLEAN NOT NULL DEFAULT TRUE;

COMMENT ON COLUMN customer_auto_replenish_settings.delete_cpa_on_ttl IS
    'When true, extract DELETEs CPA auth-file by recorded filename after warranty TTL if identity has no valid unit';
COMMENT ON COLUMN customer_auto_replenish_settings.delete_cpa_ws_on_402 IS
    'When true, extract may batch-DELETE org filenames for a collapsed WS; does not control CPA-local deleter fanout';
