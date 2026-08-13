-- Decouple procurement progress from Hub push retries and keep timed schedules
-- anchored to planned slots instead of the previous successful push time.

ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS next_schedule_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS schedule_cycle_started_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS schedule_remaining_quantity INTEGER NOT NULL DEFAULT 0;

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_schedule_remaining_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_schedule_remaining_check
    CHECK (schedule_remaining_quantity >= 0 AND schedule_remaining_quantity <= 3000);

UPDATE customer_auto_replenish_settings
SET next_schedule_at = COALESCE(
        last_execution_at + make_interval(mins => schedule_interval_minutes),
        updated_at,
        clock_timestamp()
    )
WHERE replenish_on_schedule
  AND next_schedule_at IS NULL;

ALTER TABLE customer_auto_replenish_runs
    ADD COLUMN IF NOT EXISTS procurement_completed_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS delivered_quantity INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS schedule_cycle_started_at TIMESTAMPTZ NULL;

ALTER TABLE customer_auto_replenish_runs
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_runs_delivered_quantity_check;
ALTER TABLE customer_auto_replenish_runs
    ADD CONSTRAINT customer_auto_replenish_runs_delivered_quantity_check
    CHECK (delivered_quantity >= 0 AND delivered_quantity <= requested_quantity);

-- Preserve an in-flight historical schedule as a catch-up cycle. Without this
-- backfill, a partially delivered order would be mistaken for watermark work
-- after deployment and its deficit would be lost.
UPDATE customer_auto_replenish_runs run
SET schedule_cycle_started_at = run.created_at
FROM customer_auto_replenish_settings settings
WHERE settings.organization_id = run.organization_id
  AND run.completed_at IS NULL
  AND run.schedule_cycle_started_at IS NULL
  AND settings.replenish_on_schedule
  AND (
    run.trigger_reason LIKE 'scheduled%'
    OR (
      settings.replenish_on_eta
      AND run.trigger_reason LIKE 'low_watermark%'
      AND (
        settings.last_execution_at IS NULL
        OR run.created_at >= settings.last_execution_at
            + make_interval(mins => settings.schedule_interval_minutes)
      )
    )
  );

UPDATE customer_auto_replenish_settings settings
SET schedule_cycle_started_at = run.schedule_cycle_started_at,
    schedule_remaining_quantity = GREATEST(
        run.requested_quantity
        - CASE
            WHEN pickup.state IN ('completed', 'cancelled')
              THEN COALESCE(pickup.delivered_quantity, 0)
            ELSE 0
          END,
        0
    ),
    next_schedule_at = run.schedule_cycle_started_at
        + make_interval(mins => settings.schedule_interval_minutes)
FROM customer_auto_replenish_runs run
LEFT JOIN customer_pickup_orders pickup
  ON pickup.public_id = run.pickup_order_public_id
WHERE run.organization_id = settings.organization_id
  AND run.completed_at IS NULL
  AND run.schedule_cycle_started_at IS NOT NULL;

UPDATE customer_auto_replenish_settings
SET schedule_cycle_started_at = NULL
WHERE schedule_remaining_quantity = 0;

-- Closed pickup orders have released their procurement slot even when their
-- Hub push remains retryable.
UPDATE customer_auto_replenish_runs run
SET procurement_completed_at = COALESCE(run.procurement_completed_at, pickup.completed_at, pickup.updated_at),
    delivered_quantity = LEAST(run.requested_quantity, COALESCE(pickup.delivered_quantity, 0))
FROM customer_pickup_orders pickup
WHERE pickup.public_id = run.pickup_order_public_id
  AND pickup.state IN ('completed', 'cancelled')
  AND run.procurement_completed_at IS NULL;

-- Historical terminal runs without an attached pickup order are also closed.
UPDATE customer_auto_replenish_runs
SET procurement_completed_at = COALESCE(completed_at, updated_at, created_at),
    delivered_quantity = LEAST(requested_quantity, GREATEST(delivered_quantity, 0))
WHERE completed_at IS NOT NULL
  AND procurement_completed_at IS NULL;

ALTER TABLE customer_auto_replenish_runs
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_runs_requested_quantity_check;
ALTER TABLE customer_auto_replenish_runs
    ADD CONSTRAINT customer_auto_replenish_runs_requested_quantity_check
    CHECK (requested_quantity > 0 AND requested_quantity <= 3000);

DROP INDEX IF EXISTS customer_auto_replenish_runs_one_active_org_uq;
CREATE UNIQUE INDEX customer_auto_replenish_runs_one_active_org_uq
    ON customer_auto_replenish_runs (organization_id)
    WHERE procurement_completed_at IS NULL;

CREATE INDEX IF NOT EXISTS customer_auto_replenish_runs_detached_push_due_idx
    ON customer_auto_replenish_runs (next_attempt_at, created_at)
    WHERE procurement_completed_at IS NOT NULL
      AND completed_at IS NULL
      AND state IN ('pushing', 'retryable', 'blocked_hub');
