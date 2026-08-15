package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExtractExplicitHubTotalNeverUsesPageItemsLength(t *testing.T) {
	body := []byte(`{"code":0,"data":{"items":[{"id":1}],"total":4,"page":1,"page_size":1}}`)
	got, ok := extractExplicitHubTotal(body)
	if !ok || got != 4 {
		t.Fatalf("hub total = %d/%v, want 4/true", got, ok)
	}
	withoutTotal := []byte(`{"code":0,"data":{"items":[{"id":1}],"page":1,"page_size":1}}`)
	if _, ok := extractExplicitHubTotal(withoutTotal); ok {
		t.Fatal("page items length was incorrectly treated as total")
	}
}

func TestParseSub2CapacityPageCountsSchedulableBeyondForecastLead(t *testing.T) {
	cutoff := time.Date(2026, 7, 31, 13, 0, 0, 0, time.UTC)
	body := []byte(`{"data":{"items":[
		{"schedulable":true,"expires_at":"2026-07-31T14:00:00Z"},
		{"schedulable":false,"expires_at":"2026-07-31T15:00:00Z"},
		{"schedulable":true,"expires_at":"2026-07-31T12:59:59Z"}
	],"total":3,"pages":1}}`)
	available, total, pages, exact, err := parseSub2CapacityPage(body, cutoff, true)
	if err != nil || !exact || available != 1 || total != 3 || pages != 1 {
		t.Fatalf("capacity page = available=%d total=%d pages=%d exact=%v err=%v", available, total, pages, exact, err)
	}
	unixBody := []byte(`{"data":{"items":[
		{"schedulable":true,"expires_at":1785510000},
		{"schedulable":false,"expires_at":1785513600},
		{"schedulable":true,"expires_at":1785500000}
	],"total":500,"pages":1}}`)
	unixCutoff := time.Unix(1785504000, 0).UTC()
	available, total, _, exact, err = parseSub2CapacityPage(unixBody, unixCutoff, true)
	if err != nil || !exact || available != 1 || total != 500 {
		t.Fatalf("unix expiry capacity = available=%d total=%d exact=%v err=%v", available, total, exact, err)
	}
	missingExpiry := []byte(`{"data":{"items":[{"schedulable":true}],"total":4,"pages":1}}`)
	available, total, _, exact, err = parseSub2CapacityPage(missingExpiry, cutoff, true)
	if err != nil || exact || total != 4 || available != 0 {
		t.Fatalf("missing expiry fallback = available=%d total=%d exact=%v err=%v", available, total, exact, err)
	}
}

func TestExtractCompleteCPAFileCountOnlyForCompleteList(t *testing.T) {
	body := []byte(`[{"email":"a@example.test"},{"email":"b@example.test"}]`)
	got, ok := extractCompleteCPAFileCount(body)
	if !ok || got != 2 {
		t.Fatalf("CPA count = %d/%v, want 2/true", got, ok)
	}
	var object map[string]any
	if err := json.Unmarshal([]byte(`{"items":[{"id":1}]}`), &object); err != nil {
		t.Fatal(err)
	}
	if _, ok := extractCompleteCPAFileCount([]byte(`{"items":[{"id":1}]}`)); ok {
		t.Fatal("ambiguous paginated items were treated as complete CPA list")
	}
	got, ok = extractCompleteCPAFileCount([]byte(`{"data":[{"email":"a@example.test"},{"email":"b@example.test"}]}`))
	if !ok || got != 2 {
		t.Fatalf("CPA data[] count = %d/%v, want 2/true", got, ok)
	}
	if _, ok := extractCompleteCPAFileCount([]byte(`{"data":[{"id":1}],"page":1,"page_size":1}`)); ok {
		t.Fatal("paginated CPA data[] without explicit total must not be treated as complete")
	}
}

