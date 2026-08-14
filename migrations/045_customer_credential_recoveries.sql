-- Customer-visible recovery claims for delivered credentials that were observed
-- unauthorized and later replaced. PostgreSQL stores only revision identities,
-- one-way fingerprints/digests and lifecycle metadata; reusable credentials stay
-- in the encrypted external secret store.

CREATE TABLE IF NOT EXISTS customer_delivery_recoveries (
    id UUID PRIMARY KEY,
    public_id TEXT NOT NULL UNIQUE CHECK (BTRIM(public_id) <> ''),
    organization_id UUID NOT NULL REFERENCES customer_organizations(id) ON DELETE CASCADE,
    pickup_order_id UUID NOT NULL REFERENCES customer_pickup_orders(id) ON DELETE CASCADE,
    delivery_item_id UUID NOT NULL REFERENCES supply_delivery_items(id) ON DELETE CASCADE,
    identity_id UUID NOT NULL REFERENCES supply_identities(id),
    warranty_id UUID NULL REFERENCES customer_delivery_warranties(id) ON DELETE SET NULL,
    workspace_external_id TEXT NOT NULL CHECK (BTRIM(workspace_external_id) <> ''),
    email_normalized TEXT NOT NULL CHECK (
        BTRIM(email_normalized) <> '' AND email_normalized = lower(email_normalized)
    ),
    source_revision_id UUID NOT NULL REFERENCES supply_credential_revisions(id),
    target_revision_id UUID NULL REFERENCES supply_credential_revisions(id),
    source_credential_fingerprint TEXT NOT NULL CHECK (
        source_credential_fingerprint ~ '^[0-9a-f]{64}$'
    ),
    target_credential_fingerprint TEXT NULL CHECK (
        target_credential_fingerprint IS NULL
        OR target_credential_fingerprint ~ '^[0-9a-f]{64}$'
    ),
    credential_version BIGINT NOT NULL CHECK (credential_version >= 2),
    state TEXT NOT NULL DEFAULT 'repairing' CHECK (state IN (
        'repairing', 'claimable', 'claimed', 'resolved',
        'manual_review', 'expired', 'superseded'
    )),
    recovery_expires_at TIMESTAMPTZ NOT NULL,
    detected_at TIMESTAMPTZ NOT NULL,
    repaired_at TIMESTAMPTZ NULL,
    claimed_at TIMESTAMPTZ NULL,
    claim_idempotency_key_sha256 TEXT NULL CHECK (
        claim_idempotency_key_sha256 IS NULL
        OR claim_idempotency_key_sha256 ~ '^[0-9a-f]{64}$'
    ),
    claim_response_sha256 TEXT NULL CHECK (
        claim_response_sha256 IS NULL
        OR claim_response_sha256 ~ '^[0-9a-f]{64}$'
    ),
    claim_replay_until TIMESTAMPTZ NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    version BIGINT NOT NULL DEFAULT 1 CHECK (version > 0),
    UNIQUE (delivery_item_id, credential_version),
    UNIQUE (id, credential_version),
    CONSTRAINT customer_delivery_recoveries_target_pair_check CHECK (
        (target_revision_id IS NULL) = (target_credential_fingerprint IS NULL)
    ),
    CONSTRAINT customer_delivery_recoveries_target_change_check CHECK (
        target_revision_id IS NULL
        OR (
            target_revision_id <> source_revision_id
            AND target_credential_fingerprint <> source_credential_fingerprint
        )
    ),
    CONSTRAINT customer_delivery_recoveries_state_target_check CHECK (
        state NOT IN ('claimable', 'claimed')
        OR (target_revision_id IS NOT NULL AND repaired_at IS NOT NULL)
    ),
    CONSTRAINT customer_delivery_recoveries_repair_time_check CHECK (
        repaired_at IS NULL
        OR (
            target_revision_id IS NOT NULL
            AND repaired_at >= detected_at
        )
    ),
    CONSTRAINT customer_delivery_recoveries_claim_fields_check CHECK (
        (
            claimed_at IS NULL
            AND claim_idempotency_key_sha256 IS NULL
            AND claim_response_sha256 IS NULL
            AND claim_replay_until IS NULL
        )
        OR (
            claimed_at IS NOT NULL
            AND claim_idempotency_key_sha256 IS NOT NULL
            AND claim_response_sha256 IS NOT NULL
            AND claim_replay_until IS NOT NULL
            AND repaired_at IS NOT NULL
            AND claimed_at >= repaired_at
            AND claim_replay_until >= claimed_at
            AND claim_replay_until <= recovery_expires_at
            AND state IN ('claimed', 'resolved', 'manual_review', 'expired', 'superseded')
        )
    ),
    CONSTRAINT customer_delivery_recoveries_claimed_state_check CHECK (
        state <> 'claimed' OR claimed_at IS NOT NULL
    ),
    CONSTRAINT customer_delivery_recoveries_time_check CHECK (
        recovery_expires_at > detected_at
        AND created_at <= detected_at
        AND updated_at >= created_at
    )
);

