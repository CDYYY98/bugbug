package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"
)

func TestPickupOrderPersistsAutomaticFulfillmentMetadata(t *testing.T) {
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
		OrganizationName: "Automatic Pickup Metadata",
		Email:            "automatic-metadata@example.test",
		DisplayName:      "Automatic Metadata Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "automatic-metadata", Name: "Automatic Metadata", FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 1000, Note: "automatic_metadata"}, now); err != nil {
		t.Fatal(err)
	}

	order, err := repository.CreatePickupOrder(ctx, principal, "automatic-metadata", 1, "automatic-metadata-key", now)
	if err != nil {
		t.Fatal(err)
	}
	wantExpiry := now.Add(pickupReservationLifetime)
	if order.RequestedBy != principal.UserID || !order.ReservationExpiresAt.Equal(wantExpiry) {
		t.Fatalf("automatic metadata = requested_by %q expiry %s", order.RequestedBy, order.ReservationExpiresAt)
	}
	var requestedBy string
	var reservationExpiresAt time.Time
	if err := database.pool.QueryRow(ctx, `SELECT requested_by_user_id, reservation_expires_at FROM customer_pickup_orders WHERE public_id = $1`, order.PublicID).Scan(&requestedBy, &reservationExpiresAt); err != nil {
		t.Fatal(err)
	}
	if requestedBy != principal.UserID || !reservationExpiresAt.Equal(wantExpiry) {
		t.Fatalf("persisted automatic metadata = requested_by %q expiry %s", requestedBy, reservationExpiresAt)
	}
	payload, err := json.Marshal(order)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, []byte(`"requested_by"`)) || bytes.Contains(payload, []byte(principal.UserID)) {
		t.Fatalf("order DTO exposed internal user UUID: %s", payload)
	}
	if !bytes.Contains(payload, []byte(`"reservation_expires_at"`)) {
		t.Fatalf("order DTO omitted reservation expiry: %s", payload)
	}
}

