package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

var ErrSupplyDemandUnavailable = errors.New("supply demand snapshot is unavailable")

const (
	adminSupplyDemandCacheTTL     = 3 * time.Second
	adminSupplyDemandQueryTimeout = 3 * time.Second
)

type AdminSupplyProductDemand struct {
	ProductCode                  string     `json:"product_code"`
	ProductName                  string     `json:"product_name,omitempty"`
	ActiveOrderCount             int        `json:"active_order_count"`
	ConfirmedOutstanding         int        `json:"confirmed_outstanding"`
	AutoReplenishOutstanding     int        `json:"auto_replenish_outstanding"`
	ManualOutstanding            int        `json:"manual_outstanding"`
	AllocatedInFlight            int        `json:"allocated_in_flight"`
	SellableReady                int        `json:"sellable_ready"`
	RecommendedSupply            int        `json:"recommended_supply"`
	ExpiringWithin10m            int        `json:"expiring_within_10m"`
	EarliestReservationExpiresAt *time.Time `json:"earliest_reservation_expires_at,omitempty"`
}

type AdminSupplyDemandSnapshot struct {
	AsOf                   time.Time                  `json:"as_of"`
	TotalRecommendedSupply int                        `json:"total_recommended_supply"`
	Products               []AdminSupplyProductDemand `json:"products"`
}

type adminSupplyDemandCacheEntry struct {
	snapshot AdminSupplyDemandSnapshot
	until    time.Time
}

type adminSupplyDemandCache struct {
	mu     sync.RWMutex
	entry  adminSupplyDemandCacheEntry
	flight singleflight.Group
}

type adminSupplyDemandSnapshotLoader func(context.Context, time.Time) (AdminSupplyDemandSnapshot, error)

// Supply demand is a platform-wide view. Only the highest backend role may
// read it; lower roles are scoped to their own operational surfaces.
func canViewGlobalSupplyDemand(actor AdminActor) bool {
	return actor.can(adminRoleAdmin)
}

func cloneAdminSupplyDemandSnapshot(snapshot AdminSupplyDemandSnapshot) AdminSupplyDemandSnapshot {
	if snapshot.Products == nil {
		return snapshot
	}
	products := make([]AdminSupplyProductDemand, len(snapshot.Products))
	copy(products, snapshot.Products)
	for index := range products {
		if products[index].EarliestReservationExpiresAt == nil {
			continue
		}
		deadline := *products[index].EarliestReservationExpiresAt
		products[index].EarliestReservationExpiresAt = &deadline
	}
	snapshot.Products = products
	return snapshot
}

func (cache *adminSupplyDemandCache) load(now time.Time) (AdminSupplyDemandSnapshot, bool) {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if !now.Before(cache.entry.until) {
		return AdminSupplyDemandSnapshot{}, false
	}
	return cloneAdminSupplyDemandSnapshot(cache.entry.snapshot), true
}

func (cache *adminSupplyDemandCache) remember(snapshot AdminSupplyDemandSnapshot, now time.Time) {
	cache.mu.Lock()
	cache.entry = adminSupplyDemandCacheEntry{
		snapshot: cloneAdminSupplyDemandSnapshot(snapshot),
		until:    now.Add(adminSupplyDemandCacheTTL),
	}
	cache.mu.Unlock()
}

func (s *Server) loadAdminSupplyDemandSnapshot(loader adminSupplyDemandSnapshotLoader) (AdminSupplyDemandSnapshot, error) {
	now := time.Now()
	if snapshot, ok := s.supplyDemandCache.load(now); ok {
		return snapshot, nil
	}
	result, err, _ := s.supplyDemandCache.flight.Do("global", func() (any, error) {
		if snapshot, ok := s.supplyDemandCache.load(time.Now()); ok {
			return snapshot, nil
		}
		baseContext := s.workerContext
		if baseContext == nil {
			baseContext = context.Background()
		}
		ctx, cancel := context.WithTimeout(baseContext, adminSupplyDemandQueryTimeout)
		defer cancel()
		snapshot, err := loader(ctx, time.Now())
		if err != nil {
			return nil, err
		}
		s.supplyDemandCache.remember(snapshot, time.Now())
		return snapshot, nil
	})
	if err != nil {
		return AdminSupplyDemandSnapshot{}, err
	}
	return cloneAdminSupplyDemandSnapshot(result.(AdminSupplyDemandSnapshot)), nil
}

