-- Sanitized latest Hub capacity samples. No endpoint, secret, raw response,
-- account identity, or free-form remote error is retained here.

CREATE TABLE IF NOT EXISTS customer_hub_status_latest (
    hub_connection_id UUID PRIMARY KEY REFERENCES customer_hub_connections(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id) ON DELETE CASCADE,
    state TEXT NOT NULL CHECK (state IN ('healthy', 'degraded', 'unavailable', 'pending')),
    observed_at TIMESTAMPTZ NOT NULL,
    schedulable_accounts BIGINT NULL CHECK (schedulable_accounts >= 0),
    account_concurrency INTEGER NOT NULL CHECK (account_concurrency >= 1 AND account_concurrency <= 500),
    configured_capacity BIGINT NULL CHECK (configured_capacity >= 0),
    approximate BOOLEAN NOT NULL DEFAULT FALSE,
    error_code TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS customer_hub_status_latest_org_observed_idx
    ON customer_hub_status_latest (organization_id, observed_at DESC);
