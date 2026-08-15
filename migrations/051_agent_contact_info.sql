-- Organization-published contact text shown to downlines as 上游联系方式.
-- Unstructured TEXT: no phone/email/URL format. Application also caps length.
-- Constant DEFAULT is metadata-only on PostgreSQL 11+ (no table rewrite).

ALTER TABLE customer_organizations
    ADD COLUMN IF NOT EXISTS contact_info TEXT NOT NULL DEFAULT '';

ALTER TABLE customer_organizations
    DROP CONSTRAINT IF EXISTS customer_organizations_contact_info_len;
ALTER TABLE customer_organizations
    ADD CONSTRAINT customer_organizations_contact_info_len
    CHECK (char_length(contact_info) <= 2000);