// adminSupplyDemandQuery returns one statement so orders, allocations, and
// inventory are all evaluated from the same PostgreSQL statement snapshot.
// Bucket-pinned orders consume only ready inventory from that exact 10-minute
// expiry bucket; only the inventory left after those matches can serve flexible
// orders.
func adminSupplyDemandQuery() string {
	predicate := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	return fmt.Sprintf(`
		WITH snapshot AS MATERIALIZED (
			SELECT $1::timestamptz AS as_of, $2::timestamptz AS sellable_deadline
		),
		eligible_order_base AS MATERIALIZED (
			SELECT pickup.id AS order_id,
			       pickup.product_id,
			       pickup.source,
			       pickup.outstanding_quantity,
			       LEAST(pickup.reservation_expires_at, hold.expires_at) AS reservation_expires_at,
			       CASE
			         WHEN pickup.expiry_bucket_start IS NULL THEN NULL
			         ELSE to_timestamp(floor(extract(epoch FROM pickup.expiry_bucket_start) / 600) * 600)
			       END AS expiry_bucket_start
			FROM customer_pickup_orders pickup
			JOIN customer_wallet_holds hold
			  ON hold.id=pickup.hold_id
			 AND hold.commerce_order_id=pickup.id
			CROSS JOIN snapshot clock
			WHERE pickup.state IN ('waiting_inventory','partial','ready')
			  AND pickup.outstanding_quantity > 0
			  AND pickup.reservation_expires_at > clock.as_of
			  AND hold.state='held'
			  AND hold.expires_at > clock.as_of
			  AND hold.original_fen > hold.captured_fen + hold.released_fen
		),
		valid_allocations AS MATERIALIZED (
			SELECT demand.order_id, COUNT(*)::bigint AS allocation_count
			FROM eligible_order_base demand
			JOIN supply_delivery_batches batch
			  ON batch.commerce_order_id=demand.order_id
			 AND batch.state IN ('allocating','rendering','delivering','partial','reserved','preparing','retryable','uncertain')
			JOIN supply_delivery_items item
			  ON item.batch_id=batch.id
			 AND item.state IN ('allocated','rendered','reserved','prepared','uncertain')
			JOIN supply_allocations allocation
			  ON allocation.delivery_item_id=item.id
			 AND allocation.state='active'
			JOIN supply_units allocated_unit
			  ON allocated_unit.id=allocation.supply_unit_id
			 AND allocated_unit.id=item.supply_unit_id
			 AND allocated_unit.status='reserved'
			JOIN customer_products demand_product
			  ON demand_product.id=demand.product_id
			 AND demand_product.code=allocated_unit.capability_code
			JOIN supply_identities allocated_identity
			  ON allocated_identity.id=allocated_unit.identity_id
			CROSS JOIN snapshot clock
			WHERE allocation.lease_until > clock.as_of
			  AND allocated_unit.expires_at >= clock.sellable_deadline
			  AND allocated_identity.status='ready'
			  AND COALESCE(allocated_identity.workspace_external_id, '') <> ''
			  AND (
				demand.expiry_bucket_start IS NULL
				OR (
				  allocated_unit.expires_at >= demand.expiry_bucket_start
				  AND allocated_unit.expires_at < demand.expiry_bucket_start + interval '10 minutes'
				)
			  )
			  AND EXISTS (
				SELECT 1
				FROM supply_credential_revisions credential
				WHERE credential.identity_id=allocated_unit.identity_id
				  AND credential.kind='session'
				  AND credential.revoked_at IS NULL
				  AND (
					credential.secret_ref LIKE 'redis:sub2:workspace:%%'
					OR credential.secret_ref LIKE 'redis:sub2:v1:%%'
				  )
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM chatgpt_workspace_kill killed
				WHERE killed.workspace_id=lower(btrim(allocated_identity.workspace_external_id))
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM hub_workspace_kill killed
				WHERE killed.workspace_id=lower(btrim(allocated_identity.workspace_external_id))
				  AND killed.state='killed'
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM workspace_supply_suppressions suppression
				WHERE suppression.workspace_id=lower(btrim(allocated_identity.workspace_external_id))
				  AND suppression.state='active'
			  )
			GROUP BY demand.order_id
		),
		eligible_orders AS MATERIALIZED (
			SELECT demand.*,
			       LEAST(
			         demand.outstanding_quantity::bigint,
			         COALESCE(allocation.allocation_count, 0)
			       )::bigint AS allocated_in_flight
			FROM eligible_order_base demand
			LEFT JOIN valid_allocations allocation ON allocation.order_id=demand.order_id
		),
		order_totals AS (
			SELECT demand.product_id,
			       COUNT(*)::bigint AS active_order_count,
			       SUM(demand.outstanding_quantity)::bigint AS confirmed_outstanding,
			       SUM(demand.outstanding_quantity) FILTER (
			         WHERE demand.source='auto_replenish'
			       )::bigint AS auto_replenish_outstanding,
			       SUM(demand.outstanding_quantity) FILTER (
			         WHERE demand.source='manual'
			       )::bigint AS manual_outstanding,
			       SUM(demand.allocated_in_flight)::bigint AS allocated_in_flight,
			       SUM(
			         GREATEST(demand.outstanding_quantity::bigint-demand.allocated_in_flight, 0)
			   ) FILTER (
			         WHERE demand.reservation_expires_at <= clock.as_of + interval '10 minutes'
			       )::bigint AS expiring_within_10m,
			       MIN(demand.reservation_expires_at) FILTER (
			         WHERE demand.outstanding_quantity::bigint > demand.allocated_in_flight
			       ) AS earliest_reservation_expires_at
			FROM eligible_orders demand
			CROSS JOIN snapshot clock
			GROUP BY demand.product_id
		),
		sellable_units AS MATERIALIZED (
			SELECT unit.id, product.id AS product_id, unit.expires_at
			FROM supply_units unit
			JOIN supply_identities identity ON identity.id=unit.identity_id
			JOIN customer_products product ON product.code=unit.capability_code
			WHERE %s
		),
		sellable_totals AS (
			SELECT product_id, COUNT(*)::bigint AS sellable_ready
			FROM sellable_units
			GROUP BY product_id
		),
		pinned_need AS (
			SELECT demand.product_id,
			       demand.expiry_bucket_start AS bucket_start,
			       SUM(
			         GREATEST(demand.outstanding_quantity::bigint-demand.allocated_in_flight, 0)
			       )::bigint AS net_need
			FROM eligible_orders demand
			WHERE demand.expiry_bucket_start IS NOT NULL
			GROUP BY demand.product_id, demand.expiry_bucket_start
		),
		pinned_bucket_matches AS (
			SELECT need.product_id,
			       need.bucket_start,
			       need.net_need,
			       COUNT(unit.id)::bigint AS sellable_in_bucket
			FROM pinned_need need
			LEFT JOIN sellable_units unit
			  ON unit.product_id=need.product_id
			 AND unit.expires_at >= need.bucket_start
			 AND unit.expires_at < need.bucket_start + interval '10 minutes'
			GROUP BY need.product_id, need.bucket_start, need.net_need
		),
		pinned_totals AS (
			SELECT product_id,
			       SUM(LEAST(net_need, sellable_in_bucket))::bigint AS inventory_reserved_for_pinned,
			       SUM(GREATEST(net_need-sellable_in_bucket, 0))::bigint AS pinned_gap
			FROM pinned_bucket_matches
			GROUP BY product_id
		),
		flexible_need AS (
			SELECT demand.product_id,
			       SUM(
			         GREATEST(demand.outstanding_quantity::bigint-demand.allocated_in_flight, 0)
			       )::bigint AS net_need
			FROM eligible_orders demand
			WHERE demand.expiry_bucket_start IS NULL
			GROUP BY demand.product_id
		),
		product_gap AS (
			SELECT product.id AS product_id,
			       COALESCE(pinned.pinned_gap, 0)
			       + GREATEST(
			           COALESCE(flexible.net_need, 0)
			           - GREATEST(
			               COALESCE(stock.sellable_ready, 0)
			               - COALESCE(pinned.inventory_reserved_for_pinned, 0),
			               0
			             ),
			           0
			         ) AS recommended_supply
			FROM customer_products product
			LEFT JOIN sellable_totals stock ON stock.product_id=product.id
			LEFT JOIN pinned_totals pinned ON pinned.product_id=product.id
			LEFT JOIN flexible_need flexible ON flexible.product_id=product.id
		)
		SELECT clock.as_of,
		       product.code,
		       product.name,
		       COALESCE(orders.active_order_count, 0),
		       COALESCE(orders.confirmed_outstanding, 0),
		       COALESCE(orders.auto_replenish_outstanding, 0),
		       COALESCE(orders.manual_outstanding, 0),
		       COALESCE(orders.allocated_in_flight, 0),
		       COALESCE(stock.sellable_ready, 0),
		       COALESCE(gap.recommended_supply, 0),
		       COALESCE(orders.expiring_within_10m, 0),
		       orders.earliest_reservation_expires_at
		FROM customer_products product
		CROSS JOIN snapshot clock
		LEFT JOIN order_totals orders ON orders.product_id=product.id
		LEFT JOIN sellable_totals stock ON stock.product_id=product.id
		LEFT JOIN product_gap gap ON gap.product_id=product.id
		WHERE product.enabled
		   OR orders.product_id IS NOT NULL
		   OR COALESCE(stock.sellable_ready, 0) > 0
		ORDER BY COALESCE(gap.recommended_supply, 0) DESC, product.code`, predicate)
}

