-- Arrival email tracking for partial/completed pickup waves.

ALTER TABLE customer_pickup_takes
    ADD COLUMN IF NOT EXISTS arrival_email_sent_at TIMESTAMPTZ NULL;

CREATE INDEX IF NOT EXISTS customer_pickup_takes_arrival_mail_idx
    ON customer_pickup_takes (taken_at)
    WHERE arrival_email_sent_at IS NULL;
