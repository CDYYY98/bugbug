package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	minSellableRemaining      = 10 * time.Minute
	shelfBucketWidth          = 10 * time.Minute
	shelfSoldLookback         = time.Hour
	pickupPriorityAuto        = 1
	pickupPriorityManual      = 2
	pickupSourceManual        = "manual"
	pickupSourceAutoReplenish = "auto_replenish"
)

var shelfLocation = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

func expiryBucketStart(expiresAt time.Time) time.Time {
	local := expiresAt.In(shelfLocation)
	minute := local.Minute() - (local.Minute() % 10)
	return time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), minute, 0, 0, shelfLocation)
}

func minSellableDeadline(now time.Time) time.Time {
	return now.UTC().Add(minSellableRemaining)
}

type CustomerShelfBucket struct {
	BucketStart             time.Time `json:"bucket_start"`
	DepartureAt             time.Time `json:"departure_at,omitempty"`
	Available               int       `json:"available"`
	Sold                    int       `json:"sold"`
	MinimumRemainingSeconds int       `json:"minimum_remaining_seconds,omitempty"`
	MaximumRemainingSeconds int       `json:"maximum_remaining_seconds,omitempty"`
}

func shelfBucketKeep(available, sold int, lastSoldAt time.Time, now time.Time) bool {
	if available > 0 {
		return true
	}
	return sold > 0 && !lastSoldAt.IsZero() && !lastSoldAt.Before(now.Add(-shelfSoldLookback))
}

type CustomerShelfSnapshot struct {
	ProductCode string                `json:"product"`
	Buckets     []CustomerShelfBucket `json:"buckets"`
	AsOf        time.Time             `json:"as_of"`
}

const sellableUnitPredicate = `
	unit.status = 'ready'
	AND unit.expires_at >= $DEADLINE
	AND identity.status = 'ready'
	AND COALESCE(identity.workspace_external_id, '') <> ''
	AND EXISTS (
		SELECT 1
		FROM supply_credential_revisions AS credential
		WHERE credential.identity_id = unit.identity_id
			AND credential.kind = 'session'
			AND credential.revoked_at IS NULL
			AND (
				credential.secret_ref LIKE 'redis:sub2:workspace:%'
				OR credential.secret_ref LIKE 'redis:sub2:v1:%'
			)
	)
	AND NOT EXISTS (
		SELECT 1 FROM chatgpt_workspace_kill killed
		WHERE killed.workspace_id = lower(identity.workspace_external_id)
	)
	AND NOT EXISTS (
		SELECT 1 FROM hub_workspace_kill killed
		WHERE killed.workspace_id = lower(identity.workspace_external_id)
		  AND killed.state = 'killed'
	)
	AND NOT EXISTS (
		SELECT 1 FROM workspace_supply_suppressions suppression
		WHERE suppression.workspace_id = lower(btrim(identity.workspace_external_id))
		  AND suppression.state = 'active'
	)`

func withDeadlinePlaceholder(sql string, argIndex int) string {
	return strings.ReplaceAll(sql, "$DEADLINE", fmt.Sprintf("$%d", argIndex))
}

type AdminIngressWave struct {
	BucketStart time.Time `json:"bucket_start"`
	Count       int       `json:"count"`
}

func (repository *CustomerRepository) ListIngressWaves(ctx context.Context, productCode string, limit int) ([]AdminIngressWave, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, ErrPickupProduct
	}
	if limit < 1 || limit > 200 {
		limit = 48
	}
	productCode = strings.ToLower(strings.TrimSpace(productCode))
	rows, err := repository.database.pool.Query(ctx, `
		SELECT identity.first_seen_at
		FROM supply_units AS unit
		JOIN supply_identities AS identity ON identity.id = unit.identity_id
		WHERE ($1 = '' OR unit.capability_code = $1)
		ORDER BY identity.first_seen_at DESC
		LIMIT 5000`, productCode)
	if err != nil {
		return nil, fmt.Errorf("list ingress waves: %w", err)
	}
	defer rows.Close()
	counts := map[int64]int{}
	order := make([]int64, 0)
	for rows.Next() {
		var seen time.Time
		if err := rows.Scan(&seen); err != nil {
			return nil, err
		}
		bucket := expiryBucketStart(seen)
		key := bucket.Unix()
		if _, ok := counts[key]; !ok {
			order = append(order, key)
		}
		counts[key]++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]AdminIngressWave, 0, len(order))
	for _, key := range order {
		if len(out) >= limit {
			break
		}
		out = append(out, AdminIngressWave{BucketStart: time.Unix(key, 0).In(shelfLocation), Count: counts[key]})
	}
	return out, nil
}

