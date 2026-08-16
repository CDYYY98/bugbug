-- Reversible workspace-wide quarantine for explicit Hub disabled signals.
-- A transient upstream 401/429 is deliberately insufficient: callers may only
-- create this tombstone after observing a persisted Hub account as disabled.

CREATE TABLE IF NOT EXISTS workspace_supply_suppressions (
    workspace_id TEXT PRIMARY KEY,
    state TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'cleared')),
    reason_code TEXT NOT NULL CHECK (reason_code IN ('401', '429')),
    reason TEXT NOT NULL DEFAULT '',
    source_hub_id UUID NULL REFERENCES customer_hub_connections(id) ON DELETE SET NULL,
    source_hub_type TEXT NOT NULL CHECK (source_hub_type IN ('sub2api', 'cpa')),
    source_reference TEXT NOT NULL DEFAULT '',
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    detected_at TIMESTAMPTZ NOT NULL,
    last_signal_at TIMESTAMPTZ NOT NULL,
    cleared_at TIMESTAMPTZ NULL,
    cleared_by_identity_id UUID NULL REFERENCES supply_identities(id) ON DELETE SET NULL,
    cleared_fingerprint TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL,
    version BIGINT NOT NULL DEFAULT 1 CHECK (version > 0),
    CHECK (workspace_id <> '' AND workspace_id = lower(btrim(workspace_id))),
    CHECK (
        (state = 'active' AND cleared_at IS NULL)
        OR (state = 'cleared' AND cleared_at IS NOT NULL)
    )
);

CREATE INDEX IF NOT EXISTS workspace_supply_suppressions_active_idx
    ON workspace_supply_suppressions (last_signal_at, workspace_id)
    WHERE state = 'active';

ALTER TABLE workspace_supply_suppressions
    ADD COLUMN IF NOT EXISTS reason TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS workspace_hub_cleanup_jobs (
    workspace_id TEXT NOT NULL REFERENCES workspace_supply_suppressions(workspace_id) ON DELETE CASCADE,
    hub_connection_id UUID NOT NULL REFERENCES customer_hub_connections(id) ON DELETE CASCADE,
    suppression_generation BIGINT NOT NULL CHECK (suppression_generation > 0),
    state TEXT NOT NULL DEFAULT 'queued'
        CHECK (state IN ('queued', 'running', 'retryable', 'succeeded', 'cancelled')),
    rerun_requested BOOLEAN NOT NULL DEFAULT FALSE,
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL,
    lease_until TIMESTAMPTZ NULL,
    lease_token UUID NULL,
    last_error TEXT NOT NULL DEFAULT '',
    deleted_count INTEGER NOT NULL DEFAULT 0 CHECK (deleted_count >= 0),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    completed_at TIMESTAMPTZ NULL,
    version BIGINT NOT NULL DEFAULT 1 CHECK (version > 0),
    PRIMARY KEY (workspace_id, hub_connection_id)
);

CREATE INDEX IF NOT EXISTS workspace_hub_cleanup_jobs_due_idx
    ON workspace_hub_cleanup_jobs (next_attempt_at, workspace_id, hub_connection_id)
    WHERE state IN ('queued', 'retryable');

-- Disabled Hub signals are trusted only when their remote account/file can be
-- tied back to a successful delivery into that exact Hub. Keep those binding
-- checks index-only on the common warranty and adapter-operation paths.
CREATE INDEX IF NOT EXISTS customer_delivery_warranties_hub_account_workspace_idx
    ON customer_delivery_warranties (hub_id, lower(btrim(hub_account_id)))
    INCLUDE (workspace_external_id)
    WHERE hub_account_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS supply_adapter_operations_hub_reference_success_idx
    ON supply_adapter_operations (hub_id, lower(btrim(external_reference)))
    INCLUDE (delivery_item_id)
    WHERE operation = 'import'
      AND state = 'succeeded'
      AND external_reference IS NOT NULL;

ALTER TABLE supply_identities
    ADD COLUMN IF NOT EXISTS workspace_suppression_generation BIGINT NULL,
    ADD COLUMN IF NOT EXISTS workspace_suppression_previous_status TEXT NULL;

ALTER TABLE supply_units
    ADD COLUMN IF NOT EXISTS workspace_suppression_generation BIGINT NULL,
    ADD COLUMN IF NOT EXISTS workspace_suppression_previous_status TEXT NULL;

ALTER TABLE supply_identities
    DROP CONSTRAINT IF EXISTS supply_identities_workspace_suppression_check;
ALTER TABLE supply_identities
    ADD CONSTRAINT supply_identities_workspace_suppression_check CHECK (
        (workspace_suppression_generation IS NULL AND workspace_suppression_previous_status IS NULL)
        OR (
            workspace_suppression_generation > 0
            AND workspace_suppression_previous_status IN ('verifying', 'ready', 'quarantined')
        )
    );

