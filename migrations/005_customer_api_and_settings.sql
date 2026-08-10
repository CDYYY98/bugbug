-- Customer API credentials and auto-replenish policy settings.
-- API token plaintext is never stored; only SHA-256 digests.
-- Auto-replenish settings are persisted for UI/control, but execution remains shadow-mode until fulfillment is authorized.

CREATE TABLE customer_api_credentials (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    label TEXT NOT NULL,
    token_prefix TEXT NOT NULL,
    token_sha256 TEXT NOT NULL UNIQUE CHECK (length(token_sha256) = 64),
    created_by_user_id UUID NOT NULL REFERENCES customer_users(id),
    created_at TIMESTAMPTZ NOT NULL,
    last_used_at TIMESTAMPTZ NULL,
    revoked_at TIMESTAMPTZ NULL,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX customer_api_credentials_org_idx
    ON customer_api_credentials (organization_id, created_at DESC)
    WHERE revoked_at IS NULL;

CREATE TABLE customer_auto_replenish_settings (
    organization_id UUID PRIMARY KEY REFERENCES customer_organizations(id),
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    product_code TEXT NOT NULL DEFAULT '',
    low_watermark INTEGER NOT NULL DEFAULT 1 CHECK (low_watermark >= 0 AND low_watermark <= 1000),
    replenish_limit INTEGER NOT NULL DEFAULT 10 CHECK (replenish_limit >= 1 AND replenish_limit <= 500),
    replenish_on_eta BOOLEAN NOT NULL DEFAULT TRUE,
    forecast_lead_minutes INTEGER NOT NULL DEFAULT 30 CHECK (forecast_lead_minutes >= 1 AND forecast_lead_minutes <= 1440),
    replenish_on_schedule BOOLEAN NOT NULL DEFAULT FALSE,
    schedule_interval_minutes INTEGER NOT NULL DEFAULT 60 CHECK (schedule_interval_minutes >= 5 AND schedule_interval_minutes <= 10080),
    schedule_quantity INTEGER NOT NULL DEFAULT 1 CHECK (schedule_quantity >= 1 AND schedule_quantity <= 500),
    poll_interval_seconds INTEGER NOT NULL DEFAULT 60 CHECK (poll_interval_seconds >= 5 AND poll_interval_seconds <= 3600),
    policy_state TEXT NOT NULL DEFAULT 'monitoring'
        CHECK (policy_state IN ('monitoring', 'triggered', 'ordering', 'delivering', 'stabilizing', 'cooldown', 'blocked_balance', 'blocked_inventory', 'blocked_hub', 'manual_review', 'disabled')),
    last_trigger_reason TEXT NOT NULL DEFAULT '',
    last_evaluated_at TIMESTAMPTZ NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    version BIGINT NOT NULL DEFAULT 1
);
