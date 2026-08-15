-- Harden automatic replenishment recovery and align database limits with the
-- application-wide 3000-item order ceiling.

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_replenish_limit_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_replenish_limit_check
    CHECK (replenish_limit >= 1 AND replenish_limit <= 3000);

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_schedule_quantity_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_schedule_quantity_check
    CHECK (schedule_quantity >= 1 AND schedule_quantity <= 3000);

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_target_watermark_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_target_watermark_check
    CHECK (target_watermark >= 1 AND target_watermark <= 3000);

ALTER TABLE customer_pickup_orders
    DROP CONSTRAINT IF EXISTS customer_pickup_orders_quantity_check;
ALTER TABLE customer_pickup_orders
    ADD CONSTRAINT customer_pickup_orders_quantity_check
    CHECK (quantity > 0 AND quantity <= 3000);

CREATE INDEX IF NOT EXISTS supply_adapter_operations_hub_item_import_idx
    ON supply_adapter_operations (hub_id, delivery_item_id, state)
    WHERE operation='import';

CREATE INDEX IF NOT EXISTS supply_delivery_batches_commerce_order_idx
    ON supply_delivery_batches (commerce_order_id)
    WHERE commerce_order_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS customer_auto_replenish_runs_balance_blocked_idx
    ON customer_auto_replenish_runs (organization_id, next_attempt_at)
    WHERE state='blocked_balance'
      AND pickup_order_public_id IS NULL
      AND procurement_completed_at IS NULL
      AND completed_at IS NULL;

-- A mixed schedule/watermark run can deliver more seats than the outstanding
-- schedule quantity. Persist the exact amount charged against the schedule so
-- later Hub cancellations restore only the real net deficit, never every seat
-- from the mixed run.
ALTER TABLE customer_auto_replenish_runs
    ADD COLUMN IF NOT EXISTS schedule_debit_quantity INTEGER NOT NULL DEFAULT 0;

ALTER TABLE customer_auto_replenish_runs
    ADD COLUMN IF NOT EXISTS schedule_restored_quantity INTEGER NOT NULL DEFAULT 0;

-- Migration 040/legacy executors already debited schedule_remaining_quantity,
-- but had nowhere to persist which delivered seats represented that debit.
-- Rebase those historical runs onto the *current net outstanding* schedule
-- quantity instead of treating every delivered seat as scheduled work. This is
-- important for mixed watermark+schedule runs: a run can deliver three seats
-- while only one seat was charged against the timed schedule.
--
-- The legacy executor cleared settings.schedule_cycle_started_at when a cycle
-- reached zero. Reattach only the latest, still-current cycle: the settings are
-- live and last_order_public_id still points at that exact run.
-- SaveAutoReplenishSettings leaves last_order_public_id intact. A schedule-
-- sensitive change clears the cycle and sets next_schedule_at to the same save
-- timestamp as updated_at, while a budget/poll-only save preserves the future
-- planned slot. Newer clients instead reset the slot to exactly one configured
-- interval after updated_at. Exclude both reset forms and require a genuinely
-- preserved slot. Legacy runs do not carry immutable interval/quantity
-- snapshots, so a reset cycle must be advanced normally instead of being
-- resurrected during deployment.
-- Disabled/product-switched/Hub-switched/superseded settings are left untouched.
WITH latest_legacy_schedule_cycle AS (
    SELECT DISTINCT ON (settings.organization_id)
           settings.organization_id,
           settings.version AS settings_version,
           run.schedule_cycle_started_at,
           run.pickup_order_public_id
    FROM customer_auto_replenish_settings settings
    JOIN customer_auto_replenish_runs run
      ON run.organization_id=settings.organization_id
     AND run.product_code=settings.product_code
     AND run.hub_connection_id=settings.hub_connection_id
     AND run.pickup_order_public_id=settings.last_order_public_id
    WHERE settings.enabled=TRUE
      AND settings.execution_mode='live'
      AND settings.replenish_on_schedule
      AND settings.schedule_cycle_started_at IS NULL
      AND settings.schedule_remaining_quantity=0
      AND settings.next_schedule_at IS NOT NULL
      AND settings.next_schedule_at > settings.updated_at
      AND settings.next_schedule_at > clock_timestamp()
      AND settings.next_schedule_at IS DISTINCT FROM
          settings.updated_at + make_interval(mins => settings.schedule_interval_minutes)
      AND run.schedule_cycle_started_at IS NOT NULL
      AND run.procurement_completed_at IS NOT NULL
      AND run.schedule_debit_quantity=0
      AND run.schedule_restored_quantity=0
    ORDER BY settings.organization_id,
             run.procurement_completed_at DESC,
             run.id DESC
)
UPDATE customer_auto_replenish_settings settings
SET schedule_cycle_started_at=legacy.schedule_cycle_started_at
FROM latest_legacy_schedule_cycle legacy
WHERE settings.organization_id=legacy.organization_id
  AND settings.version=legacy.settings_version
  AND settings.schedule_cycle_started_at IS NULL
  AND settings.last_order_public_id=legacy.pickup_order_public_id
  AND settings.next_schedule_at IS NOT NULL
  AND settings.next_schedule_at > settings.updated_at
  AND settings.next_schedule_at > clock_timestamp()
  AND settings.next_schedule_at IS DISTINCT FROM
      settings.updated_at + make_interval(mins => settings.schedule_interval_minutes);

