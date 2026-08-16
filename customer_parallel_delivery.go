package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	errParallelDeliveryLeased                 = errors.New("parallel delivery batch is already leased")
	errParallelDeliveryRetryPending           = errors.New("parallel delivery retry is not due")
	errParallelDeliveryAllocationLeaseExpired = errors.New("parallel delivery allocation lease expired")
)

type parallelDeliveryBatch struct {
	ID            string
	PublicID      string
	OrderID       string
	PublicOrderID string
	ProductName   string
	Version       int64
	Requested     int
	Outstanding   int
	RequireFull   bool
	Principal     CustomerPrincipal
	Items         []parallelDeliveryItem
}

type parallelDeliveryItem struct {
	ID          string
	UnitID      string
	IdentityID  string
	WorkspaceID string
	Email       string
	SecretRef   string
	Fingerprint string
	Ordinal     int
	Seconds     int
	ChargedFen  int64
	ExpiresAt   time.Time
	Account     json.RawMessage
	AccountSHA  string
}

type preparedParallelDelivery struct {
	Batch    parallelDeliveryBatch
	Artifact RenderedSupplyArtifact
}

func (repository *CustomerRepository) takePickupOrderParallel(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) (CustomerPickupTakeResult, error) {
	var requested int
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT GREATEST(COALESCE(outstanding_quantity, quantity), 1)
		FROM customer_pickup_orders
		WHERE public_id=$1 AND organization_id=$2`,
		publicID, principal.OrganizationID).Scan(&requested); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerPickupTakeResult{}, ErrPickupNotFound
		}
		return CustomerPickupTakeResult{}, fmt.Errorf("load parallel delivery admission weight: %w", err)
	}
	runtime := repository.parallelDeliveryRuntime()
	if runtime == nil {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery runtime is unavailable")
	}
	release, err := runtime.acquire(ctx, requested)
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("parallel delivery admission: %w", err)
	}
	defer release()

	batch, completed, err := repository.reserveParallelDelivery(ctx, principal, publicID, now.UTC())
	if err != nil {
		if errors.Is(err, ErrPickupReservationExpired) {
			_, _ = repository.CancelPickupOrder(ctx, principal, publicID, now.UTC())
		}
		if errors.Is(err, ErrPickupNotReady) {
			return repository.loadParallelPendingTake(ctx, principal, publicID)
		}
		return CustomerPickupTakeResult{}, err
	}
	if completed {
		result, loadErr := repository.loadCompletedParallelTake(ctx, principal, publicID)
		if loadErr != nil {
			return CustomerPickupTakeResult{}, loadErr
		}
		if result.internalOrderID != "" {
			_ = repository.attachPickupDownload(ctx, &result, result.internalOrderID, now.UTC())
		}
		return result, nil
	}
	return repository.finishReservedParallelDelivery(ctx, batch, now.UTC())
}

func (repository *CustomerRepository) finishReservedParallelDelivery(ctx context.Context, batch parallelDeliveryBatch, now time.Time) (CustomerPickupTakeResult, error) {
	runtime := repository.parallelDeliveryRuntime()
	prepareCtx, cancelPrepare := context.WithTimeout(ctx, runtime.cfg.PrepareTimeout)
	prepared, err := repository.prepareParallelDelivery(prepareCtx, batch, now)
	cancelPrepare()
	if err != nil {
		if errors.Is(err, errParallelDeliveryRetryPending) {
			return repository.loadParallelPendingTake(ctx, batch.Principal, batch.PublicOrderID)
		}
		if errors.Is(err, errParallelDeliveryLeased) {
			return repository.waitParallelDelivery(ctx, batch.Principal, batch.PublicOrderID, batch.ID)
		}
		if prepared.Batch.ID != "" {
			if transitionErr := repository.transitionParallelDeliveryFailure(prepared.Batch, err, now); transitionErr != nil {
				return CustomerPickupTakeResult{}, errors.Join(err, transitionErr)
			}
		}
		return CustomerPickupTakeResult{}, err
	}
	result, err := repository.finaliseParallelDelivery(ctx, prepared, now)
	if err != nil {
		if transitionErr := repository.transitionParallelDeliveryFailure(prepared.Batch, err, now); transitionErr != nil {
			return CustomerPickupTakeResult{}, errors.Join(err, transitionErr)
		}
		return CustomerPickupTakeResult{}, err
	}
	if result.internalOrderID != "" {
		if attachErr := repository.attachPickupDownload(ctx, &result, result.internalOrderID, now); attachErr != nil && result.Message == "" {
			result.Message = "take wave completed; download temporarily unavailable"
		}
	}
	return result, nil
}

func isPermanentParallelDeliveryError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"not found",
		"mismatch",
		"incomplete",
		"invalid",
		"duplicate",
		"exceeds order quantity",
		"no longer",
		"is not capturable",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func isPoisonedParallelDeliveryInventory(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"parallel delivery item count mismatch",
		"parallel delivery snapshot is incomplete",
		"parallel delivery credential version mismatch",
		"parallel delivery has duplicate",
		"parallel credential count mismatch",
		"parallel credential fingerprint missing",
		"parallel credential identity mismatch",
		"render parallel sub2 bundle",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return strings.Contains(message, "load parallel credentials") &&
		strings.Contains(message, "not found")
}

func (repository *CustomerRepository) transitionParallelDeliveryFailure(batch parallelDeliveryBatch, cause error, now time.Time) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if errors.Is(cause, ErrPickupBalance) || errors.Is(cause, ErrPickupReservationExpired) ||
		isPermanentParallelDeliveryError(cause) {
		if err := repository.releaseDeadParallelDelivery(
			cleanupCtx, batch, now, isPoisonedParallelDeliveryInventory(cause),
		); err != nil {
			return fmt.Errorf("release failed parallel delivery: %w", err)
		}
		if errors.Is(cause, ErrPickupReservationExpired) {
			if _, err := repository.CancelPickupOrder(
				cleanupCtx, batch.Principal, batch.PublicOrderID, now,
			); err != nil {
				return fmt.Errorf("cancel expired parallel delivery: %w", err)
			}
		}
		return nil
	}
	if err := repository.markParallelDeliveryRetryable(cleanupCtx, batch, cause, now); err != nil {
		return fmt.Errorf("schedule parallel delivery retry: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) loadParallelPendingTake(ctx context.Context, principal CustomerPrincipal, publicID string) (CustomerPickupTakeResult, error) {
	var order CustomerPickupOrder
	err := repository.database.pool.QueryRow(ctx, `
		SELECT pickup.public_id,product.code,product.name,pickup.quantity,pickup.quoted_total_fen,
		       pickup.state,pickup.requested_by_user_id,pickup.created_at,pickup.reservation_expires_at,
		       pickup.charged_fen,pickup.released_fen,pickup.delivered_quantity,pickup.outstanding_quantity,
		       pickup.completed_at,pickup.source,pickup.expiry_bucket_start
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		WHERE pickup.public_id=$1 AND pickup.organization_id=$2`,
		publicID, principal.OrganizationID).Scan(
		&order.PublicID, &order.ProductCode, &order.ProductName, &order.Quantity, &order.QuotedTotalFen,
		&order.State, &order.RequestedBy, &order.CreatedAt, &order.ReservationExpiresAt,
		&order.ChargedFen, &order.ReleasedFen, &order.DeliveredQuantity, &order.OutstandingQuantity,
		&order.CompletedAt, &order.Source, &order.ExpiryBucketStart,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupTakeResult{}, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("load pending parallel pickup: %w", err)
	}
	return CustomerPickupTakeResult{
		Order:             order,
		Status:            order.State,
		RetryAfterSeconds: 5,
		Message:           "库存不足，订单继续等待",
	}, nil
}

func (repository *CustomerRepository) waitParallelDelivery(ctx context.Context, principal CustomerPrincipal, publicID, batchID string) (CustomerPickupTakeResult, error) {
	timeout := repository.parallelDeliveryRuntime().cfg.PrepareTimeout
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var state string
		if err := repository.database.pool.QueryRow(waitCtx,
			`SELECT state FROM supply_delivery_batches WHERE id=$1`, batchID).Scan(&state); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("wait parallel delivery: %w", err)
		}
		switch state {
		case "completed":
			return repository.loadCompletedParallelTake(waitCtx, principal, publicID)
		case "dead", "cancelled":
			return CustomerPickupTakeResult{}, errors.New("parallel delivery did not complete")
		case "retryable":
			return CustomerPickupTakeResult{
				Status:            "waiting_inventory",
				RetryAfterSeconds: 2,
				Message:           "交付凭据暂不可用，订单将在后台重试",
			}, nil
		}
		select {
		case <-waitCtx.Done():
			return CustomerPickupTakeResult{
				Status:            "waiting_inventory",
				RetryAfterSeconds: 2,
				Message:           "订单正在交付，请稍后重试",
			}, nil
		case <-ticker.C:
		}
	}
}

func (repository *CustomerRepository) reserveParallelDelivery(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) (parallelDeliveryBatch, bool, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || publicID == "" {
		return parallelDeliveryBatch{}, false, ErrPickupNotFound
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("begin parallel reserve: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var batch parallelDeliveryBatch
	var holdID, productCode, state, source string
	var quantity, outstanding, billingBaseSeconds int
	var unitPrice int64
	var deadline, databaseNow time.Time
	var bucket *time.Time
	err = tx.QueryRow(ctx, `
		SELECT pickup.id, pickup.public_id, pickup.hold_id, product.code, product.name,
		       pickup.quantity, pickup.outstanding_quantity, pickup.billing_base_seconds,
		       pickup.unit_price_fen, pickup.state, pickup.source, pickup.reservation_expires_at,
		       pickup.expiry_bucket_start, clock_timestamp()
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		WHERE pickup.public_id=$1 AND pickup.organization_id=$2
		FOR UPDATE OF pickup`,
		publicID, principal.OrganizationID).Scan(
		&batch.OrderID, &batch.PublicOrderID, &holdID, &productCode, &batch.ProductName,
		&quantity, &outstanding, &billingBaseSeconds, &unitPrice, &state, &source, &deadline, &bucket, &databaseNow,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return parallelDeliveryBatch{}, false, ErrPickupNotFound
	}
	if err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("lock parallel pickup: %w", err)
	}
	if state == "completed" {
		return batch, true, nil
	}
	if state == "cancelled" {
		return parallelDeliveryBatch{}, false, errors.New("pickup order is cancelled")
	}
	batch.Outstanding = outstanding
	var holdState string
	var holdExpires time.Time
	if err := tx.QueryRow(ctx, `SELECT state, expires_at FROM customer_wallet_holds WHERE id=$1 FOR UPDATE`, holdID).Scan(&holdState, &holdExpires); err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("lock parallel hold: %w", err)
	}
	if !deadline.After(databaseNow) || !holdExpires.After(databaseNow) || holdState != "held" {
		return parallelDeliveryBatch{}, false, ErrPickupReservationExpired
	}
	if state != "waiting_inventory" && state != "partial" && state != "ready" {
		return parallelDeliveryBatch{}, false, ErrPickupNotReady
	}
	if outstanding < 1 {
		return parallelDeliveryBatch{}, false, ErrPickupNotReady
	}

	err = tx.QueryRow(ctx, `
		SELECT id, public_id, requested_quantity, version
		FROM supply_delivery_batches
		WHERE commerce_order_id=$1 AND state IN ('reserved','preparing','retryable')
		ORDER BY created_at LIMIT 1
		FOR UPDATE`, batch.OrderID).Scan(&batch.ID, &batch.PublicID, &batch.Requested, &batch.Version)
	if err == nil {
		batch.Principal = principal
		if err := tx.Commit(ctx); err != nil {
			return parallelDeliveryBatch{}, false, fmt.Errorf("commit reused parallel batch: %w", err)
		}
		return batch, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return parallelDeliveryBatch{}, false, fmt.Errorf("load active parallel batch: %w", err)
	}

	batch.RequireFull = bucket != nil
	selectionLimit := outstanding
	if batch.RequireFull && source == pickupSourceManual {
		var autoNeed int
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(pickup.outstanding_quantity), 0)
			FROM customer_pickup_orders pickup
			WHERE pickup.product_id = (
				SELECT product_id FROM customer_pickup_orders WHERE id=$1
			)
			  AND pickup.source=$2
			  AND pickup.state IN ('waiting_inventory','partial')
			  AND pickup.outstanding_quantity > 0`,
			batch.OrderID, pickupSourceAutoReplenish).Scan(&autoNeed); err != nil {
			return parallelDeliveryBatch{}, false, fmt.Errorf("load protected automatic demand: %w", err)
		}
		selectionLimit += autoNeed
	}
	args := []any{productCode, minSellableDeadline(databaseNow)}
	predicate := withDeadlinePlaceholder(sellableUnitPredicate, 2)
	bucketFilter := ""
	if bucket != nil {
		start, end := bucketBounds(*bucket)
		args = append(args, start.UTC(), end.UTC())
		bucketFilter = fmt.Sprintf(" AND unit.expires_at >= $%d AND unit.expires_at < $%d", len(args)-1, len(args))
	}
	args = append(args, selectionLimit)
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT unit.id, unit.expires_at, identity.id,
		       COALESCE(identity.workspace_external_id,''), COALESCE(identity.canonical_email_normalized,''),
		       COALESCE(credential.secret_ref,''), COALESCE(credential.fingerprint,'')
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		JOIN LATERAL (
			SELECT secret_ref, fingerprint, expires_at
			FROM supply_credential_revisions
			WHERE identity_id=identity.id AND kind='session' AND revoked_at IS NULL
			  AND (
			      secret_ref LIKE 'redis:sub2:workspace:%%'
			      OR secret_ref LIKE 'redis:sub2:v1:%%'
			  )
			ORDER BY observed_at DESC, created_at DESC, id DESC LIMIT 1
		) credential ON TRUE
		WHERE unit.capability_code=$1 AND %s%s
		ORDER BY unit.expires_at DESC, unit.id
		FOR UPDATE OF unit SKIP LOCKED
		LIMIT $%d`, predicate, bucketFilter, len(args)), args...)
	if err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("select parallel inventory: %w", err)
	}
	for rows.Next() {
		var item parallelDeliveryItem
		if err := rows.Scan(&item.UnitID, &item.ExpiresAt, &item.IdentityID, &item.WorkspaceID, &item.Email, &item.SecretRef, &item.Fingerprint); err != nil {
			rows.Close()
			return parallelDeliveryBatch{}, false, err
		}
		item.Ordinal = len(batch.Items) + 1
		item.Seconds = remainingBillableSeconds(item.ExpiresAt, databaseNow, billingBaseSeconds)
		item.ChargedFen = proratedChargeFen(unitPrice, item.Seconds, billingBaseSeconds)
		batch.Items = append(batch.Items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return parallelDeliveryBatch{}, false, err
	}
	if batch.RequireFull && len(batch.Items) < selectionLimit {
		return parallelDeliveryBatch{}, false, ErrPickupNotReady
	}
	if len(batch.Items) == 0 {
		return parallelDeliveryBatch{}, false, ErrPickupNotReady
	}
	if len(batch.Items) > outstanding {
		batch.Items = batch.Items[:outstanding]
	}
	batch.Requested = len(batch.Items)
	batch.Principal = principal
	leaseDuration := repository.parallelDeliveryRuntime().cfg.Lease
	batch.ID, err = newSupplyID()
	if err != nil {
		return parallelDeliveryBatch{}, false, err
	}
	batch.PublicID, err = newCustomerPublicID()
	if err != nil {
		return parallelDeliveryBatch{}, false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_delivery_batches(
			id,public_id,commerce_order_id,requested_quantity,state,reserved_at,next_attempt_at,
			attempt_count,created_at,updated_at)
		VALUES($1,$2,$3,$4,'reserved',$5,$5,0,$5,$5)`,
		batch.ID, batch.PublicID, batch.OrderID, batch.Requested, databaseNow); err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("create parallel batch: %w", err)
	}
	unitIDs := make([]string, len(batch.Items))
	itemRows := make([][]any, len(batch.Items))
	allocationRows := make([][]any, len(batch.Items))
	for index := range batch.Items {
		batch.Items[index].ID, err = newSupplyID()
		if err != nil {
			return parallelDeliveryBatch{}, false, err
		}
		allocationID, idErr := newSupplyID()
		if idErr != nil {
			return parallelDeliveryBatch{}, false, idErr
		}
		item := batch.Items[index]
		unitIDs[index] = item.UnitID
		itemRows[index] = []any{
			item.ID, batch.ID, item.Ordinal, item.UnitID, "reserved", item.Seconds, item.ChargedFen,
			item.IdentityID, item.WorkspaceID, item.Email, item.SecretRef, item.Fingerprint, item.ExpiresAt, databaseNow, databaseNow,
		}
		allocationRows[index] = []any{allocationID, item.UnitID, item.ID, "active", databaseNow.Add(leaseDuration), databaseNow}
	}
	copied, err := tx.CopyFrom(ctx, pgx.Identifier{"supply_delivery_items"}, []string{
		"id", "batch_id", "ordinal", "supply_unit_id", "state", "effective_seconds", "charged_fen",
		"identity_id_snapshot", "workspace_id_snapshot", "email_snapshot", "secret_ref_snapshot",
		"credential_fingerprint_snapshot", "expires_at_snapshot", "created_at", "updated_at",
	}, pgx.CopyFromRows(itemRows))
	if err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("copy parallel item snapshots: %w", err)
	}
	if copied != int64(len(itemRows)) {
		return parallelDeliveryBatch{}, false, errors.New("copy parallel item snapshot count mismatch")
	}
	copied, err = tx.CopyFrom(ctx, pgx.Identifier{"supply_allocations"}, []string{
		"id", "supply_unit_id", "delivery_item_id", "state", "lease_until", "created_at",
	}, pgx.CopyFromRows(allocationRows))
	if err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("copy parallel allocations: %w", err)
	}
	if copied != int64(len(allocationRows)) {
		return parallelDeliveryBatch{}, false, errors.New("copy parallel allocation count mismatch")
	}
	command, err := tx.Exec(ctx, `
		UPDATE supply_units SET status='reserved',updated_at=$2,version=version+1
		WHERE id=ANY($1::uuid[]) AND status='ready'`, unitIDs, databaseNow)
	if err != nil || command.RowsAffected() != int64(len(unitIDs)) {
		return parallelDeliveryBatch{}, false, fmt.Errorf("reserve parallel units: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_pickup_orders SET delivery_batch_id=$2,updated_at=$3 WHERE id=$1`, batch.OrderID, batch.ID, databaseNow); err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("link parallel batch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return parallelDeliveryBatch{}, false, fmt.Errorf("commit parallel reserve: %w", err)
	}
	batch.Version = 1
	_ = quantity
	_ = source
	return batch, false, nil
}

