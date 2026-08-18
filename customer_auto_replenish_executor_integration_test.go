package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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

func TestAutoReplenishSettingsRoundTripKeepsIndependentTriggers(t *testing.T) {
	_, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "trigger-round-trip", 5000)
	ctx := context.Background()
	input := liveAutoReplenishTestSettings("auto-replenish-trigger-round-trip", hub.PublicID, 500)
	input.ReplenishMinimum = 2
	input.ReplenishLimit = 2
	input.ProjectedInterruptionEnabled = true
	input.InterruptionLeadMinutes = 12
	input.UtilizationTriggerEnabled = true
	input.UtilizationThresholdPercent = 85
	input.ReplenishOnETA = true
	input.ReplenishOnSchedule = false
	input.TriggerMode = autoReplenishTriggerWatermark

	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, input, now); err != nil {
		t.Fatal(err)
	}
	loaded, err := repository.AutoReplenishSettings(ctx, principal, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.ReplenishOnETA || loaded.ReplenishOnSchedule || loaded.TriggerMode != autoReplenishTriggerWatermark {
		t.Fatalf("legacy trigger round-trip eta=%v schedule=%v mode=%q, want true/false/watermark", loaded.ReplenishOnETA, loaded.ReplenishOnSchedule, loaded.TriggerMode)
	}
	if !loaded.ProjectedInterruptionEnabled || loaded.InterruptionLeadMinutes != 12 ||
		!loaded.UtilizationTriggerEnabled || loaded.UtilizationThresholdPercent != 85 ||
		loaded.ReplenishMinimum != 2 {
		t.Fatalf("independent trigger round-trip lost values: %+v", loaded)
	}
}

