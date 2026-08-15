-- Stable, organization-scoped ordering for customer order history pagination.
-- The wallet row is the existing per-organization serialization point.

ALTER TABLE customer_wallets
    ADD COLUMN IF NOT EXISTS last_order_sequence BIGINT NOT NULL DEFAULT 0;

ALTER TABLE customer_pickup_orders
    ADD COLUMN IF NOT EXISTS order_sequence BIGINT;

WITH ranked_orders AS (
    SELECT id,
           ROW_NUMBER() OVER (
               PARTITION BY organization_id
               ORDER BY created_at ASC, public_id ASC
           ) AS order_sequence
    FROM customer_pickup_orders
)
UPDATE customer_pickup_orders pickup
SET order_sequence = ranked.order_sequence
FROM ranked_orders ranked
WHERE pickup.id = ranked.id;

UPDATE customer_wallets wallet
SET last_order_sequence = COALESCE((
    SELECT MAX(pickup.order_sequence)
    FROM customer_pickup_orders pickup
    WHERE pickup.organization_id = wallet.organization_id
), 0);

ALTER TABLE customer_pickup_orders
    ALTER COLUMN order_sequence SET NOT NULL;

ALTER TABLE customer_pickup_orders
    DROP CONSTRAINT IF EXISTS customer_pickup_orders_sequence_positive;
ALTER TABLE customer_pickup_orders
    ADD CONSTRAINT customer_pickup_orders_sequence_positive
    CHECK (order_sequence > 0);

CREATE UNIQUE INDEX IF NOT EXISTS customer_pickup_orders_org_sequence_uq
    ON customer_pickup_orders (organization_id, order_sequence);

CREATE OR REPLACE FUNCTION customer_pickup_orders_assign_sequence()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    assigned_sequence BIGINT;
BEGIN
    UPDATE customer_wallets
    SET last_order_sequence = last_order_sequence + 1
    WHERE organization_id = NEW.organization_id
    RETURNING last_order_sequence INTO assigned_sequence;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'customer wallet missing for pickup order organization'
            USING ERRCODE = '23503';
    END IF;

    NEW.order_sequence := assigned_sequence;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS customer_pickup_orders_assign_sequence_trg
    ON customer_pickup_orders;
CREATE TRIGGER customer_pickup_orders_assign_sequence_trg
BEFORE INSERT ON customer_pickup_orders
FOR EACH ROW
EXECUTE FUNCTION customer_pickup_orders_assign_sequence();