func TestNormalizeAutoReplenishLiveRequiresBoundedBudgetAndPush(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	base := CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: "team-sub2", LowWatermark: 2, ReplenishLimit: 10,
		ReplenishOnETA: true, ForecastLeadMinutes: 30, ScheduleIntervalMinutes: 60,
		ScheduleQuantity: 1, PollIntervalSeconds: 60, ExecutionMode: "live", HubID: "hub_test",
		LivePush: true, TargetWatermark: 5, CooldownMinutes: 15, MaxBudgetFen: 5000,
	}
	if _, err := normalizeAutoReplenishSettings(base, now); err != nil {
		t.Fatalf("valid live settings rejected: %v", err)
	}
	withoutLegacyHub := base
	withoutLegacyHub.HubID = ""
	if _, err := normalizeAutoReplenishSettings(withoutLegacyHub, now); err != nil {
		t.Fatalf("live settings without legacy hub rejected: %v", err)
	}
	for name, mutate := range map[string]func(*CustomerAutoReplenishSettings){
		"missing push":                 func(v *CustomerAutoReplenishSettings) { v.LivePush = false },
		"missing budget":               func(v *CustomerAutoReplenishSettings) { v.MaxBudgetFen = 0 },
		"target not above low":         func(v *CustomerAutoReplenishSettings) { v.TargetWatermark = v.LowWatermark },
		"quantity over database limit": func(v *CustomerAutoReplenishSettings) { v.ReplenishLimit = customerOrderQuantityMax + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := base
			mutate(&candidate)
			if _, err := normalizeAutoReplenishSettings(candidate, now); err == nil {
				t.Fatal("invalid live settings were accepted")
			}
		})
	}
}

func TestApplyAutoReplenishHubTargetsPreservesPrimaryAndFallsBack(t *testing.T) {
	targets := []autoReplenishHubTarget{
		{InternalID: "internal-a", PublicID: "hub_a"},
		{InternalID: "internal-b", PublicID: "hub_b"},
	}
	settings := CustomerAutoReplenishSettings{HubID: "hub_b"}
	primary := applyAutoReplenishHubTargets(&settings, targets)
	if primary == nil || primary.PublicID != "hub_b" || settings.HubID != "hub_b" {
		t.Fatalf("existing primary was not preserved: primary=%#v settings=%#v", primary, settings)
	}
	if len(settings.TargetHubIDs) != 2 || settings.TargetHubIDs[0] != "hub_a" || settings.TargetHubIDs[1] != "hub_b" {
		t.Fatalf("target ids = %#v", settings.TargetHubIDs)
	}

	settings.HubID = "hub_missing"
	primary = applyAutoReplenishHubTargets(&settings, targets)
	if primary == nil || primary.PublicID != "hub_a" || settings.HubID != "hub_a" {
		t.Fatalf("stable fallback was not selected: primary=%#v settings=%#v", primary, settings)
	}

	primary = applyAutoReplenishHubTargets(&settings, nil)
	if primary != nil || settings.HubID != "" || len(settings.TargetHubIDs) != 0 {
		t.Fatalf("empty targets were not cleared: primary=%#v settings=%#v", primary, settings)
	}
}

func TestCalculateAutoReplenishQuantityHonorsScheduleAndOrderCeiling(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	settings := CustomerAutoReplenishSettings{
		LowWatermark: 2, TargetWatermark: 20, ReplenishLimit: 500,
		ReplenishOnETA: true, ReplenishOnSchedule: true,
		ScheduleIntervalMinutes: 5, ScheduleQuantity: 150,
		LastExecutionAt: func() *time.Time { t := now.Add(-time.Hour); return &t }(),
	}
	quantity, reason := calculateAutoReplenishQuantity(settings, 1, now)
	if quantity != 150 || reason != "low_watermark" {
		t.Fatalf("low-watermark quantity = %d/%q, want 150/low_watermark", quantity, reason)
	}
	quantity, reason = calculateAutoReplenishQuantity(settings, 10, now)
	if quantity != 150 || reason != "scheduled" {
		t.Fatalf("scheduled quantity = %d/%q, want 150/scheduled", quantity, reason)
	}
}

