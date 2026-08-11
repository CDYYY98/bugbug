-- Parallel async supply ingest: logged staging, hash shards, identity hot snapshots.
-- Additive and recoverable; credentials stay outside PostgreSQL.

ALTER TABLE supply_upload_batches
    DROP CONSTRAINT IF EXISTS supply_upload_batches_total_count_check;

ALTER TABLE supply_upload_batches
    ADD COLUMN IF NOT EXISTS state TEXT NOT NULL DEFAULT 'completed',
    ADD COLUMN IF NOT EXISTS idempotency_key TEXT NULL,
    ADD COLUMN IF NOT EXISTS request_hash TEXT NULL,
    ADD COLUMN IF NOT EXISTS declared_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS received_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS staged_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS processed_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS ready_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS source_bytes BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS content_encoding TEXT NOT NULL DEFAULT 'identity',
    ADD COLUMN IF NOT EXISTS lease_until TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS attempt_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS started_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS last_byte_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS staged_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS completed_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS error_code TEXT NULL,
    ADD COLUMN IF NOT EXISTS error_message TEXT NULL,
    ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1;

UPDATE supply_upload_batches
SET state = 'completed',
    declared_count = total_count,
    received_count = total_count,
    staged_count = total_count,
    processed_count = total_count,
    ready_count = inserted_count + updated_count + duplicate_count,
    started_at = COALESCE(started_at, created_at),
    last_byte_at = COALESCE(last_byte_at, created_at),
    staged_at = COALESCE(staged_at, created_at),
    completed_at = COALESCE(completed_at, updated_at)
WHERE state = 'completed'
  AND completed_at IS NULL;

ALTER TABLE supply_upload_batches
    DROP CONSTRAINT IF EXISTS supply_upload_batches_state_check;
ALTER TABLE supply_upload_batches
    ADD CONSTRAINT supply_upload_batches_state_check CHECK (
        state IN (
            'receiving', 'staging', 'processing',
            'completed', 'completed_with_rejections', 'failed'
        )
    );

ALTER TABLE supply_upload_batches
    DROP CONSTRAINT IF EXISTS supply_upload_batches_counts_nonneg;
ALTER TABLE supply_upload_batches
    ADD CONSTRAINT supply_upload_batches_counts_nonneg CHECK (
        declared_count >= 0
        AND received_count >= 0
        AND staged_count >= 0
        AND processed_count >= 0
        AND ready_count >= 0
        AND source_bytes >= 0
        AND attempt_count >= 0
        AND version > 0
    );

ALTER TABLE supply_upload_batches
    DROP CONSTRAINT IF EXISTS supply_upload_batches_terminal_totals;
ALTER TABLE supply_upload_batches
    ADD CONSTRAINT supply_upload_batches_terminal_totals CHECK (
        state NOT IN ('completed', 'completed_with_rejections')
        OR (
            total_count = inserted_count + updated_count + duplicate_count + rejected_count
            AND processed_count = total_count
            AND ready_count = inserted_count + updated_count + duplicate_count
        )
    );

