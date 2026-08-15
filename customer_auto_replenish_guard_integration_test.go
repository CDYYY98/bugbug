package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAutoReplenishPolicySaveBeforeRunInsertFencesOldGeneration(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-save-before-insert", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-guard-save-before-insert"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}

	hookCalls := 0
	autoReplenishBeforeRunInsertTestHook = func(liveAutoReplenishPolicy) {
		hookCalls++
		settings.Enabled = false
		if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { autoReplenishBeforeRunInsertTestHook = nil })

	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(2*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if hookCalls != 1 {
		t.Fatalf("before-insert hook calls=%d, want 1", hookCalls)
	}
	var runs, openProcurement int
	var enabled bool
	var state, trigger string
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE procurement_completed_at IS NULL)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&runs, &openProcurement); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT enabled, policy_state, last_trigger_reason
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&enabled, &state, &trigger); err != nil {
		t.Fatal(err)
	}
	if runs != 0 || openProcurement != 0 {
		t.Fatalf("old policy created runs/open procurement=%d/%d", runs, openProcurement)
	}
	if enabled || state != "disabled" || trigger != "disabled_by_customer" {
		t.Fatalf("new settings overwritten: enabled=%v state=%q trigger=%q", enabled, state, trigger)
	}
}

func TestAutoReplenishSaveAfterBalanceGuardBeforeDeferFencesOldRun(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-save-before-defer", 100)
	ctx := context.Background()
	productCode := "auto-replenish-guard-save-before-defer"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}

	hookCalls := 0
	autoReplenishBeforeOrderingDeferTestHook = func(CustomerAutoReplenishRun) {
		hookCalls++
		settings.Enabled = false
		if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { autoReplenishBeforeOrderingDeferTestHook = nil })

	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(2*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if hookCalls != 1 {
		t.Fatalf("before-defer hook calls=%d, want 1", hookCalls)
	}
	var runState, policyState, trigger string
	var completedAt, procurementCompletedAt *time.Time
	var enabled bool
	if err := database.pool.QueryRow(ctx, `
		SELECT run.state, run.completed_at, run.procurement_completed_at,
		       settings.enabled, settings.policy_state, settings.last_trigger_reason
		FROM customer_auto_replenish_runs run
		JOIN customer_auto_replenish_settings settings
		  ON settings.organization_id=run.organization_id
		WHERE run.organization_id=$1`, principal.OrganizationID).Scan(
		&runState, &completedAt, &procurementCompletedAt,
		&enabled, &policyState, &trigger,
	); err != nil {
		t.Fatal(err)
	}
	if runState != "cancelled" || completedAt == nil || procurementCompletedAt == nil {
		t.Fatalf("old run state=%q completed=%v procurement_completed=%v", runState, completedAt, procurementCompletedAt)
	}
	if enabled || policyState != "disabled" || trigger != "disabled_by_customer" {
		t.Fatalf("new settings overwritten: enabled=%v state=%q trigger=%q", enabled, policyState, trigger)
	}
	var orders, holds int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_pickup_orders WHERE organization_id=$1`,
		principal.OrganizationID,
	).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_wallet_holds hold
		JOIN customer_wallets wallet ON wallet.id=hold.wallet_id
		WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if orders != 0 || holds != 0 {
		t.Fatalf("stale balance path created orders/holds=%d/%d", orders, holds)
	}
}

func TestAutoReplenishBlockedBalanceRetryRejectsChangedSettingsGeneration(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-generation", 100)
	ctx := context.Background()
	productCode := "auto-replenish-guard-generation"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	settings.TriggerMode = autoReplenishTriggerSchedule
	settings.ReplenishOnSchedule = true
	settings.ReplenishOnETA = false
	settings.ScheduleIntervalMinutes = 50
	settings.ScheduleQuantity = 1
	settings.ReplenishLimit = 1
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	var runID, runState string
	var runSettingsVersion, currentSettingsVersion int64
	var runCycle *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT run.id, run.state, run.settings_version, settings.version,
		       run.schedule_cycle_started_at
		FROM customer_auto_replenish_runs run
		JOIN customer_auto_replenish_settings settings
		  ON settings.organization_id=run.organization_id
		WHERE run.organization_id=$1`, principal.OrganizationID).Scan(
		&runID, &runState, &runSettingsVersion, &currentSettingsVersion, &runCycle,
	); err != nil {
		t.Fatal(err)
	}
	if runState != "blocked_balance" || runCycle == nil {
		t.Fatalf("initial run state=%q cycle=%v, want blocked_balance with schedule cycle", runState, runCycle)
	}
	if runSettingsVersion != currentSettingsVersion {
		t.Fatalf("initial generation run/settings=%d/%d", runSettingsVersion, currentSettingsVersion)
	}

	settings.TriggerMode = autoReplenishTriggerWatermark
	settings.ReplenishOnSchedule = false
	settings.ReplenishOnETA = true
	settings.ScheduleIntervalMinutes = 75
	settings.ScheduleQuantity = 3
	settings.LowWatermark = 2
	settings.TargetWatermark = 6
	settings.ReplenishLimit = 4
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	var changedSettingsVersion int64
	var replenishOnSchedule, replenishOnETA bool
	var scheduleInterval, scheduleQuantity, lowWatermark, targetWatermark, replenishLimit, scheduleRemaining int
	var currentCycle *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT version, replenish_on_schedule, replenish_on_eta,
		       schedule_interval_minutes, schedule_quantity,
		       low_watermark, target_watermark, replenish_limit,
		       schedule_cycle_started_at, schedule_remaining_quantity
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&changedSettingsVersion, &replenishOnSchedule, &replenishOnETA,
		&scheduleInterval, &scheduleQuantity, &lowWatermark, &targetWatermark,
		&replenishLimit, &currentCycle, &scheduleRemaining,
	); err != nil {
		t.Fatal(err)
	}
	if changedSettingsVersion <= runSettingsVersion {
		t.Fatalf("settings generation did not advance: old=%d new=%d", runSettingsVersion, changedSettingsVersion)
	}
	if replenishOnSchedule || !replenishOnETA || scheduleInterval != 75 || scheduleQuantity != 3 ||
		lowWatermark != 2 || targetWatermark != 6 || replenishLimit != 4 ||
		currentCycle != nil || scheduleRemaining != 0 {
		t.Fatalf(
			"changed settings not stored: schedule=%v eta=%v interval=%d quantity=%d watermarks=%d/%d limit=%d cycle=%v remaining=%d",
			replenishOnSchedule, replenishOnETA, scheduleInterval, scheduleQuantity,
			lowWatermark, targetWatermark, replenishLimit, currentCycle, scheduleRemaining,
		)
	}

	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 1000, Note: "wake stale generation",
	}, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	var completedAt, procurementCompletedAt *time.Time
	var pickupOrderID *string
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at, procurement_completed_at, pickup_order_public_id
		FROM customer_auto_replenish_runs
		WHERE id=$1`, runID).Scan(
		&runState, &completedAt, &procurementCompletedAt, &pickupOrderID,
	); err != nil {
		t.Fatal(err)
	}
	if runState != "cancelled" || completedAt == nil || procurementCompletedAt == nil || pickupOrderID != nil {
		t.Fatalf(
			"stale generation run state=%q completed=%v procurement=%v order=%v",
			runState, completedAt, procurementCompletedAt, pickupOrderID,
		)
	}

	var orders, holds int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_pickup_orders
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_wallet_holds hold
		JOIN customer_wallets wallet ON wallet.id=hold.wallet_id
		WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if orders != 0 || holds != 0 {
		t.Fatalf("stale generation retry created orders/holds=%d/%d", orders, holds)
	}
}

func TestAutoReplenishOrderingGuardBlocksPriceIncreasePastBudget(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-budget", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-guard-budget"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings(productCode, hub.PublicID, 500), now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	run := claimSingleAutoReplenishFencingRun(t, repository, now)
	if _, err := database.pool.Exec(ctx, `UPDATE customer_products SET price_fen=600 WHERE code=$1`, productCode); err != nil {
		t.Fatal(err)
	}
	_, err := repository.CreatePickupOrderEx(ctx, run.Principal, CreatePickupOrderInput{
		ProductCode: productCode, Quantity: 1,
		IdempotencyKey: "auto-replenish:" + run.PublicID, Source: pickupSourceAutoReplenish,
		AutoReplenishGuard: &AutoReplenishOrderGuard{RunID: run.InternalID, RunVersion: run.RunVersion},
	}, now.Add(time.Second))
	if !errors.Is(err, ErrPickupBudget) {
		t.Fatalf("guard error=%v, want ErrPickupBudget", err)
	}
	var orders, holds int
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_pickup_orders WHERE organization_id=$1`, principal.OrganizationID).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_wallet_holds hold
		JOIN customer_wallets wallet ON wallet.id=hold.wallet_id
		WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if orders != 0 || holds != 0 {
		t.Fatalf("budget guard created orders/holds=%d/%d", orders, holds)
	}
}

