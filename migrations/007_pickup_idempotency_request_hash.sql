-- Payload-aware idempotency for customer pickup order creation.
-- Same organization + Idempotency-Key + different product/quantity must conflict.

ALTER TABLE customer_pickup_orders
    ADD COLUMN IF NOT EXISTS request_hash_sha256 TEXT NOT NULL DEFAULT '';