CREATE UNIQUE INDEX IF NOT EXISTS customer_delivery_recoveries_one_active_item_uq
    ON customer_delivery_recoveries (delivery_item_id)
    WHERE state IN ('repairing', 'claimable');

CREATE INDEX IF NOT EXISTS customer_delivery_recoveries_org_detected_idx
    ON customer_delivery_recoveries (organization_id, detected_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS customer_delivery_recoveries_identity_active_idx
    ON customer_delivery_recoveries (identity_id, state, updated_at DESC)
    WHERE state IN ('repairing', 'claimable');

CREATE INDEX IF NOT EXISTS customer_delivery_recoveries_expiry_idx
    ON customer_delivery_recoveries (recovery_expires_at, state)
    WHERE state IN ('repairing', 'claimable', 'manual_review');

CREATE UNIQUE INDEX IF NOT EXISTS customer_delivery_recoveries_org_idempotency_uq
    ON customer_delivery_recoveries (organization_id, claim_idempotency_key_sha256)
    WHERE claim_idempotency_key_sha256 IS NOT NULL;

CREATE TABLE IF NOT EXISTS customer_delivery_recovery_tickets (
    id UUID PRIMARY KEY,
    recovery_id UUID NOT NULL,
    credential_version BIGINT NOT NULL CHECK (credential_version >= 2),
    token_sha256 TEXT NOT NULL UNIQUE CHECK (token_sha256 ~ '^[0-9a-f]{64}$'),
    expires_at TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ NULL,
    consumed_idempotency_key_sha256 TEXT NULL CHECK (
        consumed_idempotency_key_sha256 IS NULL
        OR consumed_idempotency_key_sha256 ~ '^[0-9a-f]{64}$'
    ),
    created_at TIMESTAMPTZ NOT NULL,
    FOREIGN KEY (recovery_id, credential_version)
        REFERENCES customer_delivery_recoveries(id, credential_version)
        ON DELETE CASCADE,
    CONSTRAINT customer_delivery_recovery_tickets_lifetime_check CHECK (
        expires_at > created_at
        AND expires_at <= created_at + INTERVAL '1 hour'
    ),
    CONSTRAINT customer_delivery_recovery_tickets_consumed_check CHECK (
        (consumed_at IS NULL AND consumed_idempotency_key_sha256 IS NULL)
        OR (
            consumed_at IS NOT NULL
            AND consumed_idempotency_key_sha256 IS NOT NULL
            AND consumed_at >= created_at
            AND consumed_at <= expires_at
        )
    )
);

CREATE INDEX IF NOT EXISTS customer_delivery_recovery_tickets_active_idx
    ON customer_delivery_recovery_tickets (recovery_id, expires_at, created_at)
    WHERE consumed_at IS NULL;

CREATE INDEX IF NOT EXISTS customer_delivery_recovery_tickets_expiry_idx
    ON customer_delivery_recovery_tickets (expires_at, recovery_id)
    WHERE consumed_at IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS customer_delivery_recovery_tickets_one_consumed_uq
    ON customer_delivery_recovery_tickets (recovery_id)
    WHERE consumed_at IS NOT NULL;
