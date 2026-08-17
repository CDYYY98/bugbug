package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"
)

func TestAllocationPoolSplitsLockedSupplyByOrgShare(t *testing.T) {
	fixture := newAllocationPoolFixture(t, "alloc-share")
	now := fixture.now
	weights := []int{10, 3, 3, 3}
	principals := make([]CustomerPrincipal, len(weights))
	orders := make([]CustomerPickupOrder, len(weights))
	for index, weight := range weights {
		principals[index] = fixture.createOrg(fmt.Sprintf("org-%d", index), 20000)
		orders[index] = fixture.createUnpinned(principals[index], weight, fmt.Sprintf("share-%d", index), now.Add(time.Duration(index)*time.Millisecond))
	}
	supply := 10
	for index := 0; index < supply; index++ {
		seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product,
			fmt.Sprintf("ws-share-%d", index), fmt.Sprintf("share-%d@example.test", index), 3600, now.Add(time.Second))
	}
	progressed, err := fixture.repository.ProcessAutomaticPickupRound(fixture.ctx, now.Add(10*time.Second), 50)
	if err != nil {
		t.Fatal(err)
	}
	if progressed != 1 {
		t.Fatalf("wave progressed=%d want 1", progressed)
	}
	got := fixture.reservedByOrder(orders)
	claimants := make([]allocationClaimant, len(weights))
	orderByOrg := make(map[string]string, len(weights))
	for index, weight := range weights {
		claimants[index] = allocationClaimant{
			OrgID: principals[index].OrganizationID, Weight: weight, EarliestExpiry: orders[index].ReservationExpiresAt,
		}
		orderByOrg[principals[index].OrganizationID] = orders[index].PublicID
	}
	sort.SliceStable(claimants, func(i, j int) bool { return claimants[i].OrgID < claimants[j].OrgID })
	want := hamiltonShares(supply, claimants)
	for index, share := range want {
		publicID := orderByOrg[claimants[index].OrgID]
		if got[publicID] != share {
			t.Fatalf("R-ALLOC-01 order %s reserved=%d want %d (got %v want %v)", publicID, got[publicID], share, got, want)
		}
	}
	total := 0
	for _, count := range got {
		total += count
	}
	if total != supply {
		t.Fatalf("D-ALLOC-07 reserved=%d want %d", total, supply)
	}
}

