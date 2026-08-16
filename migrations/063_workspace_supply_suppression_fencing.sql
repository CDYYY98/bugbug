-- Durable fencing for cleanup workers that receive a second disabled signal
-- while the first Hub scan is still in flight. The migration is idempotent so
-- databases that already applied 062 can be upgraded without manual repair.

ALTER TABLE workspace_hub_cleanup_jobs
    ADD COLUMN IF NOT EXISTS rerun_requested BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS workspace_hub_cleanup_jobs_running_lease_idx
    ON workspace_hub_cleanup_jobs (lease_until, workspace_id, hub_connection_id)
    WHERE state = 'running';
