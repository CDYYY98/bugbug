-- Site admin may grant site-wide aftercare order lookup to specific UIDs.
-- is_site_admin always has lookup; is_top_agent does not.

ALTER TABLE customer_organizations
    ADD COLUMN IF NOT EXISTS allow_order_lookup BOOLEAN NOT NULL DEFAULT FALSE;
