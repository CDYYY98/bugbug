-- Per-product org-share allocation pool: row lease + dwell wave clock.
-- Keys use the full customer_products UUID. Session advisory locks are forbidden.

CREATE TABLE IF NOT EXISTS supply_product_allocation_leases (
    product_id UUID PRIMARY KEY REFERENCES customer_products(id) ON DELETE CASCADE,
    owner_id TEXT NOT NULL,
    lease_token UUID NOT NULL,
    lease_until TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS supply_product_allocation_leases_until_idx
    ON supply_product_allocation_leases (lease_until);

CREATE TABLE IF NOT EXISTS supply_product_allocation_waves (
    product_id UUID PRIMARY KEY REFERENCES customer_products(id) ON DELETE CASCADE,
    due_at TIMESTAMPTZ NULL,
    last_fired_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS supply_product_allocation_waves_due_idx
    ON supply_product_allocation_waves (due_at, product_id)
    WHERE due_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS customer_pickup_orders_unpinned_org_fulfill_idx
    ON customer_pickup_orders (
        product_id, organization_id, reservation_expires_at, created_at, public_id
    )
    WHERE expiry_bucket_start IS NULL
      AND state IN ('waiting_inventory', 'partial', 'ready')
      AND outstanding_quantity > 0;
