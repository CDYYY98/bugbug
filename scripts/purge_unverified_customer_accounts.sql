-- Purge legacy customer accounts that never bound a real email.
-- Keep only email-verified accounts (OTP registration path).

BEGIN;

CREATE TEMP TABLE doomed_orgs ON COMMIT DROP AS
SELECT DISTINCT organization_id AS id
FROM customer_users
WHERE email_verified_at IS NULL
   OR email_normalized LIKE '%@customer.invalid';

CREATE TEMP TABLE doomed_users ON COMMIT DROP AS
SELECT id
FROM customer_users
WHERE organization_id IN (SELECT id FROM doomed_orgs);

-- Child rows first.
DELETE FROM customer_delivery_warranty_repairs
WHERE warranty_id IN (
  SELECT id FROM customer_delivery_warranties
  WHERE organization_id IN (SELECT id FROM doomed_orgs)
);

DELETE FROM supply_account_propagations
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_delivery_warranties
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_auto_replenish_runs
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_auto_replenish_settings
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_hub_connections
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_api_credentials
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_pickup_takes
WHERE user_id IN (SELECT id FROM doomed_users)
   OR pickup_order_id IN (
     SELECT id FROM customer_pickup_orders
     WHERE organization_id IN (SELECT id FROM doomed_orgs)
   );

UPDATE customer_wallet_ledger
SET pickup_order_id = NULL
WHERE pickup_order_id IN (
  SELECT id FROM customer_pickup_orders
  WHERE organization_id IN (SELECT id FROM doomed_orgs)
);

UPDATE customer_wallet_ledger
SET redeem_code_id = NULL
WHERE redeem_code_id IN (
  SELECT id FROM customer_redeem_codes
  WHERE redeemed_by_organization_id IN (SELECT id FROM doomed_orgs)
     OR redeemed_by_user_id IN (SELECT id FROM doomed_users)
);

DELETE FROM customer_redeem_codes
WHERE redeemed_by_organization_id IN (SELECT id FROM doomed_orgs)
   OR redeemed_by_user_id IN (SELECT id FROM doomed_users);

DELETE FROM customer_pickup_orders
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_wallet_holds
WHERE wallet_id IN (
  SELECT id FROM customer_wallets
  WHERE organization_id IN (SELECT id FROM doomed_orgs)
);

DELETE FROM customer_wallet_ledger
WHERE wallet_id IN (
  SELECT id FROM customer_wallets
  WHERE organization_id IN (SELECT id FROM doomed_orgs)
);

DELETE FROM customer_wallets
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_sessions
WHERE user_id IN (SELECT id FROM doomed_users);

DELETE FROM admin_finance_approvals
WHERE organization_id IN (SELECT id FROM doomed_orgs);

DELETE FROM customer_users
WHERE id IN (SELECT id FROM doomed_users);

DELETE FROM customer_organizations
WHERE id IN (SELECT id FROM doomed_orgs);

-- Give the verified QQ account the preferred username after legacy collision is gone.
UPDATE customer_users
SET login_normalized = '35844493',
    display_name = '35844493',
    updated_at = NOW()
WHERE email_normalized = '35844493@qq.com'
  AND login_normalized = 'l35844493'
  AND NOT EXISTS (
    SELECT 1 FROM customer_users WHERE login_normalized = '35844493'
  );

COMMIT;
