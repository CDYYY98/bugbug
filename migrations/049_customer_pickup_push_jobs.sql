-- Order×Hub async push queue. One row per (pickup_order, hub); waves of
-- supply_adapter_operations still carry per-seat import state.

CREATE TABLE IF NOT EXISTS customer_pickup_push_jobs (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    pickup_order_id UUID NOT NULL REFERENCES customer_pickup_orders(id),
    hub_id UUID NOT NULL REFERENCES customer_hub_connections(id),
    source TEXT NOT NULL CHECK (source IN ('manual', 'auto_replenish', 'ops')),
    state TEXT NOT NULL CHECK (state IN (
        'queued', 'running', 'succeeded', 'retryable', 'failed'
    )),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_until TIMESTAMPTZ NULL,
    lease_token UUID NULL,
    last_error TEXT NOT NULL DEFAULT '',
    last_auth_status INTEGER NULL,
    requested_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ NULL,
    CONSTRAINT customer_pickup_push_jobs_order_hub_uq UNIQUE (pickup_order_id, hub_id),
    CONSTRAINT customer_pickup_push_jobs_auth_status_check
        CHECK (last_auth_status IS NULL OR last_auth_status BETWEEN 400 AND 499)
);

CREATE INDEX IF NOT EXISTS customer_pickup_push_jobs_due_idx
    ON customer_pickup_push_jobs (next_attempt_at, state)
    WHERE state IN ('queued', 'retryable');

CREATE INDEX IF NOT EXISTS customer_pickup_push_jobs_hub_idx
    ON customer_pickup_push_jobs (hub_id, state);