CREATE UNIQUE INDEX IF NOT EXISTS supply_upload_batches_operator_idempotency_uq
    ON supply_upload_batches (operator_username, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

CREATE INDEX IF NOT EXISTS supply_upload_batches_state_due_idx
    ON supply_upload_batches (state, next_attempt_at NULLS FIRST, created_at)
    WHERE state IN ('staging', 'processing');

CREATE TABLE IF NOT EXISTS supply_upload_staging (
    id UUID PRIMARY KEY,
    batch_id UUID NOT NULL REFERENCES supply_upload_batches(id) ON DELETE CASCADE,
    item_index INTEGER NOT NULL CHECK (item_index > 0),
    shard_key INTEGER NOT NULL CHECK (shard_key >= 0),
    workspace_id TEXT NULL,
    email_normalized TEXT NULL CHECK (
        email_normalized IS NULL OR email_normalized = lower(email_normalized)
    ),
    plan_type TEXT NULL,
    credential_fingerprint TEXT NULL CHECK (
        credential_fingerprint IS NULL OR credential_fingerprint ~ '^[0-9a-f]{64}$'
    ),
    credential_expires_at TIMESTAMPTZ NULL,
    secret_ref TEXT NULL,
    validation_code TEXT NULL,
    reject_reason TEXT NULL,
    status TEXT NOT NULL DEFAULT 'staged' CHECK (
        status IN ('staged', 'rejected', 'finalized')
    ),
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE (batch_id, item_index)
);

CREATE INDEX IF NOT EXISTS supply_upload_staging_batch_shard_idx
    ON supply_upload_staging (batch_id, shard_key, item_index);
CREATE INDEX IF NOT EXISTS supply_upload_staging_identity_idx
    ON supply_upload_staging (batch_id, workspace_id, email_normalized)
    WHERE workspace_id IS NOT NULL AND email_normalized IS NOT NULL;

CREATE TABLE IF NOT EXISTS supply_upload_shards (
    id UUID PRIMARY KEY,
    batch_id UUID NOT NULL REFERENCES supply_upload_batches(id) ON DELETE CASCADE,
    shard_key INTEGER NOT NULL CHECK (shard_key >= 0),
    state TEXT NOT NULL CHECK (
        state IN ('queued', 'processing', 'done', 'dead')
    ),
    lease_until TIMESTAMPTZ NULL,
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TIMESTAMPTZ NULL,
    item_count INTEGER NOT NULL DEFAULT 0 CHECK (item_count >= 0),
    inserted_count INTEGER NOT NULL DEFAULT 0 CHECK (inserted_count >= 0),
    updated_count INTEGER NOT NULL DEFAULT 0 CHECK (updated_count >= 0),
    duplicate_count INTEGER NOT NULL DEFAULT 0 CHECK (duplicate_count >= 0),
    rejected_count INTEGER NOT NULL DEFAULT 0 CHECK (rejected_count >= 0),
    error_code TEXT NULL,
    error_message TEXT NULL,
    version BIGINT NOT NULL DEFAULT 1 CHECK (version > 0),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    UNIQUE (batch_id, shard_key)
);

CREATE INDEX IF NOT EXISTS supply_upload_shards_due_idx
    ON supply_upload_shards (state, next_attempt_at NULLS FIRST, created_at)
    WHERE state IN ('queued', 'processing');

ALTER TABLE supply_identities
    ADD COLUMN IF NOT EXISTS owner_operator TEXT NULL,
    ADD COLUMN IF NOT EXISTS current_fingerprint TEXT NULL,
    ADD COLUMN IF NOT EXISTS current_secret_ref TEXT NULL;

UPDATE supply_identities identity
SET owner_operator = ownership.operator_username
FROM (
    SELECT DISTINCT ON (item.identity_id)
        item.identity_id,
        batch.operator_username
    FROM supply_upload_items item
    JOIN supply_upload_batches batch ON batch.id = item.batch_id
    WHERE item.status = 'inserted'
      AND item.identity_id IS NOT NULL
    ORDER BY item.identity_id, batch.created_at, item.created_at, item.item_index
) ownership
WHERE identity.id = ownership.identity_id
  AND identity.owner_operator IS NULL;

UPDATE supply_identities identity
SET current_fingerprint = revision.fingerprint,
    current_secret_ref = revision.secret_ref
FROM (
    SELECT DISTINCT ON (credential.identity_id)
        credential.identity_id,
        credential.fingerprint,
        credential.secret_ref
    FROM supply_credential_revisions credential
    WHERE credential.kind = 'session'
      AND credential.revoked_at IS NULL
    ORDER BY credential.identity_id, credential.observed_at DESC, credential.created_at DESC
) revision
WHERE identity.id = revision.identity_id
  AND (
      identity.current_fingerprint IS DISTINCT FROM revision.fingerprint
      OR identity.current_secret_ref IS DISTINCT FROM revision.secret_ref
  );

CREATE INDEX IF NOT EXISTS supply_identities_owner_operator_idx
    ON supply_identities (owner_operator)
    WHERE owner_operator IS NOT NULL;
