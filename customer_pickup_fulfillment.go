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
	internalOrderID   string              `json:"-"`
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
			COALESCE(pickup.source, 'manual'), COALESCE(pickup.delivered_quantity, 0),
			COALESCE(pickup.outstanding_quantity, pickup.quantity), pickup.expiry_bucket_start,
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
				JOIN supply_delivery_batches batch ON batch.id = item.batch_id
				WHERE batch.commerce_order_id = pickup.id AND operation.operation = 'import'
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
			&order.RequestedBy, &order.CreatedAt, &order.ReservationExpiresAt, &charged, &released, &order.CompletedAt,
			&order.Source, &order.DeliveredQuantity, &order.OutstandingQuantity, &order.ExpiryBucketStart, &order.HubPushState); err != nil {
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
	if state != "waiting_inventory" && state != "ready" && state != "partial" {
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
	if _, err := tx.Exec(ctx, `UPDATE customer_pickup_orders SET state = 'cancelled', released_fen = $2, outstanding_quantity = 0, updated_at = $3 WHERE id = $1`, orderID, released+releaseAmount, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("mark pickup cancelled: %w", err)
	}
	// release any reserved supply linked through delivery batch if present
	if _, err := tx.Exec(ctx, `
		UPDATE supply_units AS unit
		SET status = 'ready', updated_at = $2, version = unit.version + 1
		FROM supply_delivery_items AS item
		JOIN supply_delivery_batches AS batch ON batch.id = item.batch_id
		WHERE batch.commerce_order_id = $1 AND item.supply_unit_id = unit.id AND unit.status = 'reserved'`, orderID, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("release reserved supply: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_allocations AS allocation
		SET state='released', released_at=$2, version=allocation.version+1
		FROM supply_delivery_items AS item
		JOIN supply_delivery_batches AS batch ON batch.id=item.batch_id
		WHERE batch.commerce_order_id=$1
		  AND allocation.delivery_item_id=item.id
		  AND allocation.state='active'`, orderID, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("release pickup allocations: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_delivery_items AS item
		SET state='cancelled', updated_at=$2
		FROM supply_delivery_batches AS batch
		WHERE batch.id=item.batch_id AND batch.commerce_order_id=$1
		  AND item.state IN ('reserved','prepared')`, orderID, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("cancel pickup delivery items: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_delivery_batches
		SET state='cancelled', lease_until=NULL, next_attempt_at=NULL,
		    updated_at=$2, version=version+1
		WHERE commerce_order_id=$1 AND state IN ('reserved','preparing','retryable')`, orderID, now.UTC()); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("cancel pickup delivery batches: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerPickupOrder{}, fmt.Errorf("commit cancel pickup: %w", err)
	}
	return CustomerPickupOrder{PublicID: publicID, ProductCode: productCode, ProductName: productName, Quantity: quantity, QuotedTotalFen: quoted, State: "cancelled", RequestedBy: requestedBy, CreatedAt: createdAt, ReservationExpiresAt: deadline, ChargedFen: charged, ReleasedFen: released + releaseAmount}, nil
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

func emailFromSub2Account(account json.RawMessage) (string, error) {
	var metadata struct {
		Name        string `json:"name"`
		Credentials struct {
			Email       string `json:"email"`
			AccessToken string `json:"access_token"`
		} `json:"credentials"`
	}
	if !json.Valid(account) || json.Unmarshal(account, &metadata) != nil {
		return "", errors.New("sub2 account is invalid JSON")
	}
	email := normalizedEmail(metadata.Credentials.Email)
	if email == "" {
		email = normalizedEmail(metadata.Name)
	}
	if email == "" && strings.TrimSpace(metadata.Credentials.AccessToken) != "" {
		if tokenEmail, err := EmailFromAccessToken(metadata.Credentials.AccessToken); err == nil {
			email = normalizedEmail(tokenEmail)
		}
	}
	return email, nil
}
