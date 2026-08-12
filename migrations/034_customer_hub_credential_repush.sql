-- Auto re-push latest Sub2 credentials to customer Hubs after supply re-auth.
-- Apply success marks the delivery fingerprint current; Test is optional/async.

ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS auto_repush_on_credential_update BOOLEAN NOT NULL DEFAULT TRUE;

CREATE TABLE IF NOT EXISTS customer_hub_credential_repush (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    hub_id UUID NOT NULL REFERENCES customer_hub_connections(id),
    identity_id UUID NOT NULL REFERENCES supply_identities(id),
    delivery_item_id UUID NOT NULL REFERENCES supply_delivery_items(id),
    warranty_id UUID NULL REFERENCES customer_delivery_warranties(id) ON DELETE SET NULL,
    fingerprint TEXT NOT NULL,
    hub_account_id TEXT NOT NULL DEFAULT '',
    source_batch_id UUID NULL,
    state TEXT NOT NULL CHECK (state IN (
        'queued', 'applying', 'succeeded', 'retryable', 'failed', 'skipped', 'deferred'
    )),
    verify_state TEXT NOT NULL DEFAULT 'none' CHECK (verify_state IN (
        'none', 'pending', 'ok', 'failed'
    )),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_until TIMESTAMPTZ NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ NULL,
    CONSTRAINT customer_hub_credential_repush_fingerprint_uq
        UNIQUE (identity_id, hub_id, delivery_item_id, fingerprint)
);

CREATE INDEX IF NOT EXISTS customer_hub_credential_repush_due_idx
    ON customer_hub_credential_repush (next_attempt_at, state)
    WHERE state IN ('queued', 'retryable', 'deferred');

CREATE INDEX IF NOT EXISTS customer_hub_credential_repush_verify_idx
    ON customer_hub_credential_repush (updated_at)
    WHERE state = 'succeeded' AND verify_state = 'pending';

CREATE INDEX IF NOT EXISTS customer_hub_credential_repush_hub_idx
    ON customer_hub_credential_repush (hub_id, state, next_attempt_at);
