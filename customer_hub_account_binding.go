package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

func (repository *CustomerRepository) persistSub2AccountBinding(
	ctx context.Context,
	hubID, deliveryItemID string,
	accountID int64,
) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	if strings.TrimSpace(hubID) == "" || strings.TrimSpace(deliveryItemID) == "" || accountID <= 0 {
		return errors.New("valid Hub, delivery item, and Sub2 account IDs are required")
	}
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		UPDATE supply_adapter_operations
		SET hub_sub2_account_id=$3, updated_at=GREATEST(updated_at, NOW())
		WHERE hub_id=$1::uuid
		  AND delivery_item_id=$2::uuid
		  AND operation='import'
		  AND state='succeeded'`,
		hubID, deliveryItemID, accountID)
	if err != nil {
		return fmt.Errorf("persist Sub2 operation account binding: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("succeeded Sub2 import operation was not found")
	}
	_, err = tx.Exec(ctx, `
		UPDATE customer_delivery_warranties
		SET hub_account_id=$3, updated_at=NOW(), version=version+1
		WHERE hub_id=$1::uuid
		  AND delivery_item_id=$2::uuid
		  AND hub_account_id IS DISTINCT FROM $3`,
		hubID, deliveryItemID, strconv.FormatInt(accountID, 10))
	if err != nil {
		return fmt.Errorf("persist Sub2 warranty account binding: %w", err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE customer_hub_credential_repush
		SET hub_account_id=$3,
		    not_found_confirmations=0,
		    updated_at=GREATEST(updated_at, NOW())
		WHERE hub_id=$1::uuid
		  AND delivery_item_id=$2::uuid
		  AND hub_account_id IS DISTINCT FROM $3`,
		hubID, deliveryItemID, strconv.FormatInt(accountID, 10))
	if err != nil {
		return fmt.Errorf("persist Sub2 repush account binding: %w", err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE supply_account_propagations propagation
		SET hub_account_id=$3, updated_at=GREATEST(propagation.updated_at, NOW())
		FROM customer_delivery_warranties warranty
		WHERE propagation.warranty_id=warranty.id
		  AND warranty.hub_id=$1::uuid
		  AND warranty.delivery_item_id=$2::uuid
		  AND propagation.hub_account_id IS DISTINCT FROM $3`,
		hubID, deliveryItemID, strconv.FormatInt(accountID, 10))
	if err != nil {
		return fmt.Errorf("persist Sub2 manual propagation account binding: %w", err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE customer_delivery_warranty_repairs repair
		SET hub_external_reference=$3, updated_at=GREATEST(repair.updated_at, NOW())
		FROM customer_delivery_warranties warranty
		WHERE repair.warranty_id=warranty.id
		  AND warranty.hub_id=$1::uuid
		  AND warranty.delivery_item_id=$2::uuid
		  AND repair.state IN ('refreshing','updating_hub','verifying','retryable','uncertain')
		  AND repair.hub_external_reference IS DISTINCT FROM $3`,
		hubID, deliveryItemID, strconv.FormatInt(accountID, 10))
	if err != nil {
		return fmt.Errorf("persist Sub2 warranty repair account binding: %w", err)
	}
	return tx.Commit(ctx)
}
