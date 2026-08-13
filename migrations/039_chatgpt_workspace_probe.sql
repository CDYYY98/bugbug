-- Workspace-level probe against our root supply identities, not customer hubs.

CREATE TABLE IF NOT EXISTS chatgpt_workspace_probe (
    workspace_id TEXT PRIMARY KEY,
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'probing', 'alive', 'killed')),
    last_probed_at TIMESTAMPTZ NULL,
    next_probe_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    probe_lease_until TIMESTAMPTZ NULL,
    probe_lease_owner TEXT NOT NULL DEFAULT '',
    consecutive_miss INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_miss >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS chatgpt_workspace_probe_due_idx
    ON chatgpt_workspace_probe (next_probe_at, last_probed_at)
    WHERE state IN ('pending', 'alive');
