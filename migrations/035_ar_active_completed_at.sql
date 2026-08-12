-- Active AR runs are those without completed_at. Terminal uncertain must not
-- permanently occupy the one-active-org slot after the latch fix.

UPDATE customer_auto_replenish_runs
SET completed_at = COALESCE(completed_at, updated_at, created_at, clock_timestamp()),
    updated_at = clock_timestamp()
WHERE state = 'uncertain'
  AND completed_at IS NULL;

DROP INDEX IF EXISTS customer_auto_replenish_runs_one_active_org_uq;

CREATE UNIQUE INDEX customer_auto_replenish_runs_one_active_org_uq
    ON customer_auto_replenish_runs (organization_id)
    WHERE completed_at IS NULL;
