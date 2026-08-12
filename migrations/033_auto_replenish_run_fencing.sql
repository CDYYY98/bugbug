-- Fence reclaimed auto-replenishment runs so an expired worker cannot commit
-- run or settings transitions after a newer worker has acquired the run.

ALTER TABLE customer_auto_replenish_runs
    ADD COLUMN IF NOT EXISTS run_version BIGINT NOT NULL DEFAULT 0;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'customer_auto_replenish_runs'::regclass
          AND conname = 'customer_auto_replenish_runs_run_version_check'
    ) THEN
        ALTER TABLE customer_auto_replenish_runs
            ADD CONSTRAINT customer_auto_replenish_runs_run_version_check
            CHECK (run_version >= 0) NOT VALID;
    END IF;
END $$;

ALTER TABLE customer_auto_replenish_runs
    VALIDATE CONSTRAINT customer_auto_replenish_runs_run_version_check;