func TestAllocationPoolSecondWaveUsesRemainingNeed(t *testing.T) {
	fixture := newAllocationPoolFixture(t, "alloc-wave2")
	now := fixture.now
	first := fixture.createOrg("first", 20000)
	second := fixture.createOrg("second", 20000)
	orderA := fixture.createUnpinned(first, 4, "wave2-a", now)
	orderB := fixture.createUnpinned(second, 4, "wave2-b", now.Add(time.Millisecond))
	for index := 0; index < 4; index++ {
		seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product,
			fmt.Sprintf("ws-wave2a-%d", index), fmt.Sprintf("wave2a-%d@example.test", index), 3600, now.Add(time.Second))
	}
	if _, err := fixture.repository.ProcessAutomaticPickupRound(fixture.ctx, now.Add(10*time.Second), 50); err != nil {
		t.Fatal(err)
	}
	firstShares := fixture.reservedByOrder([]CustomerPickupOrder{orderA, orderB})
	if firstShares[orderA.PublicID]+firstShares[orderB.PublicID] != 4 {
		t.Fatalf("first wave reserved=%v", firstShares)
	}
	if _, err := fixture.repository.RecoverParallelDeliveries(fixture.ctx, now.Add(11*time.Second), 50); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 4; index++ {
		seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product,
			fmt.Sprintf("ws-wave2b-%d", index), fmt.Sprintf("wave2b-%d@example.test", index), 3600, now.Add(12*time.Second))
	}
	if err := fixture.repository.openAllocationWindowForCode(fixture.ctx, fixture.product, now.Add(12*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.repository.ProcessAutomaticPickupRound(fixture.ctx, now.Add(20*time.Second), 50); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.repository.RecoverParallelDeliveries(fixture.ctx, now.Add(21*time.Second), 50); err != nil {
		t.Fatal(err)
	}
	stateA := fixture.order(first, orderA.PublicID)
	stateB := fixture.order(second, orderB.PublicID)
	if stateA.DeliveredQuantity+stateB.DeliveredQuantity != 8 {
		t.Fatalf("R-ALLOC-02 delivered a=%d b=%d want 8", stateA.DeliveredQuantity, stateB.DeliveredQuantity)
	}
}

func TestAllocationPoolUnpinnedTakeDoesNotSteal(t *testing.T) {
	fixture := newAllocationPoolFixture(t, "alloc-take")
	now := fixture.now
	principal := fixture.createOrg("take", 5000)
	other := fixture.createOrg("other", 5000)
	order := fixture.createUnpinned(principal, 1, "take-self", now)
	_ = fixture.createUnpinned(other, 1, "take-other", now.Add(time.Millisecond))
	seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product, "ws-take-1", "take-1@example.test", 3600, now.Add(time.Second))
	result, err := fixture.repository.TakePickupOrder(fixture.ctx, principal, order.PublicID, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.RetryAfterSeconds < 1 || result.Artifact != nil {
		t.Fatalf("R-ALLOC-04 take=%#v want 202 wait", result)
	}
	var ready int
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT count(*) FROM supply_units WHERE capability_code=$1 AND status='ready'`, fixture.product).Scan(&ready); err != nil {
		t.Fatal(err)
	}
	if ready != 1 {
		t.Fatalf("unpinned take stole inventory: ready=%d", ready)
	}
}

func TestAllocationPoolSlotBuyStealsReadyDuringDwell(t *testing.T) {
	fixture := newAllocationPoolFixture(t, "alloc-slot")
	now := fixture.now
	unpinned := fixture.createOrg("unpinned", 20000)
	slot := fixture.createOrg("slot", 20000)
	order := fixture.createUnpinned(unpinned, 4, "slot-unpinned", now)
	for index := 0; index < 4; index++ {
		seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product,
			fmt.Sprintf("ws-slot-%d", index), fmt.Sprintf("slot-%d@example.test", index), 3600, now.Add(time.Second))
	}
	bucket := expiryBucketStart(now.Add(time.Second).Add(3600 * time.Second))
	bought, err := fixture.repository.CreatePickupOrderEx(fixture.ctx, slot, CreatePickupOrderInput{
		ProductCode: fixture.product, Quantity: 1, IdempotencyKey: "slot-buy-one",
		ExpiryBucketStart: &bucket, Source: pickupSourceManual, ImmediateSlotBuy: true,
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if bought.State != "completed" {
		t.Fatalf("R-ALLOC-05 slot buy state=%s", bought.State)
	}
	if _, err := fixture.repository.ProcessAutomaticPickupRound(fixture.ctx, now.Add(10*time.Second), 50); err != nil {
		t.Fatal(err)
	}
	reserved := fixture.reservedByOrder([]CustomerPickupOrder{order})
	if reserved[order.PublicID] != 3 {
		t.Fatalf("after slot steal reserved=%v want 3", reserved)
	}
}

func TestAllocationPoolLeaseSkipLockedConservesShare(t *testing.T) {
	// R-DELIV-16 / D-ALLOC-07: two instances, one lease, reserved seats = S'.
	fixture := newAllocationPoolFixture(t, "alloc-lease")
	now := fixture.now
	principal := fixture.createOrg("lease", 20000)
	order := fixture.createUnpinned(principal, 4, "lease-order", now)
	for index := 0; index < 4; index++ {
		seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product,
			fmt.Sprintf("ws-lease-%d", index), fmt.Sprintf("lease-%d@example.test", index), 3600, now.Add(time.Second))
	}
	var productID string
	if err := fixture.database.pool.QueryRow(fixture.ctx, `SELECT id::text FROM customer_products WHERE code=$1`, fixture.product).Scan(&productID); err != nil {
		t.Fatal(err)
	}
	second := NewCustomerRepository(fixture.database).WithStore(fixture.store)
	start := make(chan struct{})
	assigned := make([]int, 2)
	errs := make([]error, 2)
	var wait sync.WaitGroup
	for index, repo := range []*CustomerRepository{fixture.repository, second} {
		wait.Add(1)
		go func(index int, repo *CustomerRepository) {
			defer wait.Done()
			<-start
			assigned[index], _, errs[index] = repo.fireAllocationWave(fixture.ctx, productID, now.Add(10*time.Second))
		}(index, repo)
	}
	close(start)
	wait.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("lease worker %d: %v", index, err)
		}
	}
	if assigned[0]+assigned[1] != 4 {
		t.Fatalf("D-ALLOC-07 concurrent assigned=%v want sum 4", assigned)
	}
	if (assigned[0] == 0) == (assigned[1] == 0) {
		t.Fatalf("exactly one worker should assign, got %v", assigned)
	}
	_ = order
}

func TestAllocationPoolExpiredOrderDoesNotClaimShare(t *testing.T) {
	fixture := newAllocationPoolFixture(t, "alloc-exp")
	now := fixture.now
	live := fixture.createOrg("live", 20000)
	dead := fixture.createOrg("dead", 20000)
	liveOrder := fixture.createUnpinned(live, 2, "exp-live", now)
	deadOrder := fixture.createUnpinned(dead, 2, "exp-dead", now.Add(time.Millisecond))
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		UPDATE customer_pickup_orders SET reservation_expires_at=$2
		WHERE public_id=$1`, liveOrder.PublicID, now.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		UPDATE customer_wallet_holds hold
		SET expires_at=$2
		FROM customer_pickup_orders pickup
		WHERE pickup.hold_id=hold.id AND pickup.public_id=$1`, liveOrder.PublicID, now.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		UPDATE customer_pickup_orders SET reservation_expires_at=$2
		WHERE public_id=$1`, deadOrder.PublicID, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		UPDATE customer_wallet_holds hold
		SET expires_at=$2
		FROM customer_pickup_orders pickup
		WHERE pickup.hold_id=hold.id AND pickup.public_id=$1`, deadOrder.PublicID, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product, "ws-exp-1", "exp-1@example.test", 14400, now.Add(time.Second))
	seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product, "ws-exp-2", "exp-2@example.test", 14400, now.Add(time.Second))
	if _, err := fixture.repository.ProcessAutomaticPickupRound(fixture.ctx, now.Add(2*time.Hour), 50); err != nil {
		t.Fatal(err)
	}
	reserved := fixture.reservedByOrder([]CustomerPickupOrder{liveOrder, deadOrder})
	if reserved[deadOrder.PublicID] != 0 {
		t.Fatalf("R-ALLOC-06 expired reserved=%v", reserved)
	}
}

func TestAllocationPoolEmptyWaveClearsDueAt(t *testing.T) {
	fixture := newAllocationPoolFixture(t, "alloc-empty")
	now := fixture.now
	principal := fixture.createOrg("empty", 5000)
	_ = fixture.createUnpinned(principal, 1, "empty-order", now)
	if _, err := fixture.repository.ProcessAutomaticPickupRound(fixture.ctx, now.Add(10*time.Second), 50); err != nil {
		t.Fatal(err)
	}
	var due *time.Time
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT due_at
		FROM supply_product_allocation_waves
		JOIN customer_products product ON product.id=supply_product_allocation_waves.product_id
		WHERE product.code=$1`, fixture.product).Scan(&due); err != nil {
		t.Fatal(err)
	}
	if due != nil {
		t.Fatalf("R-ALLOC-11 due_at=%v want NULL", due)
	}
}

