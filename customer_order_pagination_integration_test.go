package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestCustomerOrderPaginationMigrationBackfillIntegration(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	schema := fmt.Sprintf("order_pagination_%d", time.Now().UnixNano())
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := tx.Exec(ctx, "CREATE SCHEMA "+quotedSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+quotedSchema+", pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		CREATE TABLE customer_wallets (
			organization_id UUID PRIMARY KEY
		);
		CREATE TABLE customer_pickup_orders (
			id UUID PRIMARY KEY,
			public_id TEXT NOT NULL,
			organization_id UUID NOT NULL,
			created_at TIMESTAMPTZ NOT NULL
		)`); err != nil {
		t.Fatal(err)
	}
	const (
		orgA = "11111111-1111-4111-8111-111111111111"
		orgB = "22222222-2222-4222-8222-222222222222"
	)
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallets(organization_id) VALUES ($1), ($2)`, orgA, orgB); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_pickup_orders(id, public_id, organization_id, created_at) VALUES
		('aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1', 'cus_0000000000000002', $1, '2026-01-01T00:00:00Z'),
		('aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2', 'cus_0000000000000001', $1, '2026-01-01T00:00:00Z'),
		('aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3', 'cus_0000000000000003', $1, '2026-01-02T00:00:00Z'),
		('bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1', 'cus_0000000000000004', $2, '2026-01-01T00:00:00Z')`, orgA, orgB); err != nil {
		t.Fatal(err)
	}
	migration, err := supplyMigrationFiles.ReadFile("migrations/056_customer_order_history_pagination.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, string(migration)); err != nil {
		t.Fatal(err)
	}

	rows, err := tx.Query(ctx, `
		SELECT public_id, order_sequence
		FROM customer_pickup_orders
		WHERE organization_id=$1
		ORDER BY order_sequence`, orgA)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var publicID string
		var sequence int64
		if err := rows.Scan(&publicID, &sequence); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s:%d", publicID, sequence))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	want := []string{
		"cus_0000000000000001:1",
		"cus_0000000000000002:2",
		"cus_0000000000000003:3",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("backfilled order sequences=%v want %v", got, want)
	}
	for organizationID, wantSequence := range map[string]int64{orgA: 3, orgB: 1} {
		var sequence int64
		if err := tx.QueryRow(ctx, `SELECT last_order_sequence FROM customer_wallets WHERE organization_id=$1`, organizationID).Scan(&sequence); err != nil {
			t.Fatal(err)
		}
		if sequence != wantSequence {
			t.Fatalf("organization %s sequence=%d want %d", organizationID, sequence, wantSequence)
		}
	}

	var assigned int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO customer_pickup_orders(id, public_id, organization_id, created_at, order_sequence)
		VALUES ('aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa4', 'cus_0000000000000005', $1, '2026-01-03T00:00:00Z', 999)
		RETURNING order_sequence`, orgA).Scan(&assigned); err != nil {
		t.Fatal(err)
	}
	if assigned != 4 {
		t.Fatalf("trigger assigned sequence=%d want 4", assigned)
	}
	if _, err := tx.Exec(ctx, "SAVEPOINT missing_wallet"); err != nil {
		t.Fatal(err)
	}
	_, insertErr := tx.Exec(ctx, `
		INSERT INTO customer_pickup_orders(id, public_id, organization_id, created_at)
		VALUES ('cccccccc-cccc-4ccc-8ccc-ccccccccccc1', 'cus_0000000000000006', '33333333-3333-4333-8333-333333333333', '2026-01-04T00:00:00Z')`)
	var postgresErr *pgconn.PgError
	if !errors.As(insertErr, &postgresErr) || postgresErr.Code != "23503" {
		t.Fatalf("missing-wallet insert error=%v want SQLSTATE 23503", insertErr)
	}
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT missing_wallet"); err != nil {
		t.Fatal(err)
	}
}

func setupCustomerOrderPaginationIntegration(t *testing.T) (*SupplyPostgres, *CustomerRepository, CustomerPrincipal, CustomerPrincipal, string, time.Time) {
	t.Helper()
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ApplyMigrations(ctx); err != nil {
		database.Close()
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	repository := NewCustomerRepository(database)
	now := time.Now().UTC().Truncate(time.Microsecond)
	productCode := "order-pagination"
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Order pagination", FulfillmentKind: supplyFormatSub2,
		PriceFen: 100, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		database.Close()
		t.Fatal(err)
	}
	create := func(suffix string) CustomerPrincipal {
		principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
			OrganizationName: "Order Pagination " + suffix,
			Email:            "order-pagination-" + suffix + "@example.test",
			DisplayName:      "Order Pagination " + suffix,
			Password:         "integration-test-password-123",
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repository.AdminTopup(ctx, AdminTopupInput{
			Account: principal.Email, AmountFen: 1_000_000, Note: "order_pagination_test",
		}, now); err != nil {
			t.Fatal(err)
		}
		return principal
	}
	first := create("first")
	second := create("second")
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
		database.Close()
	})
	return database, repository, first, second, productCode, now
}

