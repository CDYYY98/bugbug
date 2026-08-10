-- 027: retire units for email-less identities; clear health rows; keep (ws,email) health UQ usable after re-upload.

UPDATE supply_units AS unit
SET status = 'retired',
    updated_at = NOW()
FROM supply_identities AS identity
WHERE unit.identity_id = identity.id
  AND identity.status = 'retired'
  AND unit.status <> 'retired';

DELETE FROM supply_account_health AS health
USING supply_identities AS identity
WHERE health.identity_id = identity.id
  AND identity.status = 'retired';
