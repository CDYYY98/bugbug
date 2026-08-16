-- Persist only sanitized, customer-safe Hub usage and supply projections.
-- The JSON values contain derived aggregates and expiry curves only; they must
-- never contain upstream responses, credentials, endpoints, or account identity.

ALTER TABLE customer_hub_status_latest
    ADD COLUMN IF NOT EXISTS usage_json JSONB NULL,
    ADD COLUMN IF NOT EXISTS supply_json JSONB NULL,
    ADD COLUMN IF NOT EXISTS projection_checked_at TIMESTAMPTZ NULL;
