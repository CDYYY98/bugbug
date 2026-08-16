package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestSupplyDemandSnapshotCountsHardDemandAndConservativeBucketStock(t *testing.T) {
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
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Second)
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	const productCode = "supply-demand-test"
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code:               productCode,
		Name:               "Supply Demand Test",
		FulfillmentKind:    "sub2_bundle_v1",
		PriceFen:           100,
		BillingBaseSeconds: 3600,
		Enabled:            true,
	}, now); err != nil {
		t.Fatal(err)
	}
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Supply Demand Customer",
		Login:            "supply-demand-owner",
		Email:            "supply-demand-owner@example.test",
		DisplayName:      "Supply Demand Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_wallets
		SET posted_balance_fen=100000, updated_at=$2
		WHERE organization_id=$1`, principal.OrganizationID, now); err != nil {
		t.Fatal(err)
	}

	bucket := expiryBucketStart(now.Add(40 * time.Minute))
	manualOrder, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode:       productCode,
		Quantity:          5,
		IdempotencyKey:    "supply-demand-manual-order",
		ExpiryBucketStart: &bucket,
		Source:            pickupSourceManual,
	}, now.Add(-2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	autoOrder, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode:    productCode,
		Quantity:       4,
		IdempotencyKey: "supply-demand-auto-order",
		Source:         pickupSourceAutoReplenish,
	}, now.Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	expiredOrder, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode:    productCode,
		Quantity:       7,
		IdempotencyKey: "supply-demand-expired-order",
		Source:         pickupSourceManual,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	manualDeadline := now.Add(5 * time.Minute)
	setSupplyDemandOrderDeadline(t, database, manualOrder.PublicID, manualDeadline)
	setSupplyDemandOrderDeadline(t, database, expiredOrder.PublicID, now.Add(-time.Minute))

	bucketExpiry := bucket.Add(5 * time.Minute)
	flexibleExpiry := bucket.Add(25 * time.Minute)
	for index := 1; index <= 3; index++ {
		seedRealSub2Inventory(
			t,
			database,
			store,
			productCode,
			fmt.Sprintf("workspace-demand-bucket-%d", index),
			fmt.Sprintf("demand-bucket-%d@example.test", index),
			int(bucketExpiry.Sub(now).Seconds()),
			now,
		)
		seedRealSub2Inventory(
			t,
			database,
			store,
			productCode,
			fmt.Sprintf("workspace-demand-flex-%d", index),
			fmt.Sprintf("demand-flex-%d@example.test", index),
			int(flexibleExpiry.Sub(now).Seconds()),
			now,
		)
	}
	seedRealSub2Inventory(t, database, store, productCode, "workspace-demand-killed", "demand-killed@example.test", int(flexibleExpiry.Sub(now).Seconds()), now)
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO chatgpt_workspace_kill(workspace_id, first_hub_type, reason, probe_id, killed_at)
		VALUES ('workspace-demand-killed','sub2api','test','supply-demand-test',$1)`, now); err != nil {
		t.Fatal(err)
	}
	if err := seedReadySupply(ctx, database, productCode, 1, flexibleExpiry, now); err != nil {
		t.Fatal(err)
	}

	seedSupplyDemandAllocation(t, database, manualOrder.PublicID, "workspace-demand-bucket-1", "partial", now.Add(20*time.Minute), now)
	seedSupplyDemandAllocation(t, database, autoOrder.PublicID, "workspace-demand-flex-1", "allocating", now.Add(-time.Minute), now)

	snapshot, err := repository.GetSupplyDemandSnapshot(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.AsOf.Equal(now) {
		t.Fatalf("snapshot as_of=%s, want %s", snapshot.AsOf, now)
	}
	if snapshot.TotalRecommendedSupply != 4 {
		t.Fatalf("total recommended supply=%d, want 4: %#v", snapshot.TotalRecommendedSupply, snapshot)
	}
	if len(snapshot.Products) != 1 {
		t.Fatalf("products=%#v, want one", snapshot.Products)
	}
	product := snapshot.Products[0]
	if product.ProductCode != productCode || product.ProductName != "Supply Demand Test" {
		t.Fatalf("unexpected product identity: %#v", product)
	}
	if product.ActiveOrderCount != 2 ||
		product.ConfirmedOutstanding != 9 ||
		product.AutoReplenishOutstanding != 4 ||
		product.ManualOutstanding != 5 ||
		product.AllocatedInFlight != 1 ||
		product.SellableReady != 4 ||
		product.RecommendedSupply != 4 ||
		product.ExpiringWithin10m != 4 {
		t.Fatalf("unexpected supply demand counters: %#v", product)
	}
	if product.EarliestReservationExpiresAt == nil || !product.EarliestReservationExpiresAt.Equal(manualDeadline) {
		t.Fatalf("earliest reservation=%v, want %s", product.EarliestReservationExpiresAt, manualDeadline)
	}
}

