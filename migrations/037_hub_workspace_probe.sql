-- Modular hub workspace probe + kill (Sub2API and CPA).
-- Per-hub gate plus upstream ChatGPT workspace death for cross-hub stop.

CREATE TABLE IF NOT EXISTS hub_workspace_kill (
    hub_connection_id UUID NOT NULL REFERENCES customer_hub_connections(id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL,
    hub_type TEXT NOT NULL CHECK (hub_type IN ('sub2api', 'cpa')),
    workspace_short TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'probing', 'alive', 'killed')),
    killed_at TIMESTAMPTZ NULL,
    killed_reason TEXT NOT NULL DEFAULT '',
    killed_class TEXT NOT NULL DEFAULT '',
    probe_id TEXT NOT NULL DEFAULT '',
    last_probed_at TIMESTAMPTZ NULL,
    next_probe_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    probe_lease_until TIMESTAMPTZ NULL,
    probe_lease_owner TEXT NOT NULL DEFAULT '',
    consecutive_miss INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_miss >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (hub_connection_id, workspace_id)
);

CREATE INDEX IF NOT EXISTS hub_workspace_kill_due_idx
    ON hub_workspace_kill (next_probe_at, last_probed_at)
    WHERE state = 'alive';

CREATE INDEX IF NOT EXISTS hub_workspace_kill_short_idx
    ON hub_workspace_kill (workspace_short);

CREATE INDEX IF NOT EXISTS hub_workspace_kill_state_idx
    ON hub_workspace_kill (hub_connection_id, state);

CREATE TABLE IF NOT EXISTS chatgpt_workspace_kill (
    workspace_id TEXT PRIMARY KEY,
    first_hub_id UUID NULL REFERENCES customer_hub_connections(id) ON DELETE SET NULL,
    first_hub_type TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    probe_id TEXT NOT NULL DEFAULT '',
    killed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS hub_workspace_probe_hit (
    id BIGSERIAL PRIMARY KEY,
    probe_id TEXT NOT NULL,
    hub_connection_id UUID NOT NULL REFERENCES customer_hub_connections(id) ON DELETE CASCADE,
    hub_type TEXT NOT NULL CHECK (hub_type IN ('sub2api', 'cpa')),
    workspace_id TEXT NOT NULL,
    attempt INTEGER NOT NULL CHECK (attempt >= 0 AND attempt <= 9),
    http_status INTEGER NOT NULL DEFAULT 0,
    class TEXT NOT NULL DEFAULT '',
    pinned BOOLEAN NOT NULL DEFAULT FALSE,
    pin_ref TEXT NOT NULL DEFAULT '',
    latency_ms INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS hub_workspace_probe_hit_probe_idx
    ON hub_workspace_probe_hit (probe_id, attempt);

CREATE INDEX IF NOT EXISTS hub_workspace_probe_hit_ws_idx
    ON hub_workspace_probe_hit (hub_connection_id, workspace_id, created_at DESC);
