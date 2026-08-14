-- Sub2 import scheduling rank. Lower number is scheduled first.
-- Independent from account_concurrency; CPA connections keep the default 0.

ALTER TABLE customer_hub_connections
    ADD COLUMN IF NOT EXISTS account_priority INTEGER NOT NULL DEFAULT 0
        CHECK (account_priority >= 0 AND account_priority <= 1000);
