package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentAutoReplenishRoundsCreateOneRunOrderAndHold(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "concurrent", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings("auto-replenish-concurrent", hub.PublicID, 500), now); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client())
			errs <- err
		}()
	}
	close(start)
	workers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	var runCount, orderCount, holdCount, holdLedgerCount int
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_auto_replenish_runs WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_pickup_orders WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderCount); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_wallet_holds hold
		JOIN customer_wallets wallet ON wallet.id=hold.wallet_id
		WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&holdCount); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_wallet_ledger ledger
		JOIN customer_wallets wallet ON wallet.id=ledger.wallet_id
		WHERE wallet.organization_id=$1 AND ledger.kind='hold'`, principal.OrganizationID).Scan(&holdLedgerCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 1 || orderCount != 1 || holdCount != 1 || holdLedgerCount != 1 {
		t.Fatalf("concurrent auto-replenish persisted runs=%d orders=%d holds=%d hold_ledgers=%d, want 1/1/1/1", runCount, orderCount, holdCount, holdLedgerCount)
	}

	var runState, orderState string
	if err := database.pool.QueryRow(ctx, `SELECT state FROM customer_auto_replenish_runs WHERE organization_id=$1`, principal.OrganizationID).Scan(&runState); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT state FROM customer_pickup_orders WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderState); err != nil {
		t.Fatal(err)
	}
	if runState != "waiting_inventory" || orderState != "waiting_inventory" {
		t.Fatalf("concurrent auto-replenish states run=%q order=%q, want waiting_inventory/waiting_inventory", runState, orderState)
	}
}

func TestAutoReplenishBudgetBlockCreatesNoOrderOrWalletMutation(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "budget", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings("auto-replenish-budget", hub.PublicID, 499), now); err != nil {
		t.Fatal(err)
	}

	before, err := repository.Dashboard(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	var ledgerBefore int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_wallet_ledger ledger
		JOIN customer_wallets wallet ON wallet.id=ledger.wallet_id
		WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&ledgerBefore); err != nil {
		t.Fatal(err)
	}

	progressed, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client())
	if err != nil {
		t.Fatal(err)
	}
	if progressed != 0 {
		t.Fatalf("budget-blocked round progressed=%d, want 0", progressed)
	}

	after, err := repository.Dashboard(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	var runCount, orderCount, holdCount, ledgerAfter int
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_auto_replenish_runs WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_pickup_orders WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderCount); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_wallet_holds hold
		JOIN customer_wallets wallet ON wallet.id=hold.wallet_id
		WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&holdCount); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_wallet_ledger ledger
		JOIN customer_wallets wallet ON wallet.id=ledger.wallet_id
		WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&ledgerAfter); err != nil {
		t.Fatal(err)
	}
	if runCount != 0 || orderCount != 0 || holdCount != 0 {
		t.Fatalf("budget block persisted runs=%d orders=%d holds=%d, want 0/0/0", runCount, orderCount, holdCount)
	}
	if ledgerAfter != ledgerBefore || after.Wallet != before.Wallet {
		t.Fatalf("budget block mutated wallet: before=%#v after=%#v ledger=%d->%d", before.Wallet, after.Wallet, ledgerBefore, ledgerAfter)
	}
	settings, err := repository.AutoReplenishSettings(ctx, principal, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if settings.PolicyState != "blocked_budget" || settings.LastTriggerReason != "budget_exceeded" {
		t.Fatalf("budget block policy state=%q reason=%q", settings.PolicyState, settings.LastTriggerReason)
	}
}

func TestBalanceTopupRetriesSameProcurementRunWithoutCooldownConflict(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "balance-recovery", 100)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(
		ctx, principal,
		liveAutoReplenishTestSettings("auto-replenish-balance-recovery", hub.PublicID, 500),
		now,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var runID, state string
	var completedAt *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT public_id, state, completed_at
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&runID, &state, &completedAt,
	); err != nil {
		t.Fatal(err)
	}
	if state != "retryable" || completedAt != nil {
		t.Fatalf("balance-blocked run state=%q completed=%v want retryable/open", state, completedAt)
	}

	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 1000, Note: "balance recovery",
	}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(3*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var runCount int
	var recoveredRunID, orderID, recoveredState string
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) OVER (), public_id, COALESCE(pickup_order_public_id, ''), state
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&runCount, &recoveredRunID, &orderID, &recoveredState,
	); err != nil {
		t.Fatal(err)
	}
	if runCount != 1 || recoveredRunID != runID || orderID == "" || recoveredState != "waiting_inventory" {
		t.Fatalf(
			"recovery count=%d run=%q/%q order=%q state=%q",
			runCount, recoveredRunID, runID, orderID, recoveredState,
		)
	}
}

func TestAutoReplenishCompletesAfterInventoryAndPushesOnceFromCompletionCooldown(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "complete", 5000)
	ctx := context.Background()
	settingsInput := liveAutoReplenishTestSettings("auto-replenish-complete", hub.PublicID, 500)
	settingsInput.CooldownMinutes = 2
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settingsInput, now); err != nil {
		t.Fatal(err)
	}

	createdAt := now.Add(time.Second)
	if _, err := repository.ProcessAutoReplenishRound(ctx, createdAt, 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var orderID string
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	if orderID == "" {
		t.Fatal("auto-replenish run did not create an order")
	}

	seededAt := now.Add(2 * time.Second)
	seedRealSub2Inventory(t, database, repository.store, "auto-replenish-complete", "workspace-auto-replenish-complete", "auto-replenish-complete@example.test", 3600, seededAt)
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("automatic pickup after inventory progressed=%d err=%v", progressed, err)
	}
	assertPickupState(t, repository, principal, orderID, "completed")

	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	completedAt := now.Add(5 * time.Second)
	if _, err := repository.ProcessAutoReplenishRound(ctx, completedAt, 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	var runState string
	if err := database.pool.QueryRow(ctx, `SELECT state FROM customer_auto_replenish_runs WHERE organization_id=$1`, principal.OrganizationID).Scan(&runState); err != nil {
		t.Fatal(err)
	}
	if runState != "succeeded" || hub.imports.Load() != 1 {
		t.Fatalf("completed auto-replenish state=%q hub_imports=%d, want succeeded/1", runState, hub.imports.Load())
	}
	settings, err := repository.AutoReplenishSettings(ctx, principal, completedAt)
	if err != nil {
		t.Fatal(err)
	}
	var databaseNow time.Time
	if err := database.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
		t.Fatal(err)
	}
	if settings.LastExecutionAt == nil || settings.NextEvaluationAt == nil ||
		settings.LastExecutionAt.After(databaseNow) ||
		settings.LastExecutionAt.Before(databaseNow.Add(-10*time.Second)) ||
		settings.NextEvaluationAt.Sub(*settings.LastExecutionAt) != 2*time.Minute {
		t.Fatalf(
			"completion cooldown last_execution=%v next_evaluation=%v database_now=%s",
			settings.LastExecutionAt, settings.NextEvaluationAt, databaseNow,
		)
	}
	if settings.LastExecutionAt.Equal(createdAt) {
		t.Fatal("cooldown was incorrectly anchored to run creation time")
	}

	if _, err := repository.ProcessAutoReplenishRound(ctx, completedAt.Add(time.Minute), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var runCount int
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_auto_replenish_runs WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 1 || hub.imports.Load() != 1 {
		t.Fatalf("pre-cooldown retry created runs=%d hub_imports=%d, want 1/1", runCount, hub.imports.Load())
	}
}

func TestScheduleCatchupStartsNextProcurementWhilePreviousPushRetries(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "pipeline-catchup", 5000)
	ctx := context.Background()
	input := liveAutoReplenishTestSettings("auto-replenish-pipeline-catchup", hub.PublicID, 5000)
	input.TriggerMode = autoReplenishTriggerSchedule
	input.ReplenishOnETA = false
	input.ReplenishOnSchedule = true
	input.ScheduleIntervalMinutes = 40
	input.ScheduleQuantity = 2
	input.ReplenishLimit = 2
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, input, now); err != nil {
		t.Fatal(err)
	}

	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var firstOrderID string
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&firstOrderID); err != nil {
		t.Fatal(err)
	}

	seedRealSub2Inventory(
		t, database, repository.store,
		"auto-replenish-pipeline-catchup",
		"workspace-auto-replenish-pipeline-catchup",
		"auto-replenish-pipeline-catchup@example.test",
		3600, now.Add(2*time.Second),
	)
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("partial fulfillment progressed=%d err=%v", progressed, err)
	}
	firstOrder, err := repository.PickupOrder(ctx, principal, firstOrderID)
	if err != nil {
		t.Fatal(err)
	}
	if firstOrder.DeliveredQuantity != 1 || firstOrder.OutstandingQuantity != 1 {
		t.Fatalf("first order delivered/outstanding=%d/%d want 1/1", firstOrder.DeliveredQuantity, firstOrder.OutstandingQuantity)
	}
	if _, err := repository.CancelPickupOrder(ctx, principal, firstOrderID, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}

	hub.importStatus.Store(http.StatusServiceUnavailable)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1 AND completed_at IS NULL`,
		principal.OrganizationID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(5*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`,
		principal.OrganizationID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1 AND completed_at IS NULL`,
		principal.OrganizationID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(6*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var runCount, procurementOpen, detachedPush int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE procurement_completed_at IS NULL),
		       count(*) FILTER (
		         WHERE procurement_completed_at IS NOT NULL
		           AND completed_at IS NULL
		           AND state IN ('pushing','retryable','blocked_hub')
		       )
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&runCount, &procurementOpen, &detachedPush,
	); err != nil {
		t.Fatal(err)
	}
	if runCount < 2 || procurementOpen != 1 || detachedPush < 1 {
		t.Fatalf(
			"pipeline runs=%d procurement_open=%d detached_push=%d want >=2/1/>=1",
			runCount, procurementOpen, detachedPush,
		)
	}
	var remaining int
	if err := database.pool.QueryRow(ctx, `
		SELECT schedule_remaining_quantity
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("schedule remaining=%d want 1 until catchup order delivers", remaining)
	}
}

func TestSavingUnrelatedSettingPreservesActiveScheduleCatchup(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "pipeline-save", 5000)
	ctx := context.Background()
	input := liveAutoReplenishTestSettings("auto-replenish-pipeline-save", hub.PublicID, 5000)
	input.TriggerMode = autoReplenishTriggerSchedule
	input.ReplenishOnETA = false
	input.ReplenishOnSchedule = true
	input.ScheduleIntervalMinutes = 40
	input.ScheduleQuantity = 1000
	input.ReplenishLimit = 1000
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, input, now); err != nil {
		t.Fatal(err)
	}
	cycleStarted := now.Add(-5 * time.Minute)
	nextSchedule := now.Add(35 * time.Minute)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET schedule_cycle_started_at=$2,
		    schedule_remaining_quantity=985,
		    next_schedule_at=$3
		WHERE organization_id=$1`,
		principal.OrganizationID, cycleStarted, nextSchedule,
	); err != nil {
		t.Fatal(err)
	}
	current, err := repository.AutoReplenishSettings(ctx, principal, now)
	if err != nil {
		t.Fatal(err)
	}
	current.AutoRepushOnCredentialUpdate = !current.AutoRepushOnCredentialUpdate
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, current, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var gotStarted, gotNext time.Time
	var gotRemaining int
	if err := database.pool.QueryRow(ctx, `
		SELECT schedule_cycle_started_at, schedule_remaining_quantity, next_schedule_at
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&gotStarted, &gotRemaining, &gotNext,
	); err != nil {
		t.Fatal(err)
	}
	if !gotStarted.Equal(cycleStarted) || gotRemaining != 985 || !gotNext.Equal(nextSchedule) {
		t.Fatalf(
			"unrelated save reset cycle started=%s remaining=%d next=%s",
			gotStarted, gotRemaining, gotNext,
		)
	}
}

func TestUncertainAutoReplenishRunDoesNotBlockNewOrganizationCycle(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "uncertain", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings("auto-replenish-uncertain", hub.PublicID, 500), now); err != nil {
		t.Fatal(err)
	}
	runID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	publicSeed, err := newCustomerPublicID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_auto_replenish_runs(
			id, public_id, organization_id, settings_version, hub_connection_id,
			product_code, trigger_reason, idempotency_key_sha256, hub_available_before,
			requested_quantity, quoted_total_fen, max_budget_fen, auto_push_enabled,
			state, next_attempt_at, created_at, updated_at, completed_at
		)
		SELECT $1,$2,$3,settings.version,hub.id,$4,'test_uncertain',$5,0,1,500,500,TRUE,
		       'uncertain',NULL,$6,$6,$6
		FROM customer_auto_replenish_settings settings
		JOIN customer_hub_connections hub ON hub.id=settings.hub_connection_id
		WHERE settings.organization_id=$3`, runID, "ar_"+publicSeed[4:], principal.OrganizationID,
		"auto-replenish-uncertain", sha256Hex([]byte("uncertain-cycle")), now); err != nil {
		t.Fatal(err)
	}

	progressed, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client())
	if err != nil {
		t.Fatal(err)
	}
	if progressed < 1 {
		t.Fatalf("residual uncertain must not latch org: progressed=%d, want >=1", progressed)
	}
	var runCount int
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_auto_replenish_runs WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount < 2 {
		t.Fatalf("expected new cycle despite residual uncertain: runs=%d", runCount)
	}
}

