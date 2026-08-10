package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrPickupBalance             = errors.New("insufficient available balance")
	ErrPickupProduct             = errors.New("pickup product is unavailable")
	ErrPickupNotReady            = errors.New("pickup order is not ready")
	ErrPickupNotFound            = errors.New("pickup order was not found")
	ErrPickupReservationExpired  = errors.New("pickup order reservation expired")
	ErrPickupIdempotencyConflict = errors.New("idempotency key was reused with a different payload")
)

const pickupReservationLifetime = time.Hour

type CustomerPickupInventory struct {
	ProductCode             string `json:"product"`
	Quantity                int    `json:"quantity"`
	Available               int    `json:"available"`
	Missing                 int    `json:"missing"`
	NeedsProduction         bool   `json:"needs_production"`
	BaseUnitPriceFen        int64  `json:"base_unit_price_fen"`
	BillingBaseSeconds      int    `json:"billing_base_seconds"`
	EstimatedUnitPriceFen   int64  `json:"estimated_unit_price_fen"`
	EstimatedTotalFen       int64  `json:"estimated_total_fen"`
	HoldTotalFen            int64  `json:"hold_total_fen"`
	MinimumRemainingSeconds int    `json:"minimum_remaining_seconds"`
	MaximumRemainingSeconds int    `json:"maximum_remaining_seconds"`
}

type CustomerPickupOrder struct {
	PublicID             string     `json:"order_id"`
	ProductCode          string     `json:"product"`
	ProductName          string     `json:"product_name"`
	Quantity             int        `json:"quantity"`
	QuotedTotalFen       int64      `json:"quoted_total_fen"`
	ChargedFen           int64      `json:"charged_fen,omitempty"`
	ReleasedFen          int64      `json:"released_fen,omitempty"`
	State                string     `json:"state"`
	RequestedBy          string     `json:"-"`
	CreatedAt            time.Time  `json:"created_at"`
	ReservationExpiresAt time.Time  `json:"reservation_expires_at"`
	CompletedAt          *time.Time `json:"completed_at,omitempty"`
	HubPushState         string     `json:"hub_push_state,omitempty"`
}

