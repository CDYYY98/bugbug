-- 026: supply identity = (workspace, email); workspace TTL anchors; health uniqueness.
-- Authority: docs/knowledge/supply-identity-ttl/

CREATE TABLE IF NOT EXISTS supply_workspace_ttl_anchors (
    workspace_external_id TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL,
    source_batch_id UUID NULL REFERENCES supply_upload_batches(id),
    source_product_code TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

ALTER TABLE supply_upload_items
    ADD COLUMN IF NOT EXISTS ttl_inherited BOOLEAN NOT NULL DEFAULT false;

-- Retire identities that cannot be keyed by email (no automatic expansion).
UPDATE supply_identities
SET status = 'retired',
    updated_at = NOW()
WHERE workspace_external_id IS NOT NULL
  AND (canonical_email_normalized IS NULL OR BTRIM(canonical_email_normalized) = '')
  AND status <> 'retired';

-- Rewrite provider subject to composite key before dropping workspace-global uniqueness.
UPDATE supply_identities
SET provider_subject_id = workspace_external_id || ':' || canonical_email_normalized,
    provider_account_id = workspace_external_id || ':' || canonical_email_normalized,
    updated_at = NOW()
WHERE workspace_external_id IS NOT NULL
  AND canonical_email_normalized IS NOT NULL
  AND BTRIM(canonical_email_normalized) <> ''
  AND status <> 'retired';

-- Point credential revisions at person-scoped Redis secret_ref (Redis dual-read covers legacy).
UPDATE supply_credential_revisions AS revision
SET secret_ref = 'redis:sub2:workspace:' || identity.workspace_external_id || ':email:' || identity.canonical_email_normalized
FROM supply_identities AS identity
WHERE revision.identity_id = identity.id
  AND identity.workspace_external_id IS NOT NULL
  AND identity.canonical_email_normalized IS NOT NULL
  AND BTRIM(identity.canonical_email_normalized) <> ''
  AND revision.secret_ref = 'redis:sub2:workspace:' || identity.workspace_external_id;

-- Backfill TTL anchors from earliest non-retired unit clock per workspace.
INSERT INTO supply_workspace_ttl_anchors (
    workspace_external_id, expires_at, source_batch_id, source_product_code, created_at, updated_at
)
SELECT DISTINCT ON (identity.workspace_external_id)
    identity.workspace_external_id,
    unit.expires_at,
    NULL,
    COALESCE(unit.capability_code, ''),
    NOW(),
    NOW()
FROM supply_units AS unit
JOIN supply_identities AS identity ON identity.id = unit.identity_id
WHERE identity.workspace_external_id IS NOT NULL
  AND BTRIM(identity.workspace_external_id) <> ''
  AND unit.status <> 'retired'
ORDER BY identity.workspace_external_id, unit.expires_at ASC, unit.created_at ASC
ON CONFLICT (workspace_external_id) DO NOTHING;

DROP INDEX IF EXISTS supply_identities_workspace_global_uq;

CREATE UNIQUE INDEX IF NOT EXISTS supply_identities_workspace_email_uq
    ON supply_identities (workspace_external_id, canonical_email_normalized)
    WHERE workspace_external_id IS NOT NULL
      AND canonical_email_normalized IS NOT NULL
      AND status <> 'retired';

-- Health: one row per person, not per workspace.
ALTER TABLE supply_account_health
    DROP CONSTRAINT IF EXISTS supply_account_health_workspace_external_id_key;

CREATE UNIQUE INDEX IF NOT EXISTS supply_account_health_workspace_email_uq
    ON supply_account_health (workspace_external_id, email_normalized);