func TestCompletedUncertainAutoReplenishRunDoesNotBlockNewCycle(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "uncertain-done", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings("auto-replenish-uncertain-done", hub.PublicID, 500), now); err != nil {
		t.Fatal(err)
	}
	runID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	publicSeed, err := newCustomerPublicID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_auto_replenish_runs(
			id, public_id, organization_id, settings_version, hub_connection_id,
			product_code, trigger_reason, idempotency_key_sha256, hub_available_before,
			requested_quantity, quoted_total_fen, max_budget_fen, auto_push_enabled,
			state, next_attempt_at, created_at, updated_at, completed_at
		)
		SELECT $1,$2,$3,settings.version,hub.id,$4,'test_uncertain_done',$5,0,1,500,500,TRUE,
		       'uncertain',NULL,$6,$6,$6
		FROM customer_auto_replenish_settings settings
		JOIN customer_hub_connections hub ON hub.id=settings.hub_connection_id
		WHERE settings.organization_id=$3`, runID, "ar_"+publicSeed[4:], principal.OrganizationID,
		"auto-replenish-uncertain-done", sha256Hex([]byte("uncertain-done-cycle")), now); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET next_evaluation_at=$2, policy_state='monitoring', updated_at=$2
		WHERE organization_id=$1`, principal.OrganizationID, now); err != nil {
		t.Fatal(err)
	}
	progressed, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client())
	if err != nil {
		t.Fatal(err)
	}
	if progressed < 1 {
		t.Fatalf("completed uncertain must not latch; progressed=%d", progressed)
	}
}