func TestSupplyDemandSnapshotRejectsCrossSKUAndUnusableAllocations(t *testing.T) {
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
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Second)
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	const (
		orderedProduct = "supply-demand-boundary-a"
		otherProduct   = "supply-demand-boundary-b"
	)
	for _, product := range []AdminProductInput{
		{
			Code:               orderedProduct,
			Name:               "Supply Demand Boundary A",
			FulfillmentKind:    "sub2_bundle_v1",
			PriceFen:           100,
			BillingBaseSeconds: 3600,
			Enabled:            true,
		},
		{
			Code:               otherProduct,
			Name:               "Supply Demand Boundary B",
			FulfillmentKind:    "sub2_bundle_v1",
			PriceFen:           100,
			BillingBaseSeconds: 3600,
			Enabled:            true,
		},
	} {
		if _, err := repository.UpsertProduct(ctx, product, now); err != nil {
			t.Fatal(err)
		}
	}
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Supply Demand Boundary Customer",
		Login:            "supply-demand-boundary-owner",
		Email:            "supply-demand-boundary-owner@example.test",
		DisplayName:      "Supply Demand Boundary Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_wallets
		SET posted_balance_fen=100000, updated_at=$2
		WHERE organization_id=$1`, principal.OrganizationID, now); err != nil {
		t.Fatal(err)
	}
	order, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode:    orderedProduct,
		Quantity:       5,
		IdempotencyKey: "supply-demand-boundary-order",
		Source:         pickupSourceManual,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	deadline := now.Add(30 * time.Minute)
	setSupplyDemandOrderDeadline(t, database, order.PublicID, deadline)
	coveredOrder, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode:    orderedProduct,
		Quantity:       1,
		IdempotencyKey: "supply-demand-boundary-covered-order",
		Source:         pickupSourceManual,
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	setSupplyDemandOrderDeadline(t, database, coveredOrder.PublicID, now.Add(5*time.Minute))
	pinnedBucket := expiryBucketStart(now.Add(40 * time.Minute))
	pinnedOrder, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode:       orderedProduct,
		Quantity:          1,
		IdempotencyKey:    "supply-demand-boundary-pinned-order",
		ExpiryBucketStart: &pinnedBucket,
		Source:            pickupSourceManual,
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	pinnedDeadline := now.Add(20 * time.Minute)
	setSupplyDemandOrderDeadline(t, database, pinnedOrder.PublicID, pinnedDeadline)

	const (
		goodWorkspace        = "workspace-demand-boundary-good"
		coveredWorkspace     = "workspace-demand-boundary-covered"
		crossSKUWorkspace    = "workspace-demand-boundary-cross-sku"
		expiringWorkspace    = "workspace-demand-boundary-expiring"
		quarantinedWorkspace = "workspace-demand-boundary-quarantined"
		revokedWorkspace     = "workspace-demand-boundary-revoked"
		wrongBucketWorkspace = "workspace-demand-boundary-wrong-bucket"
	)
	seedRealSub2Inventory(t, database, store, orderedProduct, goodWorkspace, "demand-boundary-good@example.test", 3600, now)
	seedRealSub2Inventory(t, database, store, orderedProduct, coveredWorkspace, "demand-boundary-covered@example.test", 3600, now)
	seedRealSub2Inventory(t, database, store, otherProduct, crossSKUWorkspace, "demand-boundary-cross@example.test", 3600, now)
	seedRealSub2Inventory(t, database, store, orderedProduct, expiringWorkspace, "demand-boundary-expiring@example.test", 5*60, now)
	seedRealSub2Inventory(t, database, store, orderedProduct, quarantinedWorkspace, "demand-boundary-quarantined@example.test", 3600, now)
	seedRealSub2Inventory(t, database, store, orderedProduct, revokedWorkspace, "demand-boundary-revoked@example.test", 3600, now)
	wrongBucketExpiry := pinnedBucket.Add(25 * time.Minute)
	seedRealSub2Inventory(t, database, store, orderedProduct, wrongBucketWorkspace, "demand-boundary-wrong-bucket@example.test", int(wrongBucketExpiry.Sub(now).Seconds()), now)
	for _, workspaceID := range []string{
		goodWorkspace,
		crossSKUWorkspace,
		expiringWorkspace,
		quarantinedWorkspace,
		revokedWorkspace,
	} {
		seedSupplyDemandAllocation(t, database, order.PublicID, workspaceID, "allocating", now.Add(20*time.Minute), now)
	}
	seedSupplyDemandAllocation(t, database, coveredOrder.PublicID, coveredWorkspace, "allocating", now.Add(20*time.Minute), now)
	seedSupplyDemandAllocation(t, database, pinnedOrder.PublicID, wrongBucketWorkspace, "allocating", now.Add(20*time.Minute), now)
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_identities
		SET status='quarantined', updated_at=$2, version=version+1
		WHERE workspace_external_id=$1`, quarantinedWorkspace, now); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_credential_revisions credential
		SET revoked_at=$2
		FROM supply_identities identity
		WHERE credential.identity_id=identity.id
		  AND identity.workspace_external_id=$1
		  AND credential.kind='session'`, revokedWorkspace, now); err != nil {
		t.Fatal(err)
	}

	snapshot, err := repository.GetSupplyDemandSnapshot(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	var product *AdminSupplyProductDemand
	for index := range snapshot.Products {
		if snapshot.Products[index].ProductCode == orderedProduct {
			product = &snapshot.Products[index]
			break
		}
	}
	if product == nil {
		t.Fatalf("ordered product missing from snapshot: %#v", snapshot.Products)
	}
	if product.ActiveOrderCount != 3 ||
		product.ConfirmedOutstanding != 7 ||
		product.AllocatedInFlight != 2 ||
		product.SellableReady != 0 ||
		product.RecommendedSupply != 5 {
		t.Fatalf("cross-SKU or unusable allocation reduced demand: %#v", product)
	}
	if product.EarliestReservationExpiresAt == nil || !product.EarliestReservationExpiresAt.Equal(pinnedDeadline) {
		t.Fatalf("earliest uncovered reservation=%v, want %s", product.EarliestReservationExpiresAt, pinnedDeadline)
	}
}

func TestAdminSupplyDemandRouteRejectsLowerRolesEvenWithWarmCache(t *testing.T) {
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
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	defer resetCustomerTestData(t, database)

	repository := NewCustomerRepository(database)
	password := "supply-demand-role-password"
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		role       string
		wantStatus int
	}{
		{role: adminRoleAdmin, wantStatus: http.StatusOK},
		{role: adminRoleOperator, wantStatus: http.StatusForbidden},
		{role: adminRoleFinance, wantStatus: http.StatusForbidden},
		{role: adminRoleViewer, wantStatus: http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.role, func(t *testing.T) {
			username := "supply-demand-role-" + test.role
			if err := repository.EnsureAdminOperator(ctx, username, test.role, string(hash), false); err != nil {
				t.Fatal(err)
			}
			server := &Server{
				auth:          &serverBasicAuth{username: username, passwordHash: hash, customers: repository},
				customers:     repository,
				mux:           http.NewServeMux(),
				workerContext: context.Background(),
			}
			server.mux.HandleFunc("GET /admin/api/supply/demand", server.adminSupplyDemand)
			server.supplyDemandCache.remember(AdminSupplyDemandSnapshot{
				TotalRecommendedSupply: 1,
				Products:               []AdminSupplyProductDemand{{ProductCode: "sub2", RecommendedSupply: 1}},
			}, time.Now())
			request := httptest.NewRequest(http.MethodGet, "/admin/api/supply/demand", nil)
			request.SetBasicAuth(username, password)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("role %s supply demand status=%d body=%s, want %d", test.role, response.Code, response.Body.String(), test.wantStatus)
			}
		})
	}
}

func setSupplyDemandOrderDeadline(t *testing.T, database *SupplyPostgres, publicID string, deadline time.Time) {
	t.Helper()
	command, err := database.pool.Exec(context.Background(), `
		WITH changed AS (
			UPDATE customer_pickup_orders
			SET reservation_expires_at=$2, updated_at=$2
			WHERE public_id=$1
			RETURNING hold_id
		)
		UPDATE customer_wallet_holds hold
		SET expires_at=$2, updated_at=$2
		FROM changed
		WHERE hold.id=changed.hold_id`, publicID, deadline.UTC())
	if err != nil {
		t.Fatal(err)
	}
	if command.RowsAffected() != 1 {
		t.Fatalf("updated %d holds for order %s, want 1", command.RowsAffected(), publicID)
	}
}

func seedSupplyDemandAllocation(t *testing.T, database *SupplyPostgres, orderPublicID, workspaceID, batchState string, leaseUntil, now time.Time) {
	t.Helper()
	ctx := context.Background()
	batchID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	itemID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	allocationID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var orderID, unitID string
	if err := tx.QueryRow(ctx, `SELECT id FROM customer_pickup_orders WHERE public_id=$1`, orderPublicID).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT unit.id
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE identity.workspace_external_id=$1 AND unit.status='ready'
		ORDER BY unit.id
		LIMIT 1
		FOR UPDATE OF unit`, workspaceID).Scan(&unitID); err != nil {
		t.Fatal(err)
	}
	requestedQuantity := 1
	if batchState == "partial" {
		requestedQuantity = 2
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_delivery_batches(
			id,public_id,commerce_order_id,requested_quantity,state,created_at,updated_at
		) VALUES($1,$2,$3,$4,$5,$6,$6)`, batchID, "demand-"+batchID, orderID, requestedQuantity, batchState, now); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_delivery_items(
			id,batch_id,ordinal,supply_unit_id,state,effective_seconds,charged_fen,created_at,updated_at
		) VALUES($1,$2,1,$3,'allocated',3600,100,$4,$4)`, itemID, batchID, unitID, now); err != nil {
		t.Fatal(err)
	}
	if batchState == "partial" {
		plannedItemID, idErr := newSupplyID()
		if idErr != nil {
			t.Fatal(idErr)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_delivery_items(
				id,batch_id,ordinal,state,created_at,updated_at
			) VALUES($1,$2,2,'planned',$3,$3)`, plannedItemID, batchID, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_allocations(
			id,supply_unit_id,delivery_item_id,state,lease_until,created_at
		) VALUES($1,$2,$3,'active',$4,$5)`, allocationID, unitID, itemID, leaseUntil, now); err != nil {
		t.Fatal(err)
	}
	command, err := tx.Exec(ctx, `
		UPDATE supply_units
		SET status='reserved', updated_at=$2, version=version+1
		WHERE id=$1 AND status='ready'`, unitID, now)
	if err != nil {
		t.Fatal(err)
	}
	if command.RowsAffected() != 1 {
		t.Fatal("failed to reserve supply demand test unit")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
