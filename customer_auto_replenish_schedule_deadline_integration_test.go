package main

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func scheduleDeadlineSettings(productCode, hubID string, intervalMinutes, quantity int, budgetFen int64) CustomerAutoReplenishSettings {
	settings := liveAutoReplenishTestSettings(productCode, hubID, budgetFen)
	settings.TriggerMode = autoReplenishTriggerSchedule
	settings.ReplenishOnETA = false
	settings.ReplenishOnSchedule = true
	settings.ScheduleIntervalMinutes = intervalMinutes
	settings.ScheduleQuantity = quantity
	settings.ReplenishLimit = quantity
	settings.TargetWatermark = quantity
	settings.CooldownMinutes = 1
	return settings
}

func forceScheduleNextDue(t *testing.T, database *SupplyPostgres, organizationID string, due time.Time) {
	t.Helper()
	if _, err := database.pool.Exec(context.Background(), `
		UPDATE customer_auto_replenish_settings
		SET next_schedule_at=$2,
		    next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, organizationID, due); err != nil {
		t.Fatal(err)
	}
}

func forceAutoReplenishRunsDue(t *testing.T, database *SupplyPostgres, organizationID string) {
	t.Helper()
	if _, err := database.pool.Exec(context.Background(), `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1 AND completed_at IS NULL`, organizationID); err != nil {
		t.Fatal(err)
	}
}

func readScheduleDeadlineState(t *testing.T, database *SupplyPostgres, organizationID string) (cycle time.Time, remaining int, next time.Time, reason string) {
	t.Helper()
	if err := database.pool.QueryRow(context.Background(), `
		SELECT schedule_cycle_started_at, schedule_remaining_quantity, next_schedule_at, last_trigger_reason
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, organizationID).Scan(&cycle, &remaining, &next, &reason); err != nil {
		t.Fatal(err)
	}
	return cycle, remaining, next, reason
}

func TestScheduleDeadlineEarlyCompleteWaitsForHardInterval(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-early", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-early"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 40, 1, 5000), now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	seedRealSub2Inventory(t, database, repository.store, productCode, "workspace-deadline-early", "deadline-early@example.test", 3600, now.Add(time.Second))
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(2*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("fulfill progressed=%d err=%v", progressed, err)
	}
	forceAutoReplenishRunsDue(t, database, principal.OrganizationID)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var remaining, runCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT settings.schedule_remaining_quantity,
		       (SELECT count(*) FROM customer_auto_replenish_runs WHERE organization_id=settings.organization_id)
		FROM customer_auto_replenish_settings settings
		WHERE settings.organization_id=$1`, principal.OrganizationID).Scan(&remaining, &runCount); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 || runCount != 1 {
		t.Fatalf("early complete remaining/runs=%d/%d, want 0/1", remaining, runCount)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(5*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_auto_replenish_runs WHERE organization_id=$1`,
		principal.OrganizationID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 1 {
		t.Fatalf("hard interval created extra run=%d before next slot", runCount)
	}

	forceScheduleNextDue(t, database, principal.OrganizationID, time.Now().UTC().Add(-time.Second))
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(6*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var newOpenQty int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*),
		       COALESCE(max(requested_quantity) FILTER (WHERE procurement_completed_at IS NULL), 0)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount, &newOpenQty); err != nil {
		t.Fatal(err)
	}
	if runCount != 2 || newOpenQty != 1 {
		t.Fatalf("due slot runs/open_qty=%d/%d, want 2/1", runCount, newOpenQty)
	}
}

