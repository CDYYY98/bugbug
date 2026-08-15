-- Migration 054: customer-safe Hub capacity and traffic aggregates.
--
-- These are aggregates only: do not retain Hub URLs, monitor group IDs,
-- account identifiers, raw account expiry records, raw errors, credentials,
-- or OAuth quota/balance data in this table.

ALTER TABLE customer_hub_status_latest
    ADD COLUMN IF NOT EXISTS expired_accounts BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS expiry_override_accounts BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS non_normal_accounts BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS temporarily_unavailable_accounts BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS unknown_expiry_accounts BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS expiring_within_24_hours BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS coverage_until_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS coverage_watermark INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS coverage_horizon_open_ended BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS coverage_horizon_unknown BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS coverage_below_watermark BOOLEAN NOT NULL DEFAULT FALSE,
    -- usage_checked_at is an internal request-throttle timestamp. It can move
    -- forward after an unsuccessful request without erasing the last good
    -- aggregate below.
    ADD COLUMN IF NOT EXISTS usage_checked_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS usage_observed_at TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS usage_window_start TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS usage_window_end TIMESTAMPTZ NULL,
    ADD COLUMN IF NOT EXISTS usage_request_count BIGINT NULL,
    ADD COLUMN IF NOT EXISTS usage_token_consumed BIGINT NULL;

ALTER TABLE customer_hub_status_latest
    DROP CONSTRAINT IF EXISTS customer_hub_status_latest_breakdown_nonnegative_check;
ALTER TABLE customer_hub_status_latest
    ADD CONSTRAINT customer_hub_status_latest_breakdown_nonnegative_check
    CHECK (
        expired_accounts >= 0
        AND expiry_override_accounts >= 0
        AND non_normal_accounts >= 0
        AND temporarily_unavailable_accounts >= 0
        AND unknown_expiry_accounts >= 0
        AND expiring_within_24_hours >= 0
        AND coverage_watermark >= 0
        AND (usage_request_count IS NULL OR usage_request_count >= 0)
        AND (usage_token_consumed IS NULL OR usage_token_consumed >= 0)
    );

-- A precise date and an open/unknown horizon are mutually exclusive. Keep a
-- null date for those cases so the UI cannot present a false finite promise.
ALTER TABLE customer_hub_status_latest
    DROP CONSTRAINT IF EXISTS customer_hub_status_latest_coverage_horizon_check;
ALTER TABLE customer_hub_status_latest
    ADD CONSTRAINT customer_hub_status_latest_coverage_horizon_check
    CHECK (
        coverage_until_at IS NULL
        OR (
            coverage_horizon_open_ended = FALSE
            AND coverage_horizon_unknown = FALSE
        )
    );

-- The rolling usage values are all-or-nothing. A failed usage refresh keeps
-- the last complete aggregate and advances only usage_checked_at.
ALTER TABLE customer_hub_status_latest
    DROP CONSTRAINT IF EXISTS customer_hub_status_latest_usage_window_check;
ALTER TABLE customer_hub_status_latest
    ADD CONSTRAINT customer_hub_status_latest_usage_window_check
    CHECK (
        (
            usage_observed_at IS NULL
            AND usage_window_start IS NULL
            AND usage_window_end IS NULL
            AND usage_request_count IS NULL
            AND usage_token_consumed IS NULL
        )
        OR (
            usage_observed_at IS NOT NULL
            AND usage_window_start IS NOT NULL
            AND usage_window_end IS NOT NULL
            AND usage_window_end > usage_window_start
            AND usage_request_count IS NOT NULL
            AND usage_token_consumed IS NOT NULL
        )
    );
