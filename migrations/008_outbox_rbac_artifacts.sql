-- Outbox, admin dual-control finance, and order-bound artifact storage refs.

ALTER TABLE customer_pickup_takes
    ADD COLUMN IF NOT EXISTS storage_ref TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS encryption_key_ref TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS supply_artifact_id UUID NULL,
    ADD COLUMN IF NOT EXISTS download_filename TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS storage_state TEXT NOT NULL DEFAULT 'inline'
        CHECK (storage_state IN ('inline', 'pending', 'ready', 'failed'));

ALTER TABLE supply_artifacts DROP CONSTRAINT IF EXISTS supply_artifacts_format_check;
ALTER TABLE supply_artifacts
    ADD CONSTRAINT supply_artifacts_format_check
    CHECK (format IN ('cpa_zip_v1', 'sub2_bundle_v1', 'hub_receipt_v1', 'order_meta_v1'));

CREATE TABLE IF NOT EXISTS commerce_outbox (
    id UUID PRIMARY KEY,
    aggregate_type TEXT NOT NULL,
    aggregate_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    payload_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    state TEXT NOT NULL CHECK (state IN ('pending', 'processing', 'done', 'dead')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    available_at TIMESTAMPTZ NOT NULL,
    processed_at TIMESTAMPTZ NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS commerce_outbox_pending_idx
    ON commerce_outbox (available_at, id)
    WHERE state IN ('pending', 'processing');
CREATE INDEX IF NOT EXISTS commerce_outbox_aggregate_idx
    ON commerce_outbox (aggregate_type, aggregate_id, created_at DESC);

CREATE TABLE IF NOT EXISTS admin_operators (
    id UUID PRIMARY KEY,
    username TEXT NOT NULL UNIQUE,
    role TEXT NOT NULL CHECK (role IN ('viewer', 'operator', 'finance', 'admin')),
    password_hash TEXT NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS admin_finance_approvals (
    id UUID PRIMARY KEY,
    public_id TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL CHECK (kind IN ('wallet_topup')),
    payload_json JSONB NOT NULL,
    amount_fen BIGINT NOT NULL CHECK (amount_fen > 0),
    organization_id UUID NULL REFERENCES customer_organizations(id),
    state TEXT NOT NULL CHECK (state IN ('pending', 'approved', 'rejected', 'executed', 'cancelled')),
    requested_by TEXT NOT NULL,
    approved_by TEXT NULL,
    note TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    executed_at TIMESTAMPTZ NULL
);
CREATE INDEX IF NOT EXISTS admin_finance_approvals_state_idx
    ON admin_finance_approvals (state, created_at DESC);

CREATE TABLE IF NOT EXISTS admin_audit_events (
    id UUID PRIMARY KEY,
    actor TEXT NOT NULL,
    action TEXT NOT NULL,
    target_kind TEXT NOT NULL DEFAULT '',
    target_id TEXT NOT NULL DEFAULT '',
    detail_redacted JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS admin_audit_events_created_idx
    ON admin_audit_events (created_at DESC);
CREATE INDEX IF NOT EXISTS admin_audit_events_actor_idx
    ON admin_audit_events (actor, created_at DESC);
