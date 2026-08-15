-- Organization-published announcement shown to downlines as 上级公告.
-- Unstructured TEXT: no format. Application also caps length.
-- Constant DEFAULT is metadata-only on PostgreSQL 11+ (no table rewrite).

ALTER TABLE customer_organizations
    ADD COLUMN IF NOT EXISTS announcement TEXT NOT NULL DEFAULT '';

ALTER TABLE customer_organizations
    DROP CONSTRAINT IF EXISTS customer_organizations_announcement_len;
ALTER TABLE customer_organizations
    ADD CONSTRAINT customer_organizations_announcement_len
    CHECK (char_length(announcement) <= 2000);
