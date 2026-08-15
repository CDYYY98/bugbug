package main

import (
	"context"
	"errors"
	"fmt"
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
	InternalID           string                    `json:"-"`
	PublicID             string                    `json:"order_id"`
	ProductCode          string                    `json:"product"`
	ProductName          string                    `json:"product_name"`
	Quantity             int                       `json:"quantity"`
	QuotedTotalFen       int64                     `json:"quoted_total_fen"`
	ChargedFen           int64                     `json:"charged_fen,omitempty"`
	ReleasedFen          int64                     `json:"released_fen,omitempty"`
	State                string                    `json:"state"`
	RequestedBy          string                    `json:"-"`
	CreatedAt            time.Time                 `json:"created_at"`
	ReservationExpiresAt time.Time                 `json:"reservation_expires_at"`
	CompletedAt          *time.Time                `json:"completed_at,omitempty"`
	HubPushState         string                    `json:"hub_push_state,omitempty"`
	Source               string                    `json:"source,omitempty"`
	DeliveredQuantity    int                       `json:"delivered_quantity,omitempty"`
	OutstandingQuantity  int                       `json:"outstanding_quantity,omitempty"`
	ExpiryBucketStart    *time.Time                `json:"expiry_bucket_start,omitempty"`
	HubPushSummaries     []CustomerHubPushSummary  `json:"hub_push_summaries"`
	AftercareSummary     CustomerAftercareSummary  `json:"aftercare_summary"`
	AftercareTargets     []CustomerAftercareTarget `json:"aftercare_targets"`
}

const customerPickupOrderSelectColumns = `
	pickup.id::text, pickup.public_id, product.code, product.name,
	pickup.quantity, pickup.quoted_total_fen, pickup.state,
	pickup.requested_by_user_id, pickup.created_at, pickup.reservation_expires_at,
	pickup.charged_fen, pickup.released_fen, pickup.completed_at,
	COALESCE(pickup.source, 'manual'), COALESCE(pickup.delivered_quantity, 0),
	COALESCE(pickup.outstanding_quantity, pickup.quantity), pickup.expiry_bucket_start`

type customerPickupOrderScanner interface {
	Scan(...any) error
}

func scanCustomerPickupOrder(scanner customerPickupOrderScanner) (CustomerPickupOrder, error) {
	var order CustomerPickupOrder
	err := scanner.Scan(
		&order.InternalID, &order.PublicID, &order.ProductCode, &order.ProductName,
		&order.Quantity, &order.QuotedTotalFen, &order.State,
		&order.RequestedBy, &order.CreatedAt, &order.ReservationExpiresAt,
		&order.ChargedFen, &order.ReleasedFen, &order.CompletedAt,
		&order.Source, &order.DeliveredQuantity, &order.OutstandingQuantity, &order.ExpiryBucketStart,
	)
	return order, err
}

func (repository *CustomerRepository) PickupInventory(ctx context.Context, productCode string, quantity int, now time.Time) (CustomerPickupInventory, error) {
	return repository.PickupInventoryEx(ctx, productCode, quantity, nil, 1.0, now)
}

func (repository *CustomerRepository) PickupInventoryEx(ctx context.Context, productCode string, quantity int, bucketStart *time.Time, orgRate float64, now time.Time) (CustomerPickupInventory, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || quantity < 1 || quantity > customerOrderQuantityMax {
		return CustomerPickupInventory{}, ErrPickupProduct
	}
	if orgRate <= 0 {
		orgRate = 1.0
	}
	productCode = strings.ToLower(strings.TrimSpace(productCode))
	var enabled bool
	var catalogPrice int64
	var billingBaseSeconds int
	if err := repository.database.pool.QueryRow(ctx, `SELECT enabled, price_fen, billing_base_seconds FROM customer_products WHERE code = $1`, productCode).Scan(&enabled, &catalogPrice, &billingBaseSeconds); err != nil || !enabled {
		return CustomerPickupInventory{}, ErrPickupProduct
	}
	unitPrice := agentDealUnitPriceFen(catalogPrice, orgRate)
	if unitPrice > (1<<63-1)/int64(quantity) {
		return CustomerPickupInventory{}, ErrPickupProduct
	}
	holdTotal := unitPrice * int64(quantity)
	deadline := minSellableDeadline(now)
	pred := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	args := []any{productCode, deadline}
	filters := `
		FROM supply_units AS unit
		JOIN supply_identities AS identity ON identity.id = unit.identity_id
		WHERE unit.capability_code = $1
			AND ` + pred
	if bucketStart != nil && !bucketStart.IsZero() {
		start, end := bucketBounds(*bucketStart)
		args = append(args, start.UTC(), end.UTC())
		filters += fmt.Sprintf(" AND unit.expires_at >= $%d AND unit.expires_at < $%d", len(args)-1, len(args))
	}
	var available int
	if err := repository.database.pool.QueryRow(ctx, `SELECT count(*) `+filters, args...).Scan(&available); err != nil {
		return CustomerPickupInventory{}, fmt.Errorf("count pickup inventory: %w", err)
	}
	quoteArgs := append(append([]any{}, args...), quantity)
	rows, err := repository.database.pool.Query(ctx, `
		SELECT unit.expires_at
		`+filters+`
		ORDER BY unit.expires_at DESC, unit.id
		LIMIT $`+fmt.Sprintf("%d", len(quoteArgs)), quoteArgs...)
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
	return pickupOrderRequestHashEx(productCode, quantity, nil, pickupSourceManual)
}

func (repository *CustomerRepository) PickupOrder(ctx context.Context, principal CustomerPrincipal, publicID string) (CustomerPickupOrder, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || publicID == "" {
		return CustomerPickupOrder{}, ErrPickupNotFound
	}
	order, err := scanCustomerPickupOrder(repository.database.pool.QueryRow(ctx, `
		SELECT `+customerPickupOrderSelectColumns+`
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		WHERE pickup.public_id=$1 AND pickup.organization_id=$2`, publicID, principal.OrganizationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupOrder{}, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("load pickup order: %w", err)
	}
	orders := []CustomerPickupOrder{order}
	if err := repository.hydratePickupOrderStatus(ctx, orders); err != nil {
		return CustomerPickupOrder{}, err
	}
	order = orders[0]
	return order, nil
}
