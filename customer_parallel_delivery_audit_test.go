package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestCustomerParallelDeliveryAuditCompletedOrderReleasesOwnBatch(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "audit-completed", 1000)
	fixture.seed(t, 0, 2)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 1, "audit-completed-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	batch, _, err := fixture.repository.reserveParallelDelivery(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(100*365*24*time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := fixture.repository.prepareParallelDelivery(
		fixture.ctx, batch, fixture.now.Add(time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	legacyRepository := NewCustomerRepository(fixture.database).WithStore(fixture.store)
	legacyRepository.legacyParallelBypass = true
	legacyTx, err := fixture.database.pool.BeginTx(fixture.ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer legacyTx.Rollback(context.Background())
	legacyResult, commit, err := legacyRepository.takePickupOrderTx(
		fixture.ctx, legacyTx, fixture.principal, order.PublicID, fixture.now.Add(2*time.Second),
	)
	if err != nil || !commit || legacyResult.Status != "completed" {
		t.Fatalf("legacy overlap result=%#v commit=%v err=%v", legacyResult, commit, err)
	}
	if err := legacyTx.Commit(fixture.ctx); err != nil {
		t.Fatal(err)
	}

	result, err := fixture.repository.finaliseParallelDelivery(
		fixture.ctx, prepared, fixture.now.Add(3*time.Second),
	)
	if err != nil || result.Status != "completed" {
		t.Fatalf("completed-order finalise result=%#v err=%v", result, err)
	}
	var orderState, batchState, unitState, allocationState, holdState string
	var charged, released, holdCaptured, holdReleased, ledgerCaptured, ledgerReleased int64
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT pickup.state,pickup.charged_fen,pickup.released_fen,
		       batch.state,unit.status,allocation.state,
		       hold.state,hold.captured_fen,hold.released_fen,
		       COALESCE(sum(ledger.amount_fen) FILTER (WHERE ledger.kind='capture'),0),
		       COALESCE(sum(ledger.amount_fen) FILTER (WHERE ledger.kind='release'),0)
		FROM customer_pickup_orders pickup
		JOIN supply_delivery_batches batch ON batch.id=$2
		JOIN supply_delivery_items item ON item.batch_id=batch.id
		JOIN supply_units unit ON unit.id=item.supply_unit_id
		JOIN supply_allocations allocation ON allocation.delivery_item_id=item.id
		JOIN customer_wallet_holds hold ON hold.id=pickup.hold_id
		LEFT JOIN customer_wallet_ledger ledger ON ledger.pickup_order_id=pickup.id
		WHERE pickup.id=$1
		GROUP BY pickup.id,batch.id,unit.id,allocation.id,hold.id`,
		batch.OrderID, batch.ID,
	).Scan(
		&orderState, &charged, &released, &batchState, &unitState, &allocationState,
		&holdState, &holdCaptured, &holdReleased, &ledgerCaptured, &ledgerReleased,
	); err != nil {
		t.Fatal(err)
	}
	if orderState != "completed" || holdState != "captured" ||
		charged != holdCaptured || released != holdReleased ||
		charged != -ledgerCaptured || released != ledgerReleased {
		t.Fatalf(
			"completed accounting changed: order=%s hold=%s charged=%d/%d/%d released=%d/%d/%d",
			orderState, holdState, charged, holdCaptured, ledgerCaptured, released, holdReleased, ledgerReleased,
		)
	}
	if batchState != "cancelled" || unitState != "ready" || allocationState != "released" {
		t.Fatalf("batch cleanup state batch=%s unit=%s allocation=%s", batchState, unitState, allocationState)
	}
}

func TestCustomerParallelDeliveryAuditRetryClaimsRespectDatabaseSchedule(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "audit-retry", 1000)
	fixture.seed(t, 0, 1)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 1, "audit-retry-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	batch, _, err := fixture.repository.reserveParallelDelivery(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := fixture.repository.prepareParallelDelivery(fixture.ctx, batch, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.repository.markParallelDeliveryRetryable(
		fixture.ctx, prepared.Batch, errors.New("temporary backend failure"), fixture.now.Add(100*365*24*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.repository.prepareParallelDelivery(
		fixture.ctx, prepared.Batch, fixture.now.Add(100*365*24*time.Hour),
	); !errors.Is(err, errParallelDeliveryRetryPending) {
		t.Fatalf("early retry claim error=%v, want retry pending", err)
	}
	result, err := fixture.repository.takePickupOrderParallel(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(100*365*24*time.Hour),
	)
	if err != nil || result.Status != "waiting_inventory" {
		t.Fatalf("early normal take result=%#v err=%v, want pending without waiting on lease", result, err)
	}
	progressed, err := fixture.repository.RecoverParallelDeliveries(
		fixture.ctx, fixture.now.Add(100*365*24*time.Hour), 10,
	)
	if err != nil || progressed != 0 {
		t.Fatalf("early recovery progressed=%d err=%v", progressed, err)
	}
}

func TestCustomerParallelDeliveryAuditReserveUsesDatabaseClock(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "audit-clock", 1000)
	fixture.seed(t, 0, 1)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 1, "audit-clock-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	batch, _, err := fixture.repository.reserveParallelDelivery(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(100*365*24*time.Hour),
	)
	if err != nil {
		t.Fatalf("caller-future reserve was treated as expired: %v", err)
	}
	var skewSeconds float64
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT abs(extract(epoch FROM (reserved_at-clock_timestamp())))
		FROM supply_delivery_batches WHERE id=$1`, batch.ID).Scan(&skewSeconds); err != nil {
		t.Fatal(err)
	}
	if skewSeconds > 5 {
		t.Fatalf("reserved_at differs from PostgreSQL clock by %.3fs", skewSeconds)
	}
}

