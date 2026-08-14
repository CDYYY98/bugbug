-- Human-readable organization uid, site-admin / cross-topup flags,
-- unique production tree root, and relaxed top-agent shape.

CREATE SEQUENCE IF NOT EXISTS customer_organization_uid_seq START WITH 1001 INCREMENT BY 1;

ALTER TABLE customer_organizations
    ADD COLUMN IF NOT EXISTS uid BIGINT,
    ADD COLUMN IF NOT EXISTS is_site_admin BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS allow_cross_topup BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE customer_organizations
    ALTER COLUMN uid SET DEFAULT nextval('customer_organization_uid_seq');

-- Relax before reparent: top agents may hang under the unique root.
ALTER TABLE customer_organizations
    DROP CONSTRAINT IF EXISTS customer_organizations_top_agent_shape;
ALTER TABLE customer_organizations
    ADD CONSTRAINT customer_organizations_top_agent_shape CHECK (
        NOT is_top_agent OR rate = 1.0
    );

DO $$
DECLARE
    anchor_id UUID;
    next_uid BIGINT;
    rec RECORD;
BEGIN
    SELECT org.id
    INTO anchor_id
    FROM customer_organizations org
    JOIN customer_users usr ON usr.organization_id = org.id
    WHERE usr.email_normalized = '35844493@qq.com'
       OR usr.login_normalized = '35844493'
    ORDER BY usr.created_at, usr.id
    LIMIT 1;

    IF anchor_id IS NOT NULL THEN
        UPDATE customer_organizations
        SET uid = 1001,
            is_site_admin = TRUE,
            allow_cross_topup = TRUE,
            is_top_agent = TRUE,
            rate = 1.0,
            parent_organization_id = NULL,
            updated_at = now()
        WHERE id = anchor_id;

        next_uid := 1002;
        FOR rec IN
            SELECT id
            FROM customer_organizations
            WHERE id <> anchor_id
            ORDER BY created_at, id
        LOOP
            UPDATE customer_organizations SET uid = next_uid WHERE id = rec.id;
            next_uid := next_uid + 1;
        END LOOP;

        UPDATE customer_organizations
        SET parent_organization_id = anchor_id,
            updated_at = now()
        WHERE parent_organization_id IS NULL
          AND id <> anchor_id;

        PERFORM setval('customer_organization_uid_seq', GREATEST(next_uid - 1, 1001), true);
    ELSE
        next_uid := 1001;
        FOR rec IN
            SELECT id
            FROM customer_organizations
            ORDER BY created_at, id
        LOOP
            UPDATE customer_organizations SET uid = next_uid WHERE id = rec.id;
            next_uid := next_uid + 1;
        END LOOP;
        IF next_uid > 1001 THEN
            PERFORM setval('customer_organization_uid_seq', next_uid - 1, true);
        END IF;
    END IF;
END $$;

UPDATE customer_organizations
SET uid = nextval('customer_organization_uid_seq')
WHERE uid IS NULL;

ALTER TABLE customer_organizations
    ALTER COLUMN uid SET NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS customer_organizations_uid_uidx
    ON customer_organizations (uid);

CREATE UNIQUE INDEX IF NOT EXISTS customer_organizations_site_admin_uidx
    ON customer_organizations (is_site_admin)
    WHERE is_site_admin;

ALTER TABLE customer_organizations
    DROP CONSTRAINT IF EXISTS customer_organizations_site_admin_shape;
ALTER TABLE customer_organizations
    ADD CONSTRAINT customer_organizations_site_admin_shape CHECK (
        NOT is_site_admin OR (
            rate = 1.0
            AND parent_organization_id IS NULL
            AND is_top_agent
        )
    );
