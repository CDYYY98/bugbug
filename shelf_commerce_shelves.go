package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const shelfSnapshotCacheFor = 3 * time.Second

var (
	shelfSnapshotFlight     singleflight.Group
	shelfSnapshotMemo       sync.Map
	inventorySnapshotFlight singleflight.Group
	inventorySnapshotMemo   sync.Map
	dashboardProductFlight  singleflight.Group
	dashboardProductMemo    sync.Map
)

type inventorySnapshotCached struct {
	inventory CustomerPickupInventory
	until     time.Time
}

type dashboardProductCached struct {
	products []CustomerProduct
	until    time.Time
}

func inventoryCacheKey(product string, quantity int, bucket *time.Time, rate float64) string {
	bucketKey := ""
	if bucket != nil {
		bucketKey = bucket.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("%s|%d|%s|%.4f", product, quantity, bucketKey, rate)
}

func loadCachedInventory(key string, now time.Time) (CustomerPickupInventory, bool) {
	value, ok := inventorySnapshotMemo.Load(key)
	if !ok {
		return CustomerPickupInventory{}, false
	}
	cached, ok := value.(inventorySnapshotCached)
	if !ok || !now.Before(cached.until) {
		return CustomerPickupInventory{}, false
	}
	return cached.inventory, true
}

func rememberInventory(key string, inventory CustomerPickupInventory, now time.Time) {
	inventorySnapshotMemo.Store(key, inventorySnapshotCached{inventory: inventory, until: now.Add(shelfSnapshotCacheFor)})
}

func loadCachedDashboardProducts(now time.Time) ([]CustomerProduct, bool) {
	value, ok := dashboardProductMemo.Load("enabled")
	if !ok {
		return nil, false
	}
	cached, ok := value.(dashboardProductCached)
	if !ok || !now.Before(cached.until) {
		return nil, false
	}
	out := make([]CustomerProduct, len(cached.products))
	copy(out, cached.products)
	return out, true
}

func rememberDashboardProducts(products []CustomerProduct, now time.Time) {
	copied := make([]CustomerProduct, len(products))
	copy(copied, products)
	dashboardProductMemo.Store("enabled", dashboardProductCached{products: copied, until: now.Add(shelfSnapshotCacheFor)})
}

type shelfSnapshotCached struct {
	snapshot CustomerShelfSnapshot
	until    time.Time
}

func loadCachedShelfSnapshot(product string, now time.Time) (CustomerShelfSnapshot, bool) {
	value, ok := shelfSnapshotMemo.Load(product)
	if !ok {
		return CustomerShelfSnapshot{}, false
	}
	cached, ok := value.(shelfSnapshotCached)
	if !ok || !now.Before(cached.until) {
		return CustomerShelfSnapshot{}, false
	}
	return cached.snapshot, true
}

func rememberShelfSnapshot(product string, snapshot CustomerShelfSnapshot, now time.Time) {
	shelfSnapshotMemo.Store(product, shelfSnapshotCached{snapshot: snapshot, until: now.Add(shelfSnapshotCacheFor)})
}

func (repository *CustomerRepository) ListInventoryShelves(ctx context.Context, productCode string, now time.Time) (CustomerShelfSnapshot, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerShelfSnapshot{}, ErrPickupProduct
	}
	productCode = strings.ToLower(strings.TrimSpace(productCode))
	var enabled bool
	if err := repository.database.pool.QueryRow(ctx, `SELECT enabled FROM customer_products WHERE code = $1`, productCode).Scan(&enabled); err != nil || !enabled {
		return CustomerShelfSnapshot{}, ErrPickupProduct
	}
	deadline := minSellableDeadline(now)
	pred := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	// Produce timestamptz bucket starts in Asia/Shanghai wall-clock, then convert back
	// to absolute time so Go scans the correct instant (not a shifted UTC wall clock).
	rows, err := repository.database.pool.Query(ctx, `
		SELECT
			((date_trunc('hour', unit.expires_at AT TIME ZONE 'Asia/Shanghai')
				+ make_interval(mins => (EXTRACT(MINUTE FROM unit.expires_at AT TIME ZONE 'Asia/Shanghai')::int / 10) * 10)
			) AT TIME ZONE 'Asia/Shanghai') AS bucket_start,
			COALESCE(
				min(unit.expires_at) FILTER (WHERE `+pred+`),
				min(unit.expires_at)
			) AS min_expires_at,
			COALESCE(
				min(unit.effective_from) FILTER (WHERE `+pred+`),
				min(unit.effective_from)
			) AS min_effective_from,
			count(*) FILTER (WHERE `+pred+`)::int AS available,
			count(*) FILTER (WHERE unit.status IN ('reserved','delivered'))::int AS sold,
			COALESCE(FLOOR(EXTRACT(EPOCH FROM (min(unit.expires_at) FILTER (WHERE `+pred+`) - $3)))::int, 0) AS min_remain,
			COALESCE(FLOOR(EXTRACT(EPOCH FROM (max(unit.expires_at) FILTER (WHERE `+pred+`) - $3)))::int, 0) AS max_remain
		FROM supply_units AS unit
		JOIN supply_identities AS identity ON identity.id = unit.identity_id
		WHERE unit.capability_code = $1
			AND (
				(`+pred+`)
				OR (
					unit.status IN ('reserved','delivered')
					AND unit.updated_at >= $3::timestamptz - interval '1 hour'
				)
			)
		GROUP BY 1
		HAVING count(*) FILTER (WHERE `+pred+`) > 0
			OR count(*) FILTER (WHERE unit.status IN ('reserved','delivered')) > 0
		ORDER BY 1`, productCode, deadline, now.UTC())
	if err != nil {
		return CustomerShelfSnapshot{}, fmt.Errorf("list shelf buckets: %w", err)
	}
	defer rows.Close()
	out := CustomerShelfSnapshot{ProductCode: productCode, Buckets: make([]CustomerShelfBucket, 0), AsOf: now.UTC()}
	for rows.Next() {
		var bucketStart, minExpires, minEffective time.Time
		var available, sold, minRemain, maxRemain int
		if err := rows.Scan(&bucketStart, &minExpires, &minEffective, &available, &sold, &minRemain, &maxRemain); err != nil {
			return CustomerShelfSnapshot{}, err
		}
		if minRemain < 0 {
			minRemain = 0
		}
		if maxRemain < 0 {
			maxRemain = 0
		}
		normalized := expiryBucketStart(bucketStart)
		out.Buckets = append(out.Buckets, CustomerShelfBucket{
			BucketStart:             normalized,
			DepartureAt:             shelfDepartureAt(productCode, minExpires, minEffective).In(shelfLocation),
			Available:               available,
			Sold:                    sold,
			MinimumRemainingSeconds: minRemain,
			MaximumRemainingSeconds: maxRemain,
		})
	}
	if err := rows.Err(); err != nil {
		return CustomerShelfSnapshot{}, err
	}
	return out, nil
}
