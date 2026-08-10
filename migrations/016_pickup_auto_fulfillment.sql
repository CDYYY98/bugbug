-- Persist the customer actor and reservation deadline required by the
-- automatic FIFO pickup fulfillment worker.

ALTER TABLE customer_pickup_orders
    ADD COLUMN IF NOT EXISTS requested_by_user_id UUID NULL REFERENCES customer_users(id),
    ADD COLUMN IF NOT EXISTS reservation_expires_at TIMESTAMPTZ NULL;

-- Existing orders predate the actor snapshot. Every customer organization is
-- created with at least one user; prefer the oldest owner/operator record so
-- historical open orders can also be completed by the worker.
UPDATE customer_pickup_orders AS pickup
SET requested_by_user_id = (
    SELECT user_account.id
    FROM customer_users AS user_account
    WHERE user_account.organization_id = pickup.organization_id
    ORDER BY user_account.created_at, user_account.id
    LIMIT 1
)
WHERE pickup.requested_by_user_id IS NULL;

UPDATE customer_pickup_orders AS pickup
SET reservation_expires_at = COALESCE(hold.expires_at, pickup.created_at + INTERVAL '1 hour')
FROM customer_wallet_holds AS hold
WHERE hold.id = pickup.hold_id
  AND pickup.reservation_expires_at IS NULL;

UPDATE customer_pickup_orders
SET reservation_expires_at = created_at + INTERVAL '1 hour'
WHERE reservation_expires_at IS NULL;

ALTER TABLE customer_pickup_orders
    ALTER COLUMN requested_by_user_id SET NOT NULL,
    ALTER COLUMN reservation_expires_at SET NOT NULL;

CREATE INDEX IF NOT EXISTS customer_pickup_orders_auto_fulfillment_fifo_idx
    ON customer_pickup_orders (product_id, created_at, public_id)
    WHERE state IN ('waiting_inventory', 'ready');