func TestCustomerParallelDeliveryAuditPrepareRenewsAndFinaliseChecksAllocationLease(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "audit-lease", 1000)
	fixture.seed(t, 0, 1)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 1, "audit-lease-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	batch, _, err := fixture.repository.reserveParallelDelivery(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		UPDATE supply_allocations allocation SET lease_until=clock_timestamp()-interval '1 second'
		FROM supply_delivery_items item
		WHERE item.batch_id=$1 AND allocation.delivery_item_id=item.id`, batch.ID); err != nil {
		t.Fatal(err)
	}
	prepared, err := fixture.repository.prepareParallelDelivery(fixture.ctx, batch, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	var renewed bool
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT bool_and(allocation.lease_until > clock_timestamp())
		FROM supply_allocations allocation
		JOIN supply_delivery_items item ON item.id=allocation.delivery_item_id
		WHERE item.batch_id=$1`, batch.ID).Scan(&renewed); err != nil {
		t.Fatal(err)
	}
	if !renewed {
		t.Fatal("prepare did not renew every allocation lease")
	}
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		UPDATE supply_allocations allocation SET lease_until=clock_timestamp()-interval '1 second'
		FROM supply_delivery_items item
		WHERE item.batch_id=$1 AND allocation.delivery_item_id=item.id`, batch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.repository.finaliseParallelDelivery(
		fixture.ctx, prepared, fixture.now.Add(time.Second),
	); !errors.Is(err, errParallelDeliveryAllocationLeaseExpired) {
		t.Fatalf("expired allocation finalise error=%v", err)
	}
}

func TestCustomerParallelDeliveryAuditLegacyTakeDefersActiveBatch(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "audit-legacy", 1000)
	fixture.seed(t, 0, 1)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 1, "audit-legacy-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fixture.repository.reserveParallelDelivery(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now,
	); err != nil {
		t.Fatal(err)
	}
	tx, err := fixture.database.pool.BeginTx(fixture.ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	result, commit, err := fixture.repository.takePickupOrderTx(
		fixture.ctx, tx, fixture.principal, order.PublicID, fixture.now,
	)
	if err != nil || commit || result.Status != "waiting_inventory" {
		t.Fatalf("legacy take result=%#v commit=%v err=%v", result, commit, err)
	}
}

func TestCustomerParallelDeliveryAuditImmediateShelfRaceIsAllOrNothing(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "audit-shelf-race", 100000)
	fixture.seed(t, 0, 39)
	bucket := expiryBucketStart(fixture.now.Add(time.Hour))
	start := make(chan struct{})
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	fixture.repository.immediateBeforeTake = func() {
		arrived <- struct{}{}
		<-release
	}
	orders := make([]CustomerPickupOrder, 2)
	errs := make([]error, 2)
	var wait sync.WaitGroup
	wait.Add(2)
	for index := range orders {
		go func(index int) {
			defer wait.Done()
			<-start
			orders[index], errs[index] = fixture.repository.CreatePickupOrderEx(
				fixture.ctx,
				fixture.principal,
				CreatePickupOrderInput{
					ProductCode:       fixture.product,
					Quantity:          20,
					IdempotencyKey:    "audit-shelf-race-" + string(rune('a'+index)),
					ExpiryBucketStart: &bucket,
					Source:            pickupSourceManual,
					ImmediateSlotBuy:  true,
				},
				fixture.now.Add(time.Second),
			)
		}(index)
	}
	close(start)
	<-arrived
	<-arrived
	close(release)
	wait.Wait()
	completed, rejected := 0, 0
	for index := range orders {
		switch {
		case errs[index] == nil && orders[index].State == "completed":
			completed++
		case errors.Is(errs[index], ErrPickupShelfStock):
			rejected++
		default:
			t.Fatalf("shelf race result[%d]=%#v err=%v", index, orders[index], errs[index])
		}
	}
	if completed != 1 || rejected != 1 {
		t.Fatalf("shelf race completed=%d rejected=%d, want 1/1", completed, rejected)
	}
	var completedOrders, cancelledOrders, deliveredUnits, readyUnits, activeAllocations int
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT
			(SELECT count(*) FROM customer_pickup_orders pickup JOIN customer_products product ON product.id=pickup.product_id WHERE product.code=$1 AND pickup.state='completed'),
			(SELECT count(*) FROM customer_pickup_orders pickup JOIN customer_products product ON product.id=pickup.product_id WHERE product.code=$1 AND pickup.state='cancelled'),
			(SELECT count(*) FROM supply_units WHERE capability_code=$1 AND status='delivered'),
			(SELECT count(*) FROM supply_units WHERE capability_code=$1 AND status='ready'),
			(SELECT count(*)
			 FROM supply_allocations allocation
			 JOIN supply_delivery_items item ON item.id=allocation.delivery_item_id
			 JOIN supply_delivery_batches batch ON batch.id=item.batch_id
			 JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
			 JOIN customer_products product ON product.id=pickup.product_id
			 WHERE product.code=$1 AND allocation.state='active')`,
		fixture.product,
	).Scan(&completedOrders, &cancelledOrders, &deliveredUnits, &readyUnits, &activeAllocations); err != nil {
		t.Fatal(err)
	}
	if completedOrders != 1 || cancelledOrders != 1 || deliveredUnits != 20 ||
		readyUnits != 19 || activeAllocations != 0 {
		t.Fatalf(
			"shelf conservation completed=%d cancelled=%d delivered=%d ready=%d active_allocations=%d",
			completedOrders, cancelledOrders, deliveredUnits, readyUnits, activeAllocations,
		)
	}
}

