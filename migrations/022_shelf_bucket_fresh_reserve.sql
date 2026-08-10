-- Shelf 10-minute expiry buckets, pinned workspace clocks, partial reservations,
-- email OTP auth, and fresh-first auto-replenish settings.

-- 1) Pin workspace service clock at first warehouse sighting.
ALTER TABLE supply_identities
    ADD COLUMN IF NOT EXISTS first_seen_at TIMESTAMPTZ;

UPDATE supply_identities
SET first_seen_at = created_at
WHERE first_seen_at IS NULL;

ALTER TABLE supply_identities
    ALTER COLUMN first_seen_at SET NOT NULL;

CREATE INDEX IF NOT EXISTS supply_identities_first_seen_idx
    ON supply_identities (first_seen_at, id);

-- Quarantine every legacy ready unit; only new-rule inventory is sellable.
UPDATE supply_units
SET status = 'quarantined',
    updated_at = NOW(),
    version = version + 1,
    quality_snapshot = COALESCE(quality_snapshot, '{}'::jsonb) || jsonb_build_object(
        'inventory_class', 'legacy_pre_shelf_rule',
        'quarantine_reason', 'shelf bucket commerce cutover'
    )
WHERE status = 'ready';

CREATE INDEX IF NOT EXISTS supply_units_shelf_ready_idx
    ON supply_units (capability_code, status, expires_at, id)
    WHERE status = 'ready';

-- 2) Pickup orders: partial fulfillment + source/priority + optional shelf bucket.
ALTER TABLE customer_pickup_orders
    DROP CONSTRAINT IF EXISTS customer_pickup_orders_state_check;

ALTER TABLE customer_pickup_orders
    ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'manual',
    ADD COLUMN IF NOT EXISTS priority_class INTEGER NOT NULL DEFAULT 2,
    ADD COLUMN IF NOT EXISTS expiry_bucket_start TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS delivered_quantity INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS outstanding_quantity INTEGER;

UPDATE customer_pickup_orders
SET outstanding_quantity = GREATEST(quantity - delivered_quantity, 0)
WHERE outstanding_quantity IS NULL;

ALTER TABLE customer_pickup_orders
    ALTER COLUMN outstanding_quantity SET NOT NULL;

ALTER TABLE customer_pickup_orders
    ADD CONSTRAINT customer_pickup_orders_state_check
        CHECK (state IN ('waiting_inventory', 'ready', 'partial', 'completed', 'cancelled', 'uncertain')),
    ADD CONSTRAINT customer_pickup_orders_source_check
        CHECK (source IN ('manual', 'auto_replenish')),
    ADD CONSTRAINT customer_pickup_orders_priority_check
        CHECK (priority_class IN (1, 2)),
    ADD CONSTRAINT customer_pickup_orders_qty_progress_check
        CHECK (delivered_quantity >= 0 AND outstanding_quantity >= 0
               AND delivered_quantity + outstanding_quantity <= quantity);

CREATE INDEX IF NOT EXISTS customer_pickup_orders_fulfill_queue_idx
    ON customer_pickup_orders (priority_class, product_id, created_at, id)
    WHERE state IN ('waiting_inventory', 'partial') AND outstanding_quantity > 0;

-- Allow multiple delivery waves per order (one take row per wave).
ALTER TABLE customer_pickup_takes
    DROP CONSTRAINT IF EXISTS customer_pickup_takes_pickup_order_id_key;

ALTER TABLE customer_pickup_takes
    ADD COLUMN IF NOT EXISTS wave_ordinal INTEGER NOT NULL DEFAULT 1;

CREATE UNIQUE INDEX IF NOT EXISTS customer_pickup_takes_order_wave_uq
    ON customer_pickup_takes (pickup_order_id, wave_ordinal);

-- 3) Email verification + OTP store.
ALTER TABLE customer_users
    ADD COLUMN IF NOT EXISTS email_verified_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS customer_email_otps (
    id UUID PRIMARY KEY,
    email_normalized TEXT NOT NULL CHECK (email_normalized = lower(email_normalized)),
    scene TEXT NOT NULL CHECK (scene IN ('register', 'reset')),
    code_sha256 TEXT NOT NULL CHECK (length(code_sha256) = 64),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 5 CHECK (max_attempts > 0),
    expires_at TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL,
    last_sent_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS customer_email_otps_active_idx
    ON customer_email_otps (email_normalized, scene, created_at DESC);

-- 4) Auto-replenish fresh-first window; schedule default 50 minutes.
ALTER TABLE customer_auto_replenish_settings
    ADD COLUMN IF NOT EXISTS prefer_fresh_queue BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS fresh_window_minutes INTEGER NOT NULL DEFAULT 20;

ALTER TABLE customer_auto_replenish_settings
    DROP CONSTRAINT IF EXISTS customer_auto_replenish_settings_fresh_window_check;
ALTER TABLE customer_auto_replenish_settings
    ADD CONSTRAINT customer_auto_replenish_settings_fresh_window_check
        CHECK (fresh_window_minutes >= 1 AND fresh_window_minutes <= 60);

UPDATE customer_auto_replenish_settings
SET schedule_interval_minutes = 50
WHERE schedule_interval_minutes = 60;
