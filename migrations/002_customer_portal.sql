-- Customer-facing tenancy, login session, catalog, and wallet facts.
-- Passwords and browser session tokens are always stored as one-way hashes.

CREATE TABLE customer_organizations (
    id UUID PRIMARY KEY,
    public_id TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('active', 'suspended')),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE customer_users (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    email_normalized TEXT NOT NULL UNIQUE CHECK (email_normalized = lower(email_normalized)),
    display_name TEXT NOT NULL,
    password_hash TEXT NOT NULL,
    role_code TEXT NOT NULL CHECK (role_code IN ('customer_owner', 'customer_operator', 'customer_viewer')),
    status TEXT NOT NULL CHECK (status IN ('active', 'suspended')),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX customer_users_organization_idx ON customer_users (organization_id, status);

CREATE TABLE customer_sessions (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL REFERENCES customer_users(id),
    token_sha256 TEXT NOT NULL UNIQUE CHECK (length(token_sha256) = 64),
    expires_at TIMESTAMPTZ NOT NULL,
    idle_expires_at TIMESTAMPTZ NOT NULL,
    last_seen_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL,
    CHECK (idle_expires_at <= expires_at)
);
CREATE INDEX customer_sessions_active_token_idx ON customer_sessions (token_sha256, expires_at, idle_expires_at)
    WHERE revoked_at IS NULL;

CREATE TABLE customer_wallets (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL UNIQUE REFERENCES customer_organizations(id),
    currency TEXT NOT NULL CHECK (currency = 'CNY'),
    posted_balance_fen BIGINT NOT NULL DEFAULT 0 CHECK (posted_balance_fen >= 0),
    version BIGINT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE customer_wallet_holds (
    id UUID PRIMARY KEY,
    wallet_id UUID NOT NULL REFERENCES customer_wallets(id),
    commerce_order_id UUID NULL,
    original_fen BIGINT NOT NULL CHECK (original_fen > 0),
    captured_fen BIGINT NOT NULL DEFAULT 0 CHECK (captured_fen >= 0),
    released_fen BIGINT NOT NULL DEFAULT 0 CHECK (released_fen >= 0),
    state TEXT NOT NULL CHECK (state IN ('held', 'captured', 'released', 'uncertain')),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    CHECK (captured_fen + released_fen <= original_fen)
);
CREATE INDEX customer_wallet_holds_open_idx ON customer_wallet_holds (wallet_id, expires_at)
    WHERE state IN ('held', 'uncertain');

CREATE TABLE customer_products (
    id UUID PRIMARY KEY,
    code TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    fulfillment_kind TEXT NOT NULL CHECK (fulfillment_kind IN ('cpa_zip_v1', 'sub2_bundle_v1')),
    price_fen BIGINT NOT NULL CHECK (price_fen >= 0),
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX customer_products_enabled_idx ON customer_products (code) WHERE enabled;
