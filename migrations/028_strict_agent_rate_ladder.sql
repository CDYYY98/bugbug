-- Strict public agent-rate ladder, unlimited invites, and top-agent invariants.

-- Existing platform codes had redemption-cap semantics. Revoke them before
-- removing those semantics so no previously shared code silently becomes
-- unlimited.
UPDATE agent_platform_invite_codes
SET active = FALSE,
    revoked_at = COALESCE(revoked_at, now())
WHERE active OR revoked_at IS NULL;

ALTER TABLE agent_platform_invite_codes
    DROP COLUMN IF EXISTS max_redemptions,
    DROP COLUMN IF EXISTS redemption_count;

-- Every legacy public rate is mapped to 1.0 only when the organization is
-- economically empty. Emit organization-level diagnostics instead of letting
-- the later CHECK constraint fail without context.
DO $$
DECLARE
    unsafe_organizations TEXT;
BEGIN
    WITH legacy AS (
        SELECT
            organization.public_id,
            organization.rate,
            COALESCE(wallet.posted_balance_fen, 0) AS balance_fen,
            COALESCE((
                SELECT SUM(GREATEST(hold.original_fen - hold.captured_fen - hold.released_fen, 0))
                FROM customer_wallet_holds hold
                WHERE hold.wallet_id = wallet.id
                  AND hold.state IN ('held', 'uncertain')
            ), 0) AS residual_hold_fen,
            (
                SELECT COUNT(*)
                FROM customer_pickup_orders pickup
                WHERE pickup.organization_id = organization.id
            ) AS order_count,
            (
                SELECT COUNT(*)
                FROM customer_redeem_batches batch
                JOIN customer_redeem_codes code ON code.batch_id = batch.id
                WHERE batch.issuer_organization_id = organization.id
                  AND code.state = 'unused'
            ) AS unused_agent_cdks
        FROM customer_organizations organization
        LEFT JOIN customer_wallets wallet ON wallet.organization_id = organization.id
        WHERE organization.rate IN (0.2, 0.4, 0.6, 0.8)
    )
    SELECT string_agg(
        format(
            '%s(rate=%s,balance_fen=%s,residual_hold_fen=%s,order_count=%s,unused_agent_cdks=%s)',
            public_id, rate, balance_fen, residual_hold_fen, order_count, unused_agent_cdks
        ),
        '; ' ORDER BY public_id
    )
    INTO unsafe_organizations
    FROM legacy
    WHERE balance_fen <> 0
       OR residual_hold_fen <> 0
       OR order_count <> 0
       OR unused_agent_cdks <> 0;

    IF unsafe_organizations IS NOT NULL THEN
        RAISE EXCEPTION USING
            MESSAGE = 'unsafe legacy agent-rate organizations require manual revaluation: ' || unsafe_organizations;
    END IF;
END $$;

-- Revoke organization invites whose economics were based on a legacy rate;
-- owners can issue a fresh unlimited invite after the migration.
UPDATE customer_organizations
SET rate = 1.0,
    invite_code_active = FALSE,
    invite_default_rate = NULL,
    updated_at = now()
WHERE rate IN (0.2, 0.4, 0.6, 0.8);

-- Old off-ladder organization invite defaults cannot be guessed safely. Keep
-- the organization but revoke that code until the owner selects a new tier.
UPDATE customer_organizations
SET invite_code_active = FALSE,
    invite_default_rate = NULL,
    updated_at = now()
WHERE invite_default_rate IS NOT NULL
  AND (
      invite_default_rate < rate
      OR NOT (
          invite_default_rate >= 1.0
          AND invite_default_rate <= 3.0
          AND invite_default_rate = trunc(invite_default_rate, 1)
          AND mod(invite_default_rate * 10, 2) = 0
      )
  );

DO $$
DECLARE
    invalid_organizations TEXT;
BEGIN
    SELECT string_agg(
        format('%s(rate=%s,is_top=%s,parent=%s)', public_id, rate, is_top_agent, COALESCE(parent_organization_id::text, 'NULL')),
        '; ' ORDER BY public_id
    )
    INTO invalid_organizations
    FROM customer_organizations
    WHERE NOT (
        rate >= 1.0 AND rate <= 3.0
        AND rate = trunc(rate, 1)
        AND mod(rate * 10, 2) = 0
    )
       OR (is_top_agent AND (rate <> 1.0 OR parent_organization_id IS NOT NULL));

    IF invalid_organizations IS NOT NULL THEN
        RAISE EXCEPTION USING
            MESSAGE = 'organization rows still violate the strict agent-rate constraints: ' || invalid_organizations;
    END IF;
END $$;

