-- Operator-attributed Sub2 uploads bridged into the transactional supply pool.
-- Credentials stay in the encrypted Redis store; PostgreSQL only retains a
-- secret reference and a one-way fingerprint.

CREATE UNIQUE INDEX IF NOT EXISTS supply_identities_workspace_global_uq
    ON supply_identities (workspace_external_id)
    WHERE workspace_external_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS supply_units_one_sellable_identity_uq
    ON supply_units (identity_id)
    WHERE status <> 'retired';

CREATE TABLE supply_upload_batches (
    id UUID PRIMARY KEY,
    public_id TEXT NOT NULL UNIQUE,
    operator_username TEXT NOT NULL CHECK (operator_username = lower(operator_username)),
    product_code TEXT NOT NULL REFERENCES customer_products(code),
    source_filename TEXT NOT NULL,
    source_sha256 TEXT NOT NULL CHECK (source_sha256 ~ '^[0-9a-f]{64}$'),
    service_expires_at TIMESTAMPTZ NOT NULL,
    total_count INTEGER NOT NULL DEFAULT 0 CHECK (total_count >= 0),
    inserted_count INTEGER NOT NULL DEFAULT 0 CHECK (inserted_count >= 0),
    updated_count INTEGER NOT NULL DEFAULT 0 CHECK (updated_count >= 0),
    duplicate_count INTEGER NOT NULL DEFAULT 0 CHECK (duplicate_count >= 0),
    rejected_count INTEGER NOT NULL DEFAULT 0 CHECK (rejected_count >= 0),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    CHECK (total_count = inserted_count + updated_count + duplicate_count + rejected_count)
);

CREATE INDEX supply_upload_batches_operator_created_idx
    ON supply_upload_batches (operator_username, created_at DESC);
CREATE INDEX supply_upload_batches_product_created_idx
    ON supply_upload_batches (product_code, created_at DESC);

CREATE TABLE supply_upload_items (
    id UUID PRIMARY KEY,
    batch_id UUID NOT NULL REFERENCES supply_upload_batches(id) ON DELETE CASCADE,
    item_index INTEGER NOT NULL CHECK (item_index > 0),
    workspace_id TEXT NULL,
    email_normalized TEXT NULL CHECK (email_normalized IS NULL OR email_normalized = lower(email_normalized)),
    identity_id UUID NULL REFERENCES supply_identities(id),
    supply_unit_id UUID NULL REFERENCES supply_units(id),
    status TEXT NOT NULL CHECK (status IN ('inserted', 'updated', 'duplicate', 'rejected')),
    reject_reason TEXT NULL,
    credential_fingerprint TEXT NULL CHECK (credential_fingerprint IS NULL OR credential_fingerprint ~ '^[0-9a-f]{64}$'),
    created_at TIMESTAMPTZ NOT NULL,
    UNIQUE (batch_id, item_index),
    CHECK (
        (status = 'rejected' AND reject_reason IS NOT NULL)
        OR (status <> 'rejected' AND workspace_id IS NOT NULL AND identity_id IS NOT NULL AND reject_reason IS NULL)
    )
);

CREATE INDEX supply_upload_items_workspace_idx
    ON supply_upload_items (workspace_id)
    WHERE workspace_id IS NOT NULL;
CREATE INDEX supply_upload_items_batch_status_idx
    ON supply_upload_items (batch_id, status, item_index);