func TestScheduleDeadlineReleasesPartialProcurementAndStartsFreshQuantity(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-partial", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-partial"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 40, 2, 5000), now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var oldOrderID, oldRunID string
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id, public_id
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&oldOrderID, &oldRunID); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, database, repository.store, productCode, "workspace-deadline-partial", "deadline-partial@example.test", 3600, now.Add(2*time.Second))
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("partial fulfill progressed=%d err=%v", progressed, err)
	}
	hub.importStatus.Store(http.StatusServiceUnavailable)
	forceAutoReplenishRunsDue(t, database, principal.OrganizationID)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	due := time.Now().UTC().Add(-time.Second)
	forceScheduleNextDue(t, database, principal.OrganizationID, due)
	forceAutoReplenishRunsDue(t, database, principal.OrganizationID)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(5*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	oldOrder, err := repository.PickupOrder(ctx, principal, oldOrderID)
	if err != nil {
		t.Fatal(err)
	}
	if oldOrder.State != "cancelled" || oldOrder.DeliveredQuantity != 1 || oldOrder.OutstandingQuantity != 0 {
		t.Fatalf("released order state=%q delivered/outstanding=%d/%d", oldOrder.State, oldOrder.DeliveredQuantity, oldOrder.OutstandingQuantity)
	}

	var oldState string
	var oldCompleted, oldProcurement *time.Time
	var oldDelivered int
	if err := database.pool.QueryRow(ctx, `
		SELECT state, completed_at, procurement_completed_at, delivered_quantity
		FROM customer_auto_replenish_runs
		WHERE public_id=$1`, oldRunID).Scan(&oldState, &oldCompleted, &oldProcurement, &oldDelivered); err != nil {
		t.Fatal(err)
	}
	if oldProcurement == nil || oldCompleted != nil || oldDelivered != 1 {
		t.Fatalf("old run procurement=%v completed=%v delivered=%d state=%q", oldProcurement, oldCompleted, oldDelivered, oldState)
	}
	if oldState != "pushing" && oldState != "retryable" && oldState != "blocked_hub" {
		t.Fatalf("old run state=%q, want detached push", oldState)
	}

	var runCount, openQty, remaining int
	var reason string
	if err := database.pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM customer_auto_replenish_runs WHERE organization_id=$1),
		       COALESCE((SELECT requested_quantity FROM customer_auto_replenish_runs
		                 WHERE organization_id=$1 AND procurement_completed_at IS NULL), 0),
		       settings.schedule_remaining_quantity, settings.last_trigger_reason
		FROM customer_auto_replenish_settings settings
		WHERE settings.organization_id=$1`, principal.OrganizationID).Scan(
		&runCount, &openQty, &remaining, &reason,
	); err != nil {
		t.Fatal(err)
	}
	if runCount < 2 || openQty != 2 {
		t.Fatalf("fresh cycle runs/open_qty=%d/%d, want >=2/2", runCount, openQty)
	}
	if remaining > 2 {
		t.Fatalf("fresh cycle remaining=%d reason=%q, want at most schedule quantity 2", remaining, reason)
	}
	_, _, next, _ := readScheduleDeadlineState(t, database, principal.OrganizationID)
	if !next.After(time.Now().UTC().Add(-time.Minute)) {
		t.Fatalf("rolled next_schedule_at=%s, want a future slot", next)
	}
}

func TestScheduleDeadlineMissedIntervalsOpenOneFreshCycle(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-missed", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-missed"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 20, 2, 5000), now); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(-40 * time.Minute).Truncate(time.Microsecond)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET schedule_remaining_quantity=1,
		    schedule_cycle_started_at=$2,
		    next_schedule_at=$3,
		    next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`,
		principal.OrganizationID, due.Add(-20*time.Minute), due,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	cycle, remaining, next, reason := readScheduleDeadlineState(t, database, principal.OrganizationID)
	if remaining != 2 {
		t.Fatalf("missed-slot remaining=%d reason=%q, want fresh 2", remaining, reason)
	}
	if !cycle.Equal(due) {
		t.Fatalf("missed-slot cycle=%s, want due slot %s", cycle.UTC(), due.UTC())
	}
	wantNext := nextFixedAutoReplenishSchedule(due, 20, time.Now().UTC())
	if next.Before(wantNext.Add(-2*time.Second)) || next.After(wantNext.Add(2*time.Second)) {
		t.Fatalf("missed-slot next=%s, want ~%s", next, wantNext)
	}
	var openQty int
	if err := database.pool.QueryRow(ctx, `
		SELECT COALESCE(max(requested_quantity) FILTER (WHERE procurement_completed_at IS NULL), 0)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&openQty); err != nil {
		t.Fatal(err)
	}
	if openQty != 2 {
		t.Fatalf("missed-slot open qty=%d, want 2", openQty)
	}
}

func TestScheduleDeadlineKillDoesNotAddToNewCycleRemaining(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-kill", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-kill"
	workspaceID := "dddddddd-dddd-4ddd-8ddd-ddddddddddd4"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 40, 1, 5000), now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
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
	seedRealSub2Inventory(t, database, repository.store, productCode, workspaceID, "deadline-kill@example.test", 3600, now.Add(2*time.Second))
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("fulfill progressed=%d err=%v", progressed, err)
	}
	forceAutoReplenishRunsDue(t, database, principal.OrganizationID)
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

	forceScheduleNextDue(t, database, principal.OrganizationID, time.Now().UTC().Add(-time.Second))
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(5*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	cycle, remaining, _, _ := readScheduleDeadlineState(t, database, principal.OrganizationID)
	if remaining != 1 {
		t.Fatalf("rolled remaining=%d, want 1 before kill", remaining)
	}

	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: config.InternalID, HubPublicID: hub.PublicID, HubType: "sub2api",
		WorkspaceID: workspaceID, Class: probeClassWorkspaceDead, Reason: "ws_killed:sub2api",
		Now: now.Add(6 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	assertAutoReplenishScheduleCycle(t, database, principal.OrganizationID, cycle, remaining)
	_ = itemID
}

func TestScheduleDeadlineCooldownDoesNotBlockDueSlot(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-cooldown", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-cooldown"
	settings := scheduleDeadlineSettings(productCode, hub.PublicID, 20, 1, 5000)
	settings.CooldownMinutes = 10080
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	seedRealSub2Inventory(t, database, repository.store, productCode, "workspace-deadline-cooldown", "deadline-cooldown@example.test", 3600, now.Add(time.Second))
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(2*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("fulfill progressed=%d err=%v", progressed, err)
	}
	forceAutoReplenishRunsDue(t, database, principal.OrganizationID)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	forceScheduleNextDue(t, database, principal.OrganizationID, time.Now().UTC().Add(-time.Second))
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(5*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var openQty int
	if err := database.pool.QueryRow(ctx, `
		SELECT COALESCE(max(requested_quantity) FILTER (WHERE procurement_completed_at IS NULL), 0)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&openQty); err != nil {
		t.Fatal(err)
	}
	if openQty != 1 {
		t.Fatalf("cooldown blocked due slot open_qty=%d, want 1", openQty)
	}
}

