-- Audited/idempotent rate revaluation and agent-CDK issuer-rate snapshots.

ALTER TABLE customer_redeem_batches
    ADD COLUMN IF NOT EXISTS issuer_rate_snapshot NUMERIC(12,6) NULL;

-- A current organization rate is not proof of the rate at which a historical
-- agent CDK was issued. Production has no such rows; elsewhere require an
-- explicit operator decision rather than fabricating a snapshot.
DO $$
DECLARE
    legacy_agent_batches TEXT;
BEGIN
    SELECT string_agg(public_id, ', ' ORDER BY public_id)
    INTO legacy_agent_batches
    FROM customer_redeem_batches
    WHERE issuer_organization_id IS NOT NULL
      AND issuer_rate_snapshot IS NULL;

    IF legacy_agent_batches IS NOT NULL THEN
        RAISE EXCEPTION USING
            MESSAGE = 'historical agent CDK batches require manual handling before migration 030: ' || legacy_agent_batches;
    END IF;
END $$;

ALTER TABLE customer_redeem_batches
    DROP CONSTRAINT IF EXISTS customer_redeem_batches_issuer_rate_shape;
ALTER TABLE customer_redeem_batches
    ADD CONSTRAINT customer_redeem_batches_issuer_rate_shape CHECK (
        (issuer_organization_id IS NULL AND issuer_rate_snapshot IS NULL)
        OR (
            issuer_organization_id IS NOT NULL
            AND issuer_rate_snapshot IS NOT NULL
            AND issuer_rate_snapshot >= 1.0
            AND issuer_rate_snapshot <= 3.0
            AND issuer_rate_snapshot = trunc(issuer_rate_snapshot, 1)
            AND mod(issuer_rate_snapshot * 10, 2) = 0
        )
    );

CREATE TABLE IF NOT EXISTS agent_rate_change_audits (
    id UUID PRIMARY KEY,
    actor_organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    actor_user_id UUID NOT NULL REFERENCES customer_users(id),
    target_organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    idempotency_key TEXT NOT NULL,
    expected_rate NUMERIC(12,6) NOT NULL,
    expected_available_fen BIGINT NOT NULL,
    expected_wallet_version BIGINT NOT NULL,
    old_rate NUMERIC(12,6) NOT NULL,
    new_rate NUMERIC(12,6) NOT NULL,
    old_posted_fen BIGINT NOT NULL,
    new_posted_fen BIGINT NOT NULL,
    old_available_fen BIGINT NOT NULL,
    new_available_fen BIGINT NOT NULL,
    burned_fen BIGINT NOT NULL CHECK (burned_fen >= 0),
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE (actor_organization_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS agent_rate_change_audits_target_created_idx
    ON agent_rate_change_audits (target_organization_id, created_at DESC);