-- Existing cancellations may already have restored schedule_remaining_quantity
-- under the legacy code. Therefore backfill only the net amount that is still
-- represented by non-cancelled delivered seats today:
--
--   net outstanding = schedule_quantity - schedule_remaining_quantity
--
-- Allocate that bounded amount deterministically across runs in completion
-- order. The window cap makes the statement safe for mixed runs and reruns;
-- schedule_restored_quantity starts at zero because prior restores are already
-- reflected in schedule_remaining_quantity and cancelled seats are excluded.
WITH legacy_schedule_cycles AS (
    SELECT settings.organization_id,
           settings.product_code,
           settings.hub_connection_id,
           settings.schedule_cycle_started_at,
           GREATEST(
             settings.schedule_quantity-settings.schedule_remaining_quantity,
             0
           )::bigint AS net_outstanding
    FROM customer_auto_replenish_settings settings
    WHERE settings.enabled=TRUE
      AND settings.execution_mode='live'
      AND settings.replenish_on_schedule
      AND settings.schedule_cycle_started_at IS NOT NULL
), legacy_schedule_run_capacity AS (
    SELECT run.id,
           run.organization_id,
           run.schedule_cycle_started_at,
           run.procurement_completed_at,
           run.delivered_quantity,
           run.schedule_debit_quantity,
           run.schedule_restored_quantity,
           cycle.net_outstanding,
           GREATEST(
             run.delivered_quantity-COALESCE((
               SELECT count(DISTINCT item.id)::int
               FROM customer_pickup_orders pickup
               JOIN supply_delivery_batches batch
                 ON batch.commerce_order_id=pickup.id
               JOIN supply_delivery_items item
                 ON item.batch_id=batch.id AND item.state='delivered'
               WHERE pickup.organization_id=run.organization_id
                 AND pickup.public_id=run.pickup_order_public_id
                 AND EXISTS (
                   SELECT 1
                   FROM supply_adapter_operations operation
                   WHERE operation.hub_id=run.hub_connection_id
                     AND operation.delivery_item_id=item.id
                     AND operation.operation='import'
                     AND operation.state='cancelled'
                 )
             ), 0),
             0
           )::bigint AS valid_delivered
    FROM legacy_schedule_cycles cycle
    JOIN customer_auto_replenish_runs run
      ON run.organization_id=cycle.organization_id
     AND run.product_code=cycle.product_code
     AND run.hub_connection_id=cycle.hub_connection_id
     AND run.schedule_cycle_started_at IS NOT DISTINCT FROM cycle.schedule_cycle_started_at
    WHERE run.procurement_completed_at IS NOT NULL
      AND run.pickup_order_public_id IS NOT NULL
), ranked_legacy_schedule_runs AS (
    SELECT capacity.*,
           COALESCE(
             sum(capacity.valid_delivered) OVER (
               PARTITION BY capacity.organization_id, capacity.schedule_cycle_started_at
               ORDER BY capacity.procurement_completed_at, capacity.id
               ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
             ),
             0
           ) AS valid_delivered_before
    FROM legacy_schedule_run_capacity capacity
), legacy_schedule_debits AS (
    SELECT ranked.id,
           LEAST(
             ranked.valid_delivered,
             GREATEST(ranked.net_outstanding-ranked.valid_delivered_before, 0)
           )::integer AS debit_quantity
    FROM ranked_legacy_schedule_runs ranked
)
UPDATE customer_auto_replenish_runs run
SET schedule_debit_quantity=debit.debit_quantity,
    schedule_restored_quantity=0
FROM legacy_schedule_debits debit
WHERE run.id=debit.id
  AND run.schedule_debit_quantity=0
  AND run.schedule_restored_quantity=0
  AND debit.debit_quantity > 0;

ALTER TABLE customer_auto_replenish_runs
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_runs_schedule_debit_check;
ALTER TABLE customer_auto_replenish_runs
    ADD CONSTRAINT customer_auto_replenish_runs_schedule_debit_check
    CHECK (
        schedule_debit_quantity >= 0
        AND schedule_debit_quantity <= delivered_quantity
        AND schedule_debit_quantity <= requested_quantity
    );

ALTER TABLE customer_auto_replenish_runs
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_runs_schedule_restored_check;
ALTER TABLE customer_auto_replenish_runs
    ADD CONSTRAINT customer_auto_replenish_runs_schedule_restored_check
    CHECK (
        schedule_restored_quantity >= 0
        AND schedule_restored_quantity <= schedule_debit_quantity
    );
