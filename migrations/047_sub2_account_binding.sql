-- Persist the stable numeric Sub2 account ID separately from display names.
-- external_reference remains the human-readable Sub2 name (or CPA filename).

ALTER TABLE supply_adapter_operations
    ADD COLUMN IF NOT EXISTS hub_sub2_account_id BIGINT NULL;

ALTER TABLE supply_adapter_operations
    DROP CONSTRAINT IF EXISTS supply_adapter_operations_hub_sub2_account_id_check;
ALTER TABLE supply_adapter_operations
    ADD CONSTRAINT supply_adapter_operations_hub_sub2_account_id_check
    CHECK (hub_sub2_account_id IS NULL OR hub_sub2_account_id > 0);

CREATE INDEX IF NOT EXISTS supply_adapter_operations_hub_sub2_account_idx
    ON supply_adapter_operations (hub_id, hub_sub2_account_id)
    WHERE operation = 'import' AND hub_sub2_account_id IS NOT NULL;

-- Some reconciled historical rows already stored the numeric ID in the legacy
-- text field. Backfill only values that are unambiguously positive integers.
UPDATE supply_adapter_operations operation
SET hub_sub2_account_id = operation.external_reference::BIGINT
FROM customer_hub_connections hub
WHERE hub.id = operation.hub_id
  AND hub.hub_type = 'sub2api'
  AND operation.operation = 'import'
  AND operation.state = 'succeeded'
  AND operation.hub_sub2_account_id IS NULL
  AND operation.external_reference ~ '^[1-9][0-9]*$';

-- Seed existing warranties from the latest trustworthy numeric operation
-- binding. DISTINCT ON avoids nondeterministic UPDATE ... FROM matches when a
-- delivery item has more than one historical successful import operation.
WITH latest_binding AS (
    SELECT DISTINCT ON (operation.delivery_item_id, operation.hub_id)
           operation.delivery_item_id,
           operation.hub_id,
           operation.hub_sub2_account_id,
           operation.updated_at
    FROM supply_adapter_operations operation
    JOIN customer_hub_connections hub ON hub.id = operation.hub_id
    WHERE operation.operation = 'import'
      AND operation.state = 'succeeded'
      AND operation.hub_sub2_account_id IS NOT NULL
      AND hub.hub_type = 'sub2api'
    ORDER BY operation.delivery_item_id, operation.hub_id,
             operation.updated_at DESC, operation.id DESC
)
UPDATE customer_delivery_warranties warranty
SET hub_account_id = binding.hub_sub2_account_id::TEXT,
    updated_at = GREATEST(warranty.updated_at, binding.updated_at),
    version = warranty.version + 1
FROM latest_binding binding
WHERE warranty.delivery_item_id = binding.delivery_item_id
  AND warranty.hub_id = binding.hub_id
  AND warranty.hub_account_id IS DISTINCT FROM binding.hub_sub2_account_id::TEXT;

-- A permanent identity conflict is operationally different from an exhausted
-- retry. Keep it visible and terminal until an operator resolves the binding.
ALTER TABLE customer_hub_credential_repush
    ADD COLUMN IF NOT EXISTS not_found_confirmations SMALLINT NOT NULL DEFAULT 0;
ALTER TABLE customer_hub_credential_repush
    ADD COLUMN IF NOT EXISTS manual_requested BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE customer_hub_credential_repush
    DROP CONSTRAINT IF EXISTS customer_hub_credential_repush_not_found_confirmations_check;
ALTER TABLE customer_hub_credential_repush
    ADD CONSTRAINT customer_hub_credential_repush_not_found_confirmations_check
    CHECK (not_found_confirmations BETWEEN 0 AND 2);

ALTER TABLE customer_hub_credential_repush
    DROP CONSTRAINT IF EXISTS customer_hub_credential_repush_state_check;
ALTER TABLE customer_hub_credential_repush
    ADD CONSTRAINT customer_hub_credential_repush_state_check
    CHECK (state IN (
        'queued', 'applying', 'succeeded', 'retryable', 'failed',
        'skipped', 'deferred', 'manual_review'
    ));
