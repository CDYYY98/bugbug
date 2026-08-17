package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

type allocationLockedUnit struct {
	ID          string
	IdentityID  string
	WorkspaceID string
	Email       string
	SecretRef   string
	Fingerprint string
	ExpiresAt   time.Time
}

type allocationLockedOrder struct {
	ID                 string
	PublicID           string
	OrgID              string
	HoldID             string
	Source             string
	State              string
	Outstanding        int
	BillingBaseSeconds int
	UnitPriceFen       int64
	Deadline           time.Time
	CreatedAt          time.Time
	HoldExpires        time.Time
	HoldState          string
	HasActiveBatch     bool
}

func (repository *CustomerRepository) fireAllocationWave(ctx context.Context, productID string, now time.Time) (int, bool, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || productID == "" {
		return 0, false, errors.New("allocation wave is not initialized")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, false, fmt.Errorf("begin allocation wave: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", allocationAssignTimeout().Milliseconds())); err != nil {
		return 0, false, fmt.Errorf("set allocation statement timeout: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_product_allocation_leases(product_id, owner_id, lease_token, lease_until, created_at, updated_at)
		VALUES ($1::uuid, '', '00000000-0000-4000-8000-000000000001', TIMESTAMPTZ 'epoch', $2, $2)
		ON CONFLICT (product_id) DO NOTHING`, productID, now.UTC()); err != nil {
		return 0, false, fmt.Errorf("ensure allocation lease row: %w", err)
	}

	ownerID, err := newSupplyID()
	if err != nil {
		return 0, false, err
	}
	leaseToken, err := newSupplyID()
	if err != nil {
		return 0, false, err
	}
	leaseUntil := now.UTC().Add(allocationLeaseTTL())
	var leasedID string
	err = tx.QueryRow(ctx, `
		UPDATE supply_product_allocation_leases lease
		SET owner_id=$2, lease_token=$3::uuid, lease_until=$4, updated_at=$5
		FROM (
			SELECT ctid
			FROM supply_product_allocation_leases
			WHERE product_id=$1::uuid AND lease_until < clock_timestamp()
			FOR UPDATE SKIP LOCKED
		) locked
		WHERE lease.ctid=locked.ctid
		RETURNING lease.product_id::text`, productID, ownerID, leaseToken, leaseUntil, now.UTC()).Scan(&leasedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("acquire allocation lease: %w", err)
	}

	var dueAt *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT due_at FROM supply_product_allocation_waves WHERE product_id=$1::uuid`, productID).Scan(&dueAt); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, true, fmt.Errorf("load allocation wave: %w", err)
	}
	if dueAt == nil || dueAt.After(now.UTC()) {
		if _, err := tx.Exec(ctx, `
			UPDATE supply_product_allocation_leases
			SET lease_until=clock_timestamp(), updated_at=clock_timestamp()
			WHERE product_id=$1::uuid AND lease_token=$2::uuid`, productID, leaseToken); err != nil {
			return 0, true, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, true, err
		}
		return 0, true, nil
	}

	var productCode string
	if err := tx.QueryRow(ctx, `SELECT code FROM customer_products WHERE id=$1::uuid`, productID).Scan(&productCode); err != nil {
		return 0, true, fmt.Errorf("load allocation product: %w", err)
	}

	claimants, err := repository.snapshotAllocationClaimants(ctx, tx, productID, now)
	if err != nil {
		return 0, true, err
	}
	if len(claimants) == 0 {
		if err := repository.finishAllocationWave(ctx, tx, productID, leaseToken, now, false); err != nil {
			return 0, true, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, true, err
		}
		return 0, true, nil
	}

	candidates, err := repository.listAllocationCandidateUnits(ctx, tx, productCode, now, allocationMaxUnitsPerWave())
	if err != nil {
		return 0, true, err
	}
	if len(candidates) == 0 {
		if err := repository.concludeAllocationWave(ctx, tx, productID, productCode, leaseToken, now); err != nil {
			return 0, true, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, true, err
		}
		return 0, true, nil
	}

	if err := lockSupplyProductsSharedTx(ctx, tx, []string{productCode}); err != nil {
		return 0, true, err
	}
	workspaceIDs := make([]string, 0, len(candidates))
	for _, unit := range candidates {
		workspaceIDs = append(workspaceIDs, unit.WorkspaceID)
	}
	if err := lockWorkspaceSuppressionsTx(ctx, tx, workspaceIDs); err != nil {
		return 0, true, err
	}

	orgIDs := allocationSelectOrgIDs(claimants, allocationMaxShareOrgsPerWave())
	if len(orgIDs) == 0 {
		if err := repository.concludeAllocationWave(ctx, tx, productID, productCode, leaseToken, now); err != nil {
			return 0, true, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, true, err
		}
		return 0, true, nil
	}

	orders, err := repository.lockAllocationOrders(ctx, tx, productID, orgIDs, now)
	if err != nil {
		return 0, true, err
	}
	if err := repository.cancelExpiredAllocationOrders(ctx, tx, orders, now); err != nil {
		return 0, true, err
	}
	liveClaimants, liveOrders := allocationClaimantsFromLockedOrders(orders, now)
	if len(liveClaimants) == 0 {
		if err := repository.concludeAllocationWave(ctx, tx, productID, productCode, leaseToken, now); err != nil {
			return 0, true, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, true, err
		}
		return 0, true, nil
	}

	lockedUnits, err := repository.lockAllocationCandidateUnits(ctx, tx, productCode, candidates, now)
	if err != nil {
		return 0, true, err
	}
	if len(lockedUnits) == 0 {
		if err := repository.concludeAllocationWave(ctx, tx, productID, productCode, leaseToken, now); err != nil {
			return 0, true, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, true, err
		}
		return 0, true, nil
	}

	shares := hamiltonShares(len(lockedUnits), liveClaimants)
	assigned, err := repository.assignAllocationUnits(ctx, tx, liveClaimants, liveOrders, shares, lockedUnits, now)
	if err != nil {
		return 0, true, err
	}
	if err := repository.concludeAllocationWave(ctx, tx, productID, productCode, leaseToken, now); err != nil {
		return 0, true, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, true, fmt.Errorf("commit allocation wave: %w", err)
	}
	return assigned, true, nil
}

