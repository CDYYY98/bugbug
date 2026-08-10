-- Explicit token audience prevents a supplier credential from being reused on
-- the full admin API (and prevents an admin automation key from being exposed
-- to supplier clients). Existing keys preserve their historical admin access.

ALTER TABLE admin_api_credentials
    ADD COLUMN IF NOT EXISTS scope TEXT NOT NULL DEFAULT 'admin';

ALTER TABLE admin_api_credentials
    ALTER COLUMN scope SET DEFAULT 'admin';

UPDATE admin_api_credentials
SET scope = 'admin'
WHERE scope IS NULL OR btrim(scope) = '';

ALTER TABLE admin_api_credentials
    ALTER COLUMN scope SET NOT NULL;

ALTER TABLE admin_api_credentials
    DROP CONSTRAINT IF EXISTS admin_api_credentials_scope_check;
ALTER TABLE admin_api_credentials
    ADD CONSTRAINT admin_api_credentials_scope_check
    CHECK (scope IN ('admin', 'supplier'));

ALTER TABLE admin_api_credentials
    DROP CONSTRAINT IF EXISTS admin_api_credentials_supplier_role_check;
ALTER TABLE admin_api_credentials
    ADD CONSTRAINT admin_api_credentials_supplier_role_check
    CHECK (scope <> 'supplier' OR role IN ('viewer', 'operator'));

CREATE INDEX IF NOT EXISTS admin_api_credentials_scope_active_idx
    ON admin_api_credentials (scope, expires_at DESC)
    WHERE revoked_at IS NULL;