func TestAutoReplenishBudgetDriftReleasesProcurementSlot(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-budget-slot", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-guard-budget-slot"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	run := claimSingleAutoReplenishFencingRun(t, repository, now)
	if _, err := database.pool.Exec(ctx, `UPDATE customer_products SET price_fen=600 WHERE code=$1`, productCode); err != nil {
		t.Fatal(err)
	}
	if err := repository.advanceAutoReplenishRun(ctx, run, now.Add(time.Second), hub.Client()); err != nil {
		t.Fatal(err)
	}
	var state string
	var completedAt, procurementCompletedAt *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at, procurement_completed_at
		FROM customer_auto_replenish_runs WHERE id=$1`, run.InternalID).Scan(
		&state, &completedAt, &procurementCompletedAt,
	); err != nil {
		t.Fatal(err)
	}
	if state != "blocked_budget" || completedAt == nil || procurementCompletedAt == nil {
		t.Fatalf("budget run state=%q completed=%v procurement_completed=%v", state, completedAt, procurementCompletedAt)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE customer_products SET price_fen=500 WHERE code=$1`, productCode); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if progressed, err := repository.ProcessAutoReplenishRound(ctx, now.Add(2*time.Minute), 50, hub.Client()); err != nil || progressed < 1 {
		t.Fatalf("new procurement after budget block progressed=%d err=%v", progressed, err)
	}
	var runCount int
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_auto_replenish_runs WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 2 {
		t.Fatalf("runs after budget recovery=%d, want 2", runCount)
	}
}