func (repository *CustomerRepository) concludeAllocationWave(ctx context.Context, tx pgx.Tx, productID, productCode, leaseToken string, now time.Time) error {
	reschedule, err := repository.allocationWaveShouldReschedule(ctx, tx, productID, productCode, now)
	if err != nil {
		return err
	}
	return repository.finishAllocationWave(ctx, tx, productID, leaseToken, now, reschedule)
}

func (repository *CustomerRepository) finishAllocationWave(ctx context.Context, tx pgx.Tx, productID, leaseToken string, now time.Time, reschedule bool) error {
	var due any
	if reschedule {
		due = now.UTC().Add(allocationPoolDwell())
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_product_allocation_waves(product_id, due_at, last_fired_at, created_at, updated_at)
		VALUES ($1::uuid, $3, $2, $2, $2)
		ON CONFLICT (product_id) DO UPDATE
		SET due_at=EXCLUDED.due_at, last_fired_at=$2, updated_at=$2`, productID, now.UTC(), due); err != nil {
		return fmt.Errorf("update allocation wave: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_product_allocation_leases
		SET lease_until=clock_timestamp(), updated_at=clock_timestamp()
		WHERE product_id=$1::uuid AND lease_token=$2::uuid`, productID, leaseToken); err != nil {
		return fmt.Errorf("release allocation lease: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) allocationWaveShouldReschedule(ctx context.Context, tx pgx.Tx, productID, productCode string, now time.Time) (bool, error) {
	var hasDemand, hasSellable bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM customer_pickup_orders pickup
			JOIN customer_wallet_holds hold ON hold.id=pickup.hold_id
			WHERE pickup.product_id=$1::uuid
			  AND pickup.expiry_bucket_start IS NULL
			  AND pickup.state IN ('waiting_inventory','partial','ready')
			  AND pickup.outstanding_quantity > 0
			  AND pickup.reservation_expires_at > $2
			  AND hold.state='held'
			  AND hold.expires_at > $2
			  AND NOT EXISTS (
				SELECT 1 FROM supply_delivery_batches batch
				WHERE batch.commerce_order_id=pickup.id
				  AND batch.state IN ('reserved','preparing','retryable')
			  )
		)`, productID, now.UTC()).Scan(&hasDemand); err != nil {
		return false, fmt.Errorf("check remaining allocation demand: %w", err)
	}
	if !hasDemand {
		return false, nil
	}
	deadline := minSellableDeadline(now)
	predicate := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	if err := tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT EXISTS (
			SELECT 1
			FROM supply_units unit
			JOIN supply_identities identity ON identity.id=unit.identity_id
			WHERE unit.capability_code=$1 AND unit.status='ready' AND %s
		)`, predicate), productCode, deadline).Scan(&hasSellable); err != nil {
		return false, fmt.Errorf("check remaining allocation stock: %w", err)
	}
	return hasSellable, nil
}

