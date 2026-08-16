package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

var ErrOrderSnapshotOutOfRange = errors.New("order snapshot is newer than the organization sequence")

type CustomerOrderPageOutOfRangeError struct {
	TotalPages int
}

func (err *CustomerOrderPageOutOfRangeError) Error() string {
	return "order page is out of range"
}

type CustomerOrderHistoryPage struct {
	Orders     []CustomerPickupOrder `json:"orders"`
	Page       int                   `json:"page"`
	PageSize   int                   `json:"page_size"`
	TotalItems int64                 `json:"total_items"`
	TotalPages int                   `json:"total_pages"`
	Snapshot   string                `json:"snapshot"`
	NewerCount int64                 `json:"newer_count"`
}

type CustomerAttentionOrderPage struct {
	Orders              []CustomerPickupOrder `json:"orders"`
	Page                int                   `json:"page"`
	PageSize            int                   `json:"page_size"`
	TotalItems          int64                 `json:"total_items"`
	TotalPages          int                   `json:"total_pages"`
	LatestOrderSequence string                `json:"latest_order_sequence"`
}

type CustomerOrderStatuses struct {
	Orders              []CustomerPickupOrder `json:"orders"`
	AttentionTotal      int64                 `json:"attention_total"`
	LatestOrderSequence string                `json:"latest_order_sequence"`
}

func orderNeedsAttention(order CustomerPickupOrder) bool {
	switch order.State {
	case "waiting_inventory", "ready", "partial", "uncertain":
		return true
	}
	switch order.HubPushState {
	case "pushing", "verifying", "retryable", "partial":
		return true
	}
	return order.AftercareSummary.State == "pending" || order.AftercareSummary.State == "manual"
}

func customerOrderTotalPages(total int64, pageSize int) int {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	return int((total + int64(pageSize) - 1) / int64(pageSize))
}

func (repository *CustomerRepository) latestCustomerOrderSequence(ctx context.Context, organizationID string) (int64, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || organizationID == "" {
		return 0, errors.New("customer repository is not initialized")
	}
	var sequence int64
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT last_order_sequence
		FROM customer_wallets
		WHERE organization_id=$1`, organizationID).Scan(&sequence); err != nil {
		return 0, fmt.Errorf("load customer order sequence: %w", err)
	}
	return sequence, nil
}

type customerOrderHistoryQuery struct {
	Page             int
	PageSize         int
	Snapshot         *int64
	DownloadableOnly bool
}

func (repository *CustomerRepository) ListPickupOrderHistory(ctx context.Context, principal CustomerPrincipal, page, pageSize int, requestedSnapshot *int64) (CustomerOrderHistoryPage, error) {
	return repository.listCustomerOrderHistory(ctx, principal, customerOrderHistoryQuery{Page: page, PageSize: pageSize, Snapshot: requestedSnapshot})
}

func (repository *CustomerRepository) ListDownloadablePickupOrders(ctx context.Context, principal CustomerPrincipal, page, pageSize int) (CustomerOrderHistoryPage, error) {
	return repository.listCustomerOrderHistory(ctx, principal, customerOrderHistoryQuery{Page: page, PageSize: pageSize, DownloadableOnly: true})
}

func (repository *CustomerRepository) listCustomerOrderHistory(ctx context.Context, principal CustomerPrincipal, query customerOrderHistoryQuery) (CustomerOrderHistoryPage, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerOrderHistoryPage{}, errors.New("customer repository is not initialized")
	}
	if query.Page < 1 || query.PageSize < 1 || query.PageSize > 100 || (query.Snapshot != nil && *query.Snapshot < 0) {
		return CustomerOrderHistoryPage{}, errors.New("invalid customer order history parameters")
	}

	latest, err := repository.latestCustomerOrderSequence(ctx, principal.OrganizationID)
	if err != nil {
		return CustomerOrderHistoryPage{}, err
	}
	snapshot := latest
	if query.Snapshot != nil {
		snapshot = *query.Snapshot
		if snapshot > latest {
			return CustomerOrderHistoryPage{}, ErrOrderSnapshotOutOfRange
		}
	}

	var totalItems, newerCount int64
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE order_sequence <= $2 AND (NOT $3 OR delivered_quantity > 0))::bigint,
		       count(*) FILTER (WHERE order_sequence > $2 AND (NOT $3 OR delivered_quantity > 0))::bigint
		FROM customer_pickup_orders
		WHERE organization_id=$1`, principal.OrganizationID, snapshot, query.DownloadableOnly).Scan(&totalItems, &newerCount); err != nil {
		return CustomerOrderHistoryPage{}, fmt.Errorf("count customer order history: %w", err)
	}
	totalPages := customerOrderTotalPages(totalItems, query.PageSize)
	if (totalPages == 0 && query.Page != 1) || (totalPages > 0 && query.Page > totalPages) {
		return CustomerOrderHistoryPage{}, &CustomerOrderPageOutOfRangeError{TotalPages: totalPages}
	}

	orders := make([]CustomerPickupOrder, 0, query.PageSize)
	if totalItems > 0 {
		offset := int64(query.Page-1) * int64(query.PageSize)
		rows, queryErr := repository.database.pool.Query(ctx, `
			SELECT `+customerPickupOrderSelectColumns+`
			FROM customer_pickup_orders pickup
			JOIN customer_products product ON product.id=pickup.product_id
			WHERE pickup.organization_id=$1 AND pickup.order_sequence <= $2
			  AND (NOT $3 OR pickup.delivered_quantity > 0)
			ORDER BY pickup.order_sequence DESC
			LIMIT $4 OFFSET $5`, principal.OrganizationID, snapshot, query.DownloadableOnly, query.PageSize, offset)
		if queryErr != nil {
			return CustomerOrderHistoryPage{}, fmt.Errorf("list customer order history: %w", queryErr)
		}
		for rows.Next() {
			order, scanErr := scanCustomerPickupOrder(rows)
			if scanErr != nil {
				rows.Close()
				return CustomerOrderHistoryPage{}, fmt.Errorf("scan customer order history: %w", scanErr)
			}
			orders = append(orders, order)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return CustomerOrderHistoryPage{}, fmt.Errorf("read customer order history: %w", rowsErr)
		}
		rows.Close()
		if err := repository.hydratePickupOrderStatus(ctx, orders); err != nil {
			return CustomerOrderHistoryPage{}, err
		}
	}

	return CustomerOrderHistoryPage{
		Orders: orders, Page: query.Page, PageSize: query.PageSize,
		TotalItems: totalItems, TotalPages: totalPages,
		Snapshot: strconv.FormatInt(snapshot, 10), NewerCount: newerCount,
	}, nil
}

