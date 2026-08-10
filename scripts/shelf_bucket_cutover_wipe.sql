-- Destructive cutover helper: wipe legacy customer identity and open commerce state.
-- Run ONLY after a verified database backup. Intended for ops (psql), not auto-apply.

-- BEGIN;
-- DELETE FROM customer_email_otps;
-- DELETE FROM customer_sessions;
-- DELETE FROM customer_api_credentials;
-- DELETE FROM customer_wallet_ledger;
-- DELETE FROM customer_wallet_holds;
-- DELETE FROM customer_pickup_takes;
-- DELETE FROM customer_pickup_orders WHERE state NOT IN ('completed');
-- DELETE FROM customer_users;
-- DELETE FROM customer_wallets;
-- DELETE FROM customer_organizations
--   WHERE id NOT IN (SELECT DISTINCT organization_id FROM customer_users);
-- COMMIT;

SELECT 'shelf_bucket_cutover_wipe_template_ready' AS status;
