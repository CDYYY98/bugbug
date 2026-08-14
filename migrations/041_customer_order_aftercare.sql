-- Order-scoped, credential-free aftercare audit events.
-- source_key is deterministic so worker retries cannot double count.

ALTER TABLE customer_delivery_warranties
    ADD COLUMN IF NOT EXISTS lease_token UUID NULL;

ALTER TABLE customer_hub_credential_repush
    ADD COLUMN IF NOT EXISTS lease_token UUID NULL;

CREATE TABLE IF NOT EXISTS customer_pickup_order_aftercare_events (
    id UUID PRIMARY KEY,
    pickup_order_id UUID NOT NULL REFERENCES customer_pickup_orders(id) ON DELETE CASCADE,
    delivery_item_id UUID NULL REFERENCES supply_delivery_items(id) ON DELETE SET NULL,
    hub_id UUID NULL REFERENCES customer_hub_connections(id) ON DELETE SET NULL,
    event_kind TEXT NOT NULL CHECK (event_kind IN (
        '401_detected', 'reauth_succeeded', 'repush_succeeded'
    )),
    source_key TEXT NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL,
    detail_redacted JSONB NOT NULL DEFAULT '{}'::jsonb,
    UNIQUE (event_kind, source_key)
);

CREATE INDEX IF NOT EXISTS customer_pickup_order_aftercare_order_idx
    ON customer_pickup_order_aftercare_events (pickup_order_id, occurred_at, id);

CREATE INDEX IF NOT EXISTS customer_pickup_order_aftercare_item_idx
    ON customer_pickup_order_aftercare_events (delivery_item_id, event_kind)
    WHERE delivery_item_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS supply_adapter_operations_item_hub_idx
    ON supply_adapter_operations (delivery_item_id, hub_id, operation, created_at DESC);