const customerAttentionOrdersCTE = `
WITH scoped_orders AS MATERIALIZED (
	SELECT pickup.id, pickup.order_sequence, pickup.state
	FROM customer_pickup_orders pickup
	WHERE pickup.organization_id=$1
),
delivery_items AS MATERIALIZED (
	SELECT scoped.id AS pickup_order_id, item.id AS delivery_item_id
	FROM scoped_orders scoped
	JOIN supply_delivery_batches batch ON batch.commerce_order_id=scoped.id
	JOIN supply_delivery_items item ON item.batch_id=batch.id AND item.state='delivered'
),
hub_candidates AS MATERIALIZED (
	SELECT scoped.id AS pickup_order_id, push_job.hub_id
	FROM scoped_orders scoped
	JOIN customer_pickup_push_jobs push_job ON push_job.pickup_order_id=scoped.id
	UNION
	SELECT delivery.pickup_order_id, operation.hub_id
	FROM delivery_items delivery
	JOIN supply_adapter_operations operation
	  ON operation.delivery_item_id=delivery.delivery_item_id
	 AND operation.operation='import'
	WHERE operation.hub_id IS NOT NULL
),
hub_attention AS MATERIALIZED (
	SELECT candidate.pickup_order_id AS id
	FROM hub_candidates candidate
	JOIN customer_hub_connections hub
	  ON hub.id=candidate.hub_id
	 AND hub.organization_id=$1
	 AND hub.hub_type IN ('sub2api','cpa')
	 AND octet_length(hub.api_key_cipher) > 0
	JOIN delivery_items delivery ON delivery.pickup_order_id=candidate.pickup_order_id
	LEFT JOIN LATERAL (
		SELECT candidate.state
		FROM supply_adapter_operations candidate
		WHERE candidate.delivery_item_id=delivery.delivery_item_id
		  AND candidate.hub_id=hub.id
		  AND candidate.operation='import'
		ORDER BY candidate.created_at DESC, candidate.id DESC
		LIMIT 1
	) operation ON TRUE
	LEFT JOIN customer_pickup_push_jobs push_job
	  ON push_job.pickup_order_id=candidate.pickup_order_id AND push_job.hub_id=hub.id
	GROUP BY candidate.pickup_order_id, hub.id, push_job.state
	HAVING (
		push_job.state IN ('queued','running','retryable')
		OR count(delivery.delivery_item_id) FILTER (
			WHERE operation.state IN ('queued','running','uncertain','retryable')
		) > 0
		OR (
			count(delivery.delivery_item_id) FILTER (WHERE operation.state='succeeded') > 0
			AND count(delivery.delivery_item_id) FILTER (
				WHERE operation.state IN ('succeeded','cancelled')
			) < count(delivery.delivery_item_id)
		)
	)
),
aftercare_attention AS MATERIALIZED (
	SELECT DISTINCT delivery.pickup_order_id AS id
	FROM delivery_items delivery
	JOIN supply_delivery_items item ON item.id=delivery.delivery_item_id
	JOIN supply_units unit ON unit.id=item.supply_unit_id
	JOIN supply_identities identity ON identity.id=unit.identity_id
	JOIN LATERAL (
		SELECT DISTINCT ON (candidate.hub_id)
		       candidate.hub_id, candidate.state, candidate.verify_state
		FROM customer_hub_credential_repush candidate
		WHERE candidate.delivery_item_id=item.id
		  AND candidate.identity_id=identity.id
		  AND candidate.fingerprint=identity.current_fingerprint
		  AND candidate.state<>'skipped'
		ORDER BY candidate.hub_id, candidate.created_at DESC, candidate.id DESC
	) repush ON TRUE
	JOIN customer_hub_connections hub
	  ON hub.id=repush.hub_id
	 AND hub.organization_id=$1
	WHERE NOT (
		repush.state='succeeded'
		AND (repush.verify_state='ok' OR hub.hub_type='cpa')
	)
),
attention_orders AS MATERIALIZED (
	SELECT scoped.id, scoped.order_sequence
	FROM scoped_orders scoped
	WHERE scoped.state IN ('waiting_inventory','ready','partial','uncertain')
	   OR EXISTS (SELECT 1 FROM hub_attention hub WHERE hub.id=scoped.id)
	   OR EXISTS (SELECT 1 FROM aftercare_attention aftercare WHERE aftercare.id=scoped.id)
)`

