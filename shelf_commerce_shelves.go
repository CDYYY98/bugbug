package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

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
				min(unit.effective_from) FILTER (WHERE `+pred+`),
				min(unit.effective_from)
			) AS departure_at,
			count(*) FILTER (WHERE `+pred+`)::int AS available,
			count(*) FILTER (WHERE unit.status IN ('reserved','delivered'))::int AS sold,
			COALESCE(FLOOR(EXTRACT(EPOCH FROM (min(unit.expires_at) FILTER (WHERE `+pred+`) - $3)))::int, 0) AS min_remain,
			COALESCE(FLOOR(EXTRACT(EPOCH FROM (max(unit.expires_at) FILTER (WHERE `+pred+`) - $3)))::int, 0) AS max_remain
		FROM supply_units AS unit
		JOIN supply_identities AS identity ON identity.id = unit.identity_id
		WHERE unit.capability_code = $1
			AND (
				(`+pred+`)
				OR unit.status IN ('reserved','delivered')
			)
		GROUP BY 1
		HAVING count(*) FILTER (WHERE `+pred+`) > 0
			OR (
				count(*) FILTER (WHERE unit.status IN ('reserved','delivered')) > 0
				AND max(unit.updated_at) FILTER (WHERE unit.status IN ('reserved','delivered')) >= $3::timestamptz - interval '1 hour'
			)
		ORDER BY 1`, productCode, deadline, now.UTC())
	if err != nil {
		return CustomerShelfSnapshot{}, fmt.Errorf("list shelf buckets: %w", err)
	}
	defer rows.Close()
	out := CustomerShelfSnapshot{ProductCode: productCode, Buckets: make([]CustomerShelfBucket, 0), AsOf: now.UTC()}
	for rows.Next() {
		var bucketStart, departureAt time.Time
		var available, sold, minRemain, maxRemain int
		if err := rows.Scan(&bucketStart, &departureAt, &available, &sold, &minRemain, &maxRemain); err != nil {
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
			DepartureAt:             departureAt.In(shelfLocation),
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
