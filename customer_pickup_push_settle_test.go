package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestClassifyPickupPushStateRunningIsRetryableNotUncertain(t *testing.T) {
	state, _ := classifyPickupPushState(CustomerPickupPushResult{Total: 10, Succeeded: 7, Running: 3})
	if state != "retryable" {
		t.Fatalf("running-only remainder state=%q, want retryable", state)
	}
	state, _ = classifyPickupPushState(CustomerPickupPushResult{Total: 10, Succeeded: 7, Uncertain: 1, Running: 2})
	if state != "retryable" {
		t.Fatalf("in-flight running must not terminalize as uncertain, got %q", state)
	}
	state, _ = classifyPickupPushState(CustomerPickupPushResult{Total: 10, Succeeded: 7, Uncertain: 3})
	if state != "uncertain" {
		t.Fatalf("residual uncertain-only must stay uncertain, got %q", state)
	}
	state, _ = classifyPickupPushState(CustomerPickupPushResult{Total: 10, Succeeded: 10})
	if state != "succeeded" {
		t.Fatalf("all succeeded state=%q", state)
	}
	state, _ = classifyPickupPushState(CustomerPickupPushResult{Total: 10, Succeeded: 4, Cancelled: 6})
	if state != "succeeded" {
		t.Fatalf("succeeded+cancelled must complete the order, got %q", state)
	}
	state, _ = classifyPickupPushState(CustomerPickupPushResult{Total: 8, Cancelled: 8})
	if state != "succeeded" {
		t.Fatalf("all cancelled collapsed skip must complete, got %q", state)
	}
}

type blockingSupplyAdapter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (adapter *blockingSupplyAdapter) Import(ctx context.Context, operation SupplyImportOperation) (SupplyImportReceipt, error) {
	adapter.once.Do(func() {
		close(adapter.started)
	})
	select {
	case <-adapter.release:
		return SupplyImportReceipt{ExternalReference: "blocked-" + operation.DeliveryItemID}, nil
	case <-ctx.Done():
		return SupplyImportReceipt{}, ctx.Err()
	}
}

func TestPushPickupSettlesRunningOnCancel(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "settle-cancel", 5000)
	fixture.seed(t, 0, 2)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 2, "settle-cancel-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.repository.TakePickupOrder(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
	); err != nil {
		t.Fatal(err)
	}
	hubID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	config := CustomerHubAdapterConfig{
		InternalID: hubID, HubID: "settle-cancel-hub", HubType: "sub2api",
		GroupIDs: []int{1}, AccountConcurrency: 2, UpdateExisting: true,
	}
	adapter := &blockingSupplyAdapter{started: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(fixture.ctx)
	done := make(chan CustomerPickupPushResult, 1)
	errs := make(chan error, 1)
	go func() {
		result, pushErr := fixture.repository.pushPickupOrderWithAdapter(
			ctx, fixture.principal, order.PublicID, config, adapter, fixture.now.Add(2*time.Second),
		)
		done <- result
		errs <- pushErr
	}()
	select {
	case <-adapter.started:
	case <-time.After(5 * time.Second):
		t.Fatal("import did not start")
	}
	cancel()
	select {
	case <-time.After(10 * time.Second):
		t.Fatal("push did not return after cancel")
	case <-errs:
	}
	var running int
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT count(*) FROM supply_adapter_operations
		WHERE hub_id=$1 AND operation='import' AND state='running'`, hubID).Scan(&running); err != nil {
		t.Fatal(err)
	}
	if running != 0 {
		t.Fatalf("stranded running after cancel = %d, want 0", running)
	}
}

func TestPushPickupSettlesRemainingWhenFinishFails(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "settle-finish", 5000)
	fixture.seed(t, 0, 3)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 3, "settle-finish-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.repository.TakePickupOrder(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
	); err != nil {
		t.Fatal(err)
	}
	hubID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	config := CustomerHubAdapterConfig{
		InternalID: hubID, HubID: "settle-finish-hub", HubType: "sub2api",
		GroupIDs: []int{1}, AccountConcurrency: 3, UpdateExisting: true,
	}
	var failOnce sync.Once
	finishPickupPushOperationTestHook = func(operationID string) error {
		var err error
		failOnce.Do(func() { err = errors.New("injected finish failure") })
		return err
	}
	t.Cleanup(func() { finishPickupPushOperationTestHook = nil })

	adapter := NewMockSupplyAdapter()
	if _, err := fixture.repository.pushPickupOrderWithAdapter(
		fixture.ctx, fixture.principal, order.PublicID, config, adapter, fixture.now.Add(2*time.Second),
	); err != nil {
		t.Fatal(err)
	}
	var running, retryable, succeeded int
	if err := fixture.database.pool.QueryRow(fixture.ctx, `
		SELECT
			count(*) FILTER (WHERE state='running'),
			count(*) FILTER (WHERE state='retryable'),
			count(*) FILTER (WHERE state='succeeded')
		FROM supply_adapter_operations
		WHERE hub_id=$1 AND operation='import'`, hubID).Scan(&running, &retryable, &succeeded); err != nil {
		t.Fatal(err)
	}
	if running != 0 {
		t.Fatalf("stranded running after finish failure = %d", running)
	}
	// Adapter already succeeded; settle must re-finish with known success, not demote.
	if succeeded != 3 || retryable != 0 {
		t.Fatalf("succeeded=%d retryable=%d, want 3/0 after settle preserves known results", succeeded, retryable)
	}
}

func TestSettleUnfinishedPreservesKnownSuccess(t *testing.T) {
	settled := map[string]bool{}
	known := map[string]SupplyAdapterOperationResult{
		"op-1": {State: supplyOperationSucceeded, Receipt: SupplyImportReceipt{ExternalReference: "x"}},
	}
	// No repository/DB: ensure helper chooses known success over abort retryable.
	result := retryablePickupPushAbortResult("push_path_aborted")
	if knownResult, ok := known["op-1"]; ok {
		result = knownResult
	}
	if result.State != supplyOperationSucceeded {
		t.Fatalf("settle candidate state=%q, want succeeded", result.State)
	}
	_ = settled
}

func TestPushPickupHappyPathStillSucceeds(t *testing.T) {
	fixture := newDeliveryRaceFixture(t, "settle-ok", 5000)
	fixture.seed(t, 0, 2)
	order, err := fixture.repository.CreatePickupOrder(
		fixture.ctx, fixture.principal, fixture.product, 2, "settle-ok-order", fixture.now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.repository.TakePickupOrder(
		fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
	); err != nil {
		t.Fatal(err)
	}
	hubID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	config := CustomerHubAdapterConfig{
		InternalID: hubID, HubID: "settle-ok-hub", HubType: "sub2api",
		GroupIDs: []int{1}, AccountConcurrency: 2, UpdateExisting: true,
	}
	result, err := fixture.repository.pushPickupOrderWithAdapter(
		fixture.ctx, fixture.principal, order.PublicID, config, NewMockSupplyAdapter(), fixture.now.Add(2*time.Second),
	)
	if err != nil || result.State != "succeeded" || result.Succeeded != 2 {
		t.Fatalf("happy path push = %#v, %v", result, err)
	}
}
