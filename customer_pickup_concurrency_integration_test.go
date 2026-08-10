package main

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"
)

func TestConcurrentCustomersCannotReceiveSameSupplyAccount(t *testing.T) {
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
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code:               "concurrent-real-sub2",
		Name:               "Concurrent real Sub2",
		FulfillmentKind:    "sub2_bundle_v1",
		PriceFen:           500,
		BillingBaseSeconds: 3600,
		Enabled:            true,
	}, now); err != nil {
		t.Fatal(err)
	}
	first, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Concurrent Buyer A",
		Email:            "concurrent-a@example.test",
		DisplayName:      "Buyer A",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Concurrent Buyer B",
		Email:            "concurrent-b@example.test",
		DisplayName:      "Buyer B",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, principal := range []CustomerPrincipal{first, second} {
		if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 1000, Note: "concurrency_test"}, now); err != nil {
			t.Fatal(err)
		}
	}
	const workspaceID = "workspace-concurrent-single"
	seedRealSub2Inventory(t, database, store, "concurrent-real-sub2", workspaceID, "single-supply@example.test", 3600, now)
	firstOrder, err := repository.CreatePickupOrder(ctx, first, "concurrent-real-sub2", 1, "concurrent-order-a", now)
	if err != nil {
		t.Fatal(err)
	}
	secondOrder, err := repository.CreatePickupOrder(ctx, second, "concurrent-real-sub2", 1, "concurrent-order-b", now)
	if err != nil {
		t.Fatal(err)
	}

	type takeOutcome struct {
		principal CustomerPrincipal
		orderID   string
		result    CustomerPickupTakeResult
		err       error
	}
	start := make(chan struct{})
	outcomes := make(chan takeOutcome, 2)
	var workers sync.WaitGroup
	for _, request := range []struct {
		principal CustomerPrincipal
		orderID   string
	}{{first, firstOrder.PublicID}, {second, secondOrder.PublicID}} {
		workers.Add(1)
		go func(principal CustomerPrincipal, orderID string) {
			defer workers.Done()
			<-start
			result, err := repository.TakePickupOrder(ctx, principal, orderID, now.Add(time.Second))
			outcomes <- takeOutcome{principal: principal, orderID: orderID, result: result, err: err}
		}(request.principal, request.orderID)
	}
	close(start)
	workers.Wait()
	close(outcomes)

	completed := 0
	waiting := 0
	var waitingOutcome takeOutcome
	for outcome := range outcomes {
		if outcome.err != nil {
			t.Fatalf("concurrent take %s failed: %v", outcome.orderID, outcome.err)
		}
		switch outcome.result.Status {
		case "completed":
			completed++
			var artifact struct {
				Accounts []json.RawMessage `json:"accounts"`
			}
			if err := json.Unmarshal(outcome.result.Artifact, &artifact); err != nil {
				t.Fatal(err)
			}
			if len(artifact.Accounts) != 1 {
				t.Fatalf("completed artifact account count = %d", len(artifact.Accounts))
			}
			gotWorkspace, err := workspaceFromSub2Account(artifact.Accounts[0])
			if err != nil || gotWorkspace != workspaceID {
				t.Fatalf("completed artifact workspace validation = %q, %v", gotWorkspace, err)
			}
		case "waiting_inventory":
			waiting++
			waitingOutcome = outcome
			if len(outcome.result.Artifact) != 0 {
				t.Fatal("waiting buyer received an artifact")
			}
		default:
			t.Fatalf("unexpected concurrent take status %q", outcome.result.Status)
		}
	}
	if completed != 1 || waiting != 1 {
		t.Fatalf("concurrent outcomes completed=%d waiting=%d, want 1/1", completed, waiting)
	}
	var deliveredUnits int
	if err := database.pool.QueryRow(ctx, `SELECT COUNT(*) FROM supply_units WHERE status = 'delivered'`).Scan(&deliveredUnits); err != nil {
		t.Fatal(err)
	}
	if deliveredUnits != 1 {
		t.Fatalf("delivered units = %d, want 1", deliveredUnits)
	}
	retry, err := repository.TakePickupOrder(ctx, waitingOutcome.principal, waitingOutcome.orderID, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if retry.Status != "waiting_inventory" || len(retry.Artifact) != 0 {
		t.Fatalf("waiting order retry = %#v", retry)
	}
}