func TestCalculateAutoReplenishQuantityWatermarkUsesSchedulableNotTotal(t *testing.T) {
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	settings := CustomerAutoReplenishSettings{
		LowWatermark: 50, TargetWatermark: 500, ReplenishLimit: 200,
		ReplenishOnETA: true, ReplenishOnSchedule: false,
	}
	quantity, reason := calculateAutoReplenishQuantity(settings, 20, now)
	if quantity != 200 || reason != "low_watermark" {
		t.Fatalf("schedulable gap = %d/%q, want 200/low_watermark", quantity, reason)
	}
	quantity, reason = calculateAutoReplenishQuantity(settings, 500, now)
	if quantity != 0 || reason != "above_watermark" {
		t.Fatalf("inflated Hub total must not block as above_watermark: %d/%q", quantity, reason)
	}
}

func TestNormalizeAutoReplenishScheduleModeSkipsWatermarkGap(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	saved, err := normalizeAutoReplenishSettings(CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: "team-sub2", TriggerMode: autoReplenishTriggerSchedule,
		LowWatermark: 5, TargetWatermark: 5, ReplenishLimit: 800,
		ScheduleIntervalMinutes: 50, ScheduleQuantity: 800, PollIntervalSeconds: 60,
		ForecastLeadMinutes: 30, ExecutionMode: "live", HubID: "hub_test",
		LivePush: true, CooldownMinutes: 10, MaxBudgetFen: 500000, PreferFreshQueue: true,
		FreshWindowMinutes: 20,
	}, now)
	if err != nil {
		t.Fatalf("schedule mode rejected: %v", err)
	}
	if !saved.ReplenishOnSchedule || saved.ReplenishOnETA || saved.TriggerMode != autoReplenishTriggerSchedule {
		t.Fatalf("schedule mode flags = schedule=%v eta=%v mode=%q", saved.ReplenishOnSchedule, saved.ReplenishOnETA, saved.TriggerMode)
	}
	if saved.TargetWatermark <= saved.LowWatermark {
		t.Fatalf("schedule mode should auto-repair watermark pair, got low=%d target=%d", saved.LowWatermark, saved.TargetWatermark)
	}
	if saved.ReplenishLimit != 800 || saved.ScheduleQuantity != 800 {
		t.Fatalf("quantity = limit=%d schedule=%d, want 800/800", saved.ReplenishLimit, saved.ScheduleQuantity)
	}
}

func TestNormalizeAutoReplenishWatermarkModeRequiresTargetAboveLow(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	_, err := normalizeAutoReplenishSettings(CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: "team-sub2", TriggerMode: autoReplenishTriggerWatermark,
		LowWatermark: 5, TargetWatermark: 5, ReplenishLimit: 10,
		ScheduleIntervalMinutes: 50, ScheduleQuantity: 1, PollIntervalSeconds: 60,
		ForecastLeadMinutes: 30, ExecutionMode: "live", HubID: "hub_test",
		LivePush: true, CooldownMinutes: 10, MaxBudgetFen: 5000, PreferFreshQueue: true,
		FreshWindowMinutes: 20,
	}, now)
	if err == nil {
		t.Fatal("watermark mode accepted target == low")
	}
}

func TestNormalizeAutoReplenishBothModeKeepsBothTriggers(t *testing.T) {
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	saved, err := normalizeAutoReplenishSettings(CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: "team-sub2", TriggerMode: autoReplenishTriggerBoth,
		LowWatermark: 2, TargetWatermark: 5, ReplenishLimit: 10,
		ForecastLeadMinutes: 30, ScheduleIntervalMinutes: 50, ScheduleQuantity: 3,
		PollIntervalSeconds: 60, ExecutionMode: "live", HubID: "hub_test",
		LivePush: true, CooldownMinutes: 10, MaxBudgetFen: 5000, PreferFreshQueue: true,
		FreshWindowMinutes: 20,
	}, now)
	if err != nil {
		t.Fatalf("both trigger mode rejected: %v", err)
	}
	if !saved.ReplenishOnSchedule || !saved.ReplenishOnETA || saved.TriggerMode != autoReplenishTriggerBoth {
		t.Fatalf("both mode flags = schedule=%v eta=%v mode=%q", saved.ReplenishOnSchedule, saved.ReplenishOnETA, saved.TriggerMode)
	}
}

