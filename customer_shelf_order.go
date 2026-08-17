package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrPickupShelfStock = errors.New("selected shelf bucket lacks enough sellable inventory")
var ErrPickupBudget = errors.New("pickup order exceeds authorized budget")
var ErrAutoReplenishConfigChanged = errors.New("auto replenish configuration changed")

type AutoReplenishOrderGuard struct {
	RunID      string
	RunVersion int64
}

type CreatePickupOrderInput struct {
	ProductCode        string
	Quantity           int
	IdempotencyKey     string
	ExpiryBucketStart  *time.Time
	Source             string
	ImmediateSlotBuy   bool
	AutoReplenishGuard *AutoReplenishOrderGuard
}

func pickupOrderRequestHashEx(productCode string, quantity int, bucket *time.Time, source string) string {
	normalized := strings.ToLower(strings.TrimSpace(productCode))
	bucketKey := ""
	if bucket != nil {
		bucketKey = expiryBucketStart(*bucket).UTC().Format(time.RFC3339)
	}
	sum := sha256.Sum256([]byte(normalized + "\x00" + fmt.Sprintf("%d", quantity) + "\x00" + bucketKey + "\x00" + source))
	return fmt.Sprintf("%x", sum)
}

func (repository *CustomerRepository) CreatePickupOrderEx(ctx context.Context, principal CustomerPrincipal, input CreatePickupOrderInput, now time.Time) (CustomerPickupOrder, error) {
	productCode := strings.ToLower(strings.TrimSpace(input.ProductCode))
	source := input.Source
	if source == "" {
		source = pickupSourceManual
	}
	priority := pickupPriorityManual
	if source == pickupSourceAutoReplenish {
		priority = pickupPriorityAuto
	}
	// Manual/ops pickup is outside the hard-clock schedule. It must not write
	// next_schedule_at, remaining, last_execution_at, or last_order_public_id.
	// Those fields are recorded only when an auto-replenish task starts or rolls.
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || principal.UserID == "" || productCode == "" || input.Quantity < 1 || input.Quantity > customerOrderQuantityMax || len(input.IdempotencyKey) < 8 || len(input.IdempotencyKey) > 256 {
		return CustomerPickupOrder{}, ErrPickupProduct
	}
	var bucket *time.Time
	if input.ExpiryBucketStart != nil && !input.ExpiryBucketStart.IsZero() {
		start, _ := bucketBounds(*input.ExpiryBucketStart)
		bucket = &start
	}
	immediate := input.ImmediateSlotBuy && bucket != nil
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(input.IdempotencyKey)))
	requestHash := pickupOrderRequestHashEx(productCode, input.Quantity, bucket, source)
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("begin pickup order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existing CustomerPickupOrder
	var existingHash string
	var existingBucket *time.Time
	err = tx.QueryRow(ctx, `
		SELECT pickup.public_id, product.code, product.name, pickup.quantity, pickup.quoted_total_fen, pickup.state,
			pickup.requested_by_user_id, pickup.created_at, pickup.reservation_expires_at,
			COALESCE(pickup.request_hash_sha256, ''), COALESCE(pickup.charged_fen, 0), COALESCE(pickup.released_fen, 0),
			COALESCE(pickup.delivered_quantity, 0), COALESCE(pickup.outstanding_quantity, pickup.quantity),
			COALESCE(pickup.source, 'manual'), pickup.expiry_bucket_start
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.organization_id = $1 AND pickup.idempotency_key_sha256 = $2`,
		principal.OrganizationID, digest,
	).Scan(&existing.PublicID, &existing.ProductCode, &existing.ProductName, &existing.Quantity, &existing.QuotedTotalFen, &existing.State,
		&existing.RequestedBy, &existing.CreatedAt, &existing.ReservationExpiresAt, &existingHash, &existing.ChargedFen, &existing.ReleasedFen,
		&existing.DeliveredQuantity, &existing.OutstandingQuantity, &existing.Source, &existingBucket)
	if err == nil {
		samePayload := existingHash == requestHash
		if existingHash == "" {
			samePayload = strings.EqualFold(existing.ProductCode, productCode) && existing.Quantity == input.Quantity &&
				strings.EqualFold(existing.Source, source) &&
				((bucket == nil && existingBucket == nil) || (bucket != nil && existingBucket != nil && expiryBucketStart(*bucket).Equal(expiryBucketStart(*existingBucket))))
		}
		if !samePayload {
			return CustomerPickupOrder{}, ErrPickupIdempotencyConflict
		}
		existing.ExpiryBucketStart = existingBucket
		if immediate && existing.State != "completed" && existing.State != "cancelled" {
			_ = tx.Rollback(ctx)
			repository.beforeImmediatePickupTake()
			takeResult, takeErr := repository.TakePickupOrder(ctx, principal, existing.PublicID, now)
			if takeErr != nil {
				compensated, cancelErr := repository.cancelImmediatePickup(principal, existing.PublicID, now)
				if cancelErr != nil {
					return CustomerPickupOrder{}, errors.Join(takeErr, cancelErr)
				}
				if compensated.State == "completed" {
					compensated.Source = source
					compensated.ExpiryBucketStart = bucket
					return compensated, nil
				}
				if errors.Is(takeErr, ErrPickupNotReady) || errors.Is(takeErr, ErrPickupShelfStock) {
					return CustomerPickupOrder{}, ErrPickupShelfStock
				}
				return CustomerPickupOrder{}, takeErr
			}
			if takeResult.Status != "completed" {
				compensated, cancelErr := repository.cancelImmediatePickup(principal, existing.PublicID, now)
				if cancelErr != nil {
					return CustomerPickupOrder{}, errors.Join(ErrPickupShelfStock, cancelErr)
				}
				if compensated.State == "completed" {
					compensated.Source = source
					compensated.ExpiryBucketStart = bucket
					return compensated, nil
				}
				return CustomerPickupOrder{}, ErrPickupShelfStock
			}
			return takeResult.Order, nil
		}
		if immediate && existing.State == "cancelled" {
			return CustomerPickupOrder{}, ErrPickupShelfStock
		}
		if existingBucket == nil && existing.State != "completed" && existing.State != "cancelled" {
			_ = repository.openAllocationWindowForCode(ctx, existing.ProductCode, now)
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupOrder{}, fmt.Errorf("load idempotent pickup: %w", err)
	}

	var guardedBudget int64
	if input.AutoReplenishGuard != nil {
		guard := input.AutoReplenishGuard
		var runVersion int64
		var runState, runProduct, runHubID, currentProduct, executionMode, currentHubID string
		var runBudget, currentBudget int64
		var enabled, runAutoPush, currentAutoPush, hubLivePush bool
		var pickupOrderID *string
		err := tx.QueryRow(ctx, `
			SELECT run.run_version, run.state, run.product_code, run.hub_connection_id::text,
			       run.max_budget_fen, run.auto_push_enabled, run.pickup_order_public_id,
			       settings.enabled, settings.execution_mode, settings.product_code,
			       COALESCE(settings.hub_connection_id::text, ''), settings.max_budget_fen,
			       settings.auto_push_enabled, COALESCE(hub.live_push_enabled, FALSE)
			FROM customer_auto_replenish_runs run
			JOIN customer_auto_replenish_settings settings ON settings.organization_id=run.organization_id
			LEFT JOIN customer_hub_connections hub ON hub.id=settings.hub_connection_id
			WHERE run.id=$1 AND run.organization_id=$2
			  AND settings.version=run.settings_version
			FOR UPDATE OF run, settings`, guard.RunID, principal.OrganizationID).Scan(
			&runVersion, &runState, &runProduct, &runHubID, &runBudget, &runAutoPush, &pickupOrderID,
			&enabled, &executionMode, &currentProduct, &currentHubID, &currentBudget,
			&currentAutoPush, &hubLivePush,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerPickupOrder{}, ErrAutoReplenishConfigChanged
		}
		if err != nil {
			return CustomerPickupOrder{}, fmt.Errorf("load auto-replenish order guard: %w", err)
		}
		if runVersion != guard.RunVersion || runState != "ordering" || pickupOrderID != nil {
			return CustomerPickupOrder{}, ErrAutoReplenishConfigChanged
		}
		if !enabled || executionMode != "live" || !runAutoPush || !currentAutoPush || !hubLivePush ||
			!strings.EqualFold(runProduct, productCode) || !strings.EqualFold(currentProduct, productCode) ||
			runHubID == "" || runHubID != currentHubID {
			return CustomerPickupOrder{}, ErrAutoReplenishConfigChanged
		}
		guardedBudget = runBudget
		if currentBudget < guardedBudget {
			guardedBudget = currentBudget
		}
	}

	var productID, productName string
	var catalogPrice int64
	var billingBaseSeconds int
	if err := tx.QueryRow(ctx, `SELECT id, name, price_fen, billing_base_seconds FROM customer_products WHERE code = $1 AND enabled FOR SHARE`, productCode).Scan(&productID, &productName, &catalogPrice, &billingBaseSeconds); err != nil {
		return CustomerPickupOrder{}, ErrPickupProduct
	}
	var orgRate float64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(rate::float8, 1) FROM customer_organizations WHERE id=$1`, principal.OrganizationID).Scan(&orgRate); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("load organization rate: %w", err)
	}
	if orgRate <= 0 {
		orgRate = 1.0
	}
	unitPrice := agentDealUnitPriceFen(catalogPrice, orgRate)
	var total int64
	if unitPrice > 0 && int64(input.Quantity) > (int64(^uint64(0)>>1)/unitPrice) {
		return CustomerPickupOrder{}, ErrPickupBudget
	}
	total = unitPrice * int64(input.Quantity)
	if input.AutoReplenishGuard != nil && (guardedBudget <= 0 || total > guardedBudget) {
		return CustomerPickupOrder{}, ErrPickupBudget
	}
	var walletID string
	var balance, held int64
	if err := tx.QueryRow(ctx, `SELECT id, posted_balance_fen FROM customer_wallets WHERE organization_id = $1 FOR UPDATE`, principal.OrganizationID).Scan(&walletID, &balance); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("lock pickup wallet: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN state IN ('held', 'uncertain') AND expires_at > $2 THEN original_fen-captured_fen-released_fen ELSE 0 END),0) FROM customer_wallet_holds WHERE wallet_id=$1`, walletID, now.UTC()).Scan(&held); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("load pickup holds: %w", err)
	}
	if balance-held < total {
		return CustomerPickupOrder{}, ErrPickupBalance
	}

	orderID, err := newSupplyID()
	if err != nil {
		return CustomerPickupOrder{}, err
	}
	holdID, err := newSupplyID()
	if err != nil {
		return CustomerPickupOrder{}, err
	}
	publicID, err := newCustomerPublicID()
	if err != nil {
		return CustomerPickupOrder{}, err
	}
	deadline := now.UTC().Add(pickupReservationLifetime)
	if _, err = tx.Exec(ctx, `INSERT INTO customer_wallet_holds(id,wallet_id,commerce_order_id,original_fen,state,expires_at,created_at,updated_at) VALUES($1,$2,$3,$4,'held',$5,$6,$6)`, holdID, walletID, orderID, total, deadline, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("create pickup hold: %w", err)
	}
	var bucketArg any
	if bucket != nil {
		bucketArg = bucket.UTC()
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO customer_pickup_orders(
			id, public_id, organization_id, product_id, quantity, unit_price_fen, billing_base_seconds, quoted_total_fen,
			state, hold_id, idempotency_key_sha256, request_hash_sha256, requested_by_user_id, reservation_expires_at,
			source, priority_class, expiry_bucket_start, delivered_quantity, outstanding_quantity,
			catalog_unit_price_fen, rate_snapshot, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'waiting_inventory',$9,$10,$11,$12,$13,$14,$15,$16,0,$17,$18,$19,$20,$20)`,
		orderID, publicID, principal.OrganizationID, productID, input.Quantity, unitPrice, billingBaseSeconds, total,
		holdID, digest, requestHash, principal.UserID, deadline,
		source, priority, bucketArg, input.Quantity, catalogPrice, orgRate, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("create pickup order: %w", err)
	}
	ledgerID, err := newSupplyID()
	if err != nil {
		return CustomerPickupOrder{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,pickup_order_id,kind,amount_fen,created_at) VALUES($1,$2,$3,'hold',$4,$5)`, ledgerID, walletID, orderID, -total, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("write pickup ledger: %w", err)
	}

	order := CustomerPickupOrder{
		PublicID: publicID, ProductCode: productCode, ProductName: productName, Quantity: input.Quantity,
		QuotedTotalFen: total, State: "waiting_inventory", RequestedBy: principal.UserID, CreatedAt: now.UTC(),
		ReservationExpiresAt: deadline, DeliveredQuantity: 0, OutstandingQuantity: input.Quantity, Source: source,
		ExpiryBucketStart: bucket,
	}
	if immediate {
		if err := tx.Commit(ctx); err != nil {
			return CustomerPickupOrder{}, fmt.Errorf("commit slot order: %w", err)
		}
		repository.beforeImmediatePickupTake()
		takeResult, takeErr := repository.TakePickupOrder(ctx, principal, publicID, now)
		if takeErr != nil {
			compensated, cancelErr := repository.cancelImmediatePickup(principal, publicID, now)
			if cancelErr != nil {
				return CustomerPickupOrder{}, errors.Join(takeErr, cancelErr)
			}
			if compensated.State == "completed" {
				compensated.Source = source
				compensated.ExpiryBucketStart = bucket
				return compensated, nil
			}
			if errors.Is(takeErr, ErrPickupNotReady) || errors.Is(takeErr, ErrPickupShelfStock) {
				return CustomerPickupOrder{}, ErrPickupShelfStock
			}
			return CustomerPickupOrder{}, takeErr
		}
		if takeResult.Status != "completed" {
			compensated, cancelErr := repository.cancelImmediatePickup(principal, publicID, now)
			if cancelErr != nil {
				return CustomerPickupOrder{}, errors.Join(ErrPickupShelfStock, cancelErr)
			}
			if compensated.State == "completed" {
				compensated.Source = source
				compensated.ExpiryBucketStart = bucket
				return compensated, nil
			}
			return CustomerPickupOrder{}, ErrPickupShelfStock
		}
		order = takeResult.Order
		order.Source = source
		order.ExpiryBucketStart = bucket
		return order, nil
	}

	if err = tx.Commit(ctx); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("commit pickup order: %w", err)
	}
	if bucket == nil {
		_ = repository.openAllocationWindow(ctx, productID, now)
	}
	return order, nil
}

func (repository *CustomerRepository) cancelImmediatePickup(principal CustomerPrincipal, publicID string, now time.Time) (CustomerPickupOrder, error) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return repository.CancelPickupOrder(cleanupCtx, principal, publicID, now)
}

func (repository *CustomerRepository) beforeImmediatePickupTake() {
	if repository != nil && repository.immediateBeforeTake != nil {
		repository.immediateBeforeTake()
	}
}

func (repository *CustomerRepository) CreatePickupOrder(ctx context.Context, principal CustomerPrincipal, productCode string, quantity int, idempotencyKey string, now time.Time) (CustomerPickupOrder, error) {
	return repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode: productCode, Quantity: quantity, IdempotencyKey: idempotencyKey, Source: pickupSourceManual,
	}, now)
}