func TestScheduleDeadlineDoesNotCancelDetachedCompletedOrder(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-detached", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-detached"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 40, 1, 5000), now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	seedRealSub2Inventory(t, database, repository.store, productCode, "workspace-deadline-detached", "deadline-detached@example.test", 3600, now.Add(time.Second))
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(2*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var oldOrderID string
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&oldOrderID); err != nil {
		t.Fatal(err)
	}
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("fulfill progressed=%d err=%v", progressed, err)
	}
	hub.importStatus.Store(http.StatusServiceUnavailable)
	forceAutoReplenishRunsDue(t, database, principal.OrganizationID)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(4*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	oldOrder, err := repository.PickupOrder(ctx, principal, oldOrderID)
	if err != nil {
		t.Fatal(err)
	}
	if oldOrder.State != "completed" {
		t.Fatalf("setup order state=%q, want completed", oldOrder.State)
	}
	forceScheduleNextDue(t, database, principal.OrganizationID, time.Now().UTC().Add(-time.Second))
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(5*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	oldOrder, err = repository.PickupOrder(ctx, principal, oldOrderID)
	if err != nil {
		t.Fatal(err)
	}
	if oldOrder.State != "completed" {
		t.Fatalf("detached due slot cancelled completed order: %q", oldOrder.State)
	}
	var runCount, openQty int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE procurement_completed_at IS NULL)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount, &openQty); err != nil {
		t.Fatal(err)
	}
	if runCount < 2 || openQty != 1 {
		t.Fatalf("detached due slot runs/open=%d/%d, want >=2/1", runCount, openQty)
	}
}