func (repository *CustomerRepository) attentionPickupOrderPageIDs(ctx context.Context, organizationID string, page, pageSize int) ([]string, int64, error) {
	offset := int64(page-1) * int64(pageSize)
	rows, err := repository.database.pool.Query(ctx, customerAttentionOrdersCTE+`,
totals AS (
	SELECT count(*)::bigint AS total_items FROM attention_orders
),
page_rows AS (
	SELECT id, order_sequence
	FROM attention_orders
	ORDER BY order_sequence DESC
	LIMIT $2 OFFSET $3
)
SELECT totals.total_items, page_rows.id::text
FROM totals
LEFT JOIN page_rows ON TRUE
ORDER BY page_rows.order_sequence DESC NULLS LAST`, organizationID, pageSize, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list attention order ids: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0, pageSize)
	var total int64
	for rows.Next() {
		var id *string
		if err := rows.Scan(&total, &id); err != nil {
			return nil, 0, fmt.Errorf("scan attention order id: %w", err)
		}
		if id != nil {
			ids = append(ids, *id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("read attention order ids: %w", err)
	}
	return ids, total, nil
}

func (repository *CustomerRepository) countAttentionPickupOrders(ctx context.Context, organizationID string) (int64, error) {
	var total int64
	if err := repository.database.pool.QueryRow(ctx, customerAttentionOrdersCTE+`
SELECT count(*)::bigint FROM attention_orders`, organizationID).Scan(&total); err != nil {
		return 0, fmt.Errorf("count attention orders: %w", err)
	}
	return total, nil
}

func (repository *CustomerRepository) pickupOrdersByInternalIDs(ctx context.Context, organizationID string, ids []string) ([]CustomerPickupOrder, error) {
	if len(ids) == 0 {
		return []CustomerPickupOrder{}, nil
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT `+customerPickupOrderSelectColumns+`
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		WHERE pickup.organization_id=$1 AND pickup.id=ANY($2::uuid[])
		ORDER BY array_position($2::uuid[], pickup.id)`, organizationID, ids)
	if err != nil {
		return nil, fmt.Errorf("load attention orders: %w", err)
	}
	defer rows.Close()
	orders := make([]CustomerPickupOrder, 0, len(ids))
	for rows.Next() {
		order, scanErr := scanCustomerPickupOrder(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan attention order: %w", scanErr)
		}
		orders = append(orders, order)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read attention orders: %w", err)
	}
	if len(orders) != len(ids) {
		return nil, ErrPickupNotFound
	}
	if err := repository.hydratePickupOrderStatus(ctx, orders); err != nil {
		return nil, err
	}
	return orders, nil
}

func (repository *CustomerRepository) ListAttentionPickupOrders(ctx context.Context, principal CustomerPrincipal, page, pageSize int) (CustomerAttentionOrderPage, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerAttentionOrderPage{}, errors.New("customer repository is not initialized")
	}
	if page < 1 || pageSize < 1 || pageSize > 100 {
		return CustomerAttentionOrderPage{}, errors.New("invalid attention order parameters")
	}

	ids, totalItems, err := repository.attentionPickupOrderPageIDs(ctx, principal.OrganizationID, page, pageSize)
	if err != nil {
		return CustomerAttentionOrderPage{}, err
	}
	totalPages := customerOrderTotalPages(totalItems, pageSize)
	if (totalPages == 0 && page != 1) || (totalPages > 0 && page > totalPages) {
		return CustomerAttentionOrderPage{}, &CustomerOrderPageOutOfRangeError{TotalPages: totalPages}
	}
	orders, err := repository.pickupOrdersByInternalIDs(ctx, principal.OrganizationID, ids)
	if err != nil {
		return CustomerAttentionOrderPage{}, err
	}
	latest, err := repository.latestCustomerOrderSequence(ctx, principal.OrganizationID)
	if err != nil {
		return CustomerAttentionOrderPage{}, err
	}
	return CustomerAttentionOrderPage{
		Orders: orders, Page: page, PageSize: pageSize,
		TotalItems: totalItems, TotalPages: totalPages,
		LatestOrderSequence: strconv.FormatInt(latest, 10),
	}, nil
}

func uniqueCustomerOrderIDs(ids []string) []string {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique
}

func (repository *CustomerRepository) PickupOrdersByPublicIDs(ctx context.Context, principal CustomerPrincipal, requestedIDs []string) ([]CustomerPickupOrder, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return nil, errors.New("customer repository is not initialized")
	}
	ids := uniqueCustomerOrderIDs(requestedIDs)
	if len(ids) == 0 || len(ids) > 50 {
		return nil, errors.New("invalid pickup order id list")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT `+customerPickupOrderSelectColumns+`
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		WHERE pickup.organization_id=$1 AND pickup.public_id=ANY($2::text[])
		ORDER BY array_position($2::text[], pickup.public_id)`, principal.OrganizationID, ids)
	if err != nil {
		return nil, fmt.Errorf("load pickup orders by public ids: %w", err)
	}
	defer rows.Close()
	orders := make([]CustomerPickupOrder, 0, len(ids))
	for rows.Next() {
		order, scanErr := scanCustomerPickupOrder(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan pickup order by public id: %w", scanErr)
		}
		orders = append(orders, order)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read pickup orders by public ids: %w", err)
	}
	if len(orders) != len(ids) {
		return nil, ErrPickupNotFound
	}
	if err := repository.hydratePickupOrderStatus(ctx, orders); err != nil {
		return nil, err
	}
	return orders, nil
}

func (repository *CustomerRepository) PickupOrderStatuses(ctx context.Context, principal CustomerPrincipal, ids []string) (CustomerOrderStatuses, error) {
	orders, err := repository.PickupOrdersByPublicIDs(ctx, principal, ids)
	if err != nil {
		return CustomerOrderStatuses{}, err
	}
	attentionTotal, err := repository.countAttentionPickupOrders(ctx, principal.OrganizationID)
	if err != nil {
		return CustomerOrderStatuses{}, err
	}
	latest, err := repository.latestCustomerOrderSequence(ctx, principal.OrganizationID)
	if err != nil {
		return CustomerOrderStatuses{}, err
	}
	return CustomerOrderStatuses{
		Orders: orders, AttentionTotal: attentionTotal,
		LatestOrderSequence: strconv.FormatInt(latest, 10),
	}, nil
}
