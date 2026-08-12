package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

type pickupWorkerAuditFixture struct {
	ctx        context.Context
	database   *SupplyPostgres
	store      *Store
	repository *CustomerRepository
	principal  CustomerPrincipal
	now        time.Time
}

func newPickupWorkerAuditFixture(t *testing.T, suffix string, admissionWeight int64) *pickupWorkerAuditFixture {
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
	store := openTestStore(t)
	repository := NewCustomerRepository(database).WithStore(store)
	repository.deliveryOnce.Do(func() {
		repository.delivery = newCustomerParallelDeliveryRuntime(customerParallelDeliveryConfig{
			Enabled:            true,
			AdmissionMaxWeight: admissionWeight,
			AcquireTimeout:     time.Second,
			WorkerCount:        4,
			PrepareTimeout:     5 * time.Second,
			Lease:              10 * time.Second,
			RetryBase:          time.Second,
			RetryMax:           time.Minute,
			MaxAttempts:        8,
		})
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Pickup Worker Audit " + suffix,
		Email:            suffix + "@pickup-worker-audit.example.test",
		DisplayName:      "Pickup Worker Audit",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 100000, Note: "pickup_worker_audit",
	}, now); err != nil {
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	fixture := &pickupWorkerAuditFixture{
		ctx: ctx, database: database, store: store, repository: repository,
		principal: principal, now: now,
	}
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
		_ = store.Close()
		database.Close()
	})
	return fixture
}

func (fixture *pickupWorkerAuditFixture) addProduct(t *testing.T, code string) {
	t.Helper()
	if _, err := fixture.repository.UpsertProduct(fixture.ctx, AdminProductInput{
		Code: code, Name: code, FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, fixture.now); err != nil {
		t.Fatal(err)
	}
}

func (fixture *pickupWorkerAuditFixture) addOrder(
	t *testing.T,
	product string,
	quantity int,
	key string,
	createdAt time.Time,
) CustomerPickupOrder {
	t.Helper()
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx,
		fixture.principal,
		product,
		quantity,
		key,
		createdAt,
	)
	if err != nil {
		t.Fatal(err)
	}
	return order
}

func TestAutomaticPickupWorkerDoesNotStarveLaterStockedProduct(t *testing.T) {
	fixture := newPickupWorkerAuditFixture(t, "fairness", 50)
	// Exceed the global window with distinct FIFO heads. Merely ordering by
	// product_ordinal still starves the stocked product unless actionable heads
	// are prioritized inside each FIFO layer.
	const stocklessProductCount = 60
	const ordersPerProduct = 1

	stocklessOrders := make([]CustomerPickupOrder, 0, stocklessProductCount*ordersPerProduct)
	orderOrdinal := 0
	for productOrdinal := 0; productOrdinal < stocklessProductCount; productOrdinal++ {
		product := fmt.Sprintf("audit-stockless-%02d", productOrdinal)
		fixture.addProduct(t, product)
		for productOrder := 0; productOrder < ordersPerProduct; productOrder++ {
			stocklessOrders = append(stocklessOrders, fixture.addOrder(
				t,
				product,
				1,
				fmt.Sprintf("%s-%d", product, productOrder),
				fixture.now.Add(time.Duration(orderOrdinal)*time.Millisecond),
			))
			orderOrdinal++
		}
	}

	const stockedProduct = "audit-stocked-later"
	fixture.addProduct(t, stockedProduct)
	stockedOrder := fixture.addOrder(
		t,
		stockedProduct,
		1,
		"audit-stocked-later-order",
		fixture.now.Add(time.Duration(orderOrdinal)*time.Millisecond),
	)
	seedRealSub2Inventory(
		t,
		fixture.database,
		fixture.store,
		stockedProduct,
		"workspace-audit-stocked-later",
		"audit-stocked-later@example.test",
		3600,
		fixture.now,
	)

	progressed, err := fixture.repository.ProcessAutomaticPickupRound(
		fixture.ctx,
		fixture.now.Add(time.Minute),
		pickupFulfillmentBatchLimit,
	)
	if err != nil {
		t.Fatal(err)
	}
	if progressed != 1 {
		t.Fatalf("automatic fairness round progressed = %d, want 1", progressed)
	}
	assertPickupState(t, fixture.repository, fixture.principal, stockedOrder.PublicID, "completed")
	for _, order := range stocklessOrders {
		assertPickupState(t, fixture.repository, fixture.principal, order.PublicID, "waiting_inventory")
	}
}

func TestAutomaticPickupWorkerPacksRemainingAdmissionCapacity(t *testing.T) {
	fixture := newPickupWorkerAuditFixture(t, "capacity", 3)
	for _, product := range []string{
		"audit-capacity-first",
		"audit-capacity-too-large",
		"audit-capacity-small",
	} {
		fixture.addProduct(t, product)
	}

	first := fixture.addOrder(
		t, "audit-capacity-first", 21, "audit-capacity-first-order", fixture.now,
	)
	tooLarge := fixture.addOrder(
		t,
		"audit-capacity-too-large",
		21,
		"audit-capacity-too-large-order",
		fixture.now.Add(time.Millisecond),
	)
	small := fixture.addOrder(
		t,
		"audit-capacity-small",
		1,
		"audit-capacity-small-order",
		fixture.now.Add(2*time.Millisecond),
	)
	for index := 0; index < 21; index++ {
		for _, product := range []string{"audit-capacity-first", "audit-capacity-too-large"} {
			seedRealSub2Inventory(
				t,
				fixture.database,
				fixture.store,
				product,
				fmt.Sprintf("workspace-%s-%02d", product, index),
				fmt.Sprintf("%s-%02d@example.test", product, index),
				3600,
				fixture.now,
			)
		}
	}
	seedRealSub2Inventory(
		t,
		fixture.database,
		fixture.store,
		"audit-capacity-small",
		"workspace-audit-capacity-small",
		"audit-capacity-small@example.test",
		3600,
		fixture.now,
	)

	progressed, err := fixture.repository.ProcessAutomaticPickupRound(
		fixture.ctx,
		fixture.now.Add(time.Minute),
		pickupFulfillmentBatchLimit,
	)
	if err != nil {
		t.Fatal(err)
	}
	if progressed != 2 {
		t.Fatalf("automatic capacity round progressed = %d, want 2", progressed)
	}
	assertPickupState(t, fixture.repository, fixture.principal, first.PublicID, "completed")
	assertPickupState(t, fixture.repository, fixture.principal, tooLarge.PublicID, "waiting_inventory")
	assertPickupState(t, fixture.repository, fixture.principal, small.PublicID, "completed")
}
