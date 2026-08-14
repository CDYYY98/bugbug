-- Dedicated Sub2 watermark monitor group, separate from customer business group_ids.

ALTER TABLE customer_hub_connections
    ADD COLUMN IF NOT EXISTS monitor_group_id INTEGER NULL,
    ADD COLUMN IF NOT EXISTS monitor_group_name TEXT NOT NULL DEFAULT '';