type autoReplenishTestHub struct {
	*httptest.Server
	PublicID     string
	imports      *atomic.Int32
	importStatus *atomic.Int32
}

func TestKillWorkspaceKeepsMixedAutoReplenishPushRun(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "mixed-kill", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-mixed-kill"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings(productCode, hub.PublicID, 5000), now); err != nil {
		t.Fatal(err)
	}
	deadWS := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
	liveWS := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb2"
	orderPublicID, hubID := insertDetachedMixedPushRun(t, database, principal, productCode, now, deadWS, liveWS)

	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: hubID, HubPublicID: hub.PublicID, HubType: "sub2api",
		WorkspaceID: deadWS, Class: probeClassWorkspaceDead, Reason: "ws_killed:sub2api",
		Now: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	var runState string
	var completedAt *time.Time
	var runVersion int64
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at, run_version
		FROM customer_auto_replenish_runs
		WHERE pickup_order_public_id=$1`, orderPublicID).Scan(&runState, &completedAt, &runVersion); err != nil {
		t.Fatal(err)
	}
	if completedAt != nil || (runState != "pushing" && runState != "retryable" && runState != "blocked_hub") {
		t.Fatalf("mixed-order kill closed the run: state=%q completed=%v", runState, completedAt)
	}
	if runVersion < 1 {
		t.Fatalf("mixed-order kill did not fence run_version=%d", runVersion)
	}

	var cancelled, remaining int
	if err := database.pool.QueryRow(ctx, `
		SELECT
		  count(*) FILTER (
		    WHERE lower(item.workspace_id_snapshot)=$2
		      AND operation.state='cancelled'
		  ),
		  count(*) FILTER (
		    WHERE lower(item.workspace_id_snapshot)=$3
		      AND (operation.id IS NULL OR operation.state NOT IN ('succeeded','cancelled'))
		  )
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id=item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		LEFT JOIN customer_hub_connections hub ON hub.organization_id=pickup.organization_id
		LEFT JOIN supply_adapter_operations operation
		  ON operation.hub_id=hub.id
		 AND operation.delivery_item_id=item.id
		 AND operation.operation='import'
		WHERE pickup.public_id=$1`,
		orderPublicID, deadWS, liveWS,
	).Scan(&cancelled, &remaining); err != nil {
		t.Fatal(err)
	}
	if cancelled != 1 || remaining != 1 {
		t.Fatalf("after killing one workspace cancelled=%d remaining=%d, want 1/1", cancelled, remaining)
	}

	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: hubID, HubPublicID: hub.PublicID, HubType: "sub2api",
		WorkspaceID: liveWS, Class: probeClassWorkspaceDead, Reason: "ws_killed:sub2api",
		Now: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at
		FROM customer_auto_replenish_runs
		WHERE pickup_order_public_id=$1`, orderPublicID).Scan(&runState, &completedAt); err != nil {
		t.Fatal(err)
	}
	if completedAt == nil || runState != "cancelled" {
		t.Fatalf("drained mixed-order run state=%q completed=%v, want cancelled with completed_at", runState, completedAt)
	}
}