func (repository *CustomerRepository) PickupInventory(ctx context.Context, productCode string, quantity int, now time.Time) (CustomerPickupInventory, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || quantity < 1 || quantity > 100 {
		return CustomerPickupInventory{}, ErrPickupProduct
	}
	productCode = strings.ToLower(strings.TrimSpace(productCode))
	var enabled bool
	var unitPrice int64
	var billingBaseSeconds int
	if err := repository.database.pool.QueryRow(ctx, `SELECT enabled, price_fen, billing_base_seconds FROM customer_products WHERE code = $1`, productCode).Scan(&enabled, &unitPrice, &billingBaseSeconds); err != nil || !enabled {
		return CustomerPickupInventory{}, ErrPickupProduct
	}
	if unitPrice > (1<<63-1)/int64(quantity) {
		return CustomerPickupInventory{}, ErrPickupProduct
	}
	holdTotal := unitPrice * int64(quantity)
	var available int
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM supply_units AS unit
		JOIN supply_identities AS identity ON identity.id = unit.identity_id
		WHERE unit.capability_code = $1
			AND unit.status = 'ready'
			AND unit.expires_at > $2
			AND identity.status = 'ready'
			AND COALESCE(identity.workspace_external_id, '') <> ''
			AND EXISTS (
				SELECT 1
				FROM supply_credential_revisions AS credential
				WHERE credential.identity_id = unit.identity_id
					AND credential.kind = 'session'
					AND credential.revoked_at IS NULL
					AND credential.secret_ref LIKE 'redis:sub2:workspace:%'
			)`, productCode, now.UTC()).Scan(&available); err != nil {
		return CustomerPickupInventory{}, fmt.Errorf("count pickup inventory: %w", err)
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT unit.expires_at
		FROM supply_units AS unit
		JOIN supply_identities AS identity ON identity.id = unit.identity_id
		WHERE unit.capability_code = $1
			AND unit.status = 'ready'
			AND unit.expires_at > $2
			AND identity.status = 'ready'
			AND COALESCE(identity.workspace_external_id, '') <> ''
			AND EXISTS (
				SELECT 1
				FROM supply_credential_revisions AS credential
				WHERE credential.identity_id = unit.identity_id
					AND credential.kind = 'session'
					AND credential.revoked_at IS NULL
					AND credential.secret_ref LIKE 'redis:sub2:workspace:%'
			)
		ORDER BY unit.expires_at, unit.id
		LIMIT $3`, productCode, now.UTC(), quantity)
	if err != nil {
		return CustomerPickupInventory{}, fmt.Errorf("quote pickup inventory: %w", err)
	}
	defer rows.Close()
	selected := 0
	minimumRemaining := 0
	maximumRemaining := 0
	var estimatedTotal int64
	for rows.Next() {
		var expiresAt time.Time
		if err := rows.Scan(&expiresAt); err != nil {
			return CustomerPickupInventory{}, fmt.Errorf("scan pickup quote: %w", err)
		}
		remaining := remainingBillableSeconds(expiresAt, now, billingBaseSeconds)
		if selected == 0 || remaining < minimumRemaining {
			minimumRemaining = remaining
		}
		if remaining > maximumRemaining {
			maximumRemaining = remaining
		}
		estimatedTotal += proratedChargeFen(unitPrice, remaining, billingBaseSeconds)
		selected++
	}
	if err := rows.Err(); err != nil {
		return CustomerPickupInventory{}, fmt.Errorf("read pickup quote: %w", err)
	}
	missing := quantity - selected
	if missing > 0 {
		estimatedTotal += unitPrice * int64(missing)
	}
	return CustomerPickupInventory{
		ProductCode:             productCode,
		Quantity:                quantity,
		Available:               available,
		Missing:                 missing,
		NeedsProduction:         missing > 0,
		BaseUnitPriceFen:        unitPrice,
		BillingBaseSeconds:      billingBaseSeconds,
		EstimatedUnitPriceFen:   roundedAverageFen(estimatedTotal, quantity),
		EstimatedTotalFen:       estimatedTotal,
		HoldTotalFen:            holdTotal,
		MinimumRemainingSeconds: minimumRemaining,
		MaximumRemainingSeconds: maximumRemaining,
	}, nil
}
func pickupOrderRequestHash(productCode string, quantity int) string {
	normalized := strings.ToLower(strings.TrimSpace(productCode))
	sum := sha256.Sum256([]byte(normalized + "\x00" + strconv.Itoa(quantity)))
	return fmt.Sprintf("%x", sum)
}

