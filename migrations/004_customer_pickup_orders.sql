-- Transactional, customer-scoped pickup orders for owned capacity artifacts.
-- No provider credentials or upstream identities are represented here.

CREATE TABLE customer_pickup_orders (
    id UUID PRIMARY KEY,
    public_id TEXT NOT NULL UNIQUE,
    organization_id UUID NOT NULL REFERENCES customer_organizations(id),
    product_id UUID NOT NULL REFERENCES customer_products(id),
    quantity INTEGER NOT NULL CHECK (quantity > 0 AND quantity <= 100),
    unit_price_fen BIGINT NOT NULL CHECK (unit_price_fen >= 0),
    quoted_total_fen BIGINT NOT NULL CHECK (quoted_total_fen >= 0),
    state TEXT NOT NULL CHECK (state IN ('waiting_inventory', 'ready', 'completed', 'cancelled', 'uncertain')),
    delivery_batch_id UUID NULL REFERENCES supply_delivery_batches(id),
    hold_id UUID NULL REFERENCES customer_wallet_holds(id),
    idempotency_key_sha256 TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    completed_at TIMESTAMPTZ NULL,
    UNIQUE (organization_id, idempotency_key_sha256)
);
CREATE INDEX customer_pickup_orders_organization_idx
    ON customer_pickup_orders (organization_id, created_at DESC);

CREATE TABLE customer_wallet_ledger (
    id UUID PRIMARY KEY,
    wallet_id UUID NOT NULL REFERENCES customer_wallets(id),
    pickup_order_id UUID NULL REFERENCES customer_pickup_orders(id),
    kind TEXT NOT NULL CHECK (kind IN ('hold', 'capture', 'release', 'adjustment')),
    amount_fen BIGINT NOT NULL CHECK (amount_fen <> 0),
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX customer_wallet_ledger_wallet_idx ON customer_wallet_ledger (wallet_id, created_at DESC);

CREATE TABLE customer_pickup_takes (
    id UUID PRIMARY KEY,
    pickup_order_id UUID NOT NULL UNIQUE REFERENCES customer_pickup_orders(id),
    user_id UUID NOT NULL REFERENCES customer_users(id),
    taken_at TIMESTAMPTZ NOT NULL
);
