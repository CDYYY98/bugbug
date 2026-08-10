-- Freeze the customer-visible product label used by downstream Hub imports.
-- This keeps retries idempotent even if an administrator later renames a product.

ALTER TABLE customer_pickup_takes
    ADD COLUMN IF NOT EXISTS product_name_snapshot TEXT NOT NULL DEFAULT '';