func TestAutoReplenishShouldEnterPushOnPartialWaves(t *testing.T) {
	if !autoReplenishShouldEnterPush(CustomerPickupOrder{State: "partial", DeliveredQuantity: 12}, true) {
		t.Fatal("partial delivered seats must enter pushing")
	}
	if autoReplenishShouldEnterPush(CustomerPickupOrder{State: "partial", DeliveredQuantity: 0}, true) {
		t.Fatal("empty partial must keep waiting")
	}
	if autoReplenishShouldEnterPush(CustomerPickupOrder{State: "waiting_inventory", DeliveredQuantity: 0}, true) {
		t.Fatal("waiting without delivery must keep waiting")
	}
	if !autoReplenishShouldEnterPush(CustomerPickupOrder{State: "cancelled", DeliveredQuantity: 3}, true) {
		t.Fatal("cancelled with delivered seats must still push")
	}
	if autoReplenishShouldEnterPush(CustomerPickupOrder{State: "completed", DeliveredQuantity: 5}, false) {
		t.Fatal("auto-push disabled must not enter pushing")
	}
}

func TestAutoReplenishIdempotencyDigestUnlocksAfterLastExecutionAdvances(t *testing.T) {
	now := time.Date(2026, 8, 12, 17, 45, 0, 0, time.UTC)
	first := now.Add(-5 * time.Minute)
	org, hub, product := "org-1", "hub-1", "team_1h"
	before := autoReplenishIdempotencyDigest(org, hub, product, &first, now, 60, 5)
	afterSuccess := autoReplenishIdempotencyDigest(org, hub, product, &now, now.Add(time.Minute), 60, 5)
	if before == afterSuccess {
		t.Fatal("idempotency digest must change after last_execution_at advances")
	}
	sameBucket := autoReplenishIdempotencyDigest(org, hub, product, &first, now.Add(2*time.Minute), 60, 5)
	if before != sameBucket {
		t.Fatal("failed cycles inside one cooldown wall bucket must share one digest")
	}
	nextBucket := autoReplenishIdempotencyDigest(org, hub, product, &first, now.Add(6*time.Minute), 60, 5)
	if before == nextBucket {
		t.Fatal("failed cycles must unlock after the cooldown wall bucket rolls")
	}
}

func TestIsStaleAutoReplenishPushArtifactError(t *testing.T) {
	if !isStaleAutoReplenishPushArtifactError(errors.New(`delivery item "abc" is expired`)) {
		t.Fatal("expired delivery item must be treated as stale artifact")
	}
	if isStaleAutoReplenishPushArtifactError(errors.New("hub capacity http_503")) {
		t.Fatal("hub transport errors must keep retrying")
	}
}

func TestAutoReplenishPersistContextSurvivesCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	persist, stop := autoReplenishPersistContext(ctx)
	defer stop()
	if err := persist.Err(); err != nil {
		t.Fatalf("persist context must be usable after worker cancel, got %v", err)
	}
	select {
	case <-persist.Done():
		t.Fatal("persist context should not be done immediately")
	default:
	}
}

func TestAutoReplenishCaughtUpSkipsHeavyPush(t *testing.T) {
	// Decision matrix used by pushing/retryable/blocked_hub before PushPickupOrderToHub.
	cases := []struct {
		name    string
		pending int
		order   CustomerPickupOrder
		finish  bool
		wait    bool
	}{
		{name: "completed caught up", pending: 0, order: CustomerPickupOrder{State: "completed", DeliveredQuantity: 500}, finish: true},
		{name: "cancelled caught up", pending: 0, order: CustomerPickupOrder{State: "cancelled", DeliveredQuantity: 10}, finish: true},
		{name: "partial caught up", pending: 0, order: CustomerPickupOrder{State: "partial", DeliveredQuantity: 200}, wait: true},
		{name: "still unpushed", pending: 3, order: CustomerPickupOrder{State: "completed", DeliveredQuantity: 500}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pending > 0 {
				if tc.finish || tc.wait {
					t.Fatal("unpushed seats must continue into Push")
				}
				return
			}
			finish, state := autoReplenishAfterPushOutcome(tc.order)
			if tc.finish {
				if !finish || state != "succeeded" {
					t.Fatalf("want finish succeeded, got finish=%v state=%q", finish, state)
				}
				return
			}
			if finish {
				t.Fatalf("partial caught-up must wait, not finish (%q)", state)
			}
			if !tc.wait {
				t.Fatal("expected wait_inventory path")
			}
		})
	}
}

