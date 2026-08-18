-- Sub2 imports are workspace-identity based. Email-based update matching can
-- overwrite another workspace that happens to use the same email, so the
-- customer-facing Hub policy is permanently disabled.

UPDATE customer_hub_connections
SET update_existing = FALSE
WHERE update_existing IS DISTINCT FROM FALSE;

ALTER TABLE customer_hub_connections
    ALTER COLUMN update_existing SET DEFAULT FALSE;