func (repository *CustomerRepository) GetSupplyDemandSnapshot(ctx context.Context, now time.Time) (AdminSupplyDemandSnapshot, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AdminSupplyDemandSnapshot{}, ErrSupplyDemandUnavailable
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	snapshot := AdminSupplyDemandSnapshot{
		AsOf:     now,
		Products: make([]AdminSupplyProductDemand, 0),
	}
	rows, err := repository.database.pool.Query(
		ctx,
		adminSupplyDemandQuery(),
		now,
		minSellableDeadline(now),
	)
	if err != nil {
		return AdminSupplyDemandSnapshot{}, fmt.Errorf("query supply demand snapshot: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var product AdminSupplyProductDemand
		var asOf time.Time
		if err := rows.Scan(
			&asOf,
			&product.ProductCode,
			&product.ProductName,
			&product.ActiveOrderCount,
			&product.ConfirmedOutstanding,
			&product.AutoReplenishOutstanding,
			&product.ManualOutstanding,
			&product.AllocatedInFlight,
			&product.SellableReady,
			&product.RecommendedSupply,
			&product.ExpiringWithin10m,
			&product.EarliestReservationExpiresAt,
		); err != nil {
			return AdminSupplyDemandSnapshot{}, fmt.Errorf("scan supply demand snapshot: %w", err)
		}
		snapshot.AsOf = asOf.UTC()
		snapshot.TotalRecommendedSupply += product.RecommendedSupply
		snapshot.Products = append(snapshot.Products, product)
	}
	if err := rows.Err(); err != nil {
		return AdminSupplyDemandSnapshot{}, fmt.Errorf("read supply demand snapshot: %w", err)
	}
	return snapshot, nil
}

func (s *Server) adminSupplyDemand(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	// The snapshot combines all customers and inventory. Operators, viewers,
	// and finance users must not receive this global supply view.
	if !canViewGlobalSupplyDemand(actor) {
		writeError(w, ErrAdminForbidden, http.StatusForbidden)
		return
	}
	snapshot, err := s.loadAdminSupplyDemandSnapshot(s.customers.GetSupplyDemandSnapshot)
	if err != nil {
		writeError(w, errors.New("supply demand snapshot is temporarily unavailable"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, snapshot, http.StatusOK)
}