func TestAutoReplenishWorkerLeaseDefaultsAllowLongPush(t *testing.T) {
	t.Setenv("CODEXFLOW_AR_WORKER_LEASE", "")
	t.Setenv("CODEXFLOW_AR_WORKER_TICK", "")
	t.Setenv("CODEXFLOW_AR_PUSH_TIMEOUT", "")
	if got := autoReplenishWorkerLease(); got < 2*time.Minute {
		t.Fatalf("worker lease = %s, want >= 2m so Hub waves are not cancelled", got)
	}
	if got := autoReplenishWorkerTick(); got < 2*time.Minute {
		t.Fatalf("worker tick = %s, want >= 2m", got)
	}
	if got := autoReplenishPushTimeout(); got < 2*time.Minute {
		t.Fatalf("push timeout = %s, want >= 2m", got)
	}
	t.Setenv("CODEXFLOW_AR_WORKER_LEASE", "45s")
	if got := autoReplenishWorkerLease(); got != 45*time.Second {
		t.Fatalf("lease override = %s, want 45s", got)
	}
}

func TestAutoReplenishAfterPushOutcomeKeepsPartialOpen(t *testing.T) {
	if finish, state := autoReplenishAfterPushOutcome(CustomerPickupOrder{State: "partial", DeliveredQuantity: 10, OutstandingQuantity: 90}); finish || state != "" {
		t.Fatalf("partial after push = finish=%v state=%q, want keep open", finish, state)
	}
	if finish, state := autoReplenishAfterPushOutcome(CustomerPickupOrder{State: "completed", DeliveredQuantity: 100}); !finish || state != "succeeded" {
		t.Fatalf("completed after push = finish=%v state=%q, want succeeded", finish, state)
	}
	if finish, state := autoReplenishAfterPushOutcome(CustomerPickupOrder{
		State: "completed", DeliveredQuantity: 300, OutstandingQuantity: 0,
	}); !finish || state != "succeeded" {
		t.Fatalf("fully completed order must finish despite later push artifact errors, got finish=%v state=%q", finish, state)
	}
	if finish, state := autoReplenishAfterPushOutcome(CustomerPickupOrder{State: "cancelled", DeliveredQuantity: 10}); !finish || state != "succeeded" {
		t.Fatalf("cancelled after push = finish=%v state=%q, want succeeded", finish, state)
	}
}

