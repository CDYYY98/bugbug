-- Customer Hub connection settings (Sub2API / CPA).
-- Secrets are AES-GCM ciphertext only; live push remains disabled by default.

CREATE TABLE IF NOT EXISTS customer_hub_connections (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    public_id TEXT NOT NULL UNIQUE,
    hub_type TEXT NOT NULL CHECK (hub_type IN ('sub2api', 'cpa')),
    label TEXT NOT NULL DEFAULT '',
    base_url TEXT NOT NULL DEFAULT '',
    api_key_cipher BYTEA NULL,
    api_key_fingerprint TEXT NOT NULL DEFAULT '',
    admin_email TEXT NOT NULL DEFAULT '',
    admin_password_cipher BYTEA NULL,
    group_ids_json JSONB NOT NULL DEFAULT '[]'::jsonb,
    account_concurrency INTEGER NOT NULL DEFAULT 20 CHECK (account_concurrency >= 1 AND account_concurrency <= 500),
    update_existing BOOLEAN NOT NULL DEFAULT TRUE,
    live_push_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    last_validated_at TIMESTAMPTZ NULL,
    last_validation_status TEXT NOT NULL DEFAULT '',
    last_validation_note TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    UNIQUE (organization_id, hub_type, label)
);
CREATE INDEX IF NOT EXISTS customer_hub_connections_org_idx
    ON customer_hub_connections (organization_id, updated_at DESC);