func TestAutomaticPickupWorkerUsesPerProductFIFO(t *testing.T) {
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
		OrganizationName: "Automatic Pickup FIFO",
		Email:            "automatic-fifo@example.test",
		DisplayName:      "Automatic FIFO Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, product := range []string{"automatic-fifo-a", "automatic-fifo-b"} {
		if _, err := repository.UpsertProduct(ctx, AdminProductInput{
			Code: product, Name: product, FulfillmentKind: supplyFormatSub2,
			PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
		}, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 10000, Note: "automatic_fifo"}, now); err != nil {
		t.Fatal(err)
	}

	oldestA, err := repository.CreatePickupOrder(ctx, principal, "automatic-fifo-a", 2, "automatic-fifo-a-oldest", now)
	if err != nil {
		t.Fatal(err)
	}
	newerA, err := repository.CreatePickupOrder(ctx, principal, "automatic-fifo-a", 1, "automatic-fifo-a-newer", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	orderB, err := repository.CreatePickupOrder(ctx, principal, "automatic-fifo-b", 1, "automatic-fifo-b-order", now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, database, store, "automatic-fifo-b", "workspace-auto-b-1", "auto-b-1@example.test", 3600, now.Add(3*time.Second))

	progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(4*time.Second), 50)
	if err != nil {
		t.Fatal(err)
	}
	if progressed != 1 {
		t.Fatalf("first automatic round progressed = %d, want 1", progressed)
	}
	assertPickupState(t, repository, principal, oldestA.PublicID, "waiting_inventory")
	assertPickupState(t, repository, principal, newerA.PublicID, "waiting_inventory")
	assertPickupState(t, repository, principal, orderB.PublicID, "completed")

	progressed, err = repository.ProcessAutomaticPickupRound(ctx, now.Add(5*time.Second), 50)
	if err != nil {
		t.Fatal(err)
	}
	if progressed != 0 {
		t.Fatalf("blocked product round progressed = %d, want 0", progressed)
	}
	assertPickupState(t, repository, principal, newerA.PublicID, "waiting_inventory")

	seedRealSub2Inventory(t, database, store, "automatic-fifo-a", "workspace-auto-a-1", "auto-a-1@example.test", 3600, now.Add(6*time.Second))
	seedRealSub2Inventory(t, database, store, "automatic-fifo-a", "workspace-auto-a-2", "auto-a-2@example.test", 3600, now.Add(6*time.Second))
	// R-DELIV-16 (pool off): independent worker instances may race, but FIFO
	// and take uniqueness must still be enforced by PostgreSQL.
	secondRepository := NewCustomerRepository(database).WithStore(store)
	start := make(chan struct{})
	workerErrors := make([]error, 2)
	var wait sync.WaitGroup
	for index, workerRepository := range []*CustomerRepository{repository, secondRepository} {
		wait.Add(1)
		go func(index int, workerRepository *CustomerRepository) {
			defer wait.Done()
			<-start
			_, workerErrors[index] = workerRepository.ProcessAutomaticPickupRound(ctx, now.Add(7*time.Second), 50)
		}(index, workerRepository)
	}
	close(start)
	wait.Wait()
	for index, workerErr := range workerErrors {
		if workerErr != nil {
			t.Fatalf("automatic worker %d: %v", index, workerErr)
		}
	}
	assertPickupState(t, repository, principal, oldestA.PublicID, "completed")
	assertPickupState(t, repository, principal, newerA.PublicID, "waiting_inventory")
	var oldestTakes int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_pickup_takes
		WHERE pickup_order_id=(SELECT id FROM customer_pickup_orders WHERE public_id=$1)`,
		oldestA.PublicID).Scan(&oldestTakes); err != nil {
		t.Fatal(err)
	}
	if oldestTakes != 1 {
		t.Fatalf("oldest automatic order takes=%d, want 1", oldestTakes)
	}
}

func TestAutomaticPickupWorkerReleasesExpiredReservation(t *testing.T) {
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
		OrganizationName: "Automatic Pickup Expiry",
		Email:            "automatic-expiry@example.test",
		DisplayName:      "Automatic Expiry Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "automatic-expiry", Name: "Automatic Expiry", FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 1000, Note: "automatic_expiry"}, now); err != nil {
		t.Fatal(err)
	}
	order, err := repository.CreatePickupOrder(ctx, principal, "automatic-expiry", 1, "automatic-expiry-key", now)
	if err != nil {
		t.Fatal(err)
	}
	expiredAt := now.Add(-time.Second)
	if _, err := database.pool.Exec(ctx, `UPDATE customer_pickup_orders SET reservation_expires_at = $2 WHERE public_id = $1`, order.PublicID, expiredAt); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE customer_wallet_holds SET expires_at = $2 WHERE commerce_order_id = (SELECT id FROM customer_pickup_orders WHERE public_id = $1)`, order.PublicID, expiredAt); err != nil {
		t.Fatal(err)
	}

	progressed, err := repository.ProcessAutomaticPickupRound(ctx, now, 50)
	if err != nil {
		t.Fatal(err)
	}
	if progressed != 1 {
		t.Fatalf("expired automatic round progressed = %d, want 1", progressed)
	}
	loaded, err := repository.PickupOrder(ctx, principal, order.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.State != "cancelled" || loaded.ReleasedFen != loaded.QuotedTotalFen {
		t.Fatalf("expired automatic order = %#v", loaded)
	}
}

func assertPickupState(t *testing.T, repository *CustomerRepository, principal CustomerPrincipal, publicID, want string) {
	t.Helper()
	order, err := repository.PickupOrder(context.Background(), principal, publicID)
	if err != nil {
		t.Fatal(err)
	}
	if order.State != want {
		t.Fatalf("pickup %s state = %q, want %q", publicID, order.State, want)
	}
}
