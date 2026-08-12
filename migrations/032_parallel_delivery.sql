-- Recoverable parallel customer delivery leases and immutable item snapshots.
-- The migration is additive for existing rows and preserves all legacy states.

ALTER TABLE supply_delivery_batches
    ADD COLUMN IF NOT EXISTS lease_until TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS attempt_count INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS error_code TEXT NULL,
    ADD COLUMN IF NOT EXISTS error_message TEXT NULL,
    ADD COLUMN IF NOT EXISTS reserved_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS prepared_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS completed_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS wave_ordinal INTEGER NULL,
    ADD COLUMN IF NOT EXISTS operator_version BIGINT NOT NULL DEFAULT 1;

WITH ranked_batches AS (
    SELECT id, commerce_order_id,
           row_number() OVER (
               PARTITION BY commerce_order_id ORDER BY created_at, id
           ) AS sequence
    FROM supply_delivery_batches
    WHERE commerce_order_id IS NOT NULL AND state = 'completed'
),
ranked_takes AS (
    SELECT pickup_order_id,
           row_number() OVER (
               PARTITION BY pickup_order_id ORDER BY taken_at, id
           ) AS sequence,
           COALESCE(
               wave_ordinal,
               row_number() OVER (
                   PARTITION BY pickup_order_id ORDER BY taken_at, id
               )
           ) AS wave_ordinal
    FROM customer_pickup_takes
)
UPDATE supply_delivery_batches AS batch
SET wave_ordinal = take.wave_ordinal
FROM ranked_batches AS ranked
JOIN ranked_takes AS take
  ON take.pickup_order_id = ranked.commerce_order_id
 AND take.sequence = ranked.sequence
WHERE batch.id = ranked.id
  AND batch.wave_ordinal IS NULL;

ALTER TABLE supply_delivery_batches
    DROP CONSTRAINT IF EXISTS supply_delivery_batches_state_check;
ALTER TABLE supply_delivery_batches
    ADD CONSTRAINT supply_delivery_batches_state_check CHECK (
        state IN (
            'planned', 'allocating', 'rendering', 'delivering',
            'reserved', 'preparing', 'retryable',
            'partial', 'completed', 'cancelled', 'uncertain', 'dead'
        )
    );

ALTER TABLE supply_delivery_batches
    DROP CONSTRAINT IF EXISTS supply_delivery_batches_parallel_counts_check;
ALTER TABLE supply_delivery_batches
    ADD CONSTRAINT supply_delivery_batches_parallel_counts_check CHECK (
        requested_quantity > 0
        AND attempt_count >= 0
        AND version > 0
        AND operator_version > 0
        AND (wave_ordinal IS NULL OR wave_ordinal > 0)
    );

ALTER TABLE supply_delivery_batches
    DROP CONSTRAINT IF EXISTS supply_delivery_batches_parallel_lease_check;
ALTER TABLE supply_delivery_batches
    ADD CONSTRAINT supply_delivery_batches_parallel_lease_check CHECK (
        (lease_until IS NULL OR state IN ('reserved', 'preparing', 'retryable'))
        AND (state <> 'reserved' OR reserved_at IS NOT NULL)
        AND (state <> 'preparing' OR lease_until IS NOT NULL)
        AND (state <> 'retryable' OR next_attempt_at IS NOT NULL)
        AND (prepared_at IS NULL OR reserved_at IS NULL OR prepared_at >= reserved_at)
        AND (completed_at IS NULL OR reserved_at IS NULL OR completed_at >= reserved_at)
    );

ALTER TABLE supply_delivery_items
    ADD COLUMN IF NOT EXISTS identity_id_snapshot UUID NULL,
    ADD COLUMN IF NOT EXISTS workspace_id_snapshot TEXT NULL,
    ADD COLUMN IF NOT EXISTS email_snapshot TEXT NULL,
    ADD COLUMN IF NOT EXISTS secret_ref_snapshot TEXT NULL,
    ADD COLUMN IF NOT EXISTS credential_fingerprint_snapshot TEXT NULL,
    ADD COLUMN IF NOT EXISTS expires_at_snapshot TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS account_sha256 TEXT NULL;

ALTER TABLE supply_delivery_items
    DROP CONSTRAINT IF EXISTS supply_delivery_items_state_check;
ALTER TABLE supply_delivery_items
    ADD CONSTRAINT supply_delivery_items_state_check CHECK (
        state IN (
            'planned', 'allocated', 'rendered',
            'reserved', 'prepared',
            'delivered', 'failed', 'cancelled', 'uncertain'
        )
    );

ALTER TABLE supply_delivery_items
    DROP CONSTRAINT IF EXISTS supply_delivery_items_parallel_snapshot_check;
ALTER TABLE supply_delivery_items
    ADD CONSTRAINT supply_delivery_items_parallel_snapshot_check CHECK (
        (email_snapshot IS NULL OR email_snapshot = lower(email_snapshot))
        AND (
            account_sha256 IS NULL
            OR account_sha256 ~ '^[0-9a-f]{64}$'
        )
        AND (
            state NOT IN ('reserved', 'prepared')
            OR (
                supply_unit_id IS NOT NULL
                AND identity_id_snapshot IS NOT NULL
                AND workspace_id_snapshot IS NOT NULL
                AND email_snapshot IS NOT NULL
                AND secret_ref_snapshot IS NOT NULL
                AND credential_fingerprint_snapshot IS NOT NULL
                AND expires_at_snapshot IS NOT NULL
            )
        )
        AND (state <> 'prepared' OR account_sha256 IS NOT NULL)
    );

CREATE UNIQUE INDEX IF NOT EXISTS supply_delivery_batches_one_active_order_uq
    ON supply_delivery_batches (commerce_order_id)
    WHERE commerce_order_id IS NOT NULL
      AND state IN ('reserved', 'preparing', 'retryable');

CREATE INDEX IF NOT EXISTS supply_delivery_batches_due_idx
    ON supply_delivery_batches (next_attempt_at, created_at)
    WHERE state IN ('reserved', 'preparing', 'retryable');
