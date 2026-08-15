-- Runtime isolation: row leases replace session-level advisory locks.
-- Keys use full hub UUID + full workspace_id. Truncated short IDs are forbidden.

CREATE TABLE IF NOT EXISTS hub_workspace_push_leases (
    hub_id UUID NOT NULL REFERENCES customer_hub_connections(id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL,
    owner_kind TEXT NOT NULL CHECK (owner_kind IN ('pickup_push', 'workspace_kill', 'probe')),
    owner_id TEXT NOT NULL,
    lease_token UUID NOT NULL,
    lease_until TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (hub_id, workspace_id)
);

CREATE INDEX IF NOT EXISTS hub_workspace_push_leases_until_idx
    ON hub_workspace_push_leases (lease_until);

CREATE TABLE IF NOT EXISTS supply_account_mutation_leases (
    identity_key TEXT PRIMARY KEY,
    owner_id TEXT NOT NULL,
    lease_token UUID NOT NULL,
    lease_until TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS hub_status_sampler_lease (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    lease_token UUID NOT NULL,
    lease_until TIMESTAMPTZ NOT NULL,
    holder_pid TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL
);

INSERT INTO hub_status_sampler_lease (id, lease_token, lease_until, holder_pid, updated_at)
VALUES (1, '00000000-0000-4000-8000-000000000001', TIMESTAMPTZ 'epoch', '', TIMESTAMPTZ 'epoch')
ON CONFLICT (id) DO NOTHING;

DROP INDEX IF EXISTS customer_pickup_push_jobs_running_order_uq;
CREATE UNIQUE INDEX IF NOT EXISTS customer_pickup_push_jobs_running_order_hub_uq
    ON customer_pickup_push_jobs (pickup_order_id, hub_id)
    WHERE state = 'running';

ALTER TABLE customer_delivery_warranties
    ADD COLUMN IF NOT EXISTS ttl_delete_next_attempt_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS ttl_delete_attempts INTEGER NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS customer_delivery_warranties_ttl_delete_due_idx
    ON customer_delivery_warranties (ttl_delete_next_attempt_at, warranty_expires_at, id)
    WHERE state <> 'expired';
