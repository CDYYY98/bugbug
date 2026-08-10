-- Operator-driven central account health and downstream Hub propagation.
-- Reusable OAuth credentials remain in the encrypted Redis store. PostgreSQL
-- only stores identity metadata, one-way fingerprints and redacted outcomes.

CREATE TABLE IF NOT EXISTS supply_account_health (
    identity_id UUID PRIMARY KEY REFERENCES supply_identities(id) ON DELETE CASCADE,
    workspace_external_id TEXT NOT NULL UNIQUE,
    email_normalized TEXT NOT NULL CHECK (email_normalized = lower(email_normalized)),
    owner_operator_username TEXT NOT NULL CHECK (owner_operator_username = lower(owner_operator_username)),
    state TEXT NOT NULL DEFAULT 'unknown' CHECK (state IN (
        'unknown', 'checking', 'healthy', 'unauthorized',
        'rate_limited', 'transient', 'manual_review'
    )),
    consecutive_unauthorized INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_unauthorized >= 0),
    credential_fingerprint TEXT NULL CHECK (
        credential_fingerprint IS NULL OR credential_fingerprint ~ '^[0-9a-f]{64}$'
    ),
    last_http_status INTEGER NULL,
    last_error TEXT NOT NULL DEFAULT '',
    last_checked_at TIMESTAMPTZ NULL,
    last_checked_by TEXT NOT NULL DEFAULT '',
    lease_until TIMESTAMPTZ NULL,
    credentials_updated_at TIMESTAMPTZ NULL,
    credentials_updated_by TEXT NOT NULL DEFAULT '',
    last_propagated_at TIMESTAMPTZ NULL,
    quarantined_unit_ids UUID[] NOT NULL DEFAULT ARRAY[]::UUID[],
    quarantined_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    version BIGINT NOT NULL DEFAULT 1
);

CREATE INDEX IF NOT EXISTS supply_account_health_state_updated_idx
    ON supply_account_health (state, updated_at DESC, workspace_external_id);

CREATE INDEX IF NOT EXISTS supply_account_health_owner_state_idx
    ON supply_account_health (owner_operator_username, state, updated_at DESC);

CREATE TABLE IF NOT EXISTS supply_account_propagations (
    id UUID PRIMARY KEY,
    identity_id UUID NOT NULL REFERENCES supply_identities(id) ON DELETE CASCADE,
    workspace_external_id TEXT NOT NULL,
    warranty_id UUID NOT NULL REFERENCES customer_delivery_warranties(id) ON DELETE CASCADE,
    hub_id UUID NOT NULL REFERENCES customer_hub_connections(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id) ON DELETE CASCADE,
    credential_fingerprint TEXT NOT NULL CHECK (credential_fingerprint ~ '^[0-9a-f]{64}$'),
    idempotency_key TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN (
        'updating_hub', 'verifying', 'succeeded',
        'retryable', 'failed', 'uncertain'
    )),
    attempt INTEGER NOT NULL DEFAULT 1 CHECK (attempt > 0),
    actor_username TEXT NOT NULL CHECK (actor_username = lower(actor_username)),
    hub_account_id TEXT NOT NULL DEFAULT '',
    last_http_status INTEGER NULL,
    last_error TEXT NOT NULL DEFAULT '',
    lease_until TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    completed_at TIMESTAMPTZ NULL
);

CREATE INDEX IF NOT EXISTS supply_account_propagations_workspace_created_idx
    ON supply_account_propagations (workspace_external_id, created_at DESC);

CREATE INDEX IF NOT EXISTS supply_account_propagations_warranty_created_idx
    ON supply_account_propagations (warranty_id, created_at DESC);

CREATE UNIQUE INDEX IF NOT EXISTS supply_account_propagations_one_active_uq
    ON supply_account_propagations (warranty_id)
    WHERE state IN ('updating_hub', 'verifying');

CREATE INDEX IF NOT EXISTS supply_account_propagations_active_lease_idx
    ON supply_account_propagations (lease_until, warranty_id)
    WHERE state IN ('updating_hub', 'verifying');