func TestBalanceWakeDoesNotInvertOrderingLocks(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-topup-lock-order", 100)
	ctx := context.Background()
	productCode := "auto-replenish-guard-topup-lock-order"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings(productCode, hub.PublicID, 500), now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET state='blocked_balance', next_attempt_at=clock_timestamp()+interval '1 hour'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}

	blocker, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			_ = blocker.Rollback(ctx)
		}
	}()
	var runID string
	if err := blocker.QueryRow(ctx, `
		SELECT id FROM customer_auto_replenish_runs
		WHERE organization_id=$1 FOR UPDATE`, principal.OrganizationID).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	topupErr := make(chan error, 1)
	go func() {
		_, err := repository.AdminTopup(ctx, AdminTopupInput{
			Account: principal.Email, AmountFen: 1000, Note: "lock order regression",
		}, now.Add(time.Second))
		topupErr <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	credited := false
	for time.Now().Before(deadline) {
		var balance int64
		if err := database.pool.QueryRow(ctx, `
			SELECT posted_balance_fen FROM customer_wallets
			WHERE organization_id=$1`, principal.OrganizationID).Scan(&balance); err != nil {
			t.Fatal(err)
		}
		if balance == 1100 {
			credited = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !credited {
		t.Fatal("topup could not commit while the auto-replenish run row was locked")
	}

	walletCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var walletID string
	if err := blocker.QueryRow(walletCtx, `
		SELECT id FROM customer_wallets
		WHERE organization_id=$1 FOR UPDATE`, principal.OrganizationID).Scan(&walletID); err != nil {
		t.Fatalf("run holder could not acquire wallet after topup commit: %v", err)
	}
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	released = true
	select {
	case err := <-topupErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("topup wake did not finish after the run lock was released")
	}
}

func TestAutoReplenishOrderingGuardRejectsChangedConfiguration(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-config", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-guard-config"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	run := claimSingleAutoReplenishFencingRun(t, repository, now)
	settings.Enabled = false
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err := repository.CreatePickupOrderEx(ctx, run.Principal, CreatePickupOrderInput{
		ProductCode: productCode, Quantity: 1,
		IdempotencyKey: "auto-replenish:" + run.PublicID, Source: pickupSourceAutoReplenish,
		AutoReplenishGuard: &AutoReplenishOrderGuard{RunID: run.InternalID, RunVersion: run.RunVersion},
	}, now.Add(2*time.Second))
	if !errors.Is(err, ErrAutoReplenishConfigChanged) {
		t.Fatalf("guard error=%v, want ErrAutoReplenishConfigChanged", err)
	}
}

func TestAutoReplenishOrderingGuardRejectsDisabledOldProductAfterSwitch(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-disabled-old-product", 5000)
	ctx := context.Background()
	oldProduct := "auto-replenish-guard-disabled-old-product"
	settings := liveAutoReplenishTestSettings(oldProduct, hub.PublicID, 500)
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, oldProduct, now)
	run := claimSingleAutoReplenishFencingRun(t, repository, now)
	newProduct := oldProduct + "-new"
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: newProduct, Name: newProduct, FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	settings.ProductCode = newProduct
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE customer_products SET enabled=FALSE WHERE code=$1`, oldProduct); err != nil {
		t.Fatal(err)
	}
	if err := repository.advanceAutoReplenishRun(ctx, run, now.Add(3*time.Second), hub.Client()); err != nil {
		t.Fatal(err)
	}
	var state string
	var completedAt, procurementCompletedAt *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at, procurement_completed_at
		FROM customer_auto_replenish_runs WHERE id=$1`, run.InternalID).Scan(
		&state, &completedAt, &procurementCompletedAt,
	); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" || completedAt == nil || procurementCompletedAt == nil {
		t.Fatalf("old disabled product run state=%q completed=%v procurement=%v", state, completedAt, procurementCompletedAt)
	}
}

