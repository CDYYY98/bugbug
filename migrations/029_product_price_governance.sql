-- Optimistic-lock version for governed customer product price changes.

ALTER TABLE customer_products
    ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1;

ALTER TABLE customer_products
    DROP CONSTRAINT IF EXISTS customer_products_version_positive;
ALTER TABLE customer_products
    ADD CONSTRAINT customer_products_version_positive CHECK (version > 0);
