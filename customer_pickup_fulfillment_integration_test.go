package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

func TestCustomerPickupSettlementAndCancellation(t *testing.T) {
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

	now := time.Now().UTC().Truncate(time.Microsecond)
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Settlement Test",
		Email:            "settlement@example.test",
		DisplayName:      "Settlement Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code:               "settlement-sub2",
		Name:               "Settlement Sub2",
		FulfillmentKind:    "sub2_bundle_v1",
		PriceFen:           500,
		BillingBaseSeconds: 3600,
		Enabled:            true,
	}, now); err != nil {
		t.Fatal(err)
	}
	priceAdmin := AdminActor{Username: "settlement-price-admin", Role: adminRoleAdmin}
	if err := repository.EnsureAdminOperator(ctx, priceAdmin.Username, priceAdmin.Role, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 5000, Note: "test_topup"}, now); err != nil {
		t.Fatal(err)
	}
	decoyToken := testToken(t, "decoy@example.test", "workspace-decoy")
	decoyJSON, err := json.Marshal(map[string]any{"name": "decoy@example.test", "credentials": map[string]any{"email": "decoy@example.test", "access_token": decoyToken}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-decoy", "decoy@example.test", decoyJSON, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, database, store, "settlement-sub2", "workspace-settlement-1", "supply-1@example.test", 3000, now)
	quote, err := repository.PickupInventory(ctx, "settlement-sub2", 1, now)
	if err != nil {
		t.Fatal(err)
	}
	if quote.EstimatedUnitPriceFen != 417 || quote.EstimatedTotalFen != 417 || quote.HoldTotalFen != 500 || quote.MinimumRemainingSeconds != 3000 || quote.MaximumRemainingSeconds != 3000 {
		t.Fatalf("50-minute quote = %#v", quote)
	}

	order, err := repository.CreatePickupOrder(ctx, principal, "settlement-sub2", 1, "settlement-take-key", now)
	if err != nil {
		t.Fatal(err)
	}
	if order.State != "waiting_inventory" || order.QuotedTotalFen != 500 {
		t.Fatalf("created order = %#v", order)
	}
	listed, err := repository.ListPickupOrders(ctx, principal, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Items) != 1 || listed.Items[0].PublicID != order.PublicID || listed.Items[0].ProductName != "Settlement Sub2" {
		t.Fatalf("listed order display metadata = %#v", listed.Items)
	}
	if _, err := repository.UpdateProductPrice(ctx, priceAdmin, "settlement-sub2", AdminProductPriceInput{
		PriceFen: 900, ExpectedVersion: 1, Reason: "verify pickup price snapshot",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "settlement-sub2", Name: "Settlement Sub2 Updated", FulfillmentKind: "sub2_bundle_v1", PriceFen: 900, BillingBaseSeconds: 7200, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	taken, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now)
	if err != nil {
		t.Fatal(err)
	}
	if taken.Status != "completed" || taken.Order.State != "completed" || taken.Order.ProductName != "Settlement Sub2 Updated" || taken.ChargedFen != 417 || taken.ReleasedFen != 83 || taken.ChargedFen+taken.ReleasedFen != order.QuotedTotalFen {
		t.Fatalf("take result violates settlement invariant: %#v", taken)
	}
	loadedOrder, err := repository.PickupOrder(ctx, principal, order.PublicID)
	if err != nil || loadedOrder.ChargedFen != 417 || loadedOrder.ReleasedFen != 83 {
		t.Fatalf("completed order query = %#v, %v", loadedOrder, err)
	}
	if bytes.Contains(taken.Artifact, []byte(`"unit_id"`)) || !bytes.Contains(taken.Artifact, []byte(`"email":"supply-1@example.test"`)) || bytes.Contains(taken.Artifact, []byte("decoy@example.test")) || bytes.Contains(taken.Artifact, []byte(`"billing_items"`)) {
		t.Fatalf("take artifact is not a clean Sub2 bundle: %s", taken.Artifact)
	}
	var sub2Top map[string]json.RawMessage
	if err := json.Unmarshal(taken.Artifact, &sub2Top); err != nil || len(sub2Top) != 3 || sub2Top["accounts"] == nil || sub2Top["exported_at"] == nil || sub2Top["proxies"] == nil {
		t.Fatalf("take artifact keys = %v, err=%v", sub2Top, err)
	}
	if _, err := repository.UpdateProductPrice(ctx, priceAdmin, "settlement-sub2", AdminProductPriceInput{
		PriceFen: 500, ExpectedVersion: 3, Reason: "restore pickup fixture price",
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "settlement-sub2", Name: "Settlement Sub2", FulfillmentKind: "sub2_bundle_v1", PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	repeated, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if repeated.Status != "completed" || string(repeated.Artifact) != string(taken.Artifact) || repeated.ChargedFen != taken.ChargedFen || repeated.ReleasedFen != taken.ReleasedFen {
		t.Fatalf("repeat take is not idempotent: first=%#v repeat=%#v", taken, repeated)
	}
	var deliveryItemID string
	if err := database.pool.QueryRow(ctx, `
		SELECT item.id
		FROM supply_delivery_items item
		JOIN customer_pickup_orders pickup ON pickup.delivery_batch_id = item.batch_id
		WHERE pickup.public_id = $1`, order.PublicID).Scan(&deliveryItemID); err != nil {
		t.Fatal(err)
	}
	hubInternalID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	hubConfig := CustomerHubAdapterConfig{InternalID: hubInternalID, HubID: "hub_push_test", HubType: "sub2api", GroupIDs: []int{7}, AccountConcurrency: 2, UpdateExisting: true}
	adapter := NewMockSupplyAdapter()
	pushed, err := repository.pushPickupOrderWithAdapter(ctx, principal, order.PublicID, hubConfig, adapter, now.Add(3*time.Second))
	if err != nil || pushed.State != "succeeded" || pushed.Succeeded != 1 || adapter.ExternalOperationCount() != 1 {
		t.Fatalf("first push = %#v, external=%d, err=%v", pushed, adapter.ExternalOperationCount(), err)
	}
	repeatedPush, err := repository.pushPickupOrderWithAdapter(ctx, principal, order.PublicID, hubConfig, adapter, now.Add(4*time.Second))
	if err != nil || repeatedPush.State != "succeeded" || repeatedPush.Skipped != 1 || adapter.ExternalOperationCount() != 1 {
		t.Fatalf("repeat push = %#v, external=%d, err=%v", repeatedPush, adapter.ExternalOperationCount(), err)
	}

	uncertainHubID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	uncertainConfig := hubConfig
	uncertainConfig.InternalID = uncertainHubID
	uncertainConfig.HubID = "hub_uncertain_test"
	uncertainAdapter := NewMockSupplyAdapter()
	uncertainAdapter.SetFailure(deliveryItemID, ErrSupplyOperationUncertain)
	uncertain, err := repository.pushPickupOrderWithAdapter(ctx, principal, order.PublicID, uncertainConfig, uncertainAdapter, now.Add(5*time.Second))
	if err != nil || uncertain.State != "uncertain" || uncertain.Uncertain != 1 {
		t.Fatalf("uncertain push = %#v, err=%v", uncertain, err)
	}
	idempotencyKey := pickupPushIdempotencyKey(uncertainConfig, order.PublicID, deliveryItemID)
	secondUncertain, err := repository.pushPickupOrderWithAdapter(ctx, principal, order.PublicID, uncertainConfig, uncertainAdapter, now.Add(6*time.Second))
	if err != nil || secondUncertain.State != "uncertain" || uncertainAdapter.CallCount(idempotencyKey) != 1 {
		t.Fatalf("uncertain retry = %#v, calls=%d, err=%v", secondUncertain, uncertainAdapter.CallCount(idempotencyKey), err)
	}
	dashboard, err := repository.Dashboard(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	wallet := dashboard.Wallet
	if wallet.HeldFen != 0 || wallet.BalanceFen != 5000-taken.ChargedFen || wallet.AvailableFen != wallet.BalanceFen {
		t.Fatalf("settled wallet = %#v", wallet)
	}

	cancellable, err := repository.CreatePickupOrder(ctx, principal, "settlement-sub2", 2, "settlement-cancel-key", now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	pending, err := repository.TakePickupOrder(ctx, principal, cancellable.PublicID, now.Add(4*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if pending.Status != "waiting_inventory" || pending.RetryAfterSeconds != 5 {
		t.Fatalf("empty inventory must leave order waiting: %#v", pending)
	}
	inventory, err := repository.PickupInventory(ctx, "settlement-sub2", 2, now.Add(4*time.Second))
	if err != nil || inventory.Available != 0 || inventory.Missing != 2 {
		t.Fatalf("waiting order inventory = %#v, %v", inventory, err)
	}
	cancelled, err := repository.CancelPickupOrder(ctx, principal, cancellable.PublicID, now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != "cancelled" || cancelled.ProductName != "Settlement Sub2" || cancelled.ReleasedFen != cancellable.QuotedTotalFen {
		t.Fatalf("cancelled order = %#v", cancelled)
	}
	dashboardAfterCancel, err := repository.Dashboard(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	walletAfterCancel := dashboardAfterCancel.Wallet
	if walletAfterCancel.HeldFen != 0 || walletAfterCancel.BalanceFen != wallet.BalanceFen || walletAfterCancel.AvailableFen != wallet.AvailableFen {
		t.Fatalf("cancel must release its hold without changing settled balance: before=%#v after=%#v", wallet, walletAfterCancel)
	}

	// An expired hold must never allow fulfillment to complete if the wallet was
	// spent elsewhere after the reservation stopped counting as held balance.
	riskNow := now.Add(10 * time.Second)
	seedRealSub2Inventory(t, database, store, "settlement-sub2", "workspace-settlement-3", "supply-3@example.test", 86400, riskNow)
	riskOrder, err := repository.CreatePickupOrder(ctx, principal, "settlement-sub2", 1, "settlement-expired-hold-key", riskNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen = 0 WHERE organization_id = $1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, riskOrder.PublicID, riskNow.Add(time.Second)); !errors.Is(err, ErrPickupBalance) {
		t.Fatalf("take with insufficient posted balance = %v, want ErrPickupBalance", err)
	}
	riskInventory, err := repository.PickupInventory(ctx, "settlement-sub2", 1, riskNow.Add(2*time.Hour))
	if err != nil || riskInventory.Available < 1 {
		t.Fatalf("failed settlement must roll back inventory reservation: %#v, %v", riskInventory, err)
	}
	if _, err := database.pool.Exec(ctx, `
		WITH expired_order AS (
			UPDATE customer_pickup_orders
			SET reservation_expires_at=clock_timestamp()-interval '1 second'
			WHERE public_id=$1
			RETURNING hold_id
		)
		UPDATE customer_wallet_holds
		SET expires_at=clock_timestamp()-interval '1 second'
		WHERE id=(SELECT hold_id FROM expired_order)`, riskOrder.PublicID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, riskOrder.PublicID, riskNow.Add(2*time.Hour)); !errors.Is(err, ErrPickupReservationExpired) {
		t.Fatalf("take after reservation expiry = %v, want ErrPickupReservationExpired", err)
	}
	expiredOrder, err := repository.PickupOrder(ctx, principal, riskOrder.PublicID)
	if err != nil || expiredOrder.State != "cancelled" || expiredOrder.ReleasedFen != riskOrder.QuotedTotalFen {
		t.Fatalf("expired reservation order = %#v, %v", expiredOrder, err)
	}
}

func TestCustomerPickupLegacyOwnedReadyIsNotDeliverable(t *testing.T) {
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

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	now := time.Now().UTC().Truncate(time.Microsecond)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Missing Secret Test",
		Email:            "missing-secret@example.test",
		DisplayName:      "Missing Secret Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "missing-secret-sub2", Name: "Missing Secret Sub2", FulfillmentKind: "sub2_bundle_v1", PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 1000, Note: "missing_secret_topup"}, now); err != nil {
		t.Fatal(err)
	}
	if created, err := repository.SeedInventory(ctx, AdminSeedInventoryInput{ProductCode: "missing-secret-sub2", Quantity: 1, TTLSeconds: 3600}, now); err != nil || created != 1 {
		t.Fatalf("seed fake inventory = %d, %v", created, err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_identities identity
		SET workspace_external_id = 'workspace-missing-secret'
		FROM supply_units unit
		WHERE unit.identity_id = identity.id AND unit.capability_code = 'missing-secret-sub2'`); err != nil {
		t.Fatal(err)
	}
	inventory, err := repository.PickupInventory(ctx, "missing-secret-sub2", 1, now)
	if err != nil {
		t.Fatal(err)
	}
	if inventory.Available != 0 || inventory.Missing != 1 || !inventory.NeedsProduction {
		t.Fatalf("legacy owned ready inventory was quoted as deliverable: %#v", inventory)
	}
	order, err := repository.CreatePickupOrder(ctx, principal, "missing-secret-sub2", 1, "missing-secret-take", now)
	if err != nil {
		t.Fatal(err)
	}
	take, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now)
	if err != nil {
		t.Fatalf("non-deliverable legacy inventory should remain waiting, got error: %v", err)
	}
	if take.Status != "waiting_inventory" {
		t.Fatalf("take status = %q, want waiting_inventory", take.Status)
	}
	loaded, err := repository.PickupOrder(ctx, principal, order.PublicID)
	if err != nil || loaded.State != "waiting_inventory" || loaded.ChargedFen != 0 || loaded.ReleasedFen != 0 {
		t.Fatalf("order changed after failed take: %#v, err=%v", loaded, err)
	}
	dashboard, err := repository.Dashboard(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Wallet.BalanceFen != 1000 || dashboard.Wallet.HeldFen != 500 || dashboard.Wallet.AvailableFen != 500 {
		t.Fatalf("wallet changed after failed take: %#v", dashboard.Wallet)
	}
	inventory, err = repository.PickupInventory(ctx, "missing-secret-sub2", 1, now)
	if err != nil || inventory.Available != 0 {
		t.Fatalf("legacy inventory became deliverable after take: %#v, err=%v", inventory, err)
	}
	var takeCount, allocationCount int
	if err := database.pool.QueryRow(ctx, `SELECT COUNT(*) FROM customer_pickup_takes`).Scan(&takeCount); err != nil || takeCount != 0 {
		t.Fatalf("failed take persisted artifacts: count=%d err=%v", takeCount, err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT COUNT(*) FROM supply_allocations`).Scan(&allocationCount); err != nil || allocationCount != 0 {
		t.Fatalf("legacy owned ready unit was allocated: count=%d err=%v", allocationCount, err)
	}
	var unitStatus string
	if err := database.pool.QueryRow(ctx, `
		SELECT unit.status
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE identity.workspace_external_id = 'workspace-missing-secret'`).Scan(&unitStatus); err != nil {
		t.Fatal(err)
	}
	if unitStatus != "ready" {
		t.Fatalf("legacy unit status = %q, query should ignore rather than reserve it", unitStatus)
	}
}

func TestCustomerPickupIdempotencyPayloadConflict(t *testing.T) {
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

	now := time.Now().UTC().Truncate(time.Microsecond)
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Idempotency Test",
		Email:            "idempotency@example.test",
		DisplayName:      "Idem Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "idem-a", Name: "Idem A", FulfillmentKind: "sub2_bundle_v1", PriceFen: 1000, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "idem-b", Name: "Idem B", FulfillmentKind: "sub2_bundle_v1", PriceFen: 2000, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 20000, Note: "idem_topup"}, now); err != nil {
		t.Fatal(err)
	}

	const key = "idempotency-conflict-key-001"
	first, err := repository.CreatePickupOrder(ctx, principal, "idem-a", 1, key, now)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := repository.CreatePickupOrder(ctx, principal, "idem-a", 1, key, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if replay.PublicID != first.PublicID {
		t.Fatalf("same payload replay must return same order: first=%s replay=%s", first.PublicID, replay.PublicID)
	}
	_, err = repository.CreatePickupOrder(ctx, principal, "idem-b", 1, key, now.Add(2*time.Second))
	if !errors.Is(err, ErrPickupIdempotencyConflict) {
		t.Fatalf("different product with same key = %v, want conflict", err)
	}
	_, err = repository.CreatePickupOrder(ctx, principal, "idem-a", 2, key, now.Add(3*time.Second))
	if !errors.Is(err, ErrPickupIdempotencyConflict) {
		t.Fatalf("different quantity with same key = %v, want conflict", err)
	}
}

func TestPickupOrderRequestHashStable(t *testing.T) {
	a := pickupOrderRequestHash("OAuth_30D", 2)
	b := pickupOrderRequestHash("oauth_30d", 2)
	c := pickupOrderRequestHash("oauth_30d", 3)
	if a == "" || a != b {
		t.Fatalf("hash should normalize product code: %q vs %q", a, b)
	}
	if a == c {
		t.Fatal("different quantity must change request hash")
	}
}

func seedRealSub2Inventory(t *testing.T, database *SupplyPostgres, store *Store, productCode, workspaceID, email string, ttlSeconds int, now time.Time) {
	t.Helper()
	ctx := context.Background()
	accessToken := testToken(t, email, workspaceID)
	accountJSON, err := json.Marshal(map[string]any{
		"name":     email,
		"type":     "codex",
		"platform": "openai",
		"credentials": map[string]any{
			"email":        email,
			"access_token": accessToken,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, workspaceID, email, accountJSON, now.UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	identityID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	credentialID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	unitID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_identities(id, provider_code, provider_subject_id, provider_account_id, status,
			canonical_email_normalized, plan_type, workspace_external_id, first_seen_at, created_at, updated_at)
		VALUES ($1,'openai',$2,$2,'ready',$3,'team',$4,$5,$5,$5)`,
		identityID, supplyIdentityProviderSubject(workspaceID, email), email, workspaceID, now.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_credential_revisions(id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, created_at)
		VALUES ($1,$2,'session',$3,$4,$5,$6,$6)`,
		credentialID, identityID, sub2PersonSecretRef(workspaceID, email),
		supplyCredentialFingerprint(accessToken, "", ""),
		now.UTC().Add(time.Duration(ttlSeconds)*time.Second), now.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_units(id, identity_id, capability_code, status, effective_from, expires_at, created_at, updated_at)
		VALUES ($1,$2,$3,'ready',$4,$5,$4,$4)`, unitID, identityID, productCode, now.UTC(), now.UTC().Add(time.Duration(ttlSeconds)*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