func TestAutoReplenishConfigurationDriftCancelsOnlyOldRun(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-cancel", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-guard-cancel"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	run := claimSingleAutoReplenishFencingRun(t, repository, now)
	settings.Enabled = false
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := repository.advanceAutoReplenishRun(ctx, run, now.Add(2*time.Second), hub.Client()); err != nil {
		t.Fatal(err)
	}
	var runState, policyState, trigger string
	var completedAt *time.Time
	var enabled bool
	if err := database.pool.QueryRow(ctx, `
		SELECT run.state, run.completed_at, settings.enabled,
		       settings.policy_state, settings.last_trigger_reason
		FROM customer_auto_replenish_runs run
		JOIN customer_auto_replenish_settings settings
		  ON settings.organization_id=run.organization_id
		WHERE run.id=$1`, run.InternalID).Scan(
		&runState, &completedAt, &enabled, &policyState, &trigger,
	); err != nil {
		t.Fatal(err)
	}
	if runState != "cancelled" || completedAt == nil {
		t.Fatalf("old run state=%q completed=%v, want cancelled/completed", runState, completedAt)
	}
	if enabled || policyState != "disabled" || trigger != "disabled_by_customer" {
		t.Fatalf("new settings were overwritten: enabled=%v state=%q trigger=%q", enabled, policyState, trigger)
	}
	var orders int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_pickup_orders
		WHERE organization_id=$1 AND source=$2`,
		principal.OrganizationID, pickupSourceAutoReplenish,
	).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders != 0 {
		t.Fatalf("configuration drift created %d orphan orders", orders)
	}
	var procurementCompletedAt *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT procurement_completed_at
		FROM customer_auto_replenish_runs
		WHERE id=$1`, run.InternalID).Scan(&procurementCompletedAt); err != nil {
		t.Fatal(err)
	}
	if procurementCompletedAt == nil {
		t.Fatal("cancelled pre-order run still occupies the procurement slot")
	}
	settings.Enabled = true
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if progressed, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil || progressed < 1 {
		t.Fatalf("new configuration could not start after old run cancellation: progressed=%d err=%v", progressed, err)
	}
	var runCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 2 {
		t.Fatalf("runs after re-enable=%d, want old cancelled plus one new run", runCount)
	}
}

func TestIdempotentAutoReplenishOrderAttachDoesNotOverwriteNewSettings(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "guard-attach", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-guard-attach"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	run := claimSingleAutoReplenishFencingRun(t, repository, now)
	order, err := repository.CreatePickupOrderEx(ctx, run.Principal, CreatePickupOrderInput{
		ProductCode: productCode, Quantity: 1,
		IdempotencyKey: "auto-replenish:" + run.PublicID, Source: pickupSourceAutoReplenish,
		AutoReplenishGuard: &AutoReplenishOrderGuard{RunID: run.InternalID, RunVersion: run.RunVersion},
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	settings.Enabled = false
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := repository.advanceAutoReplenishRun(ctx, run, now.Add(3*time.Second), hub.Client()); err != nil {
		t.Fatal(err)
	}
	var attachedOrder, policyState, trigger string
	var enabled bool
	if err := database.pool.QueryRow(ctx, `
		SELECT COALESCE(run.pickup_order_public_id, ''), settings.enabled,
		       settings.policy_state, settings.last_trigger_reason
		FROM customer_auto_replenish_runs run
		JOIN customer_auto_replenish_settings settings
		  ON settings.organization_id=run.organization_id
		WHERE run.id=$1`, run.InternalID).Scan(
		&attachedOrder, &enabled, &policyState, &trigger,
	); err != nil {
		t.Fatal(err)
	}
	if attachedOrder != order.PublicID {
		t.Fatalf("idempotent order was not attached: got=%q want=%q", attachedOrder, order.PublicID)
	}
	if enabled || policyState != "disabled" || trigger != "disabled_by_customer" {
		t.Fatalf("order attach overwrote new settings: enabled=%v state=%q trigger=%q", enabled, policyState, trigger)
	}
}