func (repository *CustomerRepository) CreatePickupOrder(ctx context.Context, principal CustomerPrincipal, productCode string, quantity int, idempotencyKey string, now time.Time) (CustomerPickupOrder, error) {
	productCode = strings.ToLower(strings.TrimSpace(productCode))
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || principal.UserID == "" || productCode == "" || quantity < 1 || quantity > 100 || len(idempotencyKey) < 8 || len(idempotencyKey) > 256 {
		return CustomerPickupOrder{}, ErrPickupProduct
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(idempotencyKey)))
	requestHash := pickupOrderRequestHash(productCode, quantity)
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("begin pickup order: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var existing CustomerPickupOrder
	var existingHash string
	err = tx.QueryRow(ctx, `
		SELECT pickup.public_id, product.code, product.name, pickup.quantity, pickup.quoted_total_fen, pickup.state,
			pickup.requested_by_user_id, pickup.created_at, pickup.reservation_expires_at,
			COALESCE(pickup.request_hash_sha256, ''), COALESCE(pickup.charged_fen, 0), COALESCE(pickup.released_fen, 0)
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.organization_id = $1 AND pickup.idempotency_key_sha256 = $2`,
		principal.OrganizationID, digest,
	).Scan(&existing.PublicID, &existing.ProductCode, &existing.ProductName, &existing.Quantity, &existing.QuotedTotalFen, &existing.State,
		&existing.RequestedBy, &existing.CreatedAt, &existing.ReservationExpiresAt, &existingHash, &existing.ChargedFen, &existing.ReleasedFen)
	if err == nil {
		samePayload := existingHash == requestHash ||
			(existingHash == "" && strings.EqualFold(existing.ProductCode, productCode) && existing.Quantity == quantity)
		if !samePayload {
			return CustomerPickupOrder{}, ErrPickupIdempotencyConflict
		}
		if existingHash == "" {
			if _, backfillErr := tx.Exec(ctx, `UPDATE customer_pickup_orders SET request_hash_sha256 = $2, updated_at = $3 WHERE public_id = $1 AND organization_id = $4 AND request_hash_sha256 = ''`, existing.PublicID, requestHash, now.UTC(), principal.OrganizationID); backfillErr == nil {
				_ = tx.Commit(ctx)
			}
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupOrder{}, fmt.Errorf("load idempotent pickup: %w", err)
	}
	var productID, productName string
	var unitPrice int64
	var billingBaseSeconds int
	if err := tx.QueryRow(ctx, `SELECT id, name, price_fen, billing_base_seconds FROM customer_products WHERE code = $1 AND enabled FOR SHARE`, productCode).Scan(&productID, &productName, &unitPrice, &billingBaseSeconds); err != nil {
		return CustomerPickupOrder{}, ErrPickupProduct
	}
	if unitPrice > (1<<63-1)/int64(quantity) {
		return CustomerPickupOrder{}, ErrPickupProduct
	}
	total := unitPrice * int64(quantity)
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
	if _, err = tx.Exec(ctx, `INSERT INTO customer_pickup_orders(id,public_id,organization_id,product_id,quantity,unit_price_fen,billing_base_seconds,quoted_total_fen,state,hold_id,idempotency_key_sha256,request_hash_sha256,requested_by_user_id,reservation_expires_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'waiting_inventory',$9,$10,$11,$12,$13,$14,$14)`, orderID, publicID, principal.OrganizationID, productID, quantity, unitPrice, billingBaseSeconds, total, holdID, digest, requestHash, principal.UserID, deadline, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("create pickup order: %w", err)
	}
	ledgerID, err := newSupplyID()
	if err != nil {
		return CustomerPickupOrder{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,pickup_order_id,kind,amount_fen,created_at) VALUES($1,$2,$3,'hold',$4,$5)`, ledgerID, walletID, orderID, -total, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("write pickup ledger: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("commit pickup order: %w", err)
	}
	return CustomerPickupOrder{PublicID: publicID, ProductCode: productCode, ProductName: productName, Quantity: quantity, QuotedTotalFen: total, State: "waiting_inventory", RequestedBy: principal.UserID, CreatedAt: now.UTC(), ReservationExpiresAt: deadline}, nil
}

func (repository *CustomerRepository) PickupOrder(ctx context.Context, principal CustomerPrincipal, publicID string) (CustomerPickupOrder, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || publicID == "" {
		return CustomerPickupOrder{}, ErrPickupNotFound
	}
	var order CustomerPickupOrder
	err := repository.database.pool.QueryRow(ctx, `
		SELECT pickup.public_id, product.code, product.name, pickup.quantity, pickup.quoted_total_fen, pickup.state,
		       pickup.requested_by_user_id, pickup.created_at, pickup.reservation_expires_at,
		       pickup.charged_fen, pickup.released_fen, pickup.completed_at,
		       COALESCE((
		           SELECT CASE
		               WHEN count(*) = 0 THEN ''
		               WHEN count(*) FILTER (WHERE operation.state = 'succeeded') = count(*) THEN 'succeeded'
		               WHEN count(*) FILTER (WHERE operation.state IN ('uncertain','running','queued')) > 0 THEN 'uncertain'
		               WHEN count(*) FILTER (WHERE operation.state = 'retryable') > 0 THEN 'retryable'
		               ELSE ''
		           END
		           FROM supply_adapter_operations operation
		           JOIN supply_delivery_items item ON item.id = operation.delivery_item_id
		           WHERE item.batch_id = pickup.delivery_batch_id AND operation.operation = 'import'
		       ), '')
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		WHERE pickup.public_id=$1 AND pickup.organization_id=$2`, publicID, principal.OrganizationID).Scan(
		&order.PublicID, &order.ProductCode, &order.ProductName, &order.Quantity, &order.QuotedTotalFen, &order.State,
		&order.RequestedBy, &order.CreatedAt, &order.ReservationExpiresAt,
		&order.ChargedFen, &order.ReleasedFen, &order.CompletedAt, &order.HubPushState,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupOrder{}, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("load pickup order: %w", err)
	}
	return order, nil
}