func (repository *CustomerRepository) prepareParallelDelivery(ctx context.Context, batch parallelDeliveryBatch, now time.Time) (preparedParallelDelivery, error) {
	if repository.store == nil {
		return preparedParallelDelivery{Batch: batch}, errors.New("sub2 credential store is not configured")
	}
	leaseDuration := repository.parallelDeliveryRuntime().cfg.Lease
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return preparedParallelDelivery{}, fmt.Errorf("begin parallel preparation claim: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var version int64
	err = tx.QueryRow(ctx, `
		UPDATE supply_delivery_batches
		SET state='preparing', lease_until=clock_timestamp()+$2::interval,
		    attempt_count=attempt_count+1,error_code=NULL,error_message=NULL,
		    updated_at=clock_timestamp(),version=version+1
		WHERE id=$1
		  AND (
		      state='reserved'
		      OR (state='retryable' AND next_attempt_at <= clock_timestamp())
		      OR (state='preparing' AND lease_until < clock_timestamp())
		  )
		RETURNING version`, batch.ID, leaseDuration.String()).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		var state string
		var nextAttempt *time.Time
		if inspectErr := tx.QueryRow(ctx, `
			SELECT state,next_attempt_at
			FROM supply_delivery_batches
			WHERE id=$1`, batch.ID).Scan(&state, &nextAttempt); inspectErr != nil {
			return preparedParallelDelivery{}, errParallelDeliveryLeased
		}
		if state == "retryable" && nextAttempt != nil {
			var due bool
			if inspectErr := tx.QueryRow(ctx, `SELECT $1 <= clock_timestamp()`, *nextAttempt).Scan(&due); inspectErr == nil && !due {
				return preparedParallelDelivery{}, errParallelDeliveryRetryPending
			}
		}
		return preparedParallelDelivery{}, errParallelDeliveryLeased
	}
	if err != nil {
		return preparedParallelDelivery{}, fmt.Errorf("claim parallel preparation: %w", err)
	}
	var validAllocationLeases int
	err = tx.QueryRow(ctx, `
		WITH renewed AS (
			UPDATE supply_allocations allocation
			SET lease_until=clock_timestamp()+$2::interval,version=allocation.version+1
			FROM supply_delivery_items item
			WHERE item.batch_id=$1 AND allocation.delivery_item_id=item.id
			  AND allocation.state='active'
			  AND allocation.lease_until < clock_timestamp()+$3::interval
			RETURNING allocation.id
		)
		SELECT
			(SELECT count(*) FROM renewed) +
			(SELECT count(*)
			 FROM supply_allocations allocation
			 JOIN supply_delivery_items item ON item.id=allocation.delivery_item_id
			 WHERE item.batch_id=$1 AND allocation.state='active'
			   AND allocation.lease_until >= clock_timestamp()+$3::interval)`,
		batch.ID, leaseDuration.String(),
		repository.parallelDeliveryRuntime().cfg.PrepareTimeout.String(),
	).Scan(&validAllocationLeases)
	if err != nil {
		return preparedParallelDelivery{}, fmt.Errorf("renew parallel allocation leases: %w", err)
	}
	if validAllocationLeases != batch.Requested {
		return preparedParallelDelivery{}, errors.New("parallel allocation lease renewal count mismatch")
	}
	if err := tx.Commit(ctx); err != nil {
		return preparedParallelDelivery{}, fmt.Errorf("commit parallel preparation claim: %w", err)
	}
	batch.Version = version
	rows, err := repository.database.pool.Query(ctx, `
		SELECT id,supply_unit_id,ordinal,effective_seconds,charged_fen,
		       identity_id_snapshot,workspace_id_snapshot,email_snapshot,secret_ref_snapshot,
		       credential_fingerprint_snapshot,expires_at_snapshot
		FROM supply_delivery_items
		WHERE batch_id=$1 AND state IN ('reserved','prepared')
		ORDER BY ordinal`, batch.ID)
	if err != nil {
		return preparedParallelDelivery{Batch: batch}, fmt.Errorf("load parallel snapshots: %w", err)
	}
	batch.Items = batch.Items[:0]
	for rows.Next() {
		var item parallelDeliveryItem
		if err := rows.Scan(&item.ID, &item.UnitID, &item.Ordinal, &item.Seconds, &item.ChargedFen,
			&item.IdentityID, &item.WorkspaceID, &item.Email, &item.SecretRef, &item.Fingerprint, &item.ExpiresAt); err != nil {
			rows.Close()
			return preparedParallelDelivery{Batch: batch}, err
		}
		batch.Items = append(batch.Items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return preparedParallelDelivery{Batch: batch}, err
	}
	if len(batch.Items) != batch.Requested {
		return preparedParallelDelivery{Batch: batch}, errors.New("parallel delivery item count mismatch")
	}
	refs := make([]string, len(batch.Items))
	seenRefs := make(map[string]struct{}, len(batch.Items))
	seenIdentity := make(map[string]struct{}, len(batch.Items))
	seenPerson := make(map[string]struct{}, len(batch.Items))
	for index := range batch.Items {
		item := &batch.Items[index]
		item.WorkspaceID = strings.TrimSpace(item.WorkspaceID)
		item.Email = strings.ToLower(strings.TrimSpace(item.Email))
		item.SecretRef = strings.TrimSpace(item.SecretRef)
		if item.Ordinal != index+1 || item.IdentityID == "" || item.WorkspaceID == "" || item.Email == "" || item.SecretRef == "" || item.Fingerprint == "" {
			return preparedParallelDelivery{Batch: batch}, errors.New("parallel delivery snapshot is incomplete")
		}
		if isSub2VersionedSecretRef(item.SecretRef) {
			refWorkspace, refEmail, refFingerprint, refErr := parseSub2VersionedSecretRef(item.SecretRef)
			if refErr != nil || refWorkspace != item.WorkspaceID || refEmail != item.Email || refFingerprint != strings.ToLower(item.Fingerprint) {
				return preparedParallelDelivery{Batch: batch}, errors.New("parallel delivery credential version mismatch")
			}
		}
		if _, exists := seenRefs[item.SecretRef]; exists {
			return preparedParallelDelivery{Batch: batch}, errors.New("parallel delivery has duplicate secret refs")
		}
		if _, exists := seenIdentity[item.IdentityID]; exists {
			return preparedParallelDelivery{Batch: batch}, errors.New("parallel delivery has duplicate identities")
		}
		person := item.WorkspaceID + "\x00" + item.Email
		if _, exists := seenPerson[person]; exists {
			return preparedParallelDelivery{Batch: batch}, errors.New("parallel delivery has duplicate workspace/email")
		}
		seenRefs[item.SecretRef] = struct{}{}
		seenIdentity[item.IdentityID] = struct{}{}
		seenPerson[person] = struct{}{}
		refs[index] = item.SecretRef
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, refs)
	if err != nil {
		return preparedParallelDelivery{Batch: batch}, fmt.Errorf("load parallel credentials: %w", err)
	}
	if len(secrets) != len(batch.Items) {
		return preparedParallelDelivery{Batch: batch}, errors.New("parallel credential count mismatch")
	}
	renderItems := make([]SupplyDeliveryItem, len(batch.Items))
	for index := range batch.Items {
		item := &batch.Items[index]
		secret := secrets[index]
		workspace, workspaceErr := workspaceFromSub2Account(secret.Account)
		email, emailErr := emailFromSub2Account(secret.Account)
		// Prefer fingerprint derived from the loaded cipher. A non-empty but stale
		// redis fingerprint field (left behind when UpsertAuthorizedSub2Account only
		// rewrote account_cipher) must not override the live credential bytes.
		secretFingerprint := strings.ToLower(strings.TrimSpace(secret.Fingerprint))
		accessToken, accessErr := sub2AccountCredentialString(secret.Account, "access_token")
		if accessErr == nil {
			refreshToken, _ := sub2AccountCredentialString(secret.Account, "refresh_token")
			idToken, _ := sub2AccountCredentialString(secret.Account, "id_token")
			if computed := supplyCredentialFingerprint(accessToken, refreshToken, idToken); computed != "" {
				secretFingerprint = computed
			}
		} else if secretFingerprint == "" {
			return preparedParallelDelivery{Batch: batch}, fmt.Errorf("parallel credential fingerprint missing at ordinal %d", item.Ordinal)
		}
		fingerprintMismatch := secretFingerprint != strings.ToLower(item.Fingerprint)
		if workspaceErr != nil || emailErr != nil ||
			secret.SecretRef != item.SecretRef || strings.TrimSpace(secret.WorkspaceID) != item.WorkspaceID ||
			workspace != item.WorkspaceID || normalizedEmail(secret.Email) != item.Email || email != item.Email ||
			fingerprintMismatch {
			return preparedParallelDelivery{Batch: batch}, fmt.Errorf("parallel credential identity mismatch at ordinal %d", item.Ordinal)
		}
		sum := sha256.Sum256(secret.Account)
		item.AccountSHA = hex.EncodeToString(sum[:])
		item.Account = append(json.RawMessage(nil), secret.Account...)
		renderItems[index] = SupplyDeliveryItem{
			ID: item.ID, OrderID: batch.PublicOrderID, Ordinal: item.Ordinal, IdentityID: item.IdentityID,
			WorkspaceID: item.WorkspaceID, Email: item.Email, ProductName: batch.ProductName,
			ReferenceAt: now, EffectiveSeconds: item.Seconds, ExpiresAt: item.ExpiresAt,
			State: supplyItemAllocated, Sub2Account: item.Account,
		}
	}
	artifact, err := RenderSub2Bundle(batch.PublicOrderID, renderItems, now)
	if err != nil {
		return preparedParallelDelivery{Batch: batch}, fmt.Errorf("render parallel Sub2 bundle: %w", err)
	}
	return preparedParallelDelivery{Batch: batch, Artifact: artifact}, nil
}

func (repository *CustomerRepository) finaliseParallelDelivery(ctx context.Context, prepared preparedParallelDelivery, now time.Time) (CustomerPickupTakeResult, error) {
	batch := prepared.Batch
	document, canonicalPayload, err := normalizePickupSub2Artifact(prepared.Artifact.Payload, now)
	if err != nil || strictSub2Envelope(prepared.Artifact.Payload) != nil ||
		len(document.Accounts) != batch.Requested ||
		string(canonicalPayload) != string(prepared.Artifact.Payload) {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery prepared artifact is invalid")
	}
	payloadDigest := sha256.Sum256(prepared.Artifact.Payload)
	if hex.EncodeToString(payloadDigest[:]) != prepared.Artifact.ContentSHA256 {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery prepared artifact hash mismatch")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("begin parallel finalise: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	workspaceIDs := make([]string, 0, len(batch.Items))
	for _, item := range batch.Items {
		workspaceIDs = append(workspaceIDs, item.WorkspaceID)
	}
	if err := lockWorkspaceSuppressionsTx(ctx, tx, workspaceIDs); err != nil {
		return CustomerPickupTakeResult{}, err
	}
	var holdID, orderState, requestedBy string
	var quantity, delivered, outstanding int
	var chargedTotal, releasedTotal int64
	var createdAt, deadline, databaseNow time.Time
	var completedAt *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT hold_id,state,quantity,delivered_quantity,outstanding_quantity,charged_fen,released_fen,
		       requested_by_user_id,created_at,reservation_expires_at,completed_at,clock_timestamp()
		FROM customer_pickup_orders WHERE id=$1 FOR UPDATE`,
		batch.OrderID).Scan(&holdID, &orderState, &quantity, &delivered, &outstanding, &chargedTotal, &releasedTotal,
		&requestedBy, &createdAt, &deadline, &completedAt, &databaseNow); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("lock parallel order: %w", err)
	}
	now = databaseNow
	var state string
	var version int64
	var batchLeaseUntil *time.Time
	if err := tx.QueryRow(ctx, `SELECT state,version,lease_until FROM supply_delivery_batches WHERE id=$1 FOR UPDATE`, batch.ID).Scan(&state, &version, &batchLeaseUntil); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("lock parallel batch: %w", err)
	}
	if state == "completed" {
		_ = tx.Rollback(ctx)
		return repository.loadCompletedParallelTake(ctx, batch.Principal, batch.PublicOrderID)
	}
	if orderState == "completed" {
		if state != "reserved" && state != "preparing" && state != "retryable" {
			return CustomerPickupTakeResult{}, errors.New("parallel delivery batch changed before completed-order cleanup")
		}
		if version != batch.Version {
			return CustomerPickupTakeResult{}, errors.New("parallel delivery batch changed before completed-order cleanup")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE supply_units unit SET status='ready',updated_at=$2,version=unit.version+1
			FROM supply_delivery_items item
			WHERE item.batch_id=$1 AND item.supply_unit_id=unit.id AND unit.status='reserved'`,
			batch.ID, databaseNow); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("release completed-order parallel units: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE supply_allocations allocation
			SET state='released',released_at=$2,version=allocation.version+1
			FROM supply_delivery_items item
			WHERE item.batch_id=$1 AND allocation.delivery_item_id=item.id
			  AND allocation.state='active'`, batch.ID, databaseNow); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("release completed-order parallel allocations: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE supply_delivery_items
			SET state='cancelled',updated_at=$2
			WHERE batch_id=$1 AND state IN ('reserved','prepared')`, batch.ID, databaseNow); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("cancel completed-order parallel items: %w", err)
		}
		command, err := tx.Exec(ctx, `
			UPDATE supply_delivery_batches
			SET state='cancelled',lease_until=NULL,next_attempt_at=NULL,
			    error_code='order_completed',error_message='order completed by another delivery',
			    updated_at=$2,version=version+1
			WHERE id=$1 AND version=$3 AND state IN ('reserved','preparing','retryable')`,
			batch.ID, databaseNow, batch.Version)
		if err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("cancel completed-order parallel batch: %w", err)
		}
		if command.RowsAffected() != 1 {
			return CustomerPickupTakeResult{}, errors.New("parallel completed-order cleanup CAS failed")
		}
		if err := tx.Commit(ctx); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("commit completed-order parallel cleanup: %w", err)
		}
		return repository.loadCompletedParallelTake(ctx, batch.Principal, batch.PublicOrderID)
	}
	if state != "preparing" || version != batch.Version {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery batch changed before finalise")
	}
	if batchLeaseUntil == nil || !batchLeaseUntil.After(databaseNow) {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery batch lease expired before finalise")
	}
	if !deadline.After(databaseNow) || (orderState != "waiting_inventory" && orderState != "partial" && orderState != "ready") {
		return CustomerPickupTakeResult{}, ErrPickupReservationExpired
	}
	var walletID, holdState string
	var original, captured, holdReleased int64
	var holdExpires time.Time
	if err := tx.QueryRow(ctx, `
		SELECT wallet_id,original_fen,captured_fen,released_fen,state,expires_at
		FROM customer_wallet_holds WHERE id=$1 FOR UPDATE`,
		holdID).Scan(&walletID, &original, &captured, &holdReleased, &holdState, &holdExpires); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("lock parallel hold: %w", err)
	}
	if !holdExpires.After(databaseNow) {
		return CustomerPickupTakeResult{}, ErrPickupReservationExpired
	}
	if holdState != "held" {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery hold is not capturable")
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM customer_wallets WHERE id=$1 FOR UPDATE`, walletID); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("lock parallel wallet: %w", err)
	}
	itemIDs := make([]string, len(batch.Items))
	unitIDs := make([]string, len(batch.Items))
	var waveCharged int64
	rows, err := tx.Query(ctx, `
		SELECT item.id,item.supply_unit_id,item.ordinal,item.charged_fen,item.state,unit.status,
		       allocation.state,allocation.lease_until
		FROM supply_delivery_items item
		JOIN supply_units unit ON unit.id=item.supply_unit_id
		JOIN supply_allocations allocation ON allocation.delivery_item_id=item.id
		WHERE item.batch_id=$1 ORDER BY item.ordinal
		FOR UPDATE OF item,unit,allocation`, batch.ID)
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("lock parallel items: %w", err)
	}
	index := 0
	for rows.Next() {
		var itemID, unitID, itemState, unitState, allocationState string
		var allocationLeaseUntil time.Time
		var ordinal int
		var itemCharge int64
		if err := rows.Scan(&itemID, &unitID, &ordinal, &itemCharge, &itemState, &unitState, &allocationState, &allocationLeaseUntil); err != nil {
			rows.Close()
			return CustomerPickupTakeResult{}, err
		}
		if !allocationLeaseUntil.After(databaseNow) {
			rows.Close()
			return CustomerPickupTakeResult{}, errParallelDeliveryAllocationLeaseExpired
		}
		if index >= len(batch.Items) || itemID != batch.Items[index].ID || ordinal != index+1 ||
			itemState != "reserved" || unitState != "reserved" || allocationState != "active" ||
			itemCharge != batch.Items[index].ChargedFen {
			rows.Close()
			return CustomerPickupTakeResult{}, errors.New("parallel delivery locked state mismatch")
		}
		itemIDs[index], unitIDs[index] = itemID, unitID
		waveCharged += itemCharge
		index++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return CustomerPickupTakeResult{}, err
	}
	if index != batch.Requested || index != len(batch.Items) || batch.Requested > outstanding {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery final count mismatch")
	}
	holdRemaining := original - captured - holdReleased
	if waveCharged > holdRemaining {
		return CustomerPickupTakeResult{}, ErrPickupBalance
	}
	newDelivered := delivered + batch.Requested
	newOutstanding := quantity - newDelivered
	if newOutstanding < 0 {
		return CustomerPickupTakeResult{}, errors.New("parallel delivery exceeds order quantity")
	}
	finalRelease := int64(0)
	nextHoldState := "held"
	nextOrderState := "partial"
	var completedValue *time.Time
	if newOutstanding == 0 {
		finalRelease = holdRemaining - waveCharged
		nextHoldState = "captured"
		nextOrderState = "completed"
		value := now
		completedValue = &value
	}
	command, err := tx.Exec(ctx, `
		UPDATE customer_wallets SET posted_balance_fen=posted_balance_fen-$2,updated_at=$3,version=version+1
		WHERE id=$1 AND posted_balance_fen >= $2`, walletID, waveCharged, now)
	if err != nil || command.RowsAffected() != 1 {
		return CustomerPickupTakeResult{}, ErrPickupBalance
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_wallet_holds
		SET captured_fen=captured_fen+$2,released_fen=released_fen+$3,state=$4,updated_at=$5
		WHERE id=$1 AND state='held'`,
		holdID, waveCharged, finalRelease, nextHoldState, now); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("capture parallel hold: %w", err)
	}
	if waveCharged > 0 {
		ledgerID, idErr := newSupplyID()
		if idErr != nil {
			return CustomerPickupTakeResult{}, idErr
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,pickup_order_id,kind,amount_fen,note,created_at) VALUES($1,$2,$3,'capture',$4,'take_capture',$5)`,
			ledgerID, walletID, batch.OrderID, -waveCharged, now); err != nil {
			return CustomerPickupTakeResult{}, err
		}
	}
	if finalRelease > 0 {
		ledgerID, idErr := newSupplyID()
		if idErr != nil {
			return CustomerPickupTakeResult{}, idErr
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,pickup_order_id,kind,amount_fen,note,created_at) VALUES($1,$2,$3,'release',$4,'take_release_unused',$5)`,
			ledgerID, walletID, batch.OrderID, finalRelease, now); err != nil {
			return CustomerPickupTakeResult{}, err
		}
	}
	command, err = tx.Exec(ctx, `
		UPDATE supply_units unit
		SET status='delivered',updated_at=$2,version=unit.version+1
		WHERE unit.id=ANY($1::uuid[]) AND unit.status='reserved'
		  AND NOT EXISTS (
			SELECT 1
			FROM supply_identities identity
			JOIN workspace_supply_suppressions suppression
			  ON suppression.workspace_id=lower(btrim(identity.workspace_external_id))
			 AND suppression.state='active'
			WHERE identity.id=unit.identity_id
		  )`, unitIDs, now)
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("deliver parallel units: %w", err)
	}
	if command.RowsAffected() != int64(len(unitIDs)) {
		return CustomerPickupTakeResult{}, errors.New("parallel unit delivery CAS failed")
	}
	accountHashes := make([]string, len(batch.Items))
	for index := range batch.Items {
		accountHashes[index] = batch.Items[index].AccountSHA
	}
	command, err = tx.Exec(ctx, `
		UPDATE supply_delivery_items item
		SET state='delivered',account_sha256=data.account_sha,updated_at=$3
		FROM unnest($1::uuid[],$2::text[]) AS data(id,account_sha)
		WHERE item.id=data.id AND item.state='reserved'`, itemIDs, accountHashes, now)
	if err != nil || command.RowsAffected() != int64(len(itemIDs)) {
		return CustomerPickupTakeResult{}, errors.New("parallel item delivery CAS failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE supply_allocations SET state='released',released_at=$2,version=version+1 WHERE delivery_item_id=ANY($1::uuid[]) AND state='active'`, itemIDs, now); err != nil {
		return CustomerPickupTakeResult{}, err
	}
	var waveOrdinal int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(wave_ordinal),0)+1 FROM customer_pickup_takes WHERE pickup_order_id=$1`, batch.OrderID).Scan(&waveOrdinal); err != nil {
		return CustomerPickupTakeResult{}, err
	}
	takeID, err := newSupplyID()
	if err != nil {
		return CustomerPickupTakeResult{}, err
	}
	storageState := "inline"
	if repository.HasArtifactStore() {
		storageState = "pending"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_pickup_takes(
			id,pickup_order_id,user_id,taken_at,artifact_json,charged_fen,released_fen,
			content_sha256,storage_state,download_filename,product_name_snapshot,wave_ordinal)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		takeID, batch.OrderID, requestedBy, now, prepared.Artifact.Payload, waveCharged, finalRelease,
		prepared.Artifact.ContentSHA256, storageState, prepared.Artifact.Filename, batch.ProductName, waveOrdinal); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("insert parallel take: %w", err)
	}
	if storageState == "pending" {
		if err := enqueueCommerceOutbox(ctx, tx, outboxAggregatePickupOrder, batch.OrderID, outboxEventPickupArtifactUpload, map[string]string{
			"order_id": batch.OrderID, "take_id": takeID, "batch_id": batch.ID, "public_order_id": batch.PublicOrderID,
		}, now); err != nil {
			return CustomerPickupTakeResult{}, err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_pickup_orders
		SET state=$2,charged_fen=charged_fen+$3,released_fen=released_fen+$4,
		    delivered_quantity=$5,outstanding_quantity=$6,artifact_version=artifact_version+1,
		    completed_at=COALESCE($7,completed_at),updated_at=$8
		WHERE id=$1 AND state IN ('waiting_inventory','partial','ready')`,
		batch.OrderID, nextOrderState, waveCharged, finalRelease, newDelivered, newOutstanding, completedValue, now); err != nil {
		return CustomerPickupTakeResult{}, err
	}
	command, err = tx.Exec(ctx, `
		UPDATE supply_delivery_batches
		SET state='completed',prepared_at=$2,completed_at=$2,wave_ordinal=$3,
		    lease_until=NULL,next_attempt_at=NULL,
		    error_code=NULL,error_message=NULL,updated_at=$2,version=version+1
		WHERE id=$1 AND state='preparing' AND version=$4`, batch.ID, now, waveOrdinal, batch.Version)
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("complete parallel batch: %w", err)
	}
	if command.RowsAffected() != 1 {
		return CustomerPickupTakeResult{}, errors.New("parallel batch completion CAS failed")
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("commit parallel finalise: %w", err)
	}
	if nextOrderState == "completed" {
		return repository.loadCompletedParallelTake(ctx, batch.Principal, batch.PublicOrderID)
	}
	order := CustomerPickupOrder{
		PublicID: batch.PublicOrderID, ProductName: batch.ProductName, Quantity: quantity,
		State: nextOrderState, RequestedBy: requestedBy, CreatedAt: createdAt, ReservationExpiresAt: deadline,
		ChargedFen: chargedTotal + waveCharged, ReleasedFen: releasedTotal + finalRelease,
		DeliveredQuantity: newDelivered, OutstandingQuantity: newOutstanding, CompletedAt: completedValue,
	}
	return CustomerPickupTakeResult{
		Order: order, Status: nextOrderState, ChargedFen: waveCharged, ReleasedFen: finalRelease,
		Artifact: prepared.Artifact.Payload, StorageState: storageState, Message: "take wave completed",
		internalOrderID: batch.OrderID,
	}, nil
}

