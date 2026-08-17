package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

func (repository *CustomerRepository) ProcessAllocationPoolRound(ctx context.Context, now time.Time) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if !allocationPoolEnabled() {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	skipped := make([]string, 0, 8)
	for attempt := 0; attempt < allocationMaxShareOrgsPerWave(); attempt++ {
		var productID string
		var err error
		if len(skipped) == 0 {
			err = repository.database.pool.QueryRow(ctx, `
				SELECT product_id::text
				FROM supply_product_allocation_waves
				WHERE due_at IS NOT NULL AND due_at <= $1
				ORDER BY due_at, product_id
				LIMIT 1`, now).Scan(&productID)
		} else {
			err = repository.database.pool.QueryRow(ctx, `
				SELECT product_id::text
				FROM supply_product_allocation_waves
				WHERE due_at IS NOT NULL AND due_at <= $1
				  AND product_id <> ALL($2::uuid[])
				ORDER BY due_at, product_id
				LIMIT 1`, now, skipped).Scan(&productID)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, repository.openMissingAllocationWindow(ctx, now)
		}
		if err != nil {
			return 0, fmt.Errorf("load due allocation wave: %w", err)
		}
		assigned, acquired, fireErr := repository.fireAllocationWave(ctx, productID, now)
		if fireErr != nil {
			return 0, fireErr
		}
		if !acquired {
			skipped = append(skipped, productID)
			continue
		}
		if assigned > 0 {
			return 1, nil
		}
		return 0, nil
	}
	return 0, nil
}

func (repository *CustomerRepository) openMissingAllocationWindow(ctx context.Context, now time.Time) error {
	if !allocationPoolEnabled() || repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil
	}
	var productID string
	deadline := minSellableDeadline(now)
	predicate := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	err := repository.database.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT product.id::text
		FROM customer_products product
		WHERE EXISTS (
			SELECT 1
			FROM customer_pickup_orders pickup
			JOIN customer_wallet_holds hold ON hold.id=pickup.hold_id
			WHERE pickup.product_id=product.id
			  AND pickup.expiry_bucket_start IS NULL
			  AND pickup.state IN ('waiting_inventory','partial','ready')
			  AND pickup.outstanding_quantity > 0
			  AND pickup.reservation_expires_at > $1
			  AND hold.state='held'
			  AND hold.expires_at > $1
			  AND NOT EXISTS (
				SELECT 1 FROM supply_delivery_batches batch
				WHERE batch.commerce_order_id=pickup.id
				  AND batch.state IN ('reserved','preparing','retryable')
			  )
		)
		AND EXISTS (
			SELECT 1
			FROM supply_units unit
			JOIN supply_identities identity ON identity.id=unit.identity_id
			WHERE unit.capability_code=product.code AND %s
		)
		AND NOT EXISTS (
			SELECT 1 FROM supply_product_allocation_waves wave
			WHERE wave.product_id=product.id AND wave.due_at IS NOT NULL
		)
		ORDER BY product.id
		LIMIT 1`, predicate), now.UTC(), deadline).Scan(&productID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("discover allocation window: %w", err)
	}
	return repository.openAllocationWindow(ctx, productID, now)
}

func (repository *CustomerRepository) allocationProductCodeForOrder(ctx context.Context, orderID string) string {
	if repository == nil || repository.database == nil || repository.database.pool == nil || orderID == "" {
		return ""
	}
	var productCode string
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT product.code
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		WHERE pickup.id=$1::uuid`, orderID).Scan(&productCode); err != nil {
		return ""
	}
	return productCode
}

func (repository *CustomerRepository) openAllocationWindowForCode(ctx context.Context, productCode string, now time.Time) error {
	if !allocationPoolEnabled() || repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil
	}
	normalized := normalizeSupplyProductLockCodes([]string{productCode})
	if len(normalized) == 0 {
		return nil
	}
	productCode = normalized[0]
	var productID string
	err := repository.database.pool.QueryRow(ctx, `SELECT id::text FROM customer_products WHERE code=$1`, productCode).Scan(&productID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve allocation product: %w", err)
	}
	return repository.openAllocationWindow(ctx, productID, now)
}

func (repository *CustomerRepository) openAllocationWindow(ctx context.Context, productID string, now time.Time) error {
	if !allocationPoolEnabled() || repository == nil || repository.database == nil || repository.database.pool == nil || productID == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	dueAt := now.Add(allocationPoolDwell())
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO supply_product_allocation_leases(product_id, owner_id, lease_token, lease_until, created_at, updated_at)
		VALUES ($1::uuid, '', '00000000-0000-4000-8000-000000000001', TIMESTAMPTZ 'epoch', $2, $2)
		ON CONFLICT (product_id) DO NOTHING`, productID, now); err != nil {
		return fmt.Errorf("ensure allocation lease row: %w", err)
	}
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO supply_product_allocation_waves(product_id, due_at, last_fired_at, created_at, updated_at)
		VALUES ($1::uuid, $3, NULL, $2, $2)
		ON CONFLICT (product_id) DO UPDATE
		SET due_at = COALESCE(supply_product_allocation_waves.due_at, EXCLUDED.due_at),
		    updated_at = EXCLUDED.updated_at
		WHERE supply_product_allocation_waves.due_at IS NULL`, productID, now, dueAt); err != nil {
		return fmt.Errorf("open allocation window: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) openAllocationWindowForIdentity(ctx context.Context, identityID string, now time.Time) error {
	if !allocationPoolEnabled() || identityID == "" {
		return nil
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT DISTINCT product.id::text
		FROM supply_units unit
		JOIN customer_products product ON product.code=unit.capability_code
		WHERE unit.identity_id=$1::uuid AND unit.status='ready'`, identityID)
	if err != nil {
		return fmt.Errorf("load restored allocation products: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var productID string
		if err := rows.Scan(&productID); err != nil {
			return err
		}
		if err := repository.openAllocationWindow(ctx, productID, now); err != nil {
			return err
		}
	}
	return rows.Err()
}