func bucketBounds(bucketStart time.Time) (time.Time, time.Time) {
	start := bucketStart.In(shelfLocation)
	start = time.Date(start.Year(), start.Month(), start.Day(), start.Hour(), start.Minute()-start.Minute()%10, 0, 0, shelfLocation)
	return start, start.Add(shelfBucketWidth)
}

type lockedSupplyUnit struct {
	ID        string
	ExpiresAt time.Time
}

// lockProductSupplyWorkspaces takes the same workspace advisory locks that a
// suppression transaction takes before it mutates inventory. It deliberately
// covers every non-terminal unit for the product, rather than only the first
// page of currently-ready units: SKIP LOCKED can make a concurrent pickup fall
// through to another workspace while the first candidate is being finalized.
func lockProductSupplyWorkspaces(ctx context.Context, tx pgx.Tx, productCode string, now time.Time) error {
	productCode = strings.ToLower(strings.TrimSpace(productCode))
	if productCode == "" {
		return nil
	}
	// Keep the candidate-workspace enumeration and later unit selection in the
	// same product critical section. Upload finalisation takes this lock before
	// inserting supply, so a previously unseen workspace cannot appear between
	// this query and lockSellableUnits.
	if err := lockSupplyProductsTx(ctx, tx, []string{productCode}); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT lower(btrim(identity.workspace_external_id))
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE unit.capability_code=$1
		  AND unit.status IN ('verifying','ready','reserved','quarantined')
		  AND unit.expires_at >= $2
		  AND NULLIF(btrim(identity.workspace_external_id),'') IS NOT NULL
		ORDER BY 1`, productCode, minSellableDeadline(now))
	if err != nil {
		return fmt.Errorf("load product supply workspaces: %w", err)
	}
	defer rows.Close()
	workspaceIDs := make([]string, 0, 32)
	for rows.Next() {
		var workspaceID string
		if err := rows.Scan(&workspaceID); err != nil {
			return fmt.Errorf("scan product supply workspace: %w", err)
		}
		workspaceIDs = append(workspaceIDs, workspaceID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read product supply workspaces: %w", err)
	}
	if err := lockWorkspaceSuppressionsTx(ctx, tx, workspaceIDs); err != nil {
		return err
	}
	return nil
}

func lockSellableUnits(ctx context.Context, tx pgx.Tx, productCode string, quantity int, now time.Time, bucketStart *time.Time, freshAfter *time.Time, freshestFirst bool) ([]lockedSupplyUnit, error) {
	deadline := minSellableDeadline(now)
	orderBy := "unit.expires_at ASC, unit.id ASC"
	if freshestFirst {
		orderBy = "unit.expires_at DESC, unit.id ASC"
	}
	args := []any{productCode, deadline}
	pred := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	filters := `
		FROM supply_units AS unit
		JOIN supply_identities AS identity ON identity.id = unit.identity_id
		WHERE unit.capability_code = $1
			AND ` + pred
	if bucketStart != nil {
		start, end := bucketBounds(*bucketStart)
		args = append(args, start.UTC(), end.UTC())
		filters += fmt.Sprintf(" AND unit.expires_at >= $%d AND unit.expires_at < $%d", len(args)-1, len(args))
	}
	if freshAfter != nil {
		args = append(args, freshAfter.UTC())
		filters += fmt.Sprintf(" AND unit.expires_at >= $%d", len(args))
	}
	args = append(args, quantity)
	query := fmt.Sprintf(`
		SELECT unit.id, unit.expires_at
		%s
		ORDER BY %s
		FOR UPDATE OF unit SKIP LOCKED
		LIMIT $%d`, filters, orderBy, len(args))
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]lockedSupplyUnit, 0, quantity)
	for rows.Next() {
		var item lockedSupplyUnit
		if err := rows.Scan(&item.ID, &item.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