func TestScheduleDeadlineUnstartedRunOpensFreshCycleDespiteLongCooldown(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-unstarted", 0)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-unstarted"
	settings := scheduleDeadlineSettings(productCode, hub.PublicID, 20, 1, 5000)
	settings.CooldownMinutes = 10080
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var firstRunID, firstPickup string
	var firstState string
	if err := database.pool.QueryRow(ctx, `
		SELECT public_id, state, COALESCE(pickup_order_public_id, '')
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&firstRunID, &firstState, &firstPickup); err != nil {
		t.Fatal(err)
	}
	if firstPickup != "" {
		t.Fatalf("unstarted setup created pickup %q state=%q", firstPickup, firstState)
	}

	forceScheduleNextDue(t, database, principal.OrganizationID, time.Now().UTC().Add(-time.Second))
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "deadline unstarted topup",
	}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(3*time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	var runCount, openCount int
	var oldState string
	var oldCompleted, oldProcurement *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE procurement_completed_at IS NULL),
		       max(state) FILTER (WHERE public_id=$2),
		       max(completed_at) FILTER (WHERE public_id=$2),
		       max(procurement_completed_at) FILTER (WHERE public_id=$2)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID, firstRunID).Scan(
		&runCount, &openCount, &oldState, &oldCompleted, &oldProcurement,
	); err != nil {
		t.Fatal(err)
	}
	if runCount != 2 || openCount != 1 {
		t.Fatalf("unstarted deadline runs/open=%d/%d, want 2/1", runCount, openCount)
	}
	if oldState != "cancelled" || oldCompleted == nil || oldProcurement == nil {
		t.Fatalf("unstarted old run state=%q completed=%v procurement=%v", oldState, oldCompleted, oldProcurement)
	}
	var lastExec *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT last_execution_at
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&lastExec); err != nil {
		t.Fatal(err)
	}
	if lastExec == nil {
		t.Fatal("deadline roll must advance last_execution_at so the next insert is not idempotent-collided")
	}
}

func TestScheduleDeadlineIgnoresWatermarkOnlyPolicy(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-watermark", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-watermark"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 5000)
	settings.TriggerMode = autoReplenishTriggerWatermark
	settings.ReplenishOnSchedule = false
	settings.ReplenishOnETA = true
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(-time.Minute)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET schedule_remaining_quantity=2,
		    next_schedule_at=$2,
		    next_evaluation_at=clock_timestamp()+interval '1 hour'
		WHERE organization_id=$1`, principal.OrganizationID, due); err != nil {
		t.Fatal(err)
	}
	released, err := repository.releaseDueAutoReplenishScheduleCycles(ctx, time.Now().UTC(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if released != 0 {
		t.Fatalf("watermark policy released=%d, want 0", released)
	}
	var remaining int
	if err := database.pool.QueryRow(ctx, `
		SELECT schedule_remaining_quantity
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 2 {
		t.Fatalf("watermark remaining=%d, want unchanged 2", remaining)
	}
}

func TestScheduleDeadlineConcurrentReleaseRollsOnce(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-race", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-race"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 20, 2, 5000), now); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(-time.Minute)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET schedule_remaining_quantity=1,
		    schedule_cycle_started_at=$2,
		    next_schedule_at=$3,
		    next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`,
		principal.OrganizationID, due.Add(-20*time.Minute), due,
	); err != nil {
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
	_, remaining, next, _ := readScheduleDeadlineState(t, database, principal.OrganizationID)
	if remaining != 2 {
		t.Fatalf("raced remaining=%d, want 2", remaining)
	}
	if !next.After(due) {
		t.Fatalf("raced next=%s still on due slot %s", next, due)
	}
	var openCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE procurement_completed_at IS NULL)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&openCount); err != nil {
		t.Fatal(err)
	}
	if openCount != 1 {
		t.Fatalf("raced open procurement=%d, want 1", openCount)
	}
}

func TestScheduleDeadlineReleaseHoldingRunDoesNotBlockTopup(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-lock-order", 100)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-lock-order"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 40, 1, 500), now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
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
			Account: principal.Email, AmountFen: 1000, Note: "deadline lock order",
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
		t.Fatal("topup did not finish after the run lock was released")
	}
	_ = runID
}

