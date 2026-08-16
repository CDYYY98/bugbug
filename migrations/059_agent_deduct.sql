-- Reverse of rate-differential topup: direct parent deducts child available
-- and receives halfUp(deduct * parent.rate / child.rate). No cross-account
-- deduct. New ledger kinds keep clawbacks distinct from topup credits.

CREATE TABLE IF NOT EXISTS agent_deduct_idempotency (
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    idempotency_key TEXT NOT NULL,
    child_organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    deduct_fen BIGINT NOT NULL CHECK (deduct_fen > 0),
    refund_fen BIGINT NOT NULL CHECK (refund_fen > 0),
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (organization_id, idempotency_key)
);

ALTER TABLE customer_wallet_ledger
    DROP CONSTRAINT IF EXISTS customer_wallet_ledger_kind_check;
ALTER TABLE customer_wallet_ledger
    ADD CONSTRAINT customer_wallet_ledger_kind_check CHECK (kind IN (
        'hold', 'capture', 'release', 'adjustment', 'redeem',
        'agent_topup_debit', 'agent_topup_credit', 'agent_open_fee',
        'agent_cdk_mint', 'agent_cdk_mint_refund',
        'agent_rate_revaluation_burn',
        'agent_deduct_debit', 'agent_deduct_credit'
    ));
