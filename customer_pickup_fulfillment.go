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

type CustomerLedgerEntry struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	AmountFen int64     `json:"amount_fen"`
	Note      string    `json:"note"`
	OrderID   string    `json:"order_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type CustomerPickupTakeResult struct {
	Order             CustomerPickupOrder `json:"order"`
	Status            string              `json:"status"`
	ChargedFen        int64               `json:"charged_fen"`
	ReleasedFen       int64               `json:"released_fen"`
	Artifact          json.RawMessage     `json:"-"`
	DownloadURL       string              `json:"download_url,omitempty"`
	DownloadExpiresAt string              `json:"download_expires_at,omitempty"`
	StorageState      string              `json:"storage_state,omitempty"`
	RetryAfterSeconds int                 `json:"retry_after_seconds,omitempty"`
	Message           string              `json:"message,omitempty"`
}

type CustomerPage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	Limit      int    `json:"limit"`
}

func (repository *CustomerRepository) ListPickupOrders(ctx context.Context, principal CustomerPrincipal, limit int, cursor string) (CustomerPage[CustomerPickupOrder], error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerPage[CustomerPickupOrder]{}, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > 100 {
		limit = 50
	}
	cursorTime, cursorID, hasCursor := parseCreatedCursor(cursor)
	args := []any{principal.OrganizationID, limit + 1}
	query := `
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
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.organization_id = $1`
	if hasCursor {
		query += ` AND (pickup.created_at, pickup.public_id) < ($3, $4)`
		args = append(args, cursorTime, cursorID)
	}
	query += `
		ORDER BY pickup.created_at DESC, pickup.public_id DESC
		LIMIT $2`
	rows, err := repository.database.pool.Query(ctx, query, args...)
	if err != nil {
		return CustomerPage[CustomerPickupOrder]{}, fmt.Errorf("list pickup orders: %w", err)
	}
	defer rows.Close()
	orders := make([]CustomerPickupOrder, 0)
	for rows.Next() {
		var order CustomerPickupOrder
		var charged, released int64
		if err := rows.Scan(&order.PublicID, &order.ProductCode, &order.ProductName, &order.Quantity, &order.QuotedTotalFen, &order.State,
			&order.RequestedBy, &order.CreatedAt, &order.ReservationExpiresAt, &charged, &released, &order.CompletedAt, &order.HubPushState); err != nil {
			return CustomerPage[CustomerPickupOrder]{}, fmt.Errorf("scan pickup order: %w", err)
		}
		order.ChargedFen = charged
		order.ReleasedFen = released
		orders = append(orders, order)
	}
	if err := rows.Err(); err != nil {
		return CustomerPage[CustomerPickupOrder]{}, err
	}
	page := CustomerPage[CustomerPickupOrder]{Items: orders, Limit: limit}
	if len(orders) > limit {
		last := orders[limit-1]
		page.Items = orders[:limit]
		page.NextCursor = formatCreatedCursor(last.CreatedAt, last.PublicID)
	}
	return page, nil
}

func (repository *CustomerRepository) ListLedger(ctx context.Context, principal CustomerPrincipal, limit int, cursor string) (CustomerPage[CustomerLedgerEntry], error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerPage[CustomerLedgerEntry]{}, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > 200 {
		limit = 100
	}
	cursorTime, cursorID, hasCursor := parseCreatedCursor(cursor)
	args := []any{principal.OrganizationID, limit + 1}
	query := `
		SELECT ledger.id, ledger.kind, ledger.amount_fen, ledger.note, COALESCE(pickup.public_id, ''), ledger.created_at
		FROM customer_wallet_ledger ledger
		JOIN customer_wallets wallet ON wallet.id = ledger.wallet_id
		LEFT JOIN customer_pickup_orders pickup ON pickup.id = ledger.pickup_order_id
		WHERE wallet.organization_id = $1`
	if hasCursor {
		query += ` AND (ledger.created_at, ledger.id::text) < ($3, $4)`
		args = append(args, cursorTime, cursorID)
	}
	query += `
		ORDER BY ledger.created_at DESC, ledger.id DESC
		LIMIT $2`
	rows, err := repository.database.pool.Query(ctx, query, args...)
	if err != nil {
		return CustomerPage[CustomerLedgerEntry]{}, fmt.Errorf("list ledger: %w", err)
	}
	defer rows.Close()
	entries := make([]CustomerLedgerEntry, 0)
	for rows.Next() {
		var entry CustomerLedgerEntry
		if err := rows.Scan(&entry.ID, &entry.Kind, &entry.AmountFen, &entry.Note, &entry.OrderID, &entry.CreatedAt); err != nil {
			return CustomerPage[CustomerLedgerEntry]{}, fmt.Errorf("scan ledger: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return CustomerPage[CustomerLedgerEntry]{}, err
	}
	page := CustomerPage[CustomerLedgerEntry]{Items: entries, Limit: limit}
	if len(entries) > limit {
		last := entries[limit-1]
		page.Items = entries[:limit]
		page.NextCursor = formatCreatedCursor(last.CreatedAt, last.ID)
	}
	return page, nil
}

func parseCreatedCursor(cursor string) (time.Time, string, bool) {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return time.Time{}, "", false
	}
	parts := strings.SplitN(cursor, "|", 2)
	if len(parts) != 2 {
		return time.Time{}, "", false
	}
	parsed, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, parts[0])
		if err != nil {
			return time.Time{}, "", false
		}
	}
	id := strings.TrimSpace(parts[1])
	if id == "" {
		return time.Time{}, "", false
	}
	return parsed.UTC(), id, true
}

func formatCreatedCursor(at time.Time, id string) string {
	return at.UTC().Format(time.RFC3339Nano) + "|" + id
}

func canonicalJSON(raw json.RawMessage) json.RawMessage {
	var value any
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return raw
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return normalized
}

func (repository *CustomerRepository) CancelPickupOrder(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) (CustomerPickupOrder, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || publicID == "" {
		return CustomerPickupOrder{}, ErrPickupNotFound
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("begin cancel pickup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var orderID, holdID, productCode, productName, state string
	var quantity int
	var quoted, charged, released int64
	var createdAt, deadline time.Time
	var requestedBy string
	err = tx.QueryRow(ctx, `
		SELECT pickup.id, pickup.hold_id, product.code, product.name, pickup.quantity, pickup.quoted_total_fen, pickup.state,
			pickup.charged_fen, pickup.released_fen, pickup.requested_by_user_id, pickup.created_at, pickup.reservation_expires_at
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.public_id = $1 AND pickup.organization_id = $2
		FOR UPDATE OF pickup`, publicID, principal.OrganizationID).Scan(
		&orderID, &holdID, &productCode, &productName, &quantity, &quoted, &state, &charged, &released, &requestedBy, &createdAt, &deadline,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupOrder{}, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("load cancel pickup: %w", err)
	}
	if state == "completed" || state == "cancelled" {
		return CustomerPickupOrder{PublicID: publicID, ProductCode: productCode, ProductName: productName, Quantity: quantity, QuotedTotalFen: quoted, State: state, RequestedBy: requestedBy, CreatedAt: createdAt, ReservationExpiresAt: deadline, ChargedFen: charged, ReleasedFen: released}, nil
	}
	if state != "waiting_inventory" && state != "ready" {
		return CustomerPickupOrder{}, errors.New("pickup order cannot be cancelled")
	}

	var walletID string
	var original, captured, releasedHold int64
	var holdState string
	if err := tx.QueryRow(ctx, `SELECT wallet_id, original_fen, captured_fen, released_fen, state FROM customer_wallet_holds WHERE id = $1 FOR UPDATE`, holdID).Scan(&walletID, &original, &captured, &releasedHold, &holdState); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("lock cancel hold: %w", err)
	}
	releaseAmount := original - captured - releasedHold
	if releaseAmount < 0 {
		releaseAmount = 0
	}
	if releaseAmount > 0 {
		if _, err := tx.Exec(ctx, `UPDATE customer_wallet_holds SET released_fen = released_fen + $2, state = 'released', updated_at = $3 WHERE id = $1`, holdID, releaseAmount, now.UTC()); err != nil {
			return CustomerPickupOrder{}, fmt.Errorf("release cancel hold: %w", err)
		}
		ledgerID, err := newSupplyID()
		if err != nil {
			return CustomerPickupOrder{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, pickup_order_id, kind, amount_fen, note, created_at) VALUES ($1,$2,$3,'release',$4,$5,$6)`, ledgerID, walletID, orderID, releaseAmount, "cancel_release", now.UTC()); err != nil {
			return CustomerPickupOrder{}, fmt.Errorf("write cancel ledger: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_pickup_orders SET state = 'cancelled', released_fen = $2, updated_at = $3 WHERE id = $1`, orderID, released+releaseAmount, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("mark pickup cancelled: %w", err)
	}
	// release any reserved supply linked through delivery batch if present
	if _, err := tx.Exec(ctx, `
		UPDATE supply_units AS unit
		SET status = 'ready', updated_at = $2, version = version + 1
		FROM supply_delivery_items AS item
		JOIN customer_pickup_orders AS pickup ON pickup.delivery_batch_id = item.batch_id
		WHERE pickup.id = $1 AND item.supply_unit_id = unit.id AND unit.status = 'reserved'`, orderID, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("release reserved supply: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("commit cancel pickup: %w", err)
	}
	return CustomerPickupOrder{PublicID: publicID, ProductCode: productCode, ProductName: productName, Quantity: quantity, QuotedTotalFen: quoted, State: "cancelled", RequestedBy: requestedBy, CreatedAt: createdAt, ReservationExpiresAt: deadline, ChargedFen: charged, ReleasedFen: released + releaseAmount}, nil
}

func (repository *CustomerRepository) TakePickupOrder(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) (CustomerPickupTakeResult, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || publicID == "" {
		return CustomerPickupTakeResult{}, ErrPickupNotFound
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("begin take pickup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var orderID, holdID, productCode, productName, productID, fulfillmentKind, state string
	var quantity int
	var unitPrice, quoted, charged, released int64
	var billingBaseSeconds int
	var createdAt, deadline time.Time
	var requestedBy string
	var completedAt *time.Time
	var deliveryBatchID *string
	var artifactVersion int
	err = tx.QueryRow(ctx, `
		SELECT pickup.id, pickup.hold_id, product.id, product.code, product.name, product.fulfillment_kind, pickup.quantity,
			pickup.unit_price_fen, pickup.billing_base_seconds, pickup.quoted_total_fen, pickup.state, pickup.charged_fen, pickup.released_fen,
			pickup.requested_by_user_id, pickup.created_at, pickup.reservation_expires_at, pickup.completed_at, pickup.delivery_batch_id, pickup.artifact_version
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.public_id = $1 AND pickup.organization_id = $2
		FOR UPDATE OF pickup`, publicID, principal.OrganizationID).Scan(
		&orderID, &holdID, &productID, &productCode, &productName, &fulfillmentKind, &quantity, &unitPrice, &billingBaseSeconds, &quoted, &state, &charged, &released, &requestedBy, &createdAt, &deadline, &completedAt, &deliveryBatchID, &artifactVersion,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPickupTakeResult{}, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("load take pickup: %w", err)
	}
	order := CustomerPickupOrder{PublicID: publicID, ProductCode: productCode, ProductName: productName, Quantity: quantity, QuotedTotalFen: quoted, State: state, RequestedBy: requestedBy, CreatedAt: createdAt, ReservationExpiresAt: deadline, ChargedFen: charged, ReleasedFen: released, CompletedAt: completedAt}
	if state == "completed" {
		var artifact json.RawMessage
		var takeCharged, takeReleased int64
		if err := tx.QueryRow(ctx, `SELECT artifact_json, charged_fen, released_fen FROM customer_pickup_takes WHERE pickup_order_id = $1`, orderID).Scan(&artifact, &takeCharged, &takeReleased); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("load completed artifact: %w", err)
		}
		artifact = canonicalJSON(artifact)
		_ = tx.Rollback(ctx)
		result := CustomerPickupTakeResult{Order: order, Status: "completed", ChargedFen: takeCharged, ReleasedFen: takeReleased, Artifact: artifact, Message: "idempotent take"}
		if err := repository.attachPickupDownload(ctx, &result, orderID, now); err != nil {
			result.Message = "idempotent take; download temporarily unavailable"
		}
		return result, nil
	}
	if state == "cancelled" {
		return CustomerPickupTakeResult{}, errors.New("pickup order is cancelled")
	}

	var walletID string
	var original, captured, releasedHold int64
	var holdState string
	var holdExpiresAt time.Time
	if err := tx.QueryRow(ctx, `SELECT wallet_id, original_fen, captured_fen, released_fen, state, expires_at FROM customer_wallet_holds WHERE id = $1 FOR UPDATE`, holdID).Scan(&walletID, &original, &captured, &releasedHold, &holdState, &holdExpiresAt); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("lock take hold: %w", err)
	}
	if !deadline.After(now.UTC()) || !holdExpiresAt.After(now.UTC()) {
		releaseAmount := original - captured - releasedHold
		if releaseAmount < 0 {
			releaseAmount = 0
		}
		if releaseAmount > 0 {
			if _, err := tx.Exec(ctx, `UPDATE customer_wallet_holds SET released_fen = released_fen + $2, state = 'released', updated_at = $3 WHERE id = $1`, holdID, releaseAmount, now.UTC()); err != nil {
				return CustomerPickupTakeResult{}, fmt.Errorf("release expired pickup hold: %w", err)
			}
			ledgerID, err := newSupplyID()
			if err != nil {
				return CustomerPickupTakeResult{}, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, pickup_order_id, kind, amount_fen, note, created_at) VALUES ($1,$2,$3,'release',$4,'reservation_timeout',$5)`, ledgerID, walletID, orderID, releaseAmount, now.UTC()); err != nil {
				return CustomerPickupTakeResult{}, fmt.Errorf("write expired pickup release: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE customer_pickup_orders SET state = 'cancelled', released_fen = released_fen + $2, updated_at = $3 WHERE id = $1`, orderID, releaseAmount, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("cancel expired pickup order: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE supply_allocations AS allocation
			SET state = 'released', released_at = $2, version = version + 1
			FROM supply_delivery_items AS item
			JOIN customer_pickup_orders AS pickup ON pickup.delivery_batch_id = item.batch_id
			WHERE pickup.id = $1 AND allocation.delivery_item_id = item.id AND allocation.state = 'active'`, orderID, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("release expired pickup allocations: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE supply_units AS unit
			SET status = 'ready', updated_at = $2, version = version + 1
			FROM supply_delivery_items AS item
			JOIN customer_pickup_orders AS pickup ON pickup.delivery_batch_id = item.batch_id
			WHERE pickup.id = $1 AND item.supply_unit_id = unit.id AND unit.status = 'reserved'`, orderID, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("release expired pickup units: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE supply_delivery_items AS item SET state = 'cancelled', updated_at = $2 FROM customer_pickup_orders AS pickup WHERE pickup.id = $1 AND pickup.delivery_batch_id = item.batch_id AND item.state IN ('planned','allocated')`, orderID, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("cancel expired pickup items: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE supply_delivery_batches AS batch SET state = 'cancelled', updated_at = $2, version = version + 1 FROM customer_pickup_orders AS pickup WHERE pickup.id = $1 AND pickup.delivery_batch_id = batch.id AND batch.state <> 'completed'`, orderID, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("cancel expired pickup batch: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("commit expired pickup cancellation: %w", err)
		}
		return CustomerPickupTakeResult{}, ErrPickupReservationExpired
	}

	// allocate inventory if still waiting
	if state == "waiting_inventory" {
		batchID, err := newSupplyID()
		if err != nil {
			return CustomerPickupTakeResult{}, err
		}
		batchPublic, err := newCustomerPublicID()
		if err != nil {
			return CustomerPickupTakeResult{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO supply_delivery_batches(id, public_id, commerce_order_id, requested_quantity, state, created_at, updated_at) VALUES ($1,$2,$3,$4,'allocating',$5,$5)`, batchID, batchPublic, orderID, quantity, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("create delivery batch: %w", err)
		}
		allocated := 0
		for ordinal := 1; ordinal <= quantity; ordinal++ {
			itemID, err := newSupplyID()
			if err != nil {
				return CustomerPickupTakeResult{}, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO supply_delivery_items(id, batch_id, ordinal, state, created_at, updated_at) VALUES ($1,$2,$3,'planned',$4,$4)`, itemID, batchID, ordinal, now.UTC()); err != nil {
				return CustomerPickupTakeResult{}, fmt.Errorf("create delivery item: %w", err)
			}
			var unitID string
			var expiresAt time.Time
			err = tx.QueryRow(ctx, `
				SELECT unit.id, unit.expires_at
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
				FOR UPDATE OF unit SKIP LOCKED
				LIMIT 1`, productCode, now.UTC()).Scan(&unitID, &expiresAt)
			if errors.Is(err, pgx.ErrNoRows) {
				break
			}
			if err != nil {
				return CustomerPickupTakeResult{}, fmt.Errorf("select supply unit: %w", err)
			}
			if _, err := tx.Exec(ctx, `UPDATE supply_units SET status = 'reserved', updated_at = $2, version = version + 1 WHERE id = $1 AND status = 'ready'`, unitID, now.UTC()); err != nil {
				return CustomerPickupTakeResult{}, fmt.Errorf("reserve supply unit: %w", err)
			}
			allocationID, err := newSupplyID()
			if err != nil {
				return CustomerPickupTakeResult{}, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO supply_allocations(id, supply_unit_id, delivery_item_id, state, lease_until, created_at) VALUES ($1,$2,$3,'active',$4,$5)`, allocationID, unitID, itemID, now.UTC().Add(time.Hour), now.UTC()); err != nil {
				return CustomerPickupTakeResult{}, fmt.Errorf("create allocation: %w", err)
			}
			remaining := remainingBillableSeconds(expiresAt, now, billingBaseSeconds)
			itemCharge := proratedChargeFen(unitPrice, remaining, billingBaseSeconds)
			if _, err := tx.Exec(ctx, `UPDATE supply_delivery_items SET supply_unit_id = $2, state = 'allocated', effective_seconds = $3, charged_fen = $4, updated_at = $5 WHERE id = $1`, itemID, unitID, remaining, itemCharge, now.UTC()); err != nil {
				return CustomerPickupTakeResult{}, fmt.Errorf("mark item allocated: %w", err)
			}
			allocated++
		}
		if allocated < quantity {
			// This transaction intentionally rolls back every provisional item, unit reservation,
			// allocation, and delivery batch. A pickup order is all-or-nothing: exposing a partial
			// artifact while marking the requested order completed would make settlement incorrect.
			return CustomerPickupTakeResult{Order: order, Status: "waiting_inventory", RetryAfterSeconds: 5, Message: "库存不足，订单继续等待"}, nil
		}
		batchState := "rendering"
		orderState := "ready"
		if _, err := tx.Exec(ctx, `UPDATE supply_delivery_batches SET state = $2, updated_at = $3, version = version + 1 WHERE id = $1`, batchID, batchState, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("update batch state: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE customer_pickup_orders SET delivery_batch_id = $2, state = $3, updated_at = $4 WHERE id = $1`, orderID, batchID, orderState, now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("mark pickup ready: %w", err)
		}
		state = orderState
		deliveryBatchID = &batchID
		order.State = orderState
	}

	if state != "ready" {
		return CustomerPickupTakeResult{Order: order, Status: state, RetryAfterSeconds: 5, Message: "订单尚未就绪"}, nil
	}
	if deliveryBatchID == nil || *deliveryBatchID == "" {
		return CustomerPickupTakeResult{}, errors.New("pickup order missing delivery batch")
	}

	rows, err := tx.Query(ctx, `
		SELECT item.id, item.ordinal, unit.id, identity.id, unit.expires_at,
		       COALESCE(identity.canonical_email_normalized, ''), COALESCE(identity.workspace_external_id, ''),
		       COALESCE(revision.secret_ref, '')
		FROM supply_delivery_items item
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = unit.identity_id
		LEFT JOIN LATERAL (
			SELECT credential.secret_ref
			FROM supply_credential_revisions credential
			WHERE credential.identity_id = unit.identity_id
			  AND credential.kind = 'session'
			  AND credential.revoked_at IS NULL
			ORDER BY credential.observed_at DESC, credential.created_at DESC, credential.id DESC
			LIMIT 1
		) revision ON TRUE
		WHERE item.batch_id = $1 AND item.state = 'allocated'
		ORDER BY item.ordinal`, *deliveryBatchID)
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("load allocated items: %w", err)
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
	items := make([]allocatedItem, 0)
	for rows.Next() {
		var item allocatedItem
		if err := rows.Scan(&item.ItemID, &item.Ordinal, &item.UnitID, &item.IdentityID, &item.ExpiresAt, &item.Email, &item.WorkspaceID, &item.SecretRef); err != nil {
			rows.Close()
			return CustomerPickupTakeResult{}, fmt.Errorf("scan allocated item: %w", err)
		}
		items = append(items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return CustomerPickupTakeResult{}, err
	}
	if len(items) == 0 {
		return CustomerPickupTakeResult{Order: order, Status: "waiting_inventory", RetryAfterSeconds: 5, Message: "暂无已分配库存"}, nil
	}

	if len(items) != quantity {
		return CustomerPickupTakeResult{}, fmt.Errorf("allocated item count %d does not match requested quantity %d", len(items), quantity)
	}
	if repository.store == nil {
		return CustomerPickupTakeResult{}, errors.New("sub2 credential store is not configured")
	}
	secretRefs := make([]string, len(items))
	seenWorkspaces := make(map[string]struct{}, len(items))
	for index := range items {
		item := &items[index]
		item.WorkspaceID = strings.TrimSpace(item.WorkspaceID)
		item.SecretRef = strings.TrimSpace(item.SecretRef)
		if item.WorkspaceID == "" {
			return CustomerPickupTakeResult{}, fmt.Errorf("allocated item %d is missing workspace_id", item.Ordinal)
		}
		if item.SecretRef == "" {
			return CustomerPickupTakeResult{}, fmt.Errorf("allocated item %d is missing an active session credential", item.Ordinal)
		}
		secretWorkspace, err := parseSub2WorkspaceSecretRef(item.SecretRef)
		if err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("allocated item %d has invalid secret_ref: %w", item.Ordinal, err)
		}
		if secretWorkspace != item.WorkspaceID {
			return CustomerPickupTakeResult{}, fmt.Errorf("allocated item %d credential workspace does not match identity", item.Ordinal)
		}
		if _, exists := seenWorkspaces[item.WorkspaceID]; exists {
			return CustomerPickupTakeResult{}, fmt.Errorf("allocated item %d duplicates another credential", item.Ordinal)
		}
		seenWorkspaces[item.WorkspaceID] = struct{}{}
		secretRefs[index] = item.SecretRef
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, secretRefs)
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("load allocated sub2 credentials: %w", err)
	}
	if len(secrets) != len(items) {
		return CustomerPickupTakeResult{}, errors.New("loaded sub2 credential count does not match allocated items")
	}
	for index := range items {
		accountWorkspace, err := workspaceFromSub2Account(secrets[index].Account)
		if err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("validate allocated item %d credential: %w", items[index].Ordinal, err)
		}
		if secrets[index].SecretRef != items[index].SecretRef || secrets[index].WorkspaceID != items[index].WorkspaceID || accountWorkspace != items[index].WorkspaceID {
			return CustomerPickupTakeResult{}, fmt.Errorf("allocated item %d credential workspace mismatch", items[index].Ordinal)
		}
		items[index].Account = append(json.RawMessage(nil), secrets[index].Account...)
	}

	var totalCharged int64
	for index := range items {
		item := &items[index]
		item.Seconds = remainingBillableSeconds(item.ExpiresAt, now, billingBaseSeconds)
		item.Charged = proratedChargeFen(unitPrice, item.Seconds, billingBaseSeconds)
		totalCharged += item.Charged
	}
	if totalCharged > quoted {
		totalCharged = quoted
	}
	releaseAmount := quoted - totalCharged
	if releaseAmount < 0 {
		releaseAmount = 0
	}

	walletUpdate, err := tx.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen = posted_balance_fen - $2, updated_at = $3, version = version + 1 WHERE id = $1 AND posted_balance_fen >= $2`, walletID, totalCharged, now.UTC())
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("capture wallet balance: %w", err)
	}
	if walletUpdate.RowsAffected() != 1 {
		return CustomerPickupTakeResult{}, ErrPickupBalance
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_wallet_holds SET captured_fen = captured_fen + $2, released_fen = released_fen + $3, state = 'captured', updated_at = $4 WHERE id = $1`, holdID, totalCharged, releaseAmount, now.UTC()); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("update hold capture: %w", err)
	}
	if totalCharged > 0 {
		ledgerID, err := newSupplyID()
		if err != nil {
			return CustomerPickupTakeResult{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, pickup_order_id, kind, amount_fen, note, created_at) VALUES ($1,$2,$3,'capture',$4,$5,$6)`, ledgerID, walletID, orderID, -totalCharged, "take_capture", now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("write capture ledger: %w", err)
		}
	}
	if releaseAmount > 0 {
		ledgerID, err := newSupplyID()
		if err != nil {
			return CustomerPickupTakeResult{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, pickup_order_id, kind, amount_fen, note, created_at) VALUES ($1,$2,$3,'release',$4,$5,$6)`, ledgerID, walletID, orderID, releaseAmount, "take_release_unused", now.UTC()); err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("write release ledger: %w", err)
		}
	}

	renderItems := make([]SupplyDeliveryItem, 0, len(items))
	for _, item := range items {
		renderItems = append(renderItems, SupplyDeliveryItem{
			ID:               item.ItemID,
			OrderID:          publicID,
			Ordinal:          item.Ordinal,
			IdentityID:       item.IdentityID,
			WorkspaceID:      item.WorkspaceID,
			ProductName:      order.ProductName,
			ReferenceAt:      now.UTC(),
			EffectiveSeconds: item.Seconds,
			Email:            item.Email,
			State:            supplyItemAllocated,
			ExpiresAt:        item.ExpiresAt,
			Sub2Account:      item.Account,
		})
	}
	renderedArtifact, err := RenderSub2Bundle(publicID, renderItems, now)
	if err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("render Sub2 artifact: %w", err)
	}
	artifactBytes := renderedArtifact.Payload
	for index := range items {
		item := &items[index]
		unitUpdate, err := tx.Exec(ctx, `UPDATE supply_units SET status = 'delivered', updated_at = $2, version = version + 1 WHERE id = $1 AND status = 'reserved'`, item.UnitID, now.UTC())
		if err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("mark unit delivered: %w", err)
		}
		if unitUpdate.RowsAffected() != 1 {
			return CustomerPickupTakeResult{}, fmt.Errorf("allocated item %d unit is no longer reserved", item.Ordinal)
		}
		itemUpdate, err := tx.Exec(ctx, `UPDATE supply_delivery_items SET state = 'delivered', effective_seconds = $2, charged_fen = $3, updated_at = $4 WHERE batch_id = $5 AND ordinal = $1 AND state = 'allocated'`, item.Ordinal, item.Seconds, item.Charged, now.UTC(), *deliveryBatchID)
		if err != nil {
			return CustomerPickupTakeResult{}, fmt.Errorf("mark item delivered: %w", err)
		}
		if itemUpdate.RowsAffected() != 1 {
			return CustomerPickupTakeResult{}, fmt.Errorf("allocated item %d is no longer deliverable", item.Ordinal)
		}
	}
	contentHash := renderedArtifact.ContentSHA256
	takeID, err := newSupplyID()
	if err != nil {
		return CustomerPickupTakeResult{}, err
	}
	storageState := "inline"
	if repository.HasArtifactStore() {
		storageState = "pending"
	}
	downloadFilename := renderedArtifact.Filename
	if _, err := tx.Exec(ctx, `INSERT INTO customer_pickup_takes(id, pickup_order_id, user_id, taken_at, artifact_json, charged_fen, released_fen, content_sha256, storage_state, download_filename, product_name_snapshot) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, takeID, orderID, principal.UserID, now.UTC(), artifactBytes, totalCharged, releaseAmount, contentHash, storageState, downloadFilename, order.ProductName); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("insert pickup take: %w", err)
	}
	if storageState == "pending" {
		if err := enqueueCommerceOutbox(ctx, tx, outboxAggregatePickupOrder, orderID, outboxEventPickupArtifactUpload, map[string]string{
			"order_id":        orderID,
			"take_id":         takeID,
			"batch_id":        *deliveryBatchID,
			"public_order_id": publicID,
		}, now); err != nil {
			return CustomerPickupTakeResult{}, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_pickup_orders SET state = 'completed', charged_fen = $2, released_fen = $3, artifact_version = 1, completed_at = $4, updated_at = $4 WHERE id = $1`, orderID, totalCharged, releaseAmount, now.UTC()); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("complete pickup order: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE supply_delivery_batches SET state = 'completed', updated_at = $2, version = version + 1 WHERE id = $1`, *deliveryBatchID, now.UTC()); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("complete delivery batch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerPickupTakeResult{}, fmt.Errorf("commit take pickup: %w", err)
	}
	order.State = "completed"
	order.ChargedFen = totalCharged
	order.ReleasedFen = releaseAmount
	completed := now.UTC()
	order.CompletedAt = &completed
	result := CustomerPickupTakeResult{Order: order, Status: "completed", ChargedFen: totalCharged, ReleasedFen: releaseAmount, Artifact: artifactBytes, StorageState: storageState, Message: "take completed"}
	if storageState == "pending" {
		_, _ = repository.ProcessCommerceOutboxOnce(ctx, now)
	}
	if err := repository.attachPickupDownload(ctx, &result, orderID, now); err != nil {
		result.Message = "take completed; download temporarily unavailable"
	}
	return result, nil
}

func workspaceFromSub2Account(account json.RawMessage) (string, error) {
	var metadata struct {
		Credentials struct {
			AccessToken string `json:"access_token"`
		} `json:"credentials"`
	}
	if !json.Valid(account) || json.Unmarshal(account, &metadata) != nil {
		return "", errors.New("sub2 account is invalid JSON")
	}
	if strings.TrimSpace(metadata.Credentials.AccessToken) == "" {
		return "", errors.New("sub2 account is missing credentials.access_token")
	}
	workspaceID := WorkspaceFromAccessToken(metadata.Credentials.AccessToken)
	if workspaceID == "" {
		return "", errors.New("sub2 account access token is missing workspace_id")
	}
	return workspaceID, nil
}