func TestCustomerParallelDeliveryAuditImmediateShelfIdempotentRejection(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "audit-shelf-idempotency", 10000)
	fixture.seed(t, 0, 1)
	bucket := expiryBucketStart(fixture.now.Add(time.Hour))
	input := CreatePickupOrderInput{
		ProductCode:       fixture.product,
		Quantity:          2,
		IdempotencyKey:    "audit-shelf-idempotent-rejection",
		ExpiryBucketStart: &bucket,
		Source:            pickupSourceManual,
		ImmediateSlotBuy:  true,
	}
	for attempt := 0; attempt < 2; attempt++ {
		if order, err := fixture.repository.CreatePickupOrderEx(
			fixture.ctx, fixture.principal, input, fixture.now.Add(time.Duration(attempt)*time.Second),
		); !errors.Is(err, ErrPickupShelfStock) {
			t.Fatalf("attempt %d order=%#v err=%v, want shelf stock", attempt+1, order, err)
		}
	}
	var orders, cancelled, holds, releases int
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT
			(SELECT count(*) FROM customer_pickup_orders),
			(SELECT count(*) FROM customer_pickup_orders WHERE state='cancelled'),
			(SELECT count(*) FROM customer_wallet_holds),
			(SELECT count(*)
			 FROM customer_wallet_ledger ledger
			 JOIN customer_pickup_orders pickup ON pickup.id=ledger.pickup_order_id
			 WHERE ledger.kind='release' AND pickup.state='cancelled')`,
	).Scan(&orders, &cancelled, &holds, &releases); err != nil {
		t.Fatal(err)
	}
	if orders != 1 || cancelled != 1 || holds != 1 || releases != 1 {
		t.Fatalf("idempotent shelf rejection orders=%d cancelled=%d holds=%d releases=%d", orders, cancelled, holds, releases)
	}
}

func TestCustomerParallelDeliveryInvariantEvidence(t *testing.T) {
	t.Setenv("CODEXFLOW_DELIVERY_PRESERVE_EVIDENCE", "1")
	fixture := newDeliveryRaceFixture(t, "invariant-evidence", 20000)
	fixture.seed(t, 0, 20)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 20,
		"invariant-evidence-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := fixture.repository.TakePickupOrder(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
	)
	if err != nil || result.Status != "completed" {
		t.Fatalf("invariant evidence result=%#v err=%v", result, err)
	}
	strictDeliveryAccounts(t, result.Artifact, 20)
}

func TestParallelIngestFinaliseRacesHundredTakes(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "ingest-finalise-race", 100000)
	const orderCount = 100
	orders := make([]CustomerPickupOrder, orderCount)
	for index := range orders {
		var err error
		orders[index], err = fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1,
			fmt.Sprintf("ingest-finalise-race-%03d", index), fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		fixture.seedVersioned(t, index)
	}
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		UPDATE supply_units
		SET status='quarantined'
		WHERE capability_code=$1`, fixture.product); err != nil {
		t.Fatal(err)
	}
	publishTx, err := fixture.database.pool.Begin(fixture.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer publishTx.Rollback(context.Background())
	if _, err := publishTx.Exec(fixture.ctx, `
		UPDATE supply_units
		SET status='ready',updated_at=clock_timestamp(),version=version+1
		WHERE capability_code=$1 AND status='quarantined'`, fixture.product); err != nil {
		t.Fatal(err)
	}

	firstResults := make([]CustomerPickupTakeResult, orderCount)
	firstErrors := make([]error, orderCount)
	var firstWait sync.WaitGroup
	for index := range orders {
		firstWait.Add(1)
		go func(index int) {
			defer firstWait.Done()
			firstResults[index], firstErrors[index] = takePickupWithAdmissionRetry(
				fixture, orders[index].PublicID, fixture.now.Add(time.Second),
			)
		}(index)
	}
	firstWait.Wait()
	for index := range firstResults {
		if firstErrors[index] != nil || firstResults[index].Status != "waiting_inventory" {
			t.Fatalf("pre-publish take %d result=%#v err=%v", index, firstResults[index], firstErrors[index])
		}
	}
	if err := publishTx.Commit(fixture.ctx); err != nil {
		t.Fatal(err)
	}

	secondResults := make([]CustomerPickupTakeResult, orderCount)
	secondErrors := make([]error, orderCount)
	var secondWait sync.WaitGroup
	for index := range orders {
		secondWait.Add(1)
		go func(index int) {
			defer secondWait.Done()
			secondResults[index], secondErrors[index] = takePickupWithAdmissionRetry(
				fixture, orders[index].PublicID, fixture.now.Add(2*time.Second),
			)
		}(index)
	}
	secondWait.Wait()
	uniqueAccounts := make(map[string]struct{}, orderCount)
	for index := range secondResults {
		if secondErrors[index] != nil || secondResults[index].Status != "completed" {
			t.Fatalf("post-publish take %d result=%#v err=%v", index, secondResults[index], secondErrors[index])
		}
		for account := range strictDeliveryAccounts(t, secondResults[index].Artifact, 1) {
			if _, exists := uniqueAccounts[account]; exists {
				t.Fatalf("account %q was delivered twice", account)
			}
			uniqueAccounts[account] = struct{}{}
		}
	}
	if len(uniqueAccounts) != orderCount {
		t.Fatalf("unique delivered accounts=%d, want %d", len(uniqueAccounts), orderCount)
	}
}

func takePickupWithAdmissionRetry(
	fixture *deliveryRaceFixture,
	publicID string,
	now time.Time,
) (CustomerPickupTakeResult, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		result, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, publicID, now,
		)
		if !errors.Is(err, errCustomerParallelDeliveryAdmissionTimeout) ||
			time.Now().After(deadline) {
			return result, err
		}
	}
}
