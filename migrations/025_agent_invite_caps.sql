-- Platform invite redemption caps + admin top-agent ops support.

ALTER TABLE agent_platform_invite_codes
    ADD COLUMN IF NOT EXISTS max_redemptions INTEGER NOT NULL DEFAULT 1
        CHECK (max_redemptions > 0),
    ADD COLUMN IF NOT EXISTS redemption_count INTEGER NOT NULL DEFAULT 0
        CHECK (redemption_count >= 0);

ALTER TABLE agent_platform_invite_codes
    DROP CONSTRAINT IF EXISTS agent_platform_invite_redemption_cap;
ALTER TABLE agent_platform_invite_codes
    ADD CONSTRAINT agent_platform_invite_redemption_cap
    CHECK (redemption_count <= max_redemptions);