-- Disable the legacy 0.2/0.4/0.6/0.8 public ladder, then install the only
-- public ladder accepted by application and database constraints.
UPDATE agent_rate_tiers
SET status = 'disabled',
    updated_at = now()
WHERE status = 'active';

INSERT INTO agent_rate_tiers(
    id, name, rate, open_fee_fen, allow_open_child, allow_change_rate,
    status, sort_order, created_at, updated_at
)
SELECT value.id::uuid, value.name, value.rate, 0, TRUE, TRUE,
       'active', value.sort_order, now(), now()
FROM (VALUES
    ('11111111-1111-4111-8111-111111111201', '代理 1.0', 1.0::numeric, 10),
    ('11111111-1111-4111-8111-111111111202', '代理 1.2', 1.2::numeric, 20),
    ('11111111-1111-4111-8111-111111111203', '代理 1.4', 1.4::numeric, 30),
    ('11111111-1111-4111-8111-111111111204', '代理 1.6', 1.6::numeric, 40),
    ('11111111-1111-4111-8111-111111111205', '代理 1.8', 1.8::numeric, 50),
    ('11111111-1111-4111-8111-111111111206', '代理 2.0', 2.0::numeric, 60),
    ('11111111-1111-4111-8111-111111111207', '代理 2.2', 2.2::numeric, 70),
    ('11111111-1111-4111-8111-111111111208', '代理 2.4', 2.4::numeric, 80),
    ('11111111-1111-4111-8111-111111111209', '代理 2.6', 2.6::numeric, 90),
    ('11111111-1111-4111-8111-111111111210', '代理 2.8', 2.8::numeric, 100),
    ('11111111-1111-4111-8111-111111111211', '代理 3.0', 3.0::numeric, 110)
) AS value(id, name, rate, sort_order)
ON CONFLICT (rate) DO UPDATE SET
    name = EXCLUDED.name,
    open_fee_fen = EXCLUDED.open_fee_fen,
    allow_open_child = EXCLUDED.allow_open_child,
    allow_change_rate = EXCLUDED.allow_change_rate,
    status = EXCLUDED.status,
    sort_order = EXCLUDED.sort_order,
    updated_at = EXCLUDED.updated_at;

ALTER TABLE agent_rate_tiers
    DROP CONSTRAINT IF EXISTS agent_rate_tiers_strict_ladder;
ALTER TABLE agent_rate_tiers
    ADD CONSTRAINT agent_rate_tiers_strict_ladder CHECK (
        status <> 'active' OR (
            rate >= 1.0 AND rate <= 3.0
            AND rate = trunc(rate, 1)
            AND mod(rate * 10, 2) = 0
        )
    );

ALTER TABLE customer_organizations
    DROP CONSTRAINT IF EXISTS customer_organizations_strict_rate_ladder,
    DROP CONSTRAINT IF EXISTS customer_organizations_strict_invite_rate,
    DROP CONSTRAINT IF EXISTS customer_organizations_top_agent_shape;
ALTER TABLE customer_organizations
    ADD CONSTRAINT customer_organizations_strict_rate_ladder CHECK (
        rate >= 1.0 AND rate <= 3.0
        AND rate = trunc(rate, 1)
        AND mod(rate * 10, 2) = 0
    ),
    ADD CONSTRAINT customer_organizations_strict_invite_rate CHECK (
        invite_default_rate IS NULL OR (
            invite_default_rate >= rate
            AND invite_default_rate >= 1.0
            AND invite_default_rate <= 3.0
            AND invite_default_rate = trunc(invite_default_rate, 1)
            AND mod(invite_default_rate * 10, 2) = 0
        )
    ),
    ADD CONSTRAINT customer_organizations_top_agent_shape CHECK (
        NOT is_top_agent OR (rate = 1.0 AND parent_organization_id IS NULL)
    );

ALTER TABLE agent_platform_invite_codes
    DROP CONSTRAINT IF EXISTS agent_platform_invite_codes_top_rate;
ALTER TABLE agent_platform_invite_codes
    ADD CONSTRAINT agent_platform_invite_codes_top_rate CHECK (
        NOT active OR default_rate = 1.0
    );

ALTER TABLE customer_wallet_ledger
    DROP CONSTRAINT IF EXISTS customer_wallet_ledger_kind_check;
ALTER TABLE customer_wallet_ledger
    ADD CONSTRAINT customer_wallet_ledger_kind_check CHECK (kind IN (
        'hold', 'capture', 'release', 'adjustment', 'redeem',
        'agent_topup_debit', 'agent_topup_credit', 'agent_open_fee',
        'agent_cdk_mint', 'agent_cdk_mint_refund',
        'agent_rate_revaluation_burn'
    ));