func insertDetachedMixedPushRun(
	t *testing.T,
	database *SupplyPostgres,
	principal CustomerPrincipal,
	productCode string,
	now time.Time,
	deadWS, liveWS string,
) (orderPublicID, hubID string) {
	t.Helper()
	ctx := context.Background()
	orderID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	batchID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	deadItemID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	liveItemID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	runID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	publicSeed, err := newCustomerPublicID()
	if err != nil {
		t.Fatal(err)
	}
	orderPublicID = "pk_" + publicSeed[4:]
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_pickup_orders(
			id, public_id, organization_id, product_id, quantity, unit_price_fen,
			billing_base_seconds, quoted_total_fen, state, idempotency_key_sha256,
			request_hash_sha256, requested_by_user_id, reservation_expires_at,
			source, priority_class, delivered_quantity, outstanding_quantity,
			created_at, updated_at, completed_at
		)
		SELECT $1,$2,$3,product.id,2,500,3600,1000,'completed',$4,'',
		       $5,$6,'auto_replenish',2,2,0,$6,$6,$6
		FROM customer_products product
		WHERE product.organization_id=$3 AND product.code=$7`,
		orderID, orderPublicID, principal.OrganizationID,
		sha256Hex([]byte("mixed-kill:"+orderID)), principal.UserID, now, productCode,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_delivery_batches(id, public_id, commerce_order_id, requested_quantity, state, created_at, updated_at)
		VALUES ($1,$2,$3::uuid,2,'completed',$4,$4)`,
		batchID, "db_"+publicSeed[4:], orderID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_delivery_items(
			id, batch_id, ordinal, state, workspace_id_snapshot, created_at, updated_at
		) VALUES
		  ($1,$3,1,'delivered',$4,$6,$6),
		  ($2,$3,2,'delivered',$5,$6,$6)`,
		deadItemID, liveItemID, batchID, deadWS, liveWS, now); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		INSERT INTO customer_auto_replenish_runs(
			id, public_id, organization_id, settings_version, hub_connection_id,
			product_code, trigger_reason, idempotency_key_sha256, hub_available_before,
			requested_quantity, quoted_total_fen, max_budget_fen, auto_push_enabled,
			pickup_order_public_id, state, next_attempt_at, created_at, updated_at,
			procurement_completed_at, delivered_quantity
		)
		SELECT $1,$2,$3,settings.version,hub.id,$4,'mixed_kill_test',$5,0,
		       2,1000,5000,TRUE,$6,'pushing',$7,$7,$7,$7,2
		FROM customer_auto_replenish_settings settings
		JOIN customer_hub_connections hub ON hub.id=settings.hub_connection_id
		WHERE settings.organization_id=$3
		RETURNING hub.id::text`,
		runID, "ar_"+publicSeed[4:], principal.OrganizationID, productCode,
		sha256Hex([]byte("mixed-kill-run:"+runID)), orderPublicID, now,
	).Scan(&hubID); err != nil {
		t.Fatal(err)
	}
	return orderPublicID, hubID
}

