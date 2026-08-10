-- Live customer auto-replenishment execution, retry state, and audit trail.
-- Outbound Hub writes remain guarded by the global feature flag and the
-- selected Hub connection's live_push_enabled switch.

ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS execution_mode TEXT NOT NULL DEFAULT 'shadow'
        CHECK (execution_mode IN ('shadow', 'live')),
    ADD COLUMN IF NOT EXISTS hub_connection_id UUID NULL
        REFERENCES customer_hub_connections(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS auto_push_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS target_watermark INTEGER NOT NULL DEFAULT 5
        CHECK (target_watermark >= 1 AND target_watermark <= 1000),
    ADD COLUMN IF NOT EXISTS cooldown_minutes INTEGER NOT NULL DEFAULT 15
        CHECK (cooldown_minutes >= 1 AND cooldown_minutes <= 10080),
    ADD COLUMN IF NOT EXISTS max_budget_fen BIGINT NOT NULL DEFAULT 0
        CHECK (max_budget_fen >= 0),
    ADD COLUMN IF NOT EXISTS last_hub_available INTEGER NULL
        CHECK (last_hub_available IS NULL OR last_hub_available >= 0),
    ADD COLUMN IF NOT EXISTS last_order_public_id TEXT NULL,
    ADD COLUMN IF NOT EXISTS last_execution_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS next_evaluation_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS last_error TEXT NOT NULL DEFAULT '';

-- Backfill a valid target for rows created by the shadow-only migration. The
-- old low-watermark allowed 1000, while the live executor needs a reachable
-- target above it and the pickup order ceiling is 100 items per run.
UPDATE customer_auto_replenish_settings
SET low_watermark = 999
WHERE low_watermark > 999;
UPDATE customer_auto_replenish_settings
SET target_watermark = GREATEST(target_watermark, low_watermark + 1)
WHERE target_watermark <= low_watermark;

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_low_watermark_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_low_watermark_check
    CHECK (low_watermark >= 0 AND low_watermark <= 999);
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_target_above_low_check
    CHECK (target_watermark > low_watermark);

CREATE UNIQUE INDEX IF NOT EXISTS customer_hub_connections_id_org_uq
    ON customer_hub_connections (id, organization_id);
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_hub_org_fk
    FOREIGN KEY (hub_connection_id, organization_id)
    REFERENCES customer_hub_connections(id, organization_id);

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_policy_state_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_policy_state_check
    CHECK (policy_state IN (
        'monitoring', 'triggered', 'ordering', 'delivering', 'stabilizing',
        'cooldown', 'blocked_balance', 'blocked_budget', 'blocked_inventory',
        'blocked_hub', 'manual_review', 'disabled'
    ));

CREATE INDEX IF NOT EXISTS customer_auto_replenish_settings_due_idx
    ON customer_auto_replenish_settings (next_evaluation_at, organization_id)
    WHERE enabled AND execution_mode = 'live';

CREATE TABLE IF NOT EXISTS customer_auto_replenish_runs (
    id UUID PRIMARY KEY,
    public_id TEXT NOT NULL UNIQUE,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    settings_version BIGINT NOT NULL,
    hub_connection_id UUID NOT NULL REFERENCES customer_hub_connections(id),
    product_code TEXT NOT NULL,
    trigger_reason TEXT NOT NULL,
    idempotency_key_sha256 TEXT NOT NULL,
    hub_available_before INTEGER NOT NULL CHECK (hub_available_before >= 0),
    requested_quantity INTEGER NOT NULL CHECK (requested_quantity > 0 AND requested_quantity <= 100),
    quoted_total_fen BIGINT NOT NULL DEFAULT 0 CHECK (quoted_total_fen >= 0),
    max_budget_fen BIGINT NOT NULL CHECK (max_budget_fen > 0),
    auto_push_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    pickup_order_public_id TEXT NULL UNIQUE REFERENCES customer_pickup_orders(public_id),
    state TEXT NOT NULL CHECK (state IN (
        'queued', 'ordering', 'waiting_inventory', 'pushing', 'retryable',
        'uncertain', 'succeeded', 'blocked_balance', 'blocked_budget',
        'blocked_inventory', 'blocked_hub', 'cancelled', 'failed'
    )),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TIMESTAMPTZ NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    completed_at TIMESTAMPTZ NULL,
    UNIQUE (organization_id, idempotency_key_sha256)
);

ALTER TABLE customer_auto_replenish_runs
    ADD CONSTRAINT customer_auto_replenish_runs_hub_org_fk
    FOREIGN KEY (hub_connection_id, organization_id)
    REFERENCES customer_hub_connections(id, organization_id);

CREATE UNIQUE INDEX IF NOT EXISTS customer_auto_replenish_runs_one_active_org_uq
    ON customer_auto_replenish_runs (organization_id)
    WHERE state IN ('queued', 'ordering', 'waiting_inventory', 'pushing', 'retryable', 'uncertain', 'blocked_hub');

CREATE INDEX IF NOT EXISTS customer_auto_replenish_runs_due_idx
    ON customer_auto_replenish_runs (next_attempt_at, created_at)
    WHERE state IN ('queued', 'ordering', 'waiting_inventory', 'pushing', 'retryable', 'blocked_hub');

CREATE INDEX IF NOT EXISTS customer_auto_replenish_runs_org_idx
    ON customer_auto_replenish_runs (organization_id, created_at DESC);
