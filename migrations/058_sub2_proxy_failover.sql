-- Runtime failover bookkeeping for Sub2API proxies used by automatic
-- replenishment. No proxy URLs, credentials, or account tokens are persisted.
CREATE TABLE IF NOT EXISTS customer_sub2_proxy_failovers (
    id UUID PRIMARY KEY,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id) ON DELETE CASCADE,
    hub_id UUID NOT NULL REFERENCES customer_hub_connections(id) ON DELETE CASCADE,
    primary_proxy_id BIGINT NOT NULL CHECK (primary_proxy_id > 0),
    fallback_mode TEXT NOT NULL DEFAULT 'direct' CHECK (fallback_mode IN ('direct', 'proxy', 'pause')),
    fallback_proxy_id BIGINT NULL CHECK (fallback_proxy_id IS NULL OR fallback_proxy_id > 0),
    state TEXT NOT NULL DEFAULT 'observing' CHECK (state IN (
        'observing', 'queued', 'running', 'retryable', 'completed', 'paused'
    )),
    failure_count INTEGER NOT NULL DEFAULT 0 CHECK (failure_count >= 0),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    migrated_count INTEGER NOT NULL DEFAULT 0 CHECK (migrated_count >= 0),
    skipped_count INTEGER NOT NULL DEFAULT 0 CHECK (skipped_count >= 0),
    failed_count INTEGER NOT NULL DEFAULT 0 CHECK (failed_count >= 0),
    last_failure_at TIMESTAMPTZ NULL,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    lease_until TIMESTAMPTZ NULL,
    lease_token UUID NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    version BIGINT NOT NULL DEFAULT 1
);

CREATE UNIQUE INDEX IF NOT EXISTS customer_sub2_proxy_failovers_active_uq
    ON customer_sub2_proxy_failovers (organization_id, hub_id, primary_proxy_id)
    WHERE state IN ('observing', 'queued', 'running', 'retryable');

CREATE INDEX IF NOT EXISTS customer_sub2_proxy_failovers_due_idx
    ON customer_sub2_proxy_failovers (state, next_attempt_at, updated_at)
    WHERE state IN ('queued', 'retryable');

ALTER TABLE customer_sub2_proxy_failovers
    DROP CONSTRAINT IF EXISTS customer_sub2_proxy_failovers_fallback_shape;
ALTER TABLE customer_sub2_proxy_failovers
    ADD CONSTRAINT customer_sub2_proxy_failovers_fallback_shape CHECK (
        (fallback_mode = 'direct' AND fallback_proxy_id IS NULL)
        OR (fallback_mode = 'proxy' AND fallback_proxy_id IS NOT NULL)
        OR (fallback_mode = 'pause')
    );