func TestAllocationPoolManualOrderDoesNotWriteIntervalClock(t *testing.T) {
	fixture := newAllocationPoolFixture(t, "alloc-clock")
	now := fixture.now
	principal := fixture.createOrg("clock", 5000)
	_ = fixture.createUnpinned(principal, 1, "clock-order", now)
	seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product, "ws-clock-1", "clock-1@example.test", 3600, now.Add(time.Second))
	if _, err := fixture.repository.ProcessAutomaticPickupRound(fixture.ctx, now.Add(10*time.Second), 50); err != nil {
		t.Fatal(err)
	}
	var nextSchedule *time.Time
	err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT next_schedule_at FROM customer_auto_replenish_settings WHERE organization_id=$1`,
		principal.OrganizationID).Scan(&nextSchedule)
	if err == nil && nextSchedule != nil {
		t.Fatalf("R-ALLOC-14 manual fire wrote next_schedule_at=%v", nextSchedule)
	}
}

func TestAllocationPoolMergesAutoAndFreshInOneOrg(t *testing.T) {
	fixture := newAllocationPoolFixture(t, "alloc-merge")
	now := fixture.now
	principal := fixture.createOrg("merge", 20000)
	manual := fixture.createUnpinned(principal, 2, "merge-manual", now)
	auto, err := fixture.repository.CreatePickupOrderEx(fixture.ctx, principal, CreatePickupOrderInput{
		ProductCode: fixture.product, Quantity: 2, IdempotencyKey: "merge-auto",
		Source: pickupSourceAutoReplenish,
	}, now.Add(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		seedRealSub2Inventory(t, fixture.database, fixture.store, fixture.product,
			fmt.Sprintf("ws-merge-%d", index), fmt.Sprintf("merge-%d@example.test", index), 3600, now.Add(time.Second))
	}
	if _, err := fixture.repository.ProcessAutomaticPickupRound(fixture.ctx, now.Add(10*time.Second), 50); err != nil {
		t.Fatal(err)
	}
	reserved := fixture.reservedByOrder([]CustomerPickupOrder{manual, auto})
	if reserved[manual.PublicID]+reserved[auto.PublicID] != 3 {
		t.Fatalf("R-ALLOC-03 reserved=%v want 3", reserved)
	}
	if reserved[manual.PublicID] != 2 || reserved[auto.PublicID] != 1 {
		t.Fatalf("older manual order should fill first, got %v", reserved)
	}
}

type allocationPoolFixture struct {
	t          *testing.T
	ctx        context.Context
	database   *SupplyPostgres
	store      *Store
	repository *CustomerRepository
	product    string
	now        time.Time
}

func newAllocationPoolFixture(t *testing.T, product string) *allocationPoolFixture {
	t.Helper()
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_ALLOCATION_POOL", "1")
	t.Setenv("CODEXFLOW_ALLOCATION_POOL_DWELL", "1s")
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	})
	store := openTestStore(t)
	t.Cleanup(func() { store.Close() })
	now := time.Now().UTC().Truncate(time.Microsecond)
	repository := NewCustomerRepository(database).WithStore(store)
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: product, Name: product, FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	return &allocationPoolFixture{
		t: t, ctx: ctx, database: database, store: store, repository: repository, product: product, now: now,
	}
}

func (fixture *allocationPoolFixture) createOrg(suffix string, topup int64) CustomerPrincipal {
	fixture.t.Helper()
	principal, err := fixture.repository.CreateCustomer(fixture.ctx, CreateCustomerInput{
		OrganizationName: "Alloc " + suffix,
		Email:            suffix + "@alloc.example.test",
		DisplayName:      "Alloc " + suffix,
		Password:         "correct-horse-battery-staple",
	}, fixture.now)
	if err != nil {
		fixture.t.Fatal(err)
	}
	if _, err := fixture.repository.AdminTopup(fixture.ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: topup, Note: "alloc_pool",
	}, fixture.now); err != nil {
		fixture.t.Fatal(err)
	}
	return principal
}

func (fixture *allocationPoolFixture) createUnpinned(principal CustomerPrincipal, quantity int, key string, now time.Time) CustomerPickupOrder {
	fixture.t.Helper()
	if len(key) < 8 {
		key = key + "-order"
	}
	order, err := fixture.repository.CreatePickupOrder(fixture.ctx, principal, fixture.product, quantity, key, now)
	if err != nil {
		fixture.t.Fatal(err)
	}
	return order
}

func (fixture *allocationPoolFixture) reservedByOrder(orders []CustomerPickupOrder) map[string]int {
	fixture.t.Helper()
	out := make(map[string]int, len(orders))
	for _, order := range orders {
		var count int
		if err := fixture.database.pool.QueryRow(fixture.ctx, `
			SELECT count(*)
			FROM supply_delivery_items item
			JOIN supply_delivery_batches batch ON batch.id=item.batch_id
			JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
			WHERE pickup.public_id=$1
			  AND batch.state IN ('reserved','preparing','retryable','delivered')
			  AND item.state IN ('reserved','prepared','delivered')`, order.PublicID).Scan(&count); err != nil {
			fixture.t.Fatal(err)
		}
		out[order.PublicID] = count
	}
	return out
}

func (fixture *allocationPoolFixture) order(principal CustomerPrincipal, publicID string) CustomerPickupOrder {
	fixture.t.Helper()
	order, err := fixture.repository.PickupOrder(fixture.ctx, principal, publicID)
	if err != nil {
		fixture.t.Fatal(err)
	}
	return order
}