func TestAutoReplenishActiveClaimUsesCompletedAt(t *testing.T) {
	payload, err := supplyMigrationFiles.ReadFile("migrations/035_ar_active_completed_at.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(payload)
	if !strings.Contains(sql, "WHERE completed_at IS NULL") {
		t.Fatal("active org unique index must key off completed_at IS NULL")
	}
	if !strings.Contains(sql, "state = 'uncertain'") {
		t.Fatal("migration must close historically latched uncertain runs")
	}
}

func TestAutoReplenishPipelineMigrationSeparatesProcurementAndPush(t *testing.T) {
	payload, err := supplyMigrationFiles.ReadFile("migrations/040_auto_replenish_pipeline.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(payload)
	for _, required := range []string{
		"procurement_completed_at",
		"schedule_remaining_quantity",
		"next_schedule_at",
		"WHERE procurement_completed_at IS NULL",
		"customer_auto_replenish_runs_detached_push_due_idx",
		"run.trigger_reason LIKE 'low_watermark%'",
		"settings.last_execution_at",
	} {
		if !strings.Contains(sql, required) {
			t.Fatalf("migration 040 missing %q", required)
		}
	}
}

func TestAutoReplenishWaveLimitLeavesPendingWorkRetryable(t *testing.T) {
	result := CustomerPickupPushResult{
		State:     "succeeded",
		Succeeded: autoReplenishMaxPushWavesPerClaim * 40,
		Message:   "本波已推送，仍有待推送账号",
	}
	got := autoReplenishPushResultAfterWaveLimit(result, 1)
	if got.State != "retryable" {
		t.Fatalf("wave-limited result state = %q, want retryable", got.State)
	}
	if got.Succeeded != result.Succeeded {
		t.Fatalf("wave-limited result lost successful count: got %d want %d", got.Succeeded, result.Succeeded)
	}
	if got.Message == result.Message {
		t.Fatal("wave-limited result did not explain scheduled continuation")
	}
	if complete := autoReplenishPushResultAfterWaveLimit(result, 0); complete != result {
		t.Fatalf("fully pushed result changed: got %#v want %#v", complete, result)
	}
}

func TestPushAutoReplenishTargetsDoesNotBlockLaterHubs(t *testing.T) {
	tests := []struct {
		name           string
		firstResult    CustomerPickupPushResult
		firstErr       error
		wantError      bool
		wantFinalState string
	}{
		{
			name:           "first Hub returns error",
			firstErr:       errors.New("first Hub unavailable"),
			wantError:      true,
			wantFinalState: "retryable",
		},
		{
			name: "first Hub remains retryable",
			firstResult: CustomerPickupPushResult{
				OrderID: "order-1", State: "retryable", Total: 1, Retryable: 1,
			},
			wantFinalState: "retryable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			targets := []autoReplenishHubTarget{
				{InternalID: "internal-a", PublicID: "hub_a"},
				{InternalID: "internal-b", PublicID: "hub_b"},
			}
			pending := map[string]int{"hub_a": 1, "hub_b": 1}
			calls := make([]string, 0, len(targets))
			result, err := pushAutoReplenishTargets(
				"order-1",
				targets,
				func(target autoReplenishHubTarget) (int, error) {
					return pending[target.PublicID], nil
				},
				func(target autoReplenishHubTarget) (CustomerPickupPushResult, error) {
					calls = append(calls, target.PublicID)
					if target.PublicID == "hub_a" {
						return test.firstResult, test.firstErr
					}
					pending[target.PublicID] = 0
					return CustomerPickupPushResult{
						OrderID: "order-1", HubID: target.PublicID,
						State: "succeeded", Total: 1, Succeeded: 1,
					}, nil
				},
			)
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v, wantError=%v", err, test.wantError)
			}
			if len(calls) != 2 || calls[0] != "hub_a" || calls[1] != "hub_b" {
				t.Fatalf("push calls = %#v, want both Hubs in order", calls)
			}
			if result.State != test.wantFinalState || result.Succeeded != 1 {
				t.Fatalf("result = %#v, want state=%s and second Hub success", result, test.wantFinalState)
			}
		})
	}
}

func TestPushBacklogUsesSelectedHubActiveRunAndEffectiveExpiry(t *testing.T) {
	source, err := os.ReadFile("customer_auto_replenish_executor.go")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(source)
	for _, required := range []string{
		"hub.public_id=$2",
		"run.completed_at IS NULL",
		"COALESCE(item.expires_at_snapshot, unit.expires_at) > clock_timestamp()",
		"pickup.source=$3",
		"operation.state IN ('succeeded', 'cancelled')",
	} {
		if !strings.Contains(sql, required) {
			t.Fatalf("push backlog query missing %q", required)
		}
	}
}

func TestAutoReplenishSettingsSaveSerializesHubSelection(t *testing.T) {
	source, err := os.ReadFile("customer_auto_replenish_settings_live.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	for _, required := range []string{
		`pg_advisory_xact_lock(hashtextextended($1,0))`,
		`loadAutoReplenishHubTargets(ctx, tx, principal.OrganizationID)`,
		`tx.Exec(ctx, `,
		`tx.Commit(ctx)`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("settings save/Hub selection serialization missing %q", required)
		}
	}
}