func TestScheduleDeadlineDetachedSettingsCASDoesNotRewriteRolledCycle(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "deadline-detached-cas", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-deadline-detached-cas"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 20, 2, 5000), now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	var run CustomerAutoReplenishRun
	if err := database.pool.QueryRow(ctx, `
		SELECT run.id, run.public_id, run.settings_version, run.run_version,
		       COALESCE(run.pickup_order_public_id, ''), run.product_code,
		       run.auto_push_enabled, run.max_budget_fen
		FROM customer_auto_replenish_runs run
		WHERE run.organization_id=$1`, principal.OrganizationID).Scan(
		&run.InternalID, &run.PublicID, &run.SettingsVersion, &run.RunVersion,
		&run.PickupOrderID, &run.ProductCode, &run.AutoPush, &run.MaxBudgetFen,
	); err != nil {
		t.Fatal(err)
	}
	run.Principal = principal
	run.HubID = hub.PublicID

	due := time.Now().UTC().Add(-time.Minute)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET schedule_remaining_quantity=1,
		    next_schedule_at=$2,
		    next_evaluation_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID, due); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.releaseDueAutoReplenishScheduleCycles(ctx, time.Now().UTC(), 50); err != nil {
		t.Fatal(err)
	}
	cycle, remaining, next, _ := readScheduleDeadlineState(t, database, principal.OrganizationID)
	if remaining != 2 {
		t.Fatalf("rolled remaining=%d, want 2", remaining)
	}

	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := repository.updateDetachedAutoReplenishSettings(ctx, tx, run, "detached_push_retry", "stale after roll", true)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if updated {
		t.Fatal("stale detached CAS must not match the rolled settings generation")
	}
	gotCycle, gotRemaining, gotNext, _ := readScheduleDeadlineState(t, database, principal.OrganizationID)
	if !gotCycle.Equal(cycle) || gotRemaining != remaining || !gotNext.Equal(next) {
		t.Fatalf("detached CAS rewrote cycle/remaining/next=%s/%d/%s, want %s/%d/%s",
			gotCycle, gotRemaining, gotNext, cycle, remaining, next)
	}
}

func readScheduleClock(t *testing.T, database *SupplyPostgres, organizationID string) (cycle time.Time, remaining int, next time.Time, exec *time.Time, order string) {
	t.Helper()
	var cyclePtr, nextPtr *time.Time
	if err := database.pool.QueryRow(context.Background(), `
		SELECT schedule_cycle_started_at, COALESCE(schedule_remaining_quantity, 0),
		       next_schedule_at, last_execution_at, COALESCE(last_order_public_id, '')
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, organizationID).Scan(&cyclePtr, &remaining, &nextPtr, &exec, &order); err != nil {
		t.Fatal(err)
	}
	if cyclePtr != nil {
		cycle = cyclePtr.UTC()
	}
	if nextPtr != nil {
		next = nextPtr.UTC()
	}
	return cycle, remaining, next, exec, order
}

func assertScheduleClockUnchanged(t *testing.T, beforeCycle time.Time, beforeRemaining int, beforeNext time.Time, beforeExec *time.Time, beforeOrder string, afterCycle time.Time, afterRemaining int, afterNext time.Time, afterExec *time.Time, afterOrder, label string) {
	t.Helper()
	if afterRemaining != beforeRemaining || !afterNext.Equal(beforeNext) || afterOrder != beforeOrder {
		t.Fatalf("%s recorded schedule remaining/next/order=%d/%s/%s, want %d/%s/%s",
			label, afterRemaining, afterNext, afterOrder, beforeRemaining, beforeNext, beforeOrder)
	}
	if (beforeExec == nil) != (afterExec == nil) || (beforeExec != nil && afterExec != nil && !beforeExec.Equal(*afterExec)) {
		t.Fatalf("%s recorded last_execution_at=%v, want %v", label, afterExec, beforeExec)
	}
	if !beforeCycle.IsZero() && !afterCycle.Equal(beforeCycle) {
		t.Fatalf("%s moved schedule_cycle_started_at=%s, want %s", label, afterCycle, beforeCycle)
	}
}

func assertAutoSlotIgnoresManualOrder(t *testing.T, database *SupplyPostgres, repository *CustomerRepository, principal CustomerPrincipal, hub *autoReplenishTestHub, manualID string) {
	t.Helper()
	due := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, due)
	if _, err := repository.ProcessAutoReplenishRound(context.Background(), due.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}
	cycle, _, next, _ := readScheduleDeadlineState(t, database, principal.OrganizationID)
	if !cycle.Equal(due.UTC()) {
		t.Fatalf("auto cycle started at %s, want the scheduled slot %s not the manual/reserve time", cycle, due.UTC())
	}
	if !next.Equal(due.UTC().Add(20 * time.Minute)) {
		t.Fatalf("next schedule=%s, want 20m from auto slot %s, not from manual/reserve", next, due.UTC())
	}
	var lastOrder string
	if err := database.pool.QueryRow(context.Background(), `
		SELECT COALESCE(last_order_public_id, '')
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&lastOrder); err != nil {
		t.Fatal(err)
	}
	if lastOrder == "" || lastOrder == manualID {
		t.Fatalf("last_order=%q, want the auto task order not the manual/reserve pickup %s", lastOrder, manualID)
	}
}