func (repository *CustomerRepository) snapshotAllocationClaimants(ctx context.Context, tx pgx.Tx, productID string, now time.Time) ([]allocationClaimant, error) {
	rows, err := tx.Query(ctx, `
		SELECT pickup.organization_id::text,
		       SUM(pickup.outstanding_quantity)::int,
		       MIN(LEAST(pickup.reservation_expires_at, hold.expires_at))
		FROM customer_pickup_orders pickup
		JOIN customer_wallet_holds hold ON hold.id=pickup.hold_id
		WHERE pickup.product_id=$1::uuid
		  AND pickup.expiry_bucket_start IS NULL
		  AND pickup.state IN ('waiting_inventory','partial','ready')
		  AND pickup.outstanding_quantity > 0
		  AND pickup.reservation_expires_at > $2
		  AND hold.state='held'
		  AND hold.expires_at > $2
		  AND NOT EXISTS (
			SELECT 1 FROM supply_delivery_batches batch
			WHERE batch.commerce_order_id=pickup.id
			  AND batch.state IN ('reserved','preparing','retryable')
		  )
		GROUP BY pickup.organization_id
		ORDER BY pickup.organization_id`, productID, now.UTC())
	if err != nil {
		return nil, fmt.Errorf("snapshot allocation demand: %w", err)
	}
	defer rows.Close()
	claimants := make([]allocationClaimant, 0, 16)
	for rows.Next() {
		var claimant allocationClaimant
		if err := rows.Scan(&claimant.OrgID, &claimant.Weight, &claimant.EarliestExpiry); err != nil {
			return nil, err
		}
		if claimant.Weight > 0 {
			claimants = append(claimants, claimant)
		}
	}
	return claimants, rows.Err()
}

