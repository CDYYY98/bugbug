package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (repository *CustomerRepository) TakePickupOrder(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) (CustomerPickupTakeResult, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || publicID == "" {
		return CustomerPickupTakeResult{}, ErrPickupNotFound
	}
	if allocationPoolEnabled() {
		pinned, pinErr := repository.pickupOrderIsPinned(ctx, principal, publicID)
		if pinErr != nil {
			return CustomerPickupTakeResult{}, pinErr
		}
		if !pinned {
			return repository.takeUnpinnedAllocatedPickup(ctx, principal, publicID, now)
		}
	}
	if repository.parallelDeliveryEnabled() {
		return repository.takePickupOrderParallel(ctx, principal, publicID, now)
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("begin take pickup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, commit, err := repository.takePickupOrderTx(ctx, tx, principal, publicID, now)
	if commit {
		if cerr := tx.Commit(ctx); cerr != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("commit take pickup: %w", cerr)
		}
		if result.internalOrderID != "" {
			if attachErr := repository.attachPickupDownload(ctx, &result, result.internalOrderID, now); attachErr != nil && result.Message == "" {
				result.Message = "take wave completed; download temporarily unavailable"
			}
		}
	}
	if err != nil {
		return CustomerPickupTakeResult{}, err
	}
	if !commit && result.internalOrderID != "" {
		_ = tx.Rollback(ctx)
		if attachErr := repository.attachPickupDownload(ctx, &result, result.internalOrderID, now); attachErr != nil && result.Message == "idempotent take" {
			result.Message = "idempotent take; download temporarily unavailable"
		}
	}
	return result, nil
}

func (repository *CustomerRepository) takePickupOrderTx(ctx context.Context, tx pgx.Tx, principal CustomerPrincipal, publicID string, now time.Time) (CustomerPickupTakeResult, bool, error) {
	if repository == nil || tx == nil || principal.OrganizationID == "" || publicID == "" {
		return CustomerPickupTakeResult{}, false, ErrPickupNotFound
	}
	// Acquire workspace locks before the pickup row or sellable-unit row locks.
	// Suppression uses the same order, so a disabled signal cannot deadlock with
	// a legacy one-transaction pickup that reserves and delivers in one call.
	var candidateProductCode string
	err := tx.QueryRow(ctx, `
		SELECT product.code
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		WHERE pickup.public_id=$1 AND pickup.organization_id=$2`, publicID, principal.OrganizationID).Scan(&candidateProductCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupTakeResult{}, false, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("load pickup supply product: %w", err)
	}
	if err := lockProductSupplyWorkspaces(ctx, tx, candidateProductCode, now.UTC()); err != nil {
		return CustomerPickupTakeResult{}, false, err
	}
	var orderID, holdID, productCode, productName, productID, fulfillmentKind, state, source string
	var quantity, deliveredQty, outstandingQty, priorityClass int
	var unitPrice, quoted, charged, released int64
	var billingBaseSeconds int
	var createdAt, deadline time.Time
	var requestedBy string
	var completedAt *time.Time
	var deliveryBatchID *string
	var expiryBucketStart *time.Time
	err = tx.QueryRow(ctx, `
		SELECT pickup.id, pickup.hold_id, product.id, product.code, product.name, product.fulfillment_kind, pickup.quantity,
			pickup.unit_price_fen, pickup.billing_base_seconds, pickup.quoted_total_fen, pickup.state, pickup.charged_fen, pickup.released_fen,
			pickup.requested_by_user_id, pickup.created_at, pickup.reservation_expires_at, pickup.completed_at, pickup.delivery_batch_id,
			COALESCE(pickup.source, 'manual'), COALESCE(pickup.priority_class, 2),
			COALESCE(pickup.delivered_quantity, 0), COALESCE(pickup.outstanding_quantity, pickup.quantity),
			pickup.expiry_bucket_start
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.public_id = $1 AND pickup.organization_id = $2
		FOR UPDATE OF pickup`, publicID, principal.OrganizationID).Scan(
		&orderID, &holdID, &productID, &productCode, &productName, &fulfillmentKind, &quantity,
		&unitPrice, &billingBaseSeconds, &quoted, &state, &charged, &released,
		&requestedBy, &createdAt, &deadline, &completedAt, &deliveryBatchID,
		&source, &priorityClass, &deliveredQty, &outstandingQty, &expiryBucketStart,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupTakeResult{}, false, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("load take pickup: %w", err)
	}
	order := CustomerPickupOrder{
		PublicID: publicID, ProductCode: productCode, ProductName: productName, Quantity: quantity,
		QuotedTotalFen: quoted, State: state, RequestedBy: requestedBy, CreatedAt: createdAt,
		ReservationExpiresAt: deadline, ChargedFen: charged, ReleasedFen: released, CompletedAt: completedAt,
		Source: source, DeliveredQuantity: deliveredQty, OutstandingQuantity: outstandingQty, ExpiryBucketStart: expiryBucketStart,
	}
	if state == "completed" {
		var artifact json.RawMessage
		var takeCharged, takeReleased int64
		if err := tx.QueryRow(ctx, `
			SELECT artifact_json, charged_fen, released_fen
			FROM customer_pickup_takes
			WHERE pickup_order_id = $1
			ORDER BY wave_ordinal DESC, taken_at DESC
			LIMIT 1`, orderID).Scan(&artifact, &takeCharged, &takeReleased); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("load completed artifact: %w", err)
		}
		artifact = canonicalJSON(artifact)
		result := CustomerPickupTakeResult{Order: order, Status: "completed", ChargedFen: takeCharged, ReleasedFen: takeReleased, Artifact: artifact, Message: "idempotent take", internalOrderID: orderID}
		// The pickup row is still locked by this transaction. Do not query the
		// same row through the pool here: under a saturated pool that self-waits
		// forever (and keeps every concurrent take queued behind this lock).
		// TakePickupOrder attaches the download metadata after the transaction is
		// rolled back below.
		return result, false, nil
	}
	if state == "cancelled" {
		return CustomerPickupTakeResult{}, false, errors.New("pickup order is cancelled")
	}
	if !repository.legacyParallelBypass {
		var activeParallelBatchID string
		err = tx.QueryRow(ctx, `
			SELECT id
			FROM supply_delivery_batches
			WHERE commerce_order_id=$1 AND state IN ('reserved','preparing','retryable')
			ORDER BY created_at
			LIMIT 1
			FOR UPDATE`, orderID).Scan(&activeParallelBatchID)
		if err == nil {
			return CustomerPickupTakeResult{
				Order: order, Status: state, RetryAfterSeconds: 2,
				Message: "订单正在并行交付，请稍后重试",
			}, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("lock active parallel delivery batch: %w", err)
		}
	}

	var walletID string
	var original, captured, releasedHold int64
	var holdState string
	var holdExpiresAt time.Time
	if err := tx.QueryRow(ctx, `SELECT wallet_id, original_fen, captured_fen, released_fen, state, expires_at FROM customer_wallet_holds WHERE id = $1 FOR UPDATE`, holdID).Scan(&walletID, &original, &captured, &releasedHold, &holdState, &holdExpiresAt); err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("lock take hold: %w", err)
	}
	if !deadline.After(now.UTC()) || !holdExpiresAt.After(now.UTC()) {
		releaseAmount := original - captured - releasedHold
		if releaseAmount < 0 {
			releaseAmount = 0
		}
		if releaseAmount > 0 {
			if _, err := tx.Exec(ctx, `UPDATE customer_wallet_holds SET released_fen = released_fen + $2, state = 'released', updated_at = $3 WHERE id = $1`, holdID, releaseAmount, now.UTC()); err != nil {
				return CustomerPickupTakeResult{}, false, fmt.Errorf("release expired pickup hold: %w", err)
			}
			ledgerID, err := newSupplyID()
			if err != nil {
				return CustomerPickupTakeResult{}, false, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, pickup_order_id, kind, amount_fen, note, created_at) VALUES ($1,$2,$3,'release',$4,'reservation_timeout',$5)`, ledgerID, walletID, orderID, releaseAmount, now.UTC()); err != nil {
				return CustomerPickupTakeResult{}, false, fmt.Errorf("write expired pickup release: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE customer_pickup_orders
			SET state = 'cancelled', released_fen = released_fen + $2, outstanding_quantity = 0, updated_at = $3
			WHERE id = $1`, orderID, releaseAmount, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("cancel expired pickup order: %w", err)
		}
		return CustomerPickupTakeResult{}, true, ErrPickupReservationExpired
	}

	if state != "waiting_inventory" && state != "partial" && state != "ready" {
		return CustomerPickupTakeResult{Order: order, Status: state, RetryAfterSeconds: 5, Message: "订单尚未就绪"}, false, nil
	}
	if outstandingQty < 1 {
		return CustomerPickupTakeResult{Order: order, Status: state, RetryAfterSeconds: 5, Message: "订单无可交付余量"}, false, nil
	}

	requireFull := expiryBucketStart != nil
	var freshAfter *time.Time
	if source == pickupSourceAutoReplenish {
		preferFresh := true
		windowMinutes := 20
		_ = tx.QueryRow(ctx, `
			SELECT prefer_fresh_queue, fresh_window_minutes
			FROM customer_auto_replenish_settings
			WHERE organization_id = $1`, principal.OrganizationID).Scan(&preferFresh, &windowMinutes)
		if preferFresh {
			deadlineSellable := minSellableDeadline(now)
			pred := withDeadlinePlaceholder(sellableUnitPredicate, 2)
			var maxAll, maxCommercial *time.Time
			if err := tx.QueryRow(ctx, `
				SELECT max(unit.expires_at),
				       max(unit.expires_at) FILTER (WHERE unit.expires_at <= $3)
				FROM supply_units AS unit
				JOIN supply_identities AS identity ON identity.id = unit.identity_id
				WHERE unit.capability_code = $1 AND `+pred, productCode, deadlineSellable, autoReplenishCommercialCeilingLimit(productCode, now)).Scan(&maxAll, &maxCommercial); err != nil {
				return CustomerPickupTakeResult{}, false, fmt.Errorf("load fresh window ceiling: %w", err)
			}
			freshAfter = autoReplenishFreshAfter(autoReplenishFreshCeiling(maxAll, maxCommercial), windowMinutes)
		}
	}

	locked, err := lockSellableUnits(ctx, tx, productCode, outstandingQty, now, expiryBucketStart, freshAfter, true)
	if err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("lock sellable units: %w", err)
	}
	if requireFull && len(locked) < outstandingQty {
		return CustomerPickupTakeResult{}, false, ErrPickupNotReady
	}
	if len(locked) == 0 {
		return CustomerPickupTakeResult{Order: order, Status: state, RetryAfterSeconds: 5, Message: "库存不足，订单继续等待"}, false, nil
	}

	batchID, err := newSupplyID()
	if err != nil {
		return CustomerPickupTakeResult{}, false, err
	}
	batchPublic, err := newCustomerPublicID()
	if err != nil {
		return CustomerPickupTakeResult{}, false, err
	}
	waveQty := len(locked)
	if _, err := tx.Exec(ctx, `INSERT INTO supply_delivery_batches(id, public_id, commerce_order_id, requested_quantity, state, created_at, updated_at) VALUES ($1,$2,$3,$4,'allocating',$5,$5)`, batchID, batchPublic, orderID, waveQty, now.UTC()); err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("create delivery batch: %w", err)
	}

	type allocatedItem struct {
		ItemID      string
		Ordinal     int
		Seconds     int
		Charged     int64
		UnitID      string
		IdentityID  string
		ExpiresAt   time.Time
		Email       string
		WorkspaceID string
		SecretRef   string
		Account     json.RawMessage
	}
	items := make([]allocatedItem, 0, waveQty)
	for ordinal, unit := range locked {
		itemID, err := newSupplyID()
		if err != nil {
			return CustomerPickupTakeResult{}, false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO supply_delivery_items(id, batch_id, ordinal, state, created_at, updated_at) VALUES ($1,$2,$3,'planned',$4,$4)`, itemID, batchID, ordinal+1, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("create delivery item: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE supply_units SET status = 'reserved', updated_at = $2, version = version + 1 WHERE id = $1 AND status = 'ready'`, unit.ID, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("reserve supply unit: %w", err)
		}
		allocationID, err := newSupplyID()
		if err != nil {
			return CustomerPickupTakeResult{}, false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO supply_allocations(id, supply_unit_id, delivery_item_id, state, lease_until, created_at) VALUES ($1,$2,$3,'active',$4,$5)`, allocationID, unit.ID, itemID, now.UTC().Add(time.Hour), now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("create allocation: %w", err)
		}
		remaining := remainingBillableSeconds(unit.ExpiresAt, now, billingBaseSeconds)
		itemCharge := proratedChargeFen(unitPrice, remaining, billingBaseSeconds)
		if _, err := tx.Exec(ctx, `UPDATE supply_delivery_items SET supply_unit_id = $2, state = 'allocated', effective_seconds = $3, charged_fen = $4, updated_at = $5 WHERE id = $1`, itemID, unit.ID, remaining, itemCharge, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("mark item allocated: %w", err)
		}
		var identityID, email, workspaceID, secretRef string
		if err := tx.QueryRow(ctx, `
			SELECT identity.id, COALESCE(identity.canonical_email_normalized, ''), COALESCE(identity.workspace_external_id, ''),
				COALESCE((
					SELECT credential.secret_ref
					FROM supply_credential_revisions credential
					WHERE credential.identity_id = identity.id
						AND credential.kind = 'session'
						AND credential.revoked_at IS NULL
					ORDER BY credential.observed_at DESC, credential.created_at DESC, credential.id DESC
					LIMIT 1
				), '')
			FROM supply_identities identity
			JOIN supply_units unit ON unit.identity_id = identity.id
			WHERE unit.id = $1`, unit.ID).Scan(&identityID, &email, &workspaceID, &secretRef); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("load allocated identity: %w", err)
		}
		items = append(items, allocatedItem{
			ItemID: itemID, Ordinal: ordinal + 1, Seconds: remaining, Charged: itemCharge,
			UnitID: unit.ID, IdentityID: identityID, ExpiresAt: unit.ExpiresAt,
			Email: email, WorkspaceID: workspaceID, SecretRef: secretRef,
		})
	}

	if repository.store == nil {
		return CustomerPickupTakeResult{}, false, errors.New("sub2 credential store is not configured")
	}
	secretRefs := make([]string, len(items))
	seenSecrets := make(map[string]struct{}, len(items))
	for index := range items {
		item := &items[index]
		item.WorkspaceID = strings.TrimSpace(item.WorkspaceID)
		item.SecretRef = strings.TrimSpace(item.SecretRef)
		item.Email = strings.ToLower(strings.TrimSpace(item.Email))
		if item.WorkspaceID == "" || item.SecretRef == "" {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d is missing workspace or session credential", item.Ordinal)
		}
		secretWorkspace, secretEmail, err := parseAnySub2SecretRef(item.SecretRef)
		if err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d has invalid secret_ref: %w", item.Ordinal, err)
		}
		if secretWorkspace != item.WorkspaceID {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d credential workspace does not match identity", item.Ordinal)
		}
		if secretEmail != "" && item.Email != "" && secretEmail != item.Email {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d credential email does not match identity", item.Ordinal)
		}
		if _, exists := seenSecrets[item.SecretRef]; exists {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d duplicates another credential", item.Ordinal)
		}
		seenSecrets[item.SecretRef] = struct{}{}
		secretRefs[index] = item.SecretRef
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, secretRefs)
	if err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("load allocated sub2 credentials: %w", err)
	}
	if len(secrets) != len(items) {
		return CustomerPickupTakeResult{}, false, errors.New("loaded sub2 credential count does not match allocated items")
	}
	for index := range items {
		accountWorkspace, err := workspaceFromSub2Account(secrets[index].Account)
		if err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("validate allocated item %d credential: %w", items[index].Ordinal, err)
		}
		accountEmail, emailErr := emailFromSub2Account(secrets[index].Account)
		if emailErr != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("validate allocated item %d credential email: %w", items[index].Ordinal, emailErr)
		}
		if secrets[index].SecretRef != items[index].SecretRef || secrets[index].WorkspaceID != items[index].WorkspaceID || accountWorkspace != items[index].WorkspaceID {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d credential workspace mismatch", items[index].Ordinal)
		}
		if items[index].Email != "" && accountEmail != "" && accountEmail != items[index].Email {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d credential email mismatch", items[index].Ordinal)
		}
		if secrets[index].Email != "" && items[index].Email != "" && secrets[index].Email != items[index].Email {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d secret email mismatch", items[index].Ordinal)
		}
		items[index].Account = append(json.RawMessage(nil), secrets[index].Account...)
	}

	var waveCharged int64
	for index := range items {
		waveCharged += items[index].Charged
	}
	holdRemaining := original - captured - releasedHold
	if holdRemaining < 0 {
		holdRemaining = 0
	}
	if waveCharged > holdRemaining {
		waveCharged = holdRemaining
	}
	newDelivered := deliveredQty + waveQty
	newOutstanding := quantity - newDelivered
	if newOutstanding < 0 {
		newOutstanding = 0
	}
	finalRelease := int64(0)
	holdStateNext := "held"
	if newOutstanding == 0 {
		finalRelease = original - captured - releasedHold - waveCharged
		if finalRelease < 0 {
			finalRelease = 0
		}
		holdStateNext = "captured"
	}

	walletUpdate, err := tx.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen = posted_balance_fen - $2, updated_at = $3, version = version + 1 WHERE id = $1 AND posted_balance_fen >= $2`, walletID, waveCharged, now.UTC())
	if err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("capture wallet balance: %w", err)
	}
	if walletUpdate.RowsAffected() != 1 {
		return CustomerPickupTakeResult{}, false, ErrPickupBalance
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_wallet_holds SET captured_fen = captured_fen + $2, released_fen = released_fen + $3, state = $4, updated_at = $5 WHERE id = $1`, holdID, waveCharged, finalRelease, holdStateNext, now.UTC()); err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("update hold capture: %w", err)
	}
	if waveCharged > 0 {
		ledgerID, err := newSupplyID()
		if err != nil {
			return CustomerPickupTakeResult{}, false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, pickup_order_id, kind, amount_fen, note, created_at) VALUES ($1,$2,$3,'capture',$4,$5,$6)`, ledgerID, walletID, orderID, -waveCharged, "take_capture", now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("write capture ledger: %w", err)
		}
	}
	if finalRelease > 0 {
		ledgerID, err := newSupplyID()
		if err != nil {
			return CustomerPickupTakeResult{}, false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, pickup_order_id, kind, amount_fen, note, created_at) VALUES ($1,$2,$3,'release',$4,$5,$6)`, ledgerID, walletID, orderID, finalRelease, "take_release_unused", now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("write release ledger: %w", err)
		}
	}

	renderItems := make([]SupplyDeliveryItem, 0, len(items))
	for _, item := range items {
		renderItems = append(renderItems, SupplyDeliveryItem{
			ID: item.ItemID, OrderID: publicID, Ordinal: item.Ordinal, IdentityID: item.IdentityID,
			WorkspaceID: item.WorkspaceID, ProductName: order.ProductName, ReferenceAt: now.UTC(),
			EffectiveSeconds: item.Seconds, Email: item.Email, State: supplyItemAllocated,
			ExpiresAt: item.ExpiresAt, Sub2Account: item.Account,
		})
	}
	renderedArtifact, err := RenderSub2Bundle(publicID, renderItems, now)
	if err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("render Sub2 artifact: %w", err)
	}
	artifactBytes := renderedArtifact.Payload
	for _, item := range items {
		unitUpdate, err := tx.Exec(ctx, `
			UPDATE supply_units unit
			SET status='delivered',updated_at=$2,version=unit.version+1
			WHERE unit.id=$1 AND unit.status='reserved'
			  AND NOT EXISTS (
				SELECT 1
				FROM supply_identities identity
				JOIN workspace_supply_suppressions suppression
				  ON suppression.workspace_id=lower(btrim(identity.workspace_external_id))
				 AND suppression.state='active'
				WHERE identity.id=unit.identity_id
			  )`, item.UnitID, now.UTC())
		if err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("mark unit delivered: %w", err)
		}
		if unitUpdate.RowsAffected() != 1 {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d unit is no longer reserved", item.Ordinal)
		}
		itemUpdate, err := tx.Exec(ctx, `UPDATE supply_delivery_items SET state = 'delivered', effective_seconds = $2, charged_fen = $3, updated_at = $4 WHERE id = $1 AND state = 'allocated'`, item.ItemID, item.Seconds, item.Charged, now.UTC())
		if err != nil {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("mark item delivered: %w", err)
		}
		if itemUpdate.RowsAffected() != 1 {
			return CustomerPickupTakeResult{}, false, fmt.Errorf("allocated item %d is no longer deliverable", item.Ordinal)
		}
	}

	var waveOrdinal int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(wave_ordinal), 0) + 1 FROM customer_pickup_takes WHERE pickup_order_id = $1`, orderID).Scan(&waveOrdinal); err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("next wave ordinal: %w", err)
	}
	takeID, err := newSupplyID()
	if err != nil {
		return CustomerPickupTakeResult{}, false, err
	}
	storageState := "inline"
	if repository.HasArtifactStore() {
		storageState = "pending"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_pickup_takes(id, pickup_order_id, user_id, taken_at, artifact_json, charged_fen, released_fen, content_sha256, storage_state, download_filename, product_name_snapshot, wave_ordinal)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		takeID, orderID, principal.UserID, now.UTC(), artifactBytes, waveCharged, finalRelease, renderedArtifact.ContentSHA256, storageState, renderedArtifact.Filename, order.ProductName, waveOrdinal); err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("insert pickup take: %w", err)
	}
	if storageState == "pending" {
		if err := enqueueCommerceOutbox(ctx, tx, outboxAggregatePickupOrder, orderID, outboxEventPickupArtifactUpload, map[string]string{
			"order_id": orderID, "take_id": takeID, "batch_id": batchID, "public_order_id": publicID,
		}, now); err != nil {
			return CustomerPickupTakeResult{}, false, err
		}
	}

	orderState := "partial"
	var completedAtValue *time.Time
	if newOutstanding == 0 {
		orderState = "completed"
		completed := now.UTC()
		completedAtValue = &completed
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_pickup_orders
		SET state = $2, delivery_batch_id = $3, charged_fen = charged_fen + $4, released_fen = released_fen + $5,
		    delivered_quantity = $6, outstanding_quantity = $7, artifact_version = COALESCE(artifact_version, 0) + 1,
		    completed_at = COALESCE($8, completed_at), updated_at = $9
		WHERE id = $1`,
		orderID, orderState, batchID, waveCharged, finalRelease, newDelivered, newOutstanding, completedAtValue, now.UTC()); err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("update pickup progress: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_delivery_batches
		SET state='completed',wave_ordinal=$3,updated_at=$2,version=version+1
		WHERE id=$1`, batchID, now.UTC(), waveOrdinal); err != nil {
		return CustomerPickupTakeResult{}, false, fmt.Errorf("complete delivery batch: %w", err)
	}
	order.State = orderState
	order.ChargedFen = charged + waveCharged
	order.ReleasedFen = released + finalRelease
	order.DeliveredQuantity = newDelivered
	order.OutstandingQuantity = newOutstanding
	order.CompletedAt = completedAtValue
	result := CustomerPickupTakeResult{
		Order: order, Status: orderState, ChargedFen: waveCharged, ReleasedFen: finalRelease,
		Artifact: artifactBytes, StorageState: storageState, Message: "take wave completed",
		internalOrderID: orderID,
	}
	_ = productID
	_ = fulfillmentKind
	_ = priorityClass
	return result, true, nil
}
