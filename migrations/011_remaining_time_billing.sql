-- Snapshot the full-price lifetime used for proportional remaining-time billing.
-- Existing products and orders keep the historical 60-minute commercial baseline.

ALTER TABLE customer_products
    ADD COLUMN IF NOT EXISTS billing_base_seconds INTEGER NOT NULL DEFAULT 3600
        CHECK (billing_base_seconds >= 60 AND billing_base_seconds <= 86400);

ALTER TABLE customer_pickup_orders
    ADD COLUMN IF NOT EXISTS billing_base_seconds INTEGER NOT NULL DEFAULT 3600
        CHECK (billing_base_seconds >= 60 AND billing_base_seconds <= 86400);
