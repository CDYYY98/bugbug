-- Widen hub workspace probe states to pending|probing|alive|killed.

ALTER TABLE hub_workspace_kill DROP CONSTRAINT IF EXISTS hub_workspace_kill_state_check;
ALTER TABLE hub_workspace_kill
    ADD CONSTRAINT hub_workspace_kill_state_check
    CHECK (state IN ('pending', 'probing', 'alive', 'killed'));

UPDATE hub_workspace_kill
SET state = 'pending'
WHERE state = 'alive' AND last_probed_at IS NULL;
