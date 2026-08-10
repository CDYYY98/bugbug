-- Complete manual pickup settlement fields for owned capacity delivery.

ALTER TABLE customer_pickup_orders
    ADD COLUMN IF NOT EXISTS charged_fen BIGINT NOT NULL DEFAULT 0 CHECK (charged_fen >= 0),
    ADD COLUMN IF NOT EXISTS released_fen BIGINT NOT NULL DEFAULT 0 CHECK (released_fen >= 0),
    ADD COLUMN IF NOT EXISTS artifact_version INTEGER NOT NULL DEFAULT 0 CHECK (artifact_version >= 0);

ALTER TABLE customer_pickup_takes
    ADD COLUMN IF NOT EXISTS artifact_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN IF NOT EXISTS charged_fen BIGINT NOT NULL DEFAULT 0 CHECK (charged_fen >= 0),
    ADD COLUMN IF NOT EXISTS released_fen BIGINT NOT NULL DEFAULT 0 CHECK (released_fen >= 0),
    ADD COLUMN IF NOT EXISTS content_sha256 TEXT NOT NULL DEFAULT '';

ALTER TABLE customer_wallet_ledger
    ADD COLUMN IF NOT EXISTS note TEXT NOT NULL DEFAULT '';