func (repository *CustomerRepository) listAllocationCandidateUnits(ctx context.Context, tx pgx.Tx, productCode string, now time.Time, limit int) ([]allocationLockedUnit, error) {
	deadline := minSellableDeadline(now)
	predicate := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT unit.id::text, identity.id::text,
		       COALESCE(identity.workspace_external_id,''), COALESCE(identity.canonical_email_normalized,''),
		       COALESCE(credential.secret_ref,''), COALESCE(credential.fingerprint,''), unit.expires_at
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		JOIN LATERAL (
			SELECT secret_ref, fingerprint
			FROM supply_credential_revisions
			WHERE identity_id=identity.id AND kind='session' AND revoked_at IS NULL
			  AND (
			      secret_ref LIKE 'redis:sub2:workspace:%%'
			      OR secret_ref LIKE 'redis:sub2:v1:%%'
			  )
			ORDER BY observed_at DESC, created_at DESC, id DESC LIMIT 1
		) credential ON TRUE
		WHERE unit.capability_code=$1 AND %s
		ORDER BY unit.expires_at DESC, unit.id
		LIMIT $3`, predicate), productCode, deadline, limit)
	if err != nil {
		return nil, fmt.Errorf("list allocation candidates: %w", err)
	}
	defer rows.Close()
	out := make([]allocationLockedUnit, 0, limit)
	for rows.Next() {
		var unit allocationLockedUnit
		if err := rows.Scan(&unit.ID, &unit.IdentityID, &unit.WorkspaceID, &unit.Email, &unit.SecretRef, &unit.Fingerprint, &unit.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, unit)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) lockAllocationCandidateUnits(ctx context.Context, tx pgx.Tx, productCode string, candidates []allocationLockedUnit, now time.Time) ([]allocationLockedUnit, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	ids := make([]string, len(candidates))
	byID := make(map[string]allocationLockedUnit, len(candidates))
	for index, unit := range candidates {
		ids[index] = unit.ID
		byID[unit.ID] = unit
	}
	deadline := minSellableDeadline(now)
	predicate := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT unit.id::text
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE unit.id=ANY($1::uuid[]) AND unit.capability_code=$3 AND %s
		ORDER BY unit.expires_at DESC, unit.id
		FOR UPDATE OF unit SKIP LOCKED`, predicate), ids, deadline, productCode)
	if err != nil {
		return nil, fmt.Errorf("lock allocation units: %w", err)
	}
	defer rows.Close()
	locked := make([]allocationLockedUnit, 0, len(candidates))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		unit, ok := byID[id]
		if !ok {
			continue
		}
		locked = append(locked, unit)
	}
	return locked, rows.Err()
}

func (repository *CustomerRepository) lockAllocationOrders(ctx context.Context, tx pgx.Tx, productID string, orgIDs []string, now time.Time) ([]allocationLockedOrder, error) {
	_ = now
	rows, err := tx.Query(ctx, `
		SELECT pickup.id::text, pickup.public_id, pickup.organization_id::text, pickup.hold_id::text,
		       COALESCE(pickup.source,'manual'), pickup.state, pickup.outstanding_quantity,
		       pickup.billing_base_seconds, pickup.unit_price_fen, pickup.reservation_expires_at,
		       pickup.created_at, hold.expires_at, hold.state,
		       EXISTS (
			   SELECT 1 FROM supply_delivery_batches batch
			   WHERE batch.commerce_order_id=pickup.id
			     AND batch.state IN ('reserved','preparing','retryable')
		       )
		FROM customer_pickup_orders pickup
		JOIN customer_wallet_holds hold ON hold.id=pickup.hold_id
		WHERE pickup.product_id=$1::uuid
		  AND pickup.organization_id=ANY($2::uuid[])
		  AND pickup.expiry_bucket_start IS NULL
		  AND pickup.state IN ('waiting_inventory','partial','ready')
		  AND pickup.outstanding_quantity > 0
		  AND NOT EXISTS (
			SELECT 1 FROM supply_delivery_batches batch
			WHERE batch.commerce_order_id=pickup.id
			  AND batch.state IN ('reserved','preparing','retryable')
		  )
		ORDER BY pickup.id
		FOR UPDATE OF pickup`, productID, orgIDs)
	if err != nil {
		return nil, fmt.Errorf("lock allocation orders: %w", err)
	}
	defer rows.Close()
	orders := make([]allocationLockedOrder, 0, len(orgIDs))
	for rows.Next() {
		var order allocationLockedOrder
		if err := rows.Scan(&order.ID, &order.PublicID, &order.OrgID, &order.HoldID, &order.Source, &order.State,
			&order.Outstanding, &order.BillingBaseSeconds, &order.UnitPriceFen, &order.Deadline, &order.CreatedAt,
			&order.HoldExpires, &order.HoldState, &order.HasActiveBatch); err != nil {
			return nil, err
		}
		orders = append(orders, order)
	}
	return orders, rows.Err()
}