func setupAutoReplenishIntegrationTest(t *testing.T, suffix string, balanceFen int64) (*SupplyPostgres, *CustomerRepository, CustomerPrincipal, *autoReplenishTestHub, time.Time) {
	t.Helper()
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))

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
	now := time.Now().UTC().Truncate(time.Microsecond)
	productCode := "auto-replenish-" + suffix
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Auto Replenish " + suffix,
		Email:            fmt.Sprintf("auto-replenish-%s@example.test", suffix),
		DisplayName:      "Auto Replenish Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: productCode, FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: balanceFen, Note: "auto_replenish_test"}, now); err != nil {
		store.Close()
		database.Close()
		t.Fatal(err)
	}

	imports := &atomic.Int32{}
	importStatus := &atomic.Int32{}
	importStatus.Store(http.StatusOK)
	hubServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == sub2HealthPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"pages":1}}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == sub2ImportPath {
			imports.Add(1)
			if status := int(importStatus.Load()); status != http.StatusOK {
				http.Error(w, "temporary hub failure", status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"updated":0,"failed":0}`))
			return
		}
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	livePush := true
	connection, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: suffix, BaseURL: hubServer.URL, APIKey: "test-api-key",
		GroupIDs: []int{1}, AccountConcurrency: 1, LivePushEnabled: &livePush,
	}, now)
	if err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	hub := &autoReplenishTestHub{
		Server: hubServer, PublicID: connection.PublicID,
		imports: imports, importStatus: importStatus,
	}

	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
		hub.Close()
		store.Close()
		database.Close()
	})
	return database, repository, principal, hub, now
}

func liveAutoReplenishTestSettings(productCode, hubID string, maxBudgetFen int64) CustomerAutoReplenishSettings {
	return CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: productCode, LowWatermark: 0, TargetWatermark: 1,
		ReplenishLimit: 1, ReplenishOnETA: true, ForecastLeadMinutes: 1,
		ReplenishOnSchedule: false, ScheduleIntervalMinutes: 50, ScheduleQuantity: 1,
		PollIntervalSeconds: 5, ExecutionMode: "live", HubID: hubID, LivePush: true,
		CooldownMinutes: 1, MaxBudgetFen: maxBudgetFen,
		PreferFreshQueue: true, FreshWindowMinutes: 20,
	}
}
