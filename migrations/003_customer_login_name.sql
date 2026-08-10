-- Keep legacy email logins while introducing a user-chosen account identifier.
-- Public registration never needs to expose or collect an email address.

ALTER TABLE customer_users
    ADD COLUMN login_normalized TEXT;

UPDATE customer_users
SET login_normalized = email_normalized
WHERE login_normalized IS NULL;

ALTER TABLE customer_users
    ALTER COLUMN login_normalized SET NOT NULL;

CREATE UNIQUE INDEX customer_users_login_normalized_uq
    ON customer_users (login_normalized);
