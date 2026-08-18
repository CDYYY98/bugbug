-- Human-readable wallet ledger reasons and counterparty UID.
-- kind stays the posting verb; reason is the customer-facing bill label.

ALTER TABLE customer_wallet_ledger
    ADD COLUMN IF NOT EXISTS reason TEXT NOT NULL DEFAULT 'legacy_unknown';

ALTER TABLE customer_wallet_ledger
    ADD COLUMN IF NOT EXISTS counterparty_uid BIGINT NULL;

ALTER TABLE customer_wallet_ledger
    DROP CONSTRAINT IF EXISTS customer_wallet_ledger_reason_check;
ALTER TABLE customer_wallet_ledger
    ADD CONSTRAINT customer_wallet_ledger_reason_check CHECK (reason IN (
        'cdk_redeem',
        'admin_topup',
        'parent_topup',
        'order_hold',
        'order_capture',
        'order_release',
        'child_topup',
        'child_deduct',
        'parent_deduct',
        'open_fee',
        'cdk_mint',
        'cdk_mint_refund',
        'rate_burn',
        'legacy_unknown'
    ));

CREATE INDEX IF NOT EXISTS customer_wallet_ledger_wallet_reason_idx
    ON customer_wallet_ledger (wallet_id, reason, created_at DESC, id DESC);

-- 1) kind -> reason (repeatable)
UPDATE customer_wallet_ledger SET reason = 'order_hold' WHERE kind = 'hold';
UPDATE customer_wallet_ledger SET reason = 'order_capture' WHERE kind = 'capture';
UPDATE customer_wallet_ledger SET reason = 'order_release' WHERE kind = 'release';
UPDATE customer_wallet_ledger SET reason = 'cdk_redeem' WHERE kind = 'redeem';
UPDATE customer_wallet_ledger SET reason = 'admin_topup' WHERE kind = 'adjustment';
UPDATE customer_wallet_ledger SET reason = 'parent_topup' WHERE kind = 'agent_topup_credit';
UPDATE customer_wallet_ledger SET reason = 'child_topup' WHERE kind = 'agent_topup_debit';
UPDATE customer_wallet_ledger SET reason = 'parent_deduct' WHERE kind = 'agent_deduct_debit';
UPDATE customer_wallet_ledger SET reason = 'child_deduct' WHERE kind = 'agent_deduct_credit';
UPDATE customer_wallet_ledger SET reason = 'open_fee' WHERE kind = 'agent_open_fee';
UPDATE customer_wallet_ledger SET reason = 'cdk_mint' WHERE kind = 'agent_cdk_mint';
UPDATE customer_wallet_ledger SET reason = 'cdk_mint_refund' WHERE kind = 'agent_cdk_mint_refund';
UPDATE customer_wallet_ledger SET reason = 'rate_burn' WHERE kind = 'agent_rate_revaluation_burn';

-- 2) counterparty from structured notes
UPDATE customer_wallet_ledger
SET counterparty_uid = NULLIF(substring(note FROM 'payer_uid=([0-9]+)')::bigint, 0)
WHERE kind = 'agent_topup_credit'
  AND note LIKE 'agent_topup %'
  AND substring(note FROM 'payer_uid=([0-9]+)') IS NOT NULL;

UPDATE customer_wallet_ledger ledger
SET counterparty_uid = COALESCE(
    NULLIF(substring(ledger.note FROM 'agent_topup uid=([0-9]+)')::bigint, 0),
    (
        SELECT organization.uid
        FROM customer_organizations organization
        WHERE organization.public_id = substring(ledger.note FROM 'child=(cus_[A-Za-z0-9_-]+)')
    )
)
WHERE ledger.kind = 'agent_topup_debit'
  AND ledger.note LIKE 'agent_topup %';

UPDATE customer_wallet_ledger
SET counterparty_uid = NULLIF(substring(note FROM 'parent_uid=([0-9]+)')::bigint, 0)
WHERE kind = 'agent_deduct_debit'
  AND note LIKE 'agent_deduct %'
  AND substring(note FROM 'parent_uid=([0-9]+)') IS NOT NULL;

UPDATE customer_wallet_ledger
SET counterparty_uid = NULLIF(substring(note FROM 'agent_deduct uid=([0-9]+)')::bigint, 0)
WHERE kind = 'agent_deduct_credit'
  AND note LIKE 'agent_deduct %';

UPDATE customer_wallet_ledger ledger
SET counterparty_uid = organization.uid
FROM customer_organizations organization
WHERE ledger.kind = 'agent_open_fee'
  AND ledger.note LIKE 'open_child %'
  AND organization.public_id = substring(ledger.note FROM 'open_child (cus_[A-Za-z0-9_-]+)');

-- 3) CDK redeem issuer UID
UPDATE customer_wallet_ledger ledger
SET counterparty_uid = organization.uid
FROM customer_redeem_codes code
JOIN customer_redeem_batches batch ON batch.id = code.batch_id
JOIN customer_organizations organization ON organization.id = batch.issuer_organization_id
WHERE ledger.kind = 'redeem'
  AND ledger.redeem_code_id = code.id
  AND batch.issuer_organization_id IS NOT NULL;
