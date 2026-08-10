-- Post-delivery Sub2 account health monitoring and in-warranty credential repair.
-- No reusable credential material is stored in PostgreSQL; only identities,
-- one-way fingerprints, redacted errors and repair state are persisted here.

CREATE TABLE IF NOT EXISTS customer_delivery_warranties (
    id UUID PRIMARY KEY,
    delivery_item_id UUID NOT NULL REFERENCES supply_delivery_items(id) ON DELETE CASCADE,
    hub_id UUID NOT NULL REFERENCES customer_hub_connections(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id) ON DELETE CASCADE,
    hub_account_id TEXT NULL,
    email_normalized TEXT NOT NULL CHECK (email_normalized = lower(email_normalized)),
    workspace_external_id TEXT NOT NULL,
    warranty_expires_at TIMESTAMPTZ NOT NULL,
    state TEXT NOT NULL DEFAULT 'healthy' CHECK (state IN (
        'healthy', 'suspected_401', 'refreshing', 'updating_hub',
        'verifying', 'retry_wait', 'manual_review', 'expired'
    )),
    consecutive_unauthorized INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_unauthorized >= 0),
    repair_count INTEGER NOT NULL DEFAULT 0 CHECK (repair_count >= 0),
    current_credential_fingerprint TEXT NULL CHECK (
        current_credential_fingerprint IS NULL OR current_credential_fingerprint ~ '^[0-9a-f]{64}$'
    ),
    last_http_status INTEGER NULL,
    last_error TEXT NOT NULL DEFAULT '',
    last_checked_at TIMESTAMPTZ NULL,
    last_repaired_at TIMESTAMPTZ NULL,
    next_check_at TIMESTAMPTZ NOT NULL,
    lease_until TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    version BIGINT NOT NULL DEFAULT 1,
    UNIQUE (hub_id, delivery_item_id)
);

CREATE INDEX IF NOT EXISTS customer_delivery_warranties_due_idx
    ON customer_delivery_warranties (next_check_at, warranty_expires_at, id)
    WHERE state NOT IN ('manual_review', 'expired');

CREATE INDEX IF NOT EXISTS customer_delivery_warranties_hub_due_idx
    ON customer_delivery_warranties (hub_id, next_check_at, id)
    WHERE state NOT IN ('manual_review', 'expired');

CREATE TABLE IF NOT EXISTS customer_delivery_warranty_repairs (
    id UUID PRIMARY KEY,
    warranty_id UUID NOT NULL REFERENCES customer_delivery_warranties(id) ON DELETE CASCADE,
    source_credential_fingerprint TEXT NOT NULL CHECK (source_credential_fingerprint ~ '^[0-9a-f]{64}$'),
    target_credential_fingerprint TEXT NULL CHECK (
        target_credential_fingerprint IS NULL OR target_credential_fingerprint ~ '^[0-9a-f]{64}$'
    ),
    idempotency_key TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN (
        'refreshing', 'updating_hub', 'verifying',
        'succeeded', 'retryable', 'failed', 'uncertain'
    )),
    attempt INTEGER NOT NULL DEFAULT 1 CHECK (attempt > 0),
    last_error TEXT NOT NULL DEFAULT '',
    hub_external_reference TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    completed_at TIMESTAMPTZ NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS customer_delivery_warranty_repairs_one_active_uq
    ON customer_delivery_warranty_repairs (warranty_id)
    WHERE state IN ('refreshing', 'updating_hub', 'verifying');

CREATE INDEX IF NOT EXISTS customer_delivery_warranty_repairs_created_idx
    ON customer_delivery_warranty_repairs (warranty_id, created_at DESC);