func TestCustomerOrderHistoryPaginationPostgresIntegration(t *testing.T) {
	database, repository, first, second, productCode, now := setupCustomerOrderPaginationIntegration(t)
	ctx := context.Background()
	orders := make([]CustomerPickupOrder, 0, 6)
	for index := range 5 {
		order, err := repository.CreatePickupOrder(ctx, first, productCode, 1, fmt.Sprintf("history-order-%02d", index), now.Add(time.Duration(index)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		orders = append(orders, order)
	}
	firstPage, err := repository.ListPickupOrderHistory(ctx, first, 1, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if firstPage.TotalItems != 5 || firstPage.TotalPages != 3 || firstPage.Snapshot != "5" || firstPage.NewerCount != 0 || len(firstPage.Orders) != 2 || firstPage.Orders[0].PublicID != orders[4].PublicID || firstPage.Orders[1].PublicID != orders[3].PublicID {
		t.Fatalf("unexpected first history page: %#v", firstPage)
	}
	snapshot, err := strconv.ParseInt(firstPage.Snapshot, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	newOrder, err := repository.CreatePickupOrder(ctx, first, productCode, 1, "history-order-new", now.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	orders = append(orders, newOrder)
	stableFirstPage, err := repository.ListPickupOrderHistory(ctx, first, 1, 2, &snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if stableFirstPage.NewerCount != 1 || stableFirstPage.Orders[0].PublicID != orders[4].PublicID || stableFirstPage.Orders[1].PublicID != orders[3].PublicID {
		t.Fatalf("snapshot first page drifted: %#v", stableFirstPage)
	}
	secondPage, err := repository.ListPickupOrderHistory(ctx, first, 2, 2, &snapshot)
	if err != nil {
		t.Fatal(err)
	}
	thirdPage, err := repository.ListPickupOrderHistory(ctx, first, 3, 2, &snapshot)
	if err != nil {
		t.Fatal(err)
	}
	gotStableIDs := []string{
		stableFirstPage.Orders[0].PublicID, stableFirstPage.Orders[1].PublicID,
		secondPage.Orders[0].PublicID, secondPage.Orders[1].PublicID,
		thirdPage.Orders[0].PublicID,
	}
	wantStableIDs := []string{orders[4].PublicID, orders[3].PublicID, orders[2].PublicID, orders[1].PublicID, orders[0].PublicID}
	if strings.Join(gotStableIDs, ",") != strings.Join(wantStableIDs, ",") {
		t.Fatalf("snapshot pages=%v want %v", gotStableIDs, wantStableIDs)
	}
	if _, err := repository.ListPickupOrderHistory(ctx, first, 4, 2, &snapshot); err == nil {
		t.Fatal("out-of-range history page was accepted")
	} else {
		var pageErr *CustomerOrderPageOutOfRangeError
		if !errors.As(err, &pageErr) || pageErr.TotalPages != 3 {
			t.Fatalf("out-of-range error=%v", err)
		}
	}

	var sequenceBeforeReplay int64
	if err := database.pool.QueryRow(ctx, `SELECT last_order_sequence FROM customer_wallets WHERE organization_id=$1`, first.OrganizationID).Scan(&sequenceBeforeReplay); err != nil {
		t.Fatal(err)
	}
	replayed, err := repository.CreatePickupOrder(ctx, first, productCode, 1, "history-order-new", now.Add(20*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var sequenceAfterReplay int64
	if err := database.pool.QueryRow(ctx, `SELECT last_order_sequence FROM customer_wallets WHERE organization_id=$1`, first.OrganizationID).Scan(&sequenceAfterReplay); err != nil {
		t.Fatal(err)
	}
	if replayed.PublicID != newOrder.PublicID || sequenceAfterReplay != sequenceBeforeReplay {
		t.Fatalf("idempotent replay order=%q sequence=%d/%d", replayed.PublicID, sequenceBeforeReplay, sequenceAfterReplay)
	}

	secondOrder, err := repository.CreatePickupOrder(ctx, second, productCode, 1, "second-organization-order", now.Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var secondSequence int64
	if err := database.pool.QueryRow(ctx, `SELECT order_sequence FROM customer_pickup_orders WHERE public_id=$1`, secondOrder.PublicID).Scan(&secondSequence); err != nil {
		t.Fatal(err)
	}
	if secondSequence != 1 {
		t.Fatalf("second organization first sequence=%d want 1", secondSequence)
	}
	statusOrders, err := repository.PickupOrdersByPublicIDs(ctx, first, []string{orders[0].PublicID, orders[4].PublicID, orders[0].PublicID})
	if err != nil {
		t.Fatal(err)
	}
	if len(statusOrders) != 2 || statusOrders[0].PublicID != orders[0].PublicID || statusOrders[1].PublicID != orders[4].PublicID {
		t.Fatalf("status order sequence=%v", statusOrders)
	}
	if _, err := repository.PickupOrdersByPublicIDs(ctx, first, []string{orders[0].PublicID, secondOrder.PublicID}); !errors.Is(err, ErrPickupNotFound) {
		t.Fatalf("mixed-tenant status query error=%v want not found", err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_pickup_orders
		SET delivered_quantity=1, outstanding_quantity=0, state='completed', completed_at=$3
		WHERE organization_id=$1 AND public_id <> $2`, first.OrganizationID, newOrder.PublicID, now.Add(40*time.Second)); err != nil {
		t.Fatal(err)
	}
	unfiltered, err := repository.ListPickupOrderHistory(ctx, first, 1, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(unfiltered.Orders) != 2 || unfiltered.Orders[0].PublicID != newOrder.PublicID {
		t.Fatalf("unfiltered history should start with the new reservation: %#v", unfiltered)
	}
	downloadable, err := repository.ListDownloadablePickupOrders(ctx, first, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if downloadable.TotalItems != 5 || len(downloadable.Orders) != 2 || downloadable.Orders[0].PublicID == newOrder.PublicID || downloadable.Orders[0].PublicID != orders[4].PublicID || downloadable.Orders[1].PublicID != orders[3].PublicID {
		t.Fatalf("new reservation displaced downloadable history: %#v", downloadable)
	}

	var productID string
	if err := database.pool.QueryRow(ctx, `SELECT id::text FROM customer_products WHERE code=$1`, productCode).Scan(&productID); err != nil {
		t.Fatal(err)
	}
	rollbackOrderID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	rollbackPublicID, err := newCustomerPublicID()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rolledBackSequence int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO customer_pickup_orders(
			id, public_id, organization_id, product_id, quantity, unit_price_fen,
			billing_base_seconds, quoted_total_fen, state, idempotency_key_sha256,
			request_hash_sha256, requested_by_user_id, reservation_expires_at,
			source, priority_class, delivered_quantity, outstanding_quantity,
			catalog_unit_price_fen, rate_snapshot, created_at, updated_at)
		VALUES ($1,$2,$3,$4,1,100,3600,100,'waiting_inventory',$5,$6,$7,$8,
			'manual',1,0,1,100,1,$9,$9)
		RETURNING order_sequence`, rollbackOrderID, rollbackPublicID, first.OrganizationID, productID,
		strings.Repeat("a", 64), strings.Repeat("b", 64), first.UserID, now.Add(time.Hour), now.Add(40*time.Second)).Scan(&rolledBackSequence); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if rolledBackSequence != sequenceBeforeReplay+1 {
		_ = tx.Rollback(ctx)
		t.Fatalf("transaction sequence=%d want %d", rolledBackSequence, sequenceBeforeReplay+1)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var sequenceAfterRollback int64
	if err := database.pool.QueryRow(ctx, `SELECT last_order_sequence FROM customer_wallets WHERE organization_id=$1`, first.OrganizationID).Scan(&sequenceAfterRollback); err != nil {
		t.Fatal(err)
	}
	if sequenceAfterRollback != sequenceBeforeReplay {
		t.Fatalf("rolled-back insert changed wallet sequence to %d want %d", sequenceAfterRollback, sequenceBeforeReplay)
	}

	const concurrentOrders = 12
	start := make(chan struct{})
	results := make(chan error, concurrentOrders)
	var workers sync.WaitGroup
	for index := range concurrentOrders {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			<-start
			_, err := repository.CreatePickupOrder(ctx, first, productCode, 1, fmt.Sprintf("concurrent-history-%02d", index), now.Add(time.Duration(100+index)*time.Second))
			results <- err
		}(index)
	}
	close(start)
	workers.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	var lastSequence, orderCount, distinctSequences int64
	if err := database.pool.QueryRow(ctx, `
		SELECT wallet.last_order_sequence, count(pickup.id), count(DISTINCT pickup.order_sequence)
		FROM customer_wallets wallet
		JOIN customer_pickup_orders pickup ON pickup.organization_id=wallet.organization_id
		WHERE wallet.organization_id=$1
		GROUP BY wallet.last_order_sequence`, first.OrganizationID).Scan(&lastSequence, &orderCount, &distinctSequences); err != nil {
		t.Fatal(err)
	}
	if lastSequence != sequenceBeforeReplay+concurrentOrders || orderCount != lastSequence || distinctSequences != orderCount {
		t.Fatalf("concurrent sequence last/orders/distinct=%d/%d/%d", lastSequence, orderCount, distinctSequences)
	}
}

func TestCustomerAttentionStatusPostgresIntegration(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "order-attention", 10_000)
	ctx := context.Background()
	productCode := "auto-replenish-order-attention"
	seedRealSub2Inventory(t, database, repository.store, productCode, "workspace-order-attention", "order-attention@example.test", 3600, now)
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "order-attention-pickup", now)
	if err != nil {
		t.Fatal(err)
	}
	taken, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if taken.Status != "completed" {
		t.Fatalf("pickup status=%q want completed", taken.Status)
	}
	var pickupID, hubID, deliveryItemID, identityID string
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup.id::text, hub.id::text, item.id::text, unit.identity_id::text
		FROM customer_pickup_orders pickup
		JOIN supply_delivery_batches batch ON batch.commerce_order_id=pickup.id
		JOIN supply_delivery_items item ON item.batch_id=batch.id AND item.state='delivered'
		JOIN supply_units unit ON unit.id=item.supply_unit_id
		JOIN customer_hub_connections hub ON hub.public_id=$2
		WHERE pickup.public_id=$1`, order.PublicID, hub.PublicID).Scan(&pickupID, &hubID, &deliveryItemID, &identityID); err != nil {
		t.Fatal(err)
	}
	jobID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_pickup_push_jobs(
			id, organization_id, pickup_order_id, hub_id, source, state,
			next_attempt_at, requested_by, created_at, updated_at)
		VALUES ($1,$2,$3,$4,'manual','retryable',$5,$6,$5,$5)
		ON CONFLICT (pickup_order_id, hub_id) DO UPDATE
		SET state='retryable', next_attempt_at=EXCLUDED.next_attempt_at,
			lease_until=NULL, lease_token=NULL, completed_at=NULL, updated_at=EXCLUDED.updated_at`,
		jobID, principal.OrganizationID, pickupID, hubID, now.Add(2*time.Second), principal.UserID); err != nil {
		t.Fatal(err)
	}
	attention, err := repository.ListAttentionPickupOrders(ctx, principal, 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if attention.TotalItems != 1 || len(attention.Orders) != 1 || attention.Orders[0].PublicID != order.PublicID || attention.Orders[0].HubPushState != "retryable" || !orderNeedsAttention(attention.Orders[0]) {
		t.Fatalf("retryable push attention=%#v", attention)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_pickup_push_jobs
		SET state='succeeded', completed_at=$2, updated_at=$2
		WHERE pickup_order_id=$1`, pickupID, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	attention, err = repository.ListAttentionPickupOrders(ctx, principal, 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if attention.TotalItems != 0 || len(attention.Orders) != 0 {
		t.Fatalf("settled push remained in attention: %#v", attention)
	}

	fingerprint := strings.Repeat("c", 64)
	if _, err := database.pool.Exec(ctx, `UPDATE supply_identities SET current_fingerprint=$2 WHERE id=$1`, identityID, fingerprint); err != nil {
		t.Fatal(err)
	}
	repushID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_hub_credential_repush(
			id, organization_id, hub_id, identity_id, delivery_item_id,
			fingerprint, state, verify_state, next_attempt_at, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,'queued','none',$7,$7,$7)`,
		repushID, principal.OrganizationID, hubID, identityID, deliveryItemID, fingerprint, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	attention, err = repository.ListAttentionPickupOrders(ctx, principal, 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if attention.TotalItems != 1 || len(attention.Orders) != 1 || attention.Orders[0].AftercareSummary.State != "pending" {
		t.Fatalf("pending aftercare attention=%#v", attention)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE customer_hub_credential_repush SET state='manual_review', updated_at=$2 WHERE id=$1`, repushID, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	attention, err = repository.ListAttentionPickupOrders(ctx, principal, 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if attention.TotalItems != 1 || attention.Orders[0].AftercareSummary.State != "manual" {
		t.Fatalf("manual aftercare attention=%#v", attention)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_hub_credential_repush
		SET state='succeeded', verify_state='ok', completed_at=$2, updated_at=$2
		WHERE id=$1`, repushID, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	attention, err = repository.ListAttentionPickupOrders(ctx, principal, 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if attention.TotalItems != 0 || len(attention.Orders) != 0 {
		t.Fatalf("verified aftercare remained in attention: %#v", attention)
	}
}
