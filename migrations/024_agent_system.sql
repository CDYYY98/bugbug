-- Multi-tier agent orgs, rate tiers, invites, CDK issuer, ledger kinds, order rate snapshots.

ALTER TABLE customer_organizations
    ADD COLUMN IF NOT EXISTS parent_organization_id UUID NULL REFERENCES customer_organizations(id),
    ADD COLUMN IF NOT EXISTS rate NUMERIC(12,6) NOT NULL DEFAULT 1.0,
    ADD COLUMN IF NOT EXISTS is_top_agent BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS invite_code TEXT NULL,
    ADD COLUMN IF NOT EXISTS invite_default_rate NUMERIC(12,6) NULL,
    ADD COLUMN IF NOT EXISTS invite_code_active BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE customer_organizations
    DROP CONSTRAINT IF EXISTS customer_organizations_rate_positive;
ALTER TABLE customer_organizations
    ADD CONSTRAINT customer_organizations_rate_positive CHECK (rate > 0);

ALTER TABLE customer_organizations
    DROP CONSTRAINT IF EXISTS customer_organizations_invite_default_rate_positive;
ALTER TABLE customer_organizations
    ADD CONSTRAINT customer_organizations_invite_default_rate_positive
    CHECK (invite_default_rate IS NULL OR invite_default_rate > 0);

CREATE UNIQUE INDEX IF NOT EXISTS customer_organizations_invite_code_uidx
    ON customer_organizations (invite_code)
    WHERE invite_code IS NOT NULL AND invite_code_active;

CREATE INDEX IF NOT EXISTS customer_organizations_parent_idx
    ON customer_organizations (parent_organization_id)
    WHERE parent_organization_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS agent_rate_tiers (
    id UUID PRIMARY KEY,
    name TEXT NOT NULL,
    rate NUMERIC(12,6) NOT NULL CHECK (rate > 0),
    open_fee_fen BIGINT NOT NULL DEFAULT 0 CHECK (open_fee_fen >= 0),
    allow_open_child BOOLEAN NOT NULL DEFAULT TRUE,
    allow_change_rate BOOLEAN NOT NULL DEFAULT TRUE,
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    sort_order INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS agent_rate_tiers_rate_uidx ON agent_rate_tiers (rate);
CREATE INDEX IF NOT EXISTS agent_rate_tiers_status_idx ON agent_rate_tiers (status, sort_order, rate);

CREATE TABLE IF NOT EXISTS agent_platform_invite_codes (
    id UUID PRIMARY KEY,
    code TEXT NOT NULL UNIQUE,
    default_rate NUMERIC(12,6) NOT NULL CHECK (default_rate > 0),
    active BOOLEAN NOT NULL DEFAULT TRUE,
    created_by TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NULL,
    max_redemptions INTEGER NOT NULL DEFAULT 1 CHECK (max_redemptions > 0),
    redemption_count INTEGER NOT NULL DEFAULT 0 CHECK (redemption_count >= 0),
    CHECK (redemption_count <= max_redemptions)
);
CREATE INDEX IF NOT EXISTS agent_platform_invite_codes_active_idx
    ON agent_platform_invite_codes (active, created_at DESC);

CREATE TABLE IF NOT EXISTS customer_invite_redemptions (
    id UUID PRIMARY KEY,
    source_kind TEXT NOT NULL CHECK (source_kind IN ('platform', 'organization')),
    platform_invite_id UUID NULL REFERENCES agent_platform_invite_codes(id),
    inviter_organization_id UUID NULL REFERENCES customer_organizations(id),
    new_organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    new_user_id UUID NOT NULL REFERENCES customer_users(id),
    invite_code TEXT NOT NULL,
    rate NUMERIC(12,6) NOT NULL,
    client_ip TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS customer_invite_redemptions_new_org_idx
    ON customer_invite_redemptions (new_organization_id);

CREATE TABLE IF NOT EXISTS agent_topup_idempotency (
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    idempotency_key TEXT NOT NULL,
    child_organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    credit_fen BIGINT NOT NULL,
    debit_fen BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (organization_id, idempotency_key)
);

ALTER TABLE customer_redeem_batches
    ADD COLUMN IF NOT EXISTS issuer_organization_id UUID NULL REFERENCES customer_organizations(id);
CREATE INDEX IF NOT EXISTS customer_redeem_batches_issuer_idx
    ON customer_redeem_batches (issuer_organization_id)
    WHERE issuer_organization_id IS NOT NULL;

ALTER TABLE customer_pickup_orders
    ADD COLUMN IF NOT EXISTS catalog_unit_price_fen BIGINT NULL,
    ADD COLUMN IF NOT EXISTS rate_snapshot NUMERIC(12,6) NULL;

ALTER TABLE customer_wallet_ledger
    DROP CONSTRAINT IF EXISTS customer_wallet_ledger_kind_check;
ALTER TABLE customer_wallet_ledger
    ADD CONSTRAINT customer_wallet_ledger_kind_check
    CHECK (kind IN (
        'hold', 'capture', 'release', 'adjustment', 'redeem',
        'agent_topup_debit', 'agent_topup_credit', 'agent_open_fee',
        'agent_cdk_mint', 'agent_cdk_mint_refund'
    ));

-- Seed default rate tiers (wk-style ladder). Idempotent on rate unique index.
INSERT INTO agent_rate_tiers(id, name, rate, open_fee_fen, allow_open_child, allow_change_rate, status, sort_order, created_at, updated_at)
SELECT v.id::uuid, v.name, v.rate, 0, TRUE, TRUE, 'active', v.sort_order, now(), now()
FROM (VALUES
    ('11111111-1111-4111-8111-111111111101', '特约', 0.20::numeric, 10),
    ('11111111-1111-4111-8111-111111111102', '金牌', 0.40::numeric, 20),
    ('11111111-1111-4111-8111-111111111103', '银牌', 0.60::numeric, 30),
    ('11111111-1111-4111-8111-111111111104', '铜牌', 0.80::numeric, 40),
    ('11111111-1111-4111-8111-111111111105', '标准', 1.00::numeric, 50)
) AS v(id, name, rate, sort_order)
WHERE NOT EXISTS (SELECT 1 FROM agent_rate_tiers t WHERE t.rate = v.rate);