func TestManualPickupDoesNotRecordScheduleInterval(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "manual-interval", 20000)
	ctx := context.Background()
	productCode := "auto-replenish-manual-interval"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 20, 2, 20000), now); err != nil {
		t.Fatal(err)
	}
	beforeCycle, beforeRemaining, beforeNext, beforeExec, beforeOrder := readScheduleClock(t, database, principal.OrganizationID)
	seedRealSub2Inventory(t, database, repository.store, productCode, "workspace-manual-interval", "manual-interval@example.test", 3600, now.Add(time.Second))
	manual, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode:    productCode,
		Quantity:       1,
		IdempotencyKey: "manual-does-not-record-interval",
		Source:         pickupSourceManual,
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if manual.Source != pickupSourceManual {
		t.Fatalf("manual source=%q", manual.Source)
	}
	afterCycle, afterRemaining, afterNext, afterExec, afterOrder := readScheduleClock(t, database, principal.OrganizationID)
	assertScheduleClockUnchanged(t, beforeCycle, beforeRemaining, beforeNext, beforeExec, beforeOrder, afterCycle, afterRemaining, afterNext, afterExec, afterOrder, "manual pickup")
	assertAutoSlotIgnoresManualOrder(t, database, repository, principal, hub, manual.PublicID)
}

func TestFreshReserveDoesNotRecordScheduleInterval(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "fresh-reserve", 20000)
	ctx := context.Background()
	productCode := "auto-replenish-fresh-reserve"
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, scheduleDeadlineSettings(productCode, hub.PublicID, 20, 2, 20000), now); err != nil {
		t.Fatal(err)
	}
	beforeCycle, beforeRemaining, beforeNext, beforeExec, beforeOrder := readScheduleClock(t, database, principal.OrganizationID)
	reserve, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode:      productCode,
		Quantity:         1,
		IdempotencyKey:   "fresh-reserve-does-not-record-interval",
		Source:           pickupSourceManual,
		ImmediateSlotBuy: false,
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if reserve.Source != pickupSourceManual || reserve.ExpiryBucketStart != nil {
		t.Fatalf("fresh reserve source/bucket=%q/%v", reserve.Source, reserve.ExpiryBucketStart)
	}
	afterCycle, afterRemaining, afterNext, afterExec, afterOrder := readScheduleClock(t, database, principal.OrganizationID)
	assertScheduleClockUnchanged(t, beforeCycle, beforeRemaining, beforeNext, beforeExec, beforeOrder, afterCycle, afterRemaining, afterNext, afterExec, afterOrder, "fresh reserve")
	assertAutoSlotIgnoresManualOrder(t, database, repository, principal, hub, reserve.PublicID)
}