func TestAutoReplenishPreviewUsesHubCapacityWhenPolicyIsShadow(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "preview-shadow-hub", 5000)
	ctx := context.Background()
	// The preview path is deliberately GET-only, so seed the selected monitor
	// group as a normal persisted Hub setting instead of asking the preview to
	// create one.
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET monitor_group_id=1, monitor_group_name='monitor-1', updated_at=clock_timestamp()
		WHERE public_id=$1 AND organization_id=$2`, hub.PublicID, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	input := liveAutoReplenishTestSettings("auto-replenish-preview-shadow-hub", hub.PublicID, 500)
	input.ExecutionMode = "shadow"
	input.LivePush = false
	input.ReplenishOnETA = false
	input.ReplenishOnSchedule = false
	input.TriggerMode = ""
	input.ProjectedInterruptionEnabled = true
	input.InterruptionLeadMinutes = 10
	input.ReplenishMinimum = 1
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, input, now); err != nil {
		t.Fatal(err)
	}

	preview, err := repository.EvaluateAutoReplenishPreview(ctx, principal, now.Add(time.Second), hub.Client())
	if err != nil {
		t.Fatal(err)
	}
	if got := hub.trendReads.Load(); got != 0 {
		t.Fatalf("policy preview usage trend reads=%d want 0", got)
	}
	if preview.ExecutionMode != "preview" || preview.ConfiguredExecutionMode != "shadow" || preview.AvailableSource != "customer_hub" {
		t.Fatalf("preview source/mode=%q/%q/%q, want preview/shadow/customer_hub", preview.ExecutionMode, preview.ConfiguredExecutionMode, preview.AvailableSource)
	}
	if preview.HubSchedulable != 0 || preview.PendingPushBacklog != 0 || preview.EffectiveAvailable != 0 {
		t.Fatalf("preview availability hub/backlog/effective=%d/%d/%d, want 0/0/0", preview.HubSchedulable, preview.PendingPushBacklog, preview.EffectiveAvailable)
	}
	if !preview.WouldTrigger || preview.SuggestedQuantity != 1 || preview.Reason != "projected_interruption" {
		t.Fatalf("shadow preview=%+v, want projected interruption quantity 1", preview)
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
	if got := hub.trendReads.Load(); got != 0 {
		t.Fatalf("live policy usage trend reads=%d want 0", got)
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
	if state != "blocked_balance" || completedAt != nil {
		t.Fatalf("balance-blocked run state=%q completed=%v want blocked_balance/open", state, completedAt)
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

func TestPartialPushTerminalRefreshClosesProcurementSlot(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "partial-push-terminal-refresh", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-partial-push-terminal-refresh"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 1000)
	settings.TargetWatermark = 2
	settings.ReplenishLimit = 2
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}

	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var orderPublicID string
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderPublicID); err != nil {
		t.Fatal(err)
	}

	seedRealSub2Inventory(
		t, database, repository.store, productCode,
		"workspace-partial-push-terminal-refresh",
		"partial-push-terminal-refresh@example.test",
		3600, now.Add(2*time.Second),
	)
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("partial fulfillment progressed=%d err=%v", progressed, err)
	}
	order, err := repository.PickupOrder(ctx, principal, orderPublicID)
	if err != nil {
		t.Fatal(err)
	}
	if order.State != "partial" || order.DeliveredQuantity != 1 || order.OutstandingQuantity != 1 {
		t.Fatalf("partial order state=%q delivered/outstanding=%d/%d", order.State, order.DeliveredQuantity, order.OutstandingQuantity)
	}

	// First worker pass observes the partial order and moves the run to pushing.
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var pushingState string
	if err := database.pool.QueryRow(ctx, `
		SELECT state
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&pushingState); err != nil {
		t.Fatal(err)
	}
	if pushingState != "pushing" {
		t.Fatalf("run state=%q, want pushing before terminal refresh race", pushingState)
	}

	hookCalls := 0
	var hookErr error
	autoReplenishBeforePartialPushRefreshTestHook = func(run CustomerAutoReplenishRun) {
		hookCalls++
		if run.PickupOrderID != orderPublicID {
			hookErr = fmt.Errorf("partial push refreshed order %q, want %q", run.PickupOrderID, orderPublicID)
			return
		}
		_, hookErr = repository.CancelPickupOrder(context.Background(), principal, orderPublicID, now.Add(5*time.Second))
	}
	t.Cleanup(func() { autoReplenishBeforePartialPushRefreshTestHook = nil })

	// The Hub push succeeds while the order is still partial. The hook closes the
	// order immediately before the post-push refresh, reproducing the race without
	// relying on scheduler timing.
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(6*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if hookCalls != 1 {
		t.Fatalf("partial push refresh hook calls=%d, want 1", hookCalls)
	}

	var runState string
	var completedAt, procurementCompletedAt *time.Time
	var deliveredQuantity int
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at, procurement_completed_at, delivered_quantity
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&runState, &completedAt, &procurementCompletedAt, &deliveredQuantity,
	); err != nil {
		t.Fatal(err)
	}
	if runState != "succeeded" || completedAt == nil || procurementCompletedAt == nil || deliveredQuantity != 1 {
		t.Fatalf(
			"terminal refresh run state=%q completed=%v procurement_completed=%v delivered=%d",
			runState, completedAt, procurementCompletedAt, deliveredQuantity,
		)
	}
	var openProcurement int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1 AND procurement_completed_at IS NULL`,
		principal.OrganizationID,
	).Scan(&openProcurement); err != nil {
		t.Fatal(err)
	}
	if openProcurement != 0 || hub.imports.Load() != 1 {
		t.Fatalf("terminal refresh open procurement=%d hub imports=%d, want 0/1", openProcurement, hub.imports.Load())
	}
}

func TestCancelledPartialOrderWithNoPendingPushTerminatesAndKeepsScheduleDeficit(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "cancelled-no-pending-push", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-cancelled-no-pending-push"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 5000)
	settings.TriggerMode = autoReplenishTriggerSchedule
	settings.ReplenishOnETA = false
	settings.ReplenishOnSchedule = true
	settings.ScheduleIntervalMinutes = 40
	settings.ScheduleQuantity = 2
	settings.TargetWatermark = 2
	settings.ReplenishLimit = 2
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	forceRunDue := func() {
		t.Helper()
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_auto_replenish_runs
			SET next_attempt_at=clock_timestamp()-interval '1 second'
			WHERE organization_id=$1 AND completed_at IS NULL`, principal.OrganizationID); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var orderPublicID string
	var cycleStarted time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id, schedule_cycle_started_at
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&orderPublicID, &cycleStarted,
	); err != nil {
		t.Fatal(err)
	}

	seedRealSub2Inventory(
		t, database, repository.store, productCode,
		"workspace-cancelled-no-pending-push",
		"cancelled-no-pending-push@example.test",
		3600, now.Add(2*time.Second),
	)
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("partial fulfillment progressed=%d err=%v", progressed, err)
	}

	// First pass enters pushing; the second imports the only delivered seat and
	// returns to waiting_inventory while the remaining seat is still outstanding.
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	forceRunDue()
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(5*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var waitingState string
	var waitingDelivered int
	if err := database.pool.QueryRow(ctx, `
		SELECT state, delivered_quantity
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&waitingState, &waitingDelivered); err != nil {
		t.Fatal(err)
	}
	if waitingState != "waiting_inventory" || hub.imports.Load() != 1 || waitingDelivered != 1 {
		t.Fatalf("post-push run state=%q delivered=%d imports=%d, want waiting_inventory/1/1", waitingState, waitingDelivered, hub.imports.Load())
	}
	listed, listErr := repository.ListAutoReplenishRuns(ctx, principal, 1)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(listed) != 1 || listed[0].DeliveredQuantity != 1 {
		t.Fatalf("listed in-flight delivered=%v, want [1]", listed)
	}
	pending, err := repository.countUnpushedDeliveredForHub(ctx, principal, orderPublicID, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("post-push pending=%d, want 0", pending)
	}

	if _, err := repository.CancelPickupOrder(ctx, principal, orderPublicID, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	forceRunDue()
	claimed, err := repository.claimDueAutoReplenishRuns(ctx, now.Add(7*time.Second), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed runs=%d, want 1", len(claimed))
	}
	if claimed[0].State != "waiting_inventory" {
		t.Fatalf("claimed state=%q, want waiting_inventory", claimed[0].State)
	}
	terminalLease := claimed[0]
	if err := repository.advanceAutoReplenishRun(ctx, terminalLease, now.Add(7*time.Second), hub.Client()); err != nil {
		t.Fatal(err)
	}

	var runState string
	var completedAt, procurementCompletedAt, nextAttemptAt *time.Time
	var delivered int
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at, procurement_completed_at, next_attempt_at, delivered_quantity
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&runState, &completedAt, &procurementCompletedAt, &nextAttemptAt,
		&delivered,
	); err != nil {
		t.Fatal(err)
	}
	if runState != "succeeded" || completedAt == nil || procurementCompletedAt == nil || nextAttemptAt != nil || delivered != 1 {
		t.Fatalf(
			"terminal run state=%q completed=%v procurement_completed=%v next_attempt=%v delivered=%d",
			runState, completedAt, procurementCompletedAt, nextAttemptAt, delivered,
		)
	}
	assertScheduleDebitState(t, database, principal.OrganizationID, cycleStarted, 1, 1, 0)

	// Replaying the claimed generation must lose its lease and must not debit the
	// same schedule cycle a second time.
	if err := repository.advanceAutoReplenishRun(ctx, terminalLease, now.Add(8*time.Second), hub.Client()); !errors.Is(err, ErrAutoReplenishLeaseLost) {
		t.Fatalf("stale terminal replay err=%v, want ErrAutoReplenishLeaseLost", err)
	}
	assertScheduleDebitState(t, database, principal.OrganizationID, cycleStarted, 1, 1, 0)

	// The undelivered schedule seat remains a real deficit and can immediately
	// claim the now-free procurement slot.
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(9*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var runCount, newOpenProcurement, catchupQuantity int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE procurement_completed_at IS NULL),
		       COALESCE(max(requested_quantity) FILTER (WHERE procurement_completed_at IS NULL), 0)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&runCount, &newOpenProcurement, &catchupQuantity,
	); err != nil {
		t.Fatal(err)
	}
	if runCount != 2 || newOpenProcurement != 1 || catchupQuantity != 1 {
		t.Fatalf(
			"schedule catchup runs/open/quantity=%d/%d/%d, want 2/1/1",
			runCount, newOpenProcurement, catchupQuantity,
		)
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
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)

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

func TestScheduleCompletionAccountsSameCycleAfterBudgetEdit(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "schedule-budget-edit", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-schedule-budget-edit"
	input := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	input.TriggerMode = autoReplenishTriggerSchedule
	input.ReplenishOnETA = false
	input.ReplenishOnSchedule = true
	input.ScheduleIntervalMinutes = 40
	input.ScheduleQuantity = 1
	input.ReplenishLimit = 1
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, input, now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	var orderPublicID string
	var cycleStarted time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id, schedule_cycle_started_at
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderPublicID, &cycleStarted); err != nil {
		t.Fatal(err)
	}
	current, err := repository.AutoReplenishSettings(ctx, principal, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	current.MaxBudgetFen = 1000
	saved, err := repository.SaveAutoReplenishSettings(ctx, principal, current, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if saved.ScheduleCycleStartedAt == nil || !saved.ScheduleCycleStartedAt.Equal(cycleStarted) || saved.ScheduleRemaining != 1 {
		t.Fatalf(
			"budget edit changed active schedule cycle started=%v remaining=%d, want %s/1",
			saved.ScheduleCycleStartedAt, saved.ScheduleRemaining, cycleStarted,
		)
	}
	var versionBeforeCompletion int64
	if err := database.pool.QueryRow(ctx, `
		SELECT version
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&versionBeforeCompletion); err != nil {
		t.Fatal(err)
	}

	seedRealSub2Inventory(
		t, database, repository.store, productCode,
		"workspace-schedule-budget-edit", "schedule-budget-edit@example.test",
		3600, now.Add(3*time.Second),
	)
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(4*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("automatic pickup progressed=%d err=%v", progressed, err)
	}
	order, err := repository.PickupOrder(ctx, principal, orderPublicID)
	if err != nil {
		t.Fatal(err)
	}
	if order.State != "completed" || order.DeliveredQuantity != 1 {
		t.Fatalf("pickup state=%q delivered=%d, want completed/1", order.State, order.DeliveredQuantity)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	claimed, err := repository.claimDueAutoReplenishRuns(ctx, now.Add(5*time.Second), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].State != "waiting_inventory" {
		t.Fatalf("claimed runs=%#v, want one waiting_inventory run", claimed)
	}
	completedRun, err := repository.completeAutoReplenishProcurement(ctx, claimed[0], order)
	if err != nil {
		t.Fatal(err)
	}
	if completedRun.ProcurementCompletedAt == nil || completedRun.DeliveredQuantity != 1 {
		t.Fatalf("completed run procurement=%v delivered=%d", completedRun.ProcurementCompletedAt, completedRun.DeliveredQuantity)
	}

	var remaining int
	var cycleAfter *time.Time
	var maxBudgetFen, versionAfterCompletion int64
	var policyState, triggerReason string
	if err := database.pool.QueryRow(ctx, `
		SELECT schedule_remaining_quantity, schedule_cycle_started_at,
		       max_budget_fen, version, policy_state, last_trigger_reason
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&remaining, &cycleAfter, &maxBudgetFen, &versionAfterCompletion, &policyState, &triggerReason,
	); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 || cycleAfter == nil || !cycleAfter.Equal(cycleStarted) {
		t.Fatalf("completed schedule remaining=%d cycle=%v, want 0/%s", remaining, cycleAfter, cycleStarted)
	}
	if maxBudgetFen != 1000 {
		t.Fatalf("completion overwrote edited max budget=%d, want 1000", maxBudgetFen)
	}
	if policyState != "monitoring" || triggerReason != "settings_saved_live" {
		t.Fatalf("completion overwrote newer policy state=%q trigger=%q", policyState, triggerReason)
	}
	if versionAfterCompletion != versionBeforeCompletion+1 {
		t.Fatalf("completion version=%d, want %d", versionAfterCompletion, versionBeforeCompletion+1)
	}

	if _, err := repository.completeAutoReplenishProcurement(ctx, completedRun, order); err != nil {
		t.Fatal(err)
	}
	var remainingAfterReplay int
	var versionAfterReplay int64
	if err := database.pool.QueryRow(ctx, `
		SELECT schedule_remaining_quantity, version
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&remainingAfterReplay, &versionAfterReplay); err != nil {
		t.Fatal(err)
	}
	if remainingAfterReplay != 0 || versionAfterReplay != versionAfterCompletion {
		t.Fatalf(
			"completion replay remaining/version=%d/%d, want 0/%d",
			remainingAfterReplay, versionAfterReplay, versionAfterCompletion,
		)
	}

	if err := repository.advanceAutoReplenishRun(ctx, completedRun, now.Add(6*time.Second), hub.Client()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1 AND completed_at IS NULL`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(7*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(8*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	var runCount, orderCount, openProcurement int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE procurement_completed_at IS NULL)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount, &openProcurement); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_pickup_orders
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 1 || orderCount != 1 || openProcurement != 0 {
		t.Fatalf(
			"post-completion runs/orders/open procurement=%d/%d/%d, want 1/1/0",
			runCount, orderCount, openProcurement,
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
			state, next_attempt_at, created_at, updated_at, completed_at,
			procurement_completed_at, delivered_quantity
		)
		SELECT $1,$2,$3,settings.version,hub.id,$4,'test_uncertain',$5,0,1,500,500,TRUE,
		       'uncertain',NULL,$6,$6,$6,$6,0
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
			state, next_attempt_at, created_at, updated_at, completed_at,
			procurement_completed_at, delivered_quantity
		)
		SELECT $1,$2,$3,settings.version,hub.id,$4,'test_uncertain_done',$5,0,1,500,500,TRUE,
		       'uncertain',NULL,$6,$6,$6,$6,0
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
	trendReads   *atomic.Int32
}

func TestKillWorkspaceKeepsMixedAutoReplenishPushRun(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "mixed-kill", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-mixed-kill"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 5000)
	settings.TargetWatermark = 2
	settings.ReplenishLimit = 2
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	deadWS := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
	liveWS := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb2"
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var orderPublicID string
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderPublicID); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, database, repository.store, productCode, deadWS, "dead-mixed@example.test", 3600, now.Add(2*time.Second))
	seedRealSub2Inventory(t, database, repository.store, productCode, liveWS, "live-mixed@example.test", 3600, now.Add(2*time.Second))
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("automatic pickup progressed=%d err=%v", progressed, err)
	}
	assertPickupState(t, repository, principal, orderPublicID, "completed")
	// Production AR passes a nil client; enqueue only. Drain would import both
	// seats before the kill fence is installed.
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1 AND completed_at IS NULL`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	claimed, err := repository.claimDueAutoReplenishRuns(ctx, now.Add(5*time.Second), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].State != "pushing" {
		t.Fatalf("claimed runs=%#v, want one pushing run", claimed)
	}
	staleWorker := claimed[0]
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}

	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: config.InternalID, HubPublicID: hub.PublicID, HubType: "sub2api",
		WorkspaceID: deadWS, Class: probeClassWorkspaceDead, Reason: "ws_killed:sub2api",
		Now: now.Add(6 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.advanceAutoReplenishRun(ctx, staleWorker, now.Add(7*time.Second), hub.Client()); !errors.Is(err, ErrAutoReplenishLeaseLost) {
		t.Fatalf("stale worker error=%v, want ErrAutoReplenishLeaseLost", err)
	}
	if hub.imports.Load() != 0 {
		t.Fatalf("stale worker imported %d accounts after kill fencing", hub.imports.Load())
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
	if runVersion <= staleWorker.RunVersion {
		t.Fatalf("mixed-order kill did not fence run_version=%d stale=%d", runVersion, staleWorker.RunVersion)
	}

	var cancelled, remaining int
	if err := database.pool.QueryRow(ctx, `
		SELECT
		  count(*) FILTER (
		    WHERE lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$2
		      AND operation.state='cancelled'
		  ),
		  count(*) FILTER (
		    WHERE lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$3
		      AND (operation.id IS NULL OR operation.state NOT IN ('succeeded','cancelled'))
		  )
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id=item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
		LEFT JOIN supply_identities identity ON identity.id=unit.identity_id
		LEFT JOIN supply_adapter_operations operation
		  ON operation.hub_id=$4::uuid
		 AND operation.delivery_item_id=item.id
		 AND operation.operation='import'
		WHERE pickup.public_id=$1`,
		orderPublicID, deadWS, liveWS, config.InternalID,
	).Scan(&cancelled, &remaining); err != nil {
		t.Fatal(err)
	}
	if cancelled != 1 || remaining != 1 {
		t.Fatalf("after killing one workspace cancelled=%d remaining=%d, want 1/1", cancelled, remaining)
	}

	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(8*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	// Same-round drain imports the live seat; the next tick closes the run.
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1 AND completed_at IS NULL`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(9*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at
		FROM customer_auto_replenish_runs
		WHERE pickup_order_public_id=$1`, orderPublicID).Scan(&runState, &completedAt); err != nil {
		t.Fatal(err)
	}
	if completedAt == nil || runState != "succeeded" {
		t.Fatalf("mixed-order run state=%q completed=%v, want succeeded with completed_at", runState, completedAt)
	}
	var deadState, liveState string
	if err := database.pool.QueryRow(ctx, `
		SELECT
		  max(operation.state) FILTER (WHERE lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$2),
		  max(operation.state) FILTER (WHERE lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$3)
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id=item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
		LEFT JOIN supply_identities identity ON identity.id=unit.identity_id
		JOIN supply_adapter_operations operation
		  ON operation.hub_id=$4::uuid
		 AND operation.delivery_item_id=item.id
		 AND operation.operation='import'
		WHERE pickup.public_id=$1`,
		orderPublicID, deadWS, liveWS, config.InternalID,
	).Scan(&deadState, &liveState); err != nil {
		t.Fatal(err)
	}
	if deadState != "cancelled" || liveState != "succeeded" || hub.imports.Load() != 1 {
		t.Fatalf("push states dead=%q live=%q imports=%d, want cancelled/succeeded/1", deadState, liveState, hub.imports.Load())
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(10*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if hub.imports.Load() != 1 {
		t.Fatalf("completed mixed-order run pushed duplicate accounts: imports=%d", hub.imports.Load())
	}
}

func TestOldScheduleCycleCancellationDoesNotRestoreNewCycleDeficit(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "schedule-cycle-fence", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-schedule-cycle-fence"
	workspaceID := "cccccccc-cccc-4ccc-8ccc-ccccccccccc3"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 5000)
	settings.TriggerMode = autoReplenishTriggerSchedule
	settings.ReplenishOnETA = false
	settings.ReplenishOnSchedule = true
	settings.ScheduleIntervalMinutes = 40
	settings.ScheduleQuantity = 1
	settings.ReplenishLimit = 1
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var orderPublicID string
	var oldCycle time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id, schedule_cycle_started_at
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderPublicID, &oldCycle); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, database, repository.store, productCode, workspaceID, "old-cycle@example.test", 3600, now.Add(2*time.Second))
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("automatic pickup progressed=%d err=%v", progressed, err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var itemID string
	if err := database.pool.QueryRow(ctx, `
		SELECT item.id::text
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id=item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		WHERE pickup.public_id=$1`, orderPublicID).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	command, err := database.pool.Exec(ctx, `
		UPDATE supply_adapter_operations
		SET state='cancelled', updated_at=clock_timestamp()
		WHERE delivery_item_id=$1::uuid
		  AND operation='import'`, itemID)
	if err != nil {
		t.Fatal(err)
	}
	if command.RowsAffected() == 0 {
		operationID, err := newSupplyID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO supply_adapter_operations(
				id, hub_id, delivery_item_id, operation, idempotency_key,
				request_digest, state, attempt, result_redacted, created_at, updated_at
			)
			SELECT $1, run.hub_connection_id, $2::uuid, 'import', $3, $4,
			       'cancelled', 1, '{}'::jsonb, $5, $5
			FROM customer_auto_replenish_runs run
			WHERE run.pickup_order_public_id=$6`,
			operationID, itemID, "old-cycle-cancelled-op",
			sha256Hex([]byte("old-cycle-cancelled-op")), now.Add(4*time.Second), orderPublicID,
		); err != nil {
			t.Fatal(err)
		}
	}
	newCycle := oldCycle.Add(40 * time.Minute)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET schedule_cycle_started_at=$2, schedule_remaining_quantity=1,
		    next_schedule_at=$3, updated_at=clock_timestamp()
		WHERE organization_id=$1`, principal.OrganizationID, newCycle, newCycle.Add(40*time.Minute)); err != nil {
		t.Fatal(err)
	}
	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreScheduleDeficitForCancelledItems(ctx, tx, []string{itemID}, "old_cycle_cancelled"); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertAutoReplenishScheduleCycle(t, database, principal.OrganizationID, newCycle, 1)

	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: config.InternalID, HubPublicID: hub.PublicID, HubType: "sub2api",
		WorkspaceID: workspaceID, Class: probeClassWorkspaceDead, Reason: "ws_killed:sub2api",
		Now: now.Add(5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	assertAutoReplenishScheduleCycle(t, database, principal.OrganizationID, newCycle, 1)
}

func TestBothModeScheduleDebitRestoresOnlyNetDeficit(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "schedule-both-net-deficit", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-schedule-both-net-deficit"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 1500)
	settings.TriggerMode = ""
	settings.ReplenishOnETA = true
	settings.ReplenishOnSchedule = true
	settings.LowWatermark = 0
	settings.TargetWatermark = 3
	settings.ScheduleIntervalMinutes = 40
	settings.ScheduleQuantity = 1
	settings.ReplenishLimit = 3
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	var orderPublicID string
	var cycleStarted time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id, schedule_cycle_started_at
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderPublicID, &cycleStarted); err != nil {
		t.Fatal(err)
	}
	workspaces := []string{
		"10000000-0000-4000-8000-000000000001",
		"10000000-0000-4000-8000-000000000002",
		"10000000-0000-4000-8000-000000000003",
	}
	for index, workspaceID := range workspaces {
		seedRealSub2Inventory(
			t, database, repository.store, productCode, workspaceID,
			fmt.Sprintf("schedule-both-%d@example.test", index+1),
			3600, now.Add(2*time.Second),
		)
	}
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("automatic pickup progressed=%d err=%v", progressed, err)
	}
	order, err := repository.PickupOrder(ctx, principal, orderPublicID)
	if err != nil {
		t.Fatal(err)
	}
	if order.State != "completed" || order.DeliveredQuantity != 3 {
		t.Fatalf("pickup state=%q delivered=%d, want completed/3", order.State, order.DeliveredQuantity)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	claimed, err := repository.claimDueAutoReplenishRuns(ctx, now.Add(4*time.Second), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].State != "waiting_inventory" {
		t.Fatalf("claimed runs=%#v, want one waiting_inventory run", claimed)
	}
	completedRun, err := repository.completeAutoReplenishProcurement(ctx, claimed[0], order)
	if err != nil {
		t.Fatal(err)
	}
	if completedRun.ScheduleDebitQuantity != 1 || completedRun.ScheduleRestoredQuantity != 0 {
		t.Fatalf(
			"schedule debit/restored=%d/%d, want 1/0",
			completedRun.ScheduleDebitQuantity, completedRun.ScheduleRestoredQuantity,
		)
	}
	assertScheduleDebitState(t, database, principal.OrganizationID, cycleStarted, 0, 1, 0)

	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	type deliveredItem struct {
		id          string
		workspaceID string
	}
	rows, err := database.pool.Query(ctx, `
		SELECT item.id::text,
		       lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id=item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
		LEFT JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE pickup.public_id=$1
		ORDER BY item.ordinal`, orderPublicID)
	if err != nil {
		t.Fatal(err)
	}
	items := make([]deliveredItem, 0, len(workspaces))
	for rows.Next() {
		var item deliveredItem
		if err := rows.Scan(&item.id, &item.workspaceID); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if len(items) != 3 {
		t.Fatalf("delivered items=%d, want 3", len(items))
	}
	for index, item := range items {
		operationID, err := newSupplyID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO supply_adapter_operations(
				id, hub_id, delivery_item_id, operation, idempotency_key,
				request_digest, state, attempt, result_redacted, created_at, updated_at
			) VALUES ($1,$2::uuid,$3::uuid,'import',$4,$5,'retryable',1,'{}'::jsonb,$6,$6)`,
			operationID, config.InternalID, item.id,
			fmt.Sprintf("schedule-both-op-%d", index+1),
			sha256Hex([]byte(fmt.Sprintf("schedule-both-digest-%d", index+1))),
			now.Add(5*time.Second),
		); err != nil {
			t.Fatal(err)
		}
	}

	for index, item := range items {
		if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
			HubID: config.InternalID, HubPublicID: hub.PublicID, HubType: "sub2api",
			WorkspaceID: item.workspaceID, Class: probeClassWorkspaceDead,
			Reason: "ws_killed:sub2api", Now: now.Add(time.Duration(6+index) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		wantRemaining := 0
		wantRestored := 0
		if index == len(items)-1 {
			wantRemaining = 1
			wantRestored = 1
		}
		assertScheduleDebitState(
			t, database, principal.OrganizationID, cycleStarted,
			wantRemaining, 1, wantRestored,
		)
	}
	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: config.InternalID, HubPublicID: hub.PublicID, HubType: "sub2api",
		WorkspaceID: items[len(items)-1].workspaceID, Class: probeClassWorkspaceDead,
		Reason: "ws_killed:sub2api", Now: now.Add(10 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	assertScheduleDebitState(t, database, principal.OrganizationID, cycleStarted, 1, 1, 1)
}

func TestKillWorkspaceDuringMixedPushDoesNotReplayHealthyAccount(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "mixed-kill-inflight", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-mixed-kill-inflight"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 5000)
	settings.TargetWatermark = 2
	settings.ReplenishLimit = 2
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	deadWS := "dddddddd-dddd-4ddd-8ddd-ddddddddddd4"
	liveWS := "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeee5"
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var orderPublicID string
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orderPublicID); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, database, repository.store, productCode, deadWS, "dead-inflight@example.test", 3600, now.Add(2*time.Second))
	seedRealSub2Inventory(t, database, repository.store, productCode, liveWS, "live-inflight@example.test", 3600, now.Add(2*time.Second))
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("automatic pickup progressed=%d err=%v", progressed, err)
	}
	// Enqueue the push job without draining so the in-flight adapter can wrap import.
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1 AND completed_at IS NULL`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	claimed, err := repository.claimDueAutoReplenishRuns(ctx, now.Add(5*time.Second), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].State != "pushing" {
		t.Fatalf("claimed runs=%#v, want one pushing run", claimed)
	}
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	baseAdapter, err := NewCustomerHubHTTPAdapter(config, hub.Client())
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	releasePush := func() { releaseOnce.Do(func() { close(release) }) }
	defer releasePush()
	adapter := &blockingMixedPushAdapter{
		inner: baseAdapter, blockWorkspace: deadWS,
		started: started, release: release,
		calls: map[string]int{}, startOnce: &startOnce,
	}
	session, err := repository.preparePickupPushSession(ctx, principal, orderPublicID, config, adapter, now.Add(6*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	pushErr := make(chan error, 1)
	go func() {
		_, executeErr := repository.executePickupPushSession(ctx, principal, config, adapter, now.Add(6*time.Second), session)
		pushErr <- executeErr
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		releasePush()
		t.Fatal("mixed push did not reach blocked workspace import")
	}
	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: config.InternalID, HubPublicID: hub.PublicID, HubType: "sub2api",
		WorkspaceID: deadWS, Class: probeClassWorkspaceDead, Reason: "ws_killed:sub2api",
		Now: now.Add(7 * time.Second),
	}); err != nil {
		releasePush()
		t.Fatal(err)
	}
	releasePush()
	select {
	case err := <-pushErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight mixed push did not finish after release")
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(8*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if adapter.callCount(liveWS) != 1 || adapter.callCount(deadWS) != 1 {
		t.Fatalf("in-flight adapter calls live/dead=%d/%d, want 1/1", adapter.callCount(liveWS), adapter.callCount(deadWS))
	}
	if hub.imports.Load() != 1 {
		t.Fatalf("healthy Hub imports=%d, want exactly 1", hub.imports.Load())
	}
	var runState string
	var completedAt *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&runState, &completedAt); err != nil {
		t.Fatal(err)
	}
	if runState != "succeeded" || completedAt == nil {
		t.Fatalf("in-flight mixed run state=%q completed=%v, want succeeded/completed", runState, completedAt)
	}
	var running int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM supply_adapter_operations
		WHERE hub_id=$1::uuid AND state IN ('running','retryable')`, config.InternalID).Scan(&running); err != nil {
		t.Fatal(err)
	}
	if running != 0 {
		t.Fatalf("in-flight mixed push left %d running/retryable operations", running)
	}
}

type blockingMixedPushAdapter struct {
	inner          SupplyImportAdapter
	blockWorkspace string
	started        chan struct{}
	release        chan struct{}
	startOnce      *sync.Once
	mu             sync.Mutex
	calls          map[string]int
}

func (adapter *blockingMixedPushAdapter) Import(ctx context.Context, operation SupplyImportOperation) (SupplyImportReceipt, error) {
	workspaceID := strings.ToLower(strings.TrimSpace(operation.Item.WorkspaceID))
	adapter.mu.Lock()
	adapter.calls[workspaceID]++
	adapter.mu.Unlock()
	if workspaceID == strings.ToLower(strings.TrimSpace(adapter.blockWorkspace)) {
		adapter.startOnce.Do(func() { close(adapter.started) })
		select {
		case <-adapter.release:
			return SupplyImportReceipt{}, fmt.Errorf("dead workspace import interrupted by kill")
		case <-ctx.Done():
			return SupplyImportReceipt{}, ctx.Err()
		}
	}
	return adapter.inner.Import(ctx, operation)
}

func (adapter *blockingMixedPushAdapter) callCount(workspaceID string) int {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.calls[strings.ToLower(strings.TrimSpace(workspaceID))]
}

func assertAutoReplenishScheduleCycle(t *testing.T, database *SupplyPostgres, organizationID string, wantCycle time.Time, wantRemaining int) {
	t.Helper()
	var gotCycle time.Time
	var gotRemaining int
	if err := database.pool.QueryRow(context.Background(), `
		SELECT schedule_cycle_started_at, schedule_remaining_quantity
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, organizationID).Scan(&gotCycle, &gotRemaining); err != nil {
		t.Fatal(err)
	}
	if !gotCycle.Equal(wantCycle) || gotRemaining != wantRemaining {
		t.Fatalf("schedule cycle=%s remaining=%d, want %s/%d", gotCycle, gotRemaining, wantCycle, wantRemaining)
	}
}

func assertScheduleDebitState(
	t *testing.T,
	database *SupplyPostgres,
	organizationID string,
	wantCycle time.Time,
	wantRemaining, wantDebit, wantRestored int,
) {
	t.Helper()
	var cycle time.Time
	var remaining, debit, restored int
	if err := database.pool.QueryRow(context.Background(), `
		SELECT settings.schedule_cycle_started_at, settings.schedule_remaining_quantity,
		       run.schedule_debit_quantity, run.schedule_restored_quantity
		FROM customer_auto_replenish_settings settings
		JOIN customer_auto_replenish_runs run
		  ON run.organization_id=settings.organization_id
		WHERE settings.organization_id=$1`, organizationID).Scan(
		&cycle, &remaining, &debit, &restored,
	); err != nil {
		t.Fatal(err)
	}
	if !cycle.Equal(wantCycle) || remaining != wantRemaining || debit != wantDebit || restored != wantRestored {
		t.Fatalf(
			"schedule state cycle=%s remaining/debit/restored=%d/%d/%d, want %s %d/%d/%d",
			cycle, remaining, debit, restored, wantCycle,
			wantRemaining, wantDebit, wantRestored,
		)
	}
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
		Password:         "integration-test-password-123",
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
	if balanceFen > 0 {
		if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: balanceFen, Note: "auto_replenish_test"}, now); err != nil {
			store.Close()
			database.Close()
			t.Fatal(err)
		}
	}

	imports := &atomic.Int32{}
	importStatus := &atomic.Int32{}
	trendReads := &atomic.Int32{}
	importStatus.Store(http.StatusOK)
	hubServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if r.Method == http.MethodGet && (r.URL.Path == sub2DashboardSnapshotV2Path || r.URL.Path == sub2DashboardTrendPath) {
			trendReads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"trend":[]}}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == sub2HealthPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"pages":1}}`))
			return
		}
		if r.URL.Path != sub2ImportPath && strings.HasPrefix(r.URL.Path, sub2HealthPath+"/") {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				_, _ = w.Write([]byte(`{"data":{"id":7001,"group_ids":[1]}}`))
			case http.MethodPut:
				_, _ = w.Write([]byte(`{"data":{"id":7001}}`))
			default:
				http.Error(w, "unexpected account request", http.StatusBadRequest)
			}
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == sub2ImportPath {
			imports.Add(1)
			if status := int(importStatus.Load()); status != http.StatusOK {
				http.Error(w, "temporary hub failure", status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"updated":0,"failed":0,"account_id":7001}`))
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
		imports: imports, importStatus: importStatus, trendReads: trendReads,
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

// forceAutoReplenishScheduleDue is used by historical integration scenarios
// that begin after an already-planned timer slot. New settings intentionally
// wait a full interval before their first scheduled run.
func forceAutoReplenishScheduleDue(t *testing.T, database *SupplyPostgres, organizationID string, dueAt time.Time) {
	t.Helper()
	if _, err := database.pool.Exec(context.Background(), `
		UPDATE customer_auto_replenish_settings
		SET next_schedule_at=$2,
		    schedule_cycle_started_at=NULL,
		    schedule_remaining_quantity=0
		WHERE organization_id=$1`, organizationID, dueAt.UTC()); err != nil {
		t.Fatal(err)
	}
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
