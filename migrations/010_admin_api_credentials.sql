-- Admin API keys for commerce and operations automation.

CREATE TABLE IF NOT EXISTS admin_api_credentials (
    id UUID PRIMARY KEY,
    label TEXT NOT NULL,
    token_prefix TEXT NOT NULL UNIQUE,
    token_sha256 TEXT NOT NULL UNIQUE,
    role TEXT NOT NULL CHECK (role IN ('viewer', 'operator', 'finance', 'admin')),
    created_by TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    last_used_at TIMESTAMPTZ NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NULL
);

CREATE INDEX IF NOT EXISTS admin_api_credentials_active_idx
    ON admin_api_credentials (expires_at, created_at DESC)
    WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS admin_api_credentials_created_idx
    ON admin_api_credentials (created_at DESC);