func (repository *CustomerRepository) cancelExpiredAllocationOrders(ctx context.Context, tx pgx.Tx, orders []allocationLockedOrder, now time.Time) error {
	type expiredHold struct {
		orderIndex int
		orderID    string
		holdID     string
	}
	expired := make([]expiredHold, 0)
	for index, order := range orders {
		if order.HasActiveBatch {
			continue
		}
		holdDead := !order.HoldExpires.After(now.UTC()) || order.HoldState != "held"
		if !order.Deadline.After(now.UTC()) || holdDead {
			expired = append(expired, expiredHold{orderIndex: index, orderID: order.ID, holdID: order.HoldID})
		}
	}
	if len(expired) == 0 {
		return nil
	}
	sort.Slice(expired, func(i, j int) bool { return expired[i].holdID < expired[j].holdID })
	for _, item := range expired {
		var walletID string
		var original, captured, releasedHold int64
		var holdState string
		var holdExpires time.Time
		if err := tx.QueryRow(ctx, `
			SELECT wallet_id, original_fen, captured_fen, released_fen, state, expires_at
			FROM customer_wallet_holds WHERE id=$1 FOR UPDATE`, item.holdID).Scan(
			&walletID, &original, &captured, &releasedHold, &holdState, &holdExpires); err != nil {
			return fmt.Errorf("lock expired allocation hold: %w", err)
		}
		if holdState == "released" || holdState == "captured" {
			if _, err := tx.Exec(ctx, `
				UPDATE customer_pickup_orders
				SET state='cancelled', outstanding_quantity=0, updated_at=$2
				WHERE id=$1 AND state IN ('waiting_inventory','partial','ready')`, item.orderID, now.UTC()); err != nil {
				return err
			}
			orders[item.orderIndex].State = "cancelled"
			orders[item.orderIndex].Outstanding = 0
			continue
		}
		releaseAmount := original - captured - releasedHold
		if releaseAmount < 0 {
			releaseAmount = 0
		}
		if releaseAmount > 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE customer_wallet_holds
				SET released_fen=released_fen+$2, state='released', updated_at=$3
				WHERE id=$1`, item.holdID, releaseAmount, now.UTC()); err != nil {
				return err
			}
			ledgerID, err := newSupplyID()
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO customer_wallet_ledger(id, wallet_id, pickup_order_id, kind, amount_fen, note, created_at)
				VALUES ($1,$2,$3,'release',$4,'reservation_timeout',$5)`,
				ledgerID, walletID, item.orderID, releaseAmount, now.UTC()); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE customer_pickup_orders
			SET state='cancelled', released_fen=released_fen+$2, outstanding_quantity=0, updated_at=$3
			WHERE id=$1`, item.orderID, releaseAmount, now.UTC()); err != nil {
			return err
		}
		orders[item.orderIndex].State = "cancelled"
		orders[item.orderIndex].Outstanding = 0
	}
	return nil
}

func allocationClaimantsFromLockedOrders(orders []allocationLockedOrder, now time.Time) ([]allocationClaimant, []allocationLockedOrder) {
	type orgAgg struct {
		weight  int
		expiry  time.Time
		indexes []int
	}
	byOrg := make(map[string]*orgAgg)
	live := make([]allocationLockedOrder, 0, len(orders))
	for _, order := range orders {
		if order.State == "cancelled" || order.Outstanding < 1 || order.HasActiveBatch {
			continue
		}
		if !order.Deadline.After(now.UTC()) || !order.HoldExpires.After(now.UTC()) || order.HoldState != "held" {
			continue
		}
		live = append(live, order)
		expiry := order.Deadline
		if order.HoldExpires.Before(expiry) {
			expiry = order.HoldExpires
		}
		agg := byOrg[order.OrgID]
		if agg == nil {
			agg = &orgAgg{expiry: expiry}
			byOrg[order.OrgID] = agg
		}
		agg.weight += order.Outstanding
		if expiry.Before(agg.expiry) {
			agg.expiry = expiry
		}
	}
	orgIDs := make([]string, 0, len(byOrg))
	for orgID := range byOrg {
		orgIDs = append(orgIDs, orgID)
	}
	sort.Strings(orgIDs)
	claimants := make([]allocationClaimant, 0, len(orgIDs))
	for _, orgID := range orgIDs {
		agg := byOrg[orgID]
		claimants = append(claimants, allocationClaimant{
			OrgID: orgID, Weight: agg.weight, EarliestExpiry: agg.expiry,
		})
	}
	sort.SliceStable(live, func(i, j int) bool {
		if live[i].OrgID != live[j].OrgID {
			return live[i].OrgID < live[j].OrgID
		}
		if !live[i].Deadline.Equal(live[j].Deadline) {
			return live[i].Deadline.Before(live[j].Deadline)
		}
		if !live[i].CreatedAt.Equal(live[j].CreatedAt) {
			return live[i].CreatedAt.Before(live[j].CreatedAt)
		}
		if live[i].PublicID != live[j].PublicID {
			return live[i].PublicID < live[j].PublicID
		}
		return live[i].ID < live[j].ID
	})
	return claimants, live
}

func (repository *CustomerRepository) assignAllocationUnits(
	ctx context.Context,
	tx pgx.Tx,
	claimants []allocationClaimant,
	orders []allocationLockedOrder,
	shares []int,
	units []allocationLockedUnit,
	now time.Time,
) (int, error) {
	type orgBucket struct {
		orgID     string
		remaining int
		units     []allocationLockedUnit
	}
	buckets := make([]*orgBucket, 0, len(claimants))
	byOrg := make(map[string]*orgBucket, len(claimants))
	for index, claimant := range claimants {
		share := 0
		if index < len(shares) {
			share = shares[index]
		}
		if share < 1 {
			continue
		}
		bucket := &orgBucket{orgID: claimant.OrgID, remaining: share}
		buckets = append(buckets, bucket)
		byOrg[claimant.OrgID] = bucket
	}
	if len(buckets) == 0 {
		return 0, nil
	}
	cursor := 0
	for _, unit := range units {
		started := cursor
		assigned := false
		for {
			bucket := buckets[cursor]
			cursor = (cursor + 1) % len(buckets)
			if bucket.remaining > 0 {
				bucket.units = append(bucket.units, unit)
				bucket.remaining--
				assigned = true
				break
			}
			if cursor == started {
				break
			}
		}
		if !assigned {
			break
		}
	}

	ordersByOrg := make(map[string][]allocationLockedOrder)
	for _, order := range orders {
		ordersByOrg[order.OrgID] = append(ordersByOrg[order.OrgID], order)
	}
	assigned := 0
	leaseDuration := repository.parallelDeliveryRuntime().cfg.Lease
	for _, bucket := range buckets {
		if len(bucket.units) == 0 {
			continue
		}
		// R-ALLOC-15: freshness reorder stays inside this org's share.
		sort.SliceStable(bucket.units, func(i, j int) bool {
			if !bucket.units[i].ExpiresAt.Equal(bucket.units[j].ExpiresAt) {
				return bucket.units[i].ExpiresAt.After(bucket.units[j].ExpiresAt)
			}
			return bucket.units[i].ID < bucket.units[j].ID
		})
		orgOrders := ordersByOrg[bucket.orgID]
		unitOffset := 0
		for _, order := range orgOrders {
			if unitOffset >= len(bucket.units) || order.Outstanding < 1 {
				break
			}
			take := order.Outstanding
			if remaining := len(bucket.units) - unitOffset; take > remaining {
				take = remaining
			}
			waveUnits := bucket.units[unitOffset : unitOffset+take]
			unitOffset += take
			if err := repository.insertAllocationBatch(ctx, tx, order, waveUnits, leaseDuration, now); err != nil {
				return assigned, err
			}
			assigned += len(waveUnits)
		}
	}
	return assigned, nil
}

func (repository *CustomerRepository) insertAllocationBatch(
	ctx context.Context,
	tx pgx.Tx,
	order allocationLockedOrder,
	units []allocationLockedUnit,
	leaseDuration time.Duration,
	now time.Time,
) error {
	if len(units) == 0 {
		return nil
	}
	batchID, err := newSupplyID()
	if err != nil {
		return err
	}
	batchPublic, err := newCustomerPublicID()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_delivery_batches(
			id,public_id,commerce_order_id,requested_quantity,state,reserved_at,next_attempt_at,
			attempt_count,created_at,updated_at)
		VALUES($1,$2,$3,$4,'reserved',clock_timestamp(),clock_timestamp(),0,clock_timestamp(),clock_timestamp())`,
		batchID, batchPublic, order.ID, len(units)); err != nil {
		return fmt.Errorf("create allocation batch: %w", err)
	}
	unitIDs := make([]string, len(units))
	itemRows := make([][]any, len(units))
	allocationRows := make([][]any, len(units))
	for index, unit := range units {
		itemID, idErr := newSupplyID()
		if idErr != nil {
			return idErr
		}
		allocationID, allocErr := newSupplyID()
		if allocErr != nil {
			return allocErr
		}
		seconds := remainingBillableSeconds(unit.ExpiresAt, now, order.BillingBaseSeconds)
		charged := proratedChargeFen(order.UnitPriceFen, seconds, order.BillingBaseSeconds)
		unitIDs[index] = unit.ID
		itemRows[index] = []any{
			itemID, batchID, index + 1, unit.ID, "reserved", seconds, charged,
			unit.IdentityID, unit.WorkspaceID, unit.Email, unit.SecretRef, unit.Fingerprint, unit.ExpiresAt, now.UTC(), now.UTC(),
		}
		allocationRows[index] = []any{allocationID, unit.ID, itemID, "active", now.UTC().Add(leaseDuration), now.UTC()}
	}
	copied, err := tx.CopyFrom(ctx, pgx.Identifier{"supply_delivery_items"}, []string{
		"id", "batch_id", "ordinal", "supply_unit_id", "state", "effective_seconds", "charged_fen",
		"identity_id_snapshot", "workspace_id_snapshot", "email_snapshot", "secret_ref_snapshot",
		"credential_fingerprint_snapshot", "expires_at_snapshot", "created_at", "updated_at",
	}, pgx.CopyFromRows(itemRows))
	if err != nil {
		return fmt.Errorf("copy allocation items: %w", err)
	}
	if copied != int64(len(itemRows)) {
		return errors.New("copy allocation item count mismatch")
	}
	copied, err = tx.CopyFrom(ctx, pgx.Identifier{"supply_allocations"}, []string{
		"id", "supply_unit_id", "delivery_item_id", "state", "lease_until", "created_at",
	}, pgx.CopyFromRows(allocationRows))
	if err != nil {
		return fmt.Errorf("copy allocation leases: %w", err)
	}
	if copied != int64(len(allocationRows)) {
		return errors.New("copy allocation lease count mismatch")
	}
	command, err := tx.Exec(ctx, `
		UPDATE supply_units SET status='reserved',updated_at=$2,version=version+1
		WHERE id=ANY($1::uuid[]) AND status='ready'`, unitIDs, now.UTC())
	if err != nil || command.RowsAffected() != int64(len(unitIDs)) {
		return fmt.Errorf("reserve allocation units: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_pickup_orders SET delivery_batch_id=$2, updated_at=$3 WHERE id=$1`,
		order.ID, batchID, now.UTC()); err != nil {
		return fmt.Errorf("link allocation batch: %w", err)
	}
	return nil
}