ALTER TABLE supply_units
    DROP CONSTRAINT IF EXISTS supply_units_workspace_suppression_check;
ALTER TABLE supply_units
    ADD CONSTRAINT supply_units_workspace_suppression_check CHECK (
        (workspace_suppression_generation IS NULL AND workspace_suppression_previous_status IS NULL)
        OR (
            workspace_suppression_generation > 0
            AND workspace_suppression_previous_status IN ('verifying', 'ready', 'reserved', 'quarantined')
        )
    );

CREATE INDEX IF NOT EXISTS supply_identities_workspace_suppression_idx
    ON supply_identities (workspace_suppression_generation, workspace_external_id)
    WHERE workspace_suppression_generation IS NOT NULL;

CREATE INDEX IF NOT EXISTS supply_units_workspace_suppression_idx
    ON supply_units (workspace_suppression_generation, identity_id)
    WHERE workspace_suppression_generation IS NOT NULL;

CREATE OR REPLACE FUNCTION enforce_workspace_identity_suppression()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    active_generation BIGINT;
    suppression_state TEXT;
    should_suppress BOOLEAN := FALSE;
BEGIN
    IF NULLIF(btrim(COALESCE(NEW.workspace_external_id, '')), '') IS NULL
       OR NEW.status = 'retired' THEN
        RETURN NEW;
    END IF;

    SELECT suppression.generation, suppression.state
    INTO active_generation, suppression_state
    FROM workspace_supply_suppressions suppression
    WHERE suppression.workspace_id = lower(btrim(NEW.workspace_external_id));

    IF active_generation IS NULL THEN
        RETURN NEW;
    END IF;
    should_suppress := suppression_state = 'active';
    IF suppression_state = 'cleared' THEN
        IF TG_OP = 'INSERT' THEN
            should_suppress := TRUE;
        ELSE
            should_suppress := OLD.workspace_suppression_generation = active_generation
                AND NEW.workspace_suppression_generation IS NOT NULL;
        END IF;
    END IF;

    IF should_suppress THEN
        NEW.workspace_suppression_generation := active_generation;
        NEW.workspace_suppression_previous_status := COALESCE(
            NEW.workspace_suppression_previous_status,
            NEW.status
        );
        IF NEW.status <> 'quarantined' THEN
            NEW.status := 'quarantined';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS supply_identities_workspace_suppression_guard ON supply_identities;
CREATE TRIGGER supply_identities_workspace_suppression_guard
BEFORE INSERT OR UPDATE OF status, workspace_external_id ON supply_identities
FOR EACH ROW EXECUTE FUNCTION enforce_workspace_identity_suppression();

CREATE OR REPLACE FUNCTION enforce_workspace_unit_suppression()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    active_generation BIGINT;
    suppression_state TEXT;
    should_suppress BOOLEAN := FALSE;
BEGIN
    SELECT suppression.generation, suppression.state
    INTO active_generation, suppression_state
    FROM supply_identities identity
    JOIN workspace_supply_suppressions suppression
      ON suppression.workspace_id = lower(btrim(identity.workspace_external_id))
    WHERE identity.id = NEW.identity_id;

    IF active_generation IS NULL THEN
        RETURN NEW;
    END IF;

    should_suppress := suppression_state = 'active';
    IF suppression_state = 'cleared' THEN
        IF TG_OP = 'INSERT' THEN
            should_suppress := TRUE;
        ELSE
            should_suppress := OLD.workspace_suppression_generation = active_generation
                AND NEW.workspace_suppression_generation IS NOT NULL;
        END IF;
    END IF;

    IF should_suppress
       AND TG_OP = 'UPDATE'
       AND NEW.status IN ('reserved', 'delivered')
       AND OLD.status IS DISTINCT FROM NEW.status THEN
        RAISE EXCEPTION 'workspace supply is suppressed'
            USING ERRCODE = '55000';
    END IF;

    IF should_suppress AND NEW.status IN ('verifying', 'ready', 'reserved', 'quarantined') THEN
        NEW.workspace_suppression_generation := active_generation;
        NEW.workspace_suppression_previous_status := COALESCE(
            NEW.workspace_suppression_previous_status,
            NEW.status
        );
        NEW.status := 'quarantined';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS supply_units_workspace_suppression_guard ON supply_units;
CREATE TRIGGER supply_units_workspace_suppression_guard
BEFORE INSERT OR UPDATE OF status, identity_id ON supply_units
FOR EACH ROW EXECUTE FUNCTION enforce_workspace_unit_suppression();
