-- Bind every Admin API credential to the operator identity it represents.
-- Existing credentials keep working after their creator is present as an
-- enabled operator; created_by remains immutable audit metadata.

ALTER TABLE admin_api_credentials
    ADD COLUMN IF NOT EXISTS operator_username TEXT NULL;

UPDATE admin_api_credentials
SET operator_username = lower(btrim(created_by))
WHERE operator_username IS NULL OR btrim(operator_username) = '';

ALTER TABLE admin_api_credentials
    ALTER COLUMN operator_username SET NOT NULL;

CREATE INDEX IF NOT EXISTS admin_api_credentials_operator_active_idx
    ON admin_api_credentials (operator_username, expires_at DESC)
    WHERE revoked_at IS NULL;
