-- Retail (no-Hub) delivered-account 401 probe queue.
-- PostgreSQL stores only identity, lease, redacted probe state and counters.
-- Reusable credentials stay in the encrypted external secret store.

CREATE TABLE IF NOT EXISTS customer_retail_401_probes (
    identity_id UUID PRIMARY KEY REFERENCES supply_identities(id) ON DELETE CASCADE,
    state TEXT NOT NULL DEFAULT 'idle' CHECK (state IN (
        'idle', 'suspected_401', 'repairing', 'healthy', 'manual_review'
    )),
    consecutive_unauthorized INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_unauthorized >= 0),
    repair_count INTEGER NOT NULL DEFAULT 0 CHECK (repair_count >= 0),
    next_probe_at TIMESTAMPTZ NOT NULL,
    lease_until TIMESTAMPTZ NULL,
    lease_token UUID NULL,
    last_http_status INTEGER NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    version BIGINT NOT NULL DEFAULT 1 CHECK (version > 0),
    CONSTRAINT customer_retail_401_probes_lease_pair_check CHECK (
        (lease_until IS NULL) = (lease_token IS NULL)
    )
);

CREATE INDEX IF NOT EXISTS customer_retail_401_probes_due_idx
    ON customer_retail_401_probes (next_probe_at, identity_id)
    WHERE state <> 'manual_review';

CREATE INDEX IF NOT EXISTS customer_retail_401_probes_lease_idx
    ON customer_retail_401_probes (lease_until, identity_id)
    WHERE lease_until IS NOT NULL;
