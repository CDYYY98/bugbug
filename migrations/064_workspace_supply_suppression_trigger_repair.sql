-- Forward repair for databases that recorded migration 062 before the
-- cleared-tombstone guards were finalized. Applied migration files are never
-- replayed, so keep the final trigger definitions in a new migration.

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
