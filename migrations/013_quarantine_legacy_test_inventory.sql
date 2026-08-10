-- The former admin inventory seeder created placeholder identities such as
-- *@owned.invalid and marked them ready. They have no deliverable credential
-- and must never be counted as customer inventory.

UPDATE supply_units AS unit
SET status = 'quarantined',
    quality_snapshot = unit.quality_snapshot || jsonb_build_object(
        'inventory_class', 'legacy_test_seed',
        'deliverable', false,
        'quarantine_reason', 'placeholder inventory has no credential'
    ),
    updated_at = now(),
    version = unit.version + 1
FROM supply_identities AS identity
WHERE identity.id = unit.identity_id
  AND identity.provider_code = 'owned'
  AND unit.status = 'ready';
