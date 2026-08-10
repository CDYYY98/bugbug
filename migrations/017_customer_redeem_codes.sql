-- One-time customer balance redemption codes. Plaintext CDKs never reach PostgreSQL.

CREATE TABLE customer_redeem_batches (
    id UUID PRIMARY KEY,
    public_id TEXT NOT NULL UNIQUE,
    label TEXT NOT NULL DEFAULT '',
    amount_fen BIGINT NOT NULL CHECK (amount_fen > 0),
    quantity INTEGER NOT NULL CHECK (quantity > 0 AND quantity <= 1000),
    created_by TEXT NOT NULL,
    expires_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX customer_redeem_batches_created_idx
    ON customer_redeem_batches (created_at DESC);

CREATE TABLE customer_redeem_codes (
    id UUID PRIMARY KEY,
    batch_id UUID NOT NULL REFERENCES customer_redeem_batches(id),
    code_sha256 TEXT NOT NULL UNIQUE CHECK (length(code_sha256) = 64),
    code_prefix TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'unused' CHECK (state IN ('unused', 'redeemed', 'revoked')),
    redeemed_by_user_id UUID NULL REFERENCES customer_users(id),
    redeemed_by_organization_id UUID NULL REFERENCES customer_organizations(id),
    redeemed_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL,
    CHECK ((state = 'redeemed') = (redeemed_at IS NOT NULL)),
    CHECK ((state = 'redeemed') = (redeemed_by_user_id IS NOT NULL)),
    CHECK ((state = 'redeemed') = (redeemed_by_organization_id IS NOT NULL))
);
CREATE INDEX customer_redeem_codes_batch_idx
    ON customer_redeem_codes (batch_id, state);

ALTER TABLE customer_wallet_ledger
    DROP CONSTRAINT IF EXISTS customer_wallet_ledger_kind_check;
ALTER TABLE customer_wallet_ledger
    ADD CONSTRAINT customer_wallet_ledger_kind_check
    CHECK (kind IN ('hold', 'capture', 'release', 'adjustment', 'redeem'));
ALTER TABLE customer_wallet_ledger
    ADD COLUMN IF NOT EXISTS redeem_code_id UUID NULL REFERENCES customer_redeem_codes(id);
CREATE UNIQUE INDEX customer_wallet_ledger_redeem_code_idx
    ON customer_wallet_ledger (redeem_code_id)
    WHERE redeem_code_id IS NOT NULL;