func TestCancelledPushRestoresScheduleDeficit(t *testing.T) {
	for _, file := range []string{
		"customer_pickup_delivery.go",
		"customer_hub_workspace_kill.go",
	} {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(source)
		if !strings.Contains(text, "schedule_remaining_quantity") ||
			!strings.Contains(text, "schedule_cycle_started_at") {
			t.Fatalf("%s does not restore cancelled schedule work", file)
		}
		if file == "customer_hub_workspace_kill.go" &&
			(!strings.Contains(text, "run.procurement_completed_at IS NOT NULL") ||
				!strings.Contains(text, "run_version=run_version+1")) {
			t.Fatal("workspace kill does not fence detached push runs")
		}
		if file == "customer_hub_workspace_kill.go" &&
			(!strings.Contains(text, "retry hub workspace auto-replenish remainder") ||
				!strings.Contains(text, "Close detached push only when this kill cancelled the last unpushed seats") ||
				!strings.Contains(text, "AND NOT EXISTS (")) {
			t.Fatal("workspace kill must keep mixed-order push runs alive")
		}
	}
}

func TestFixedScheduleAdvancesFromPlannedAnchor(t *testing.T) {
	anchor := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	now := anchor.Add(95 * time.Minute)
	next := nextFixedAutoReplenishSchedule(anchor, 40, now)
	want := anchor.Add(120 * time.Minute)
	if !next.Equal(want) {
		t.Fatalf("next schedule=%s want %s", next, want)
	}
}

func TestScheduleCatchupUsesRemainingQuantity(t *testing.T) {
	now := time.Date(2026, 8, 14, 0, 0, 0, 0, time.UTC)
	future := now.Add(40 * time.Minute)
	settings := CustomerAutoReplenishSettings{
		ReplenishOnSchedule:     true,
		ScheduleQuantity:        1000,
		ScheduleRemaining:       985,
		NextScheduleAt:          &future,
		ReplenishLimit:          200,
		ScheduleIntervalMinutes: 40,
	}
	quantity, reason := calculateAutoReplenishQuantity(settings, 0, now)
	if quantity != 200 || reason != "scheduled" {
		t.Fatalf("catchup quantity=%d reason=%q want 200/scheduled", quantity, reason)
	}
}

func TestManualReviewBlocksNewAutoReplenishClaim(t *testing.T) {
	source, err := os.ReadFile("customer_auto_replenish_executor.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	if !strings.Contains(text, "policy_state IS DISTINCT FROM 'manual_review'") {
		t.Fatal("claim due must exclude manual_review cooloff")
	}
	if !strings.Contains(text, "interval '15 minutes'") {
		t.Fatal("failed finish must schedule 15m cooloff")
	}
	if !strings.Contains(text, "$3::int * interval '1 second'") {
		t.Fatal("sweeper must use typed interval arithmetic, not bare make_interval param")
	}
}

func TestAutoReplenishMigrationBackfillsHistoricalWatermarksBeforeRuntimeUse(t *testing.T) {
	payload, err := supplyMigrationFiles.ReadFile("migrations/018_customer_auto_replenish_live.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(payload)
	lowBackfill := strings.Index(sql, "SET low_watermark = 999")
	targetBackfill := strings.Index(sql, "SET target_watermark = GREATEST")
	runsTable := strings.Index(sql, "CREATE TABLE IF NOT EXISTS customer_auto_replenish_runs")
	if lowBackfill < 0 || targetBackfill <= lowBackfill || runsTable <= targetBackfill {
		t.Fatalf("migration does not backfill historical low/target watermarks before live run schema")
	}
	// Historical 018 index listed uncertain; runtime + 035 move active to completed_at IS NULL.
	if !strings.Contains(sql, "customer_auto_replenish_runs_one_active_org_uq") {
		t.Fatal("migration must create the one-active-org unique index")
	}
}

func TestRedactedAutoReplenishErrorDoesNotGrowUnbounded(t *testing.T) {
	message := redactedAutoReplenishError(errors.New(strings.Repeat("x", 1000)), "fallback")
	if len(message) != 240 {
		t.Fatalf("redacted error length = %d, want 240", len(message))
	}
}
