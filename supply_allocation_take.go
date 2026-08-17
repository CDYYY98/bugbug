package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

func (repository *CustomerRepository) pickupOrderIsPinned(ctx context.Context, principal CustomerPrincipal, publicID string) (bool, error) {
	var bucket *time.Time
	err := repository.database.pool.QueryRow(ctx, `
		SELECT expiry_bucket_start
		FROM customer_pickup_orders
		WHERE public_id=$1 AND organization_id=$2`, publicID, principal.OrganizationID).Scan(&bucket)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrPickupNotFound
	}
	if err != nil {
		return false, fmt.Errorf("load pickup pin: %w", err)
	}
	return bucket != nil && !bucket.IsZero(), nil
}

func (repository *CustomerRepository) takeUnpinnedAllocatedPickup(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) (CustomerPickupTakeResult, error) {
	var orderID, productCode, productName, state string
	var quantity, delivered, outstanding int
	var quoted, charged, released int64
	var createdAt, deadline time.Time
	var completedAt *time.Time
	var bucket *time.Time
	var source string
	var holdExpires time.Time
	var holdState string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT pickup.id, product.code, product.name, pickup.quantity, pickup.quoted_total_fen, pickup.state,
		       pickup.charged_fen, pickup.released_fen, pickup.delivered_quantity,
		       COALESCE(pickup.outstanding_quantity, pickup.quantity),
		       pickup.created_at, pickup.reservation_expires_at, pickup.completed_at,
		       pickup.expiry_bucket_start, COALESCE(pickup.source,'manual'),
		       hold.expires_at, hold.state
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		JOIN customer_wallet_holds hold ON hold.id=pickup.hold_id
		WHERE pickup.public_id=$1 AND pickup.organization_id=$2`,
		publicID, principal.OrganizationID).Scan(
		&orderID, &productCode, &productName, &quantity, &quoted, &state, &charged, &released,
		&delivered, &outstanding, &createdAt, &deadline, &completedAt, &bucket, &source,
		&holdExpires, &holdState,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupTakeResult{}, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("load unpinned pickup: %w", err)
	}
	order := CustomerPickupOrder{
		PublicID: publicID, ProductCode: productCode, ProductName: productName, Quantity: quantity,
		QuotedTotalFen: quoted, State: state, RequestedBy: principal.UserID, CreatedAt: createdAt,
		ReservationExpiresAt: deadline, ChargedFen: charged, ReleasedFen: released, CompletedAt: completedAt,
		Source: source, DeliveredQuantity: delivered, OutstandingQuantity: outstanding, ExpiryBucketStart: bucket,
	}
	if state == "completed" {
		return repository.loadCompletedParallelTake(ctx, principal, publicID)
	}
	if state == "cancelled" {
		return CustomerPickupTakeResult{}, errors.New("pickup order is cancelled")
	}
	if !deadline.After(now.UTC()) || !holdExpires.After(now.UTC()) || holdState != "held" {
		_, cancelErr := repository.CancelPickupOrder(ctx, principal, publicID, now)
		if cancelErr != nil {
			return CustomerPickupTakeResult{}, cancelErr
		}
		return CustomerPickupTakeResult{}, ErrPickupReservationExpired
	}
	var batch parallelDeliveryBatch
	err = repository.database.pool.QueryRow(ctx, `
		SELECT batch.id, batch.public_id, batch.requested_quantity, batch.version
		FROM supply_delivery_batches batch
		WHERE batch.commerce_order_id=$1 AND batch.state IN ('reserved','preparing','retryable')
		ORDER BY batch.created_at
		LIMIT 1`, orderID).Scan(&batch.ID, &batch.PublicID, &batch.Requested, &batch.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupTakeResult{
			Order: order, Status: state, RetryAfterSeconds: 5,
			Message: "库存不足，订单继续等待",
		}, nil
	}
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("load allocated pickup batch: %w", err)
	}
	batch.OrderID = orderID
	batch.PublicOrderID = publicID
	batch.ProductName = productName
	batch.Outstanding = outstanding
	batch.Principal = principal
	runtime := repository.parallelDeliveryRuntime()
	if runtime == nil {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery runtime is unavailable")
	}
	release, acquireErr := runtime.acquire(ctx, batch.Requested)
	if acquireErr != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("parallel delivery admission: %w", acquireErr)
	}
	defer release()
	return repository.finishReservedParallelDelivery(ctx, batch, now.UTC())
}