func (repository *CustomerRepository) markParallelDeliveryRetryable(ctx context.Context, batch parallelDeliveryBatch, cause error, now time.Time) error {
	cfg := repository.parallelDeliveryRuntime().cfg
	var attempts int
	if err := repository.database.pool.QueryRow(ctx, `SELECT attempt_count FROM supply_delivery_batches WHERE id=$1`, batch.ID).Scan(&attempts); err != nil {
		return err
	}
	if attempts >= cfg.MaxAttempts {
		return repository.releaseDeadParallelDelivery(ctx, batch, now, false)
	}
	backoff := cfg.RetryBase * time.Duration(1<<min(attempts, 20))
	if backoff > cfg.RetryMax {
		backoff = cfg.RetryMax
	}
	code := "prepare_failed"
	if errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled) {
		code = "context_error"
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE supply_delivery_batches
		SET state='retryable',lease_until=NULL,
		    next_attempt_at=clock_timestamp()+$2::interval,error_code=$3,
		    error_message='credential preparation failed',updated_at=clock_timestamp(),version=version+1
		WHERE id=$1 AND state='preparing' AND version=$4`,
		batch.ID, backoff.String(), code, batch.Version)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return errors.New("parallel delivery retry CAS failed")
	}
	return nil
}

func (repository *CustomerRepository) releaseDeadParallelDelivery(ctx context.Context, batch parallelDeliveryBatch, now time.Time, quarantine bool) error {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var orderID string
	if err := tx.QueryRow(ctx, `SELECT commerce_order_id FROM supply_delivery_batches WHERE id=$1`, batch.ID).Scan(&orderID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM customer_pickup_orders WHERE id=$1 FOR UPDATE`, orderID); err != nil {
		return err
	}
	var batchState string
	var batchVersion int64
	if err := tx.QueryRow(ctx, `SELECT state,version FROM supply_delivery_batches WHERE id=$1 FOR UPDATE`, batch.ID).Scan(&batchState, &batchVersion); err != nil {
		return err
	}
	if batchState != "reserved" && batchState != "preparing" && batchState != "retryable" {
		return tx.Commit(ctx)
	}
	if batch.Version > 0 && batchVersion != batch.Version {
		return errors.New("parallel delivery dead transition CAS failed")
	}
	unitStatus := "ready"
	errorCode := "attempts_exhausted"
	errorMessage := "credential preparation retries exhausted"
	if quarantine {
		unitStatus = "quarantined"
		errorCode = "credential_integrity_failed"
		errorMessage = "credential integrity validation failed; inventory quarantined"
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_units unit SET status=$3,updated_at=$2,version=unit.version+1
		FROM supply_delivery_items item
		WHERE item.batch_id=$1 AND item.supply_unit_id=unit.id AND unit.status='reserved'`,
		batch.ID, now, unitStatus); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_allocations allocation
		SET state='released',released_at=$2,version=allocation.version+1
		FROM supply_delivery_items item
		WHERE item.batch_id=$1 AND allocation.delivery_item_id=item.id AND allocation.state='active'`, batch.ID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE supply_delivery_items SET state='cancelled',updated_at=$2 WHERE batch_id=$1 AND state IN ('reserved','prepared')`, batch.ID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_delivery_batches
		SET state='dead',lease_until=NULL,next_attempt_at=NULL,error_code=$4,
		    error_message=$5,updated_at=$2,version=version+1
		WHERE id=$1 AND version=$3 AND state IN ('reserved','preparing','retryable')`,
		batch.ID, now, batchVersion, errorCode, errorMessage); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_pickup_orders
		SET state=CASE WHEN delivered_quantity>0 THEN 'partial' ELSE 'waiting_inventory' END,
		    delivery_batch_id=NULL,updated_at=$2
		WHERE id=$1 AND state IN ('waiting_inventory','partial','ready')`, orderID, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) loadCompletedParallelTake(ctx context.Context, principal CustomerPrincipal, publicID string) (CustomerPickupTakeResult, error) {
	var result CustomerPickupTakeResult
	var order CustomerPickupOrder
	err := repository.database.pool.QueryRow(ctx, `
		SELECT pickup.id,pickup.public_id,product.code,product.name,pickup.quantity,pickup.quoted_total_fen,
		       pickup.state,pickup.requested_by_user_id,pickup.created_at,pickup.reservation_expires_at,
		       pickup.charged_fen,pickup.released_fen,pickup.delivered_quantity,pickup.outstanding_quantity,
		       pickup.completed_at,take.artifact_json,take.charged_fen,take.released_fen,take.storage_state
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		JOIN LATERAL (
			SELECT artifact_json,charged_fen,released_fen,storage_state
			FROM customer_pickup_takes WHERE pickup_order_id=pickup.id
			ORDER BY wave_ordinal DESC,taken_at DESC LIMIT 1
		) take ON TRUE
		WHERE pickup.public_id=$1 AND pickup.organization_id=$2 AND pickup.state='completed'`,
		publicID, principal.OrganizationID).Scan(
		&result.internalOrderID, &order.PublicID, &order.ProductCode, &order.ProductName, &order.Quantity,
		&order.QuotedTotalFen, &order.State, &order.RequestedBy, &order.CreatedAt, &order.ReservationExpiresAt,
		&order.ChargedFen, &order.ReleasedFen, &order.DeliveredQuantity, &order.OutstandingQuantity,
		&order.CompletedAt, &result.Artifact, &result.ChargedFen, &result.ReleasedFen, &result.StorageState,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupTakeResult{}, ErrPickupNotReady
	}
	if err != nil {
		return CustomerPickupTakeResult{}, err
	}
	result.Order = order
	result.Status = "completed"
	result.Message = "idempotent take"
	delivery, deliveryErr := repository.loadPickupSub2Delivery(ctx, principal, publicID, false, true)
	if deliveryErr != nil {
		return CustomerPickupTakeResult{}, deliveryErr
	}
	result.Artifact = append(json.RawMessage(nil), delivery.Payload...)
	result.ChargedFen = order.ChargedFen
	result.ReleasedFen = order.ReleasedFen
	return result, nil
}

// RecoverParallelDeliveries leases due batches with SKIP LOCKED, then resumes
// preparation/finalisation outside the lease transaction.
func (repository *CustomerRepository) RecoverParallelDeliveries(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit < 1 || limit > 100 {
		limit = 16
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT batch.id,batch.public_id,batch.commerce_order_id,batch.requested_quantity,batch.version,
		       pickup.public_id,product.name,
		       organization.id,organization.public_id,organization.display_name,
		       customer.id,customer.login_normalized,customer.email_normalized,customer.display_name,customer.role_code
		FROM supply_delivery_batches batch
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		JOIN customer_products product ON product.id=pickup.product_id
		JOIN customer_organizations organization ON organization.id=pickup.organization_id
		JOIN customer_users customer ON customer.id=pickup.requested_by_user_id
		WHERE batch.state IN ('reserved','retryable','preparing')
		  AND batch.next_attempt_at <= clock_timestamp()
		  AND (batch.lease_until IS NULL OR batch.lease_until < clock_timestamp())
		ORDER BY batch.next_attempt_at,batch.created_at
		FOR UPDATE OF batch SKIP LOCKED LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	var batches []parallelDeliveryBatch
	for rows.Next() {
		var batch parallelDeliveryBatch
		p := &batch.Principal
		if err := rows.Scan(&batch.ID, &batch.PublicID, &batch.OrderID, &batch.Requested, &batch.Version,
			&batch.PublicOrderID, &batch.ProductName,
			&p.OrganizationID, &p.OrganizationPublic, &p.OrganizationName,
			&p.UserID, &p.Account, &p.Email, &p.DisplayName, &p.Role); err != nil {
			rows.Close()
			return 0, err
		}
		batches = append(batches, batch)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	progressed := 0
	var joined []error
	for _, batch := range batches {
		batchNow := time.Now().UTC()
		if now.After(batchNow) {
			batchNow = now
		}
		runtime := repository.parallelDeliveryRuntime()
		release, acquireErr := runtime.acquire(ctx, batch.Requested)
		if acquireErr != nil {
			joined = append(joined, acquireErr)
			break
		}
		prepareCtx, cancelPrepare := context.WithTimeout(ctx, runtime.cfg.PrepareTimeout)
		prepared, prepareErr := repository.prepareParallelDelivery(prepareCtx, batch, batchNow)
		cancelPrepare()
		if prepareErr == nil {
			_, prepareErr = repository.finaliseParallelDelivery(ctx, prepared, batchNow)
		}
		release()
		if prepareErr != nil {
			if errors.Is(prepareErr, errParallelDeliveryLeased) ||
				errors.Is(prepareErr, errParallelDeliveryRetryPending) {
				continue
			}
			retryBatch := prepared.Batch
			if retryBatch.ID != "" {
				if transitionErr := repository.transitionParallelDeliveryFailure(retryBatch, prepareErr, batchNow); transitionErr != nil {
					prepareErr = errors.Join(prepareErr, transitionErr)
				}
			}
			joined = append(joined, fmt.Errorf("recover batch %s: %w", batch.PublicID, prepareErr))
			continue
		}
		progressed++
	}
	return progressed, errors.Join(joined...)
}
