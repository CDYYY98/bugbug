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
		{"status":"active","schedulable":true,"auto_pause_on_expired":true,"expires_at":"2026-07-31T14:00:00Z"},
		{"status":"active","schedulable":false,"auto_pause_on_expired":true,"expires_at":"2026-07-31T15:00:00Z"},
		{"status":"active","schedulable":true,"auto_pause_on_expired":true,"expires_at":"2026-07-31T12:59:59Z"}
	],"total":3,"pages":1}}`)
	available, total, pages, exact, err := parseSub2CapacityPage(body, cutoff, true)
	if err != nil || !exact || available != 1 || total != 3 || pages != 1 {
		t.Fatalf("capacity page = available=%d total=%d pages=%d exact=%v err=%v", available, total, pages, exact, err)
	}
	unixBody := []byte(`{"data":{"items":[
		{"status":"active","schedulable":true,"auto_pause_on_expired":true,"expires_at":1785510000},
		{"status":"active","schedulable":false,"auto_pause_on_expired":true,"expires_at":1785513600},
		{"status":"active","schedulable":true,"auto_pause_on_expired":true,"expires_at":1785500000}
	],"total":500,"pages":1}}`)
	unixCutoff := time.Unix(1785504000, 0).UTC()
	available, total, _, exact, err = parseSub2CapacityPage(unixBody, unixCutoff, true)
	if err != nil || !exact || available != 1 || total != 500 {
		t.Fatalf("unix expiry capacity = available=%d total=%d exact=%v err=%v", available, total, exact, err)
	}
	missingExpiry := []byte(`{"data":{"items":[{"status":"active","schedulable":true,"auto_pause_on_expired":true}],"total":4,"pages":1}}`)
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

func TestCalculateAutoReplenishQuantityProjectedInterruptionRequiresZero(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	settings := CustomerAutoReplenishSettings{
		ReplenishLimit: 20, ReplenishMinimum: 3,
		ProjectedInterruptionEnabled: true,
		ReplenishOnSchedule:          false,
	}
	quantity, reason := calculateAutoReplenishQuantity(settings, 0, now)
	if quantity != 3 || reason != "projected_interruption" {
		t.Fatalf("zero projected capacity = %d/%q, want 3/projected_interruption", quantity, reason)
	}
	quantity, reason = calculateAutoReplenishQuantity(settings, 1, now)
	if quantity != 0 || reason != "projected_capacity_available" {
		t.Fatalf("nonzero projected capacity = %d/%q, want 0/projected_capacity_available", quantity, reason)
	}
}

func TestCalculateAutoReplenishQuantityUsesRealUtilizationOnly(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	settings := CustomerAutoReplenishSettings{
		ReplenishLimit: 20, ReplenishMinimum: 4,
		UtilizationTriggerEnabled:   true,
		UtilizationThresholdPercent: 80,
		ReplenishOnSchedule:         false,
	}
	quantity, reason := calculateAutoReplenishQuantityWithUtilization(settings, 8, now, nil)
	if quantity != 0 || reason != "utilization_unavailable" {
		t.Fatalf("missing utilization = %d/%q, want 0/utilization_unavailable", quantity, reason)
	}
	below := 79
	quantity, reason = calculateAutoReplenishQuantityWithUtilization(settings, 8, now, &below)
	if quantity != 0 || reason != "utilization_below_threshold" {
		t.Fatalf("below threshold = %d/%q, want 0/utilization_below_threshold", quantity, reason)
	}
	atThreshold := 80
	quantity, reason = calculateAutoReplenishQuantityWithUtilization(settings, 8, now, &atThreshold)
	if quantity != 4 || reason != "utilization_threshold" {
		t.Fatalf("threshold utilization = %d/%q, want 4/utilization_threshold", quantity, reason)
	}
	high := 95
	quantity, reason = calculateAutoReplenishQuantityWithUtilization(settings, 8, now, &high)
	if quantity != 12 || reason != "utilization_threshold" {
		t.Fatalf("high utilization = %d/%q, want 12/utilization_threshold", quantity, reason)
	}
	full := 100
	quantity, reason = calculateAutoReplenishQuantityWithUtilization(settings, 8, now, &full)
	if quantity != 20 || reason != "utilization_threshold" {
		t.Fatalf("full utilization = %d/%q, want 20/utilization_threshold", quantity, reason)
	}
}

func TestCalculateAutoReplenishQuantityReplacesLeadWindowSeats(t *testing.T) {
	now := time.Date(2026, time.August, 19, 12, 0, 0, 0, time.UTC)
	settings := CustomerAutoReplenishSettings{
		ReplenishLimit: 10, ReplenishMinimum: 3,
		ProjectedInterruptionEnabled: true,
	}
	quantity, reason := calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings: settings, CurrentAvailable: 7, DecisionAvailable: 0, Now: now, InterruptionEligible: true,
	})
	if quantity != 7 || reason != "projected_interruption" {
		t.Fatalf("lead-window replace = %d/%q, want 7/projected_interruption", quantity, reason)
	}
	quantity, reason = calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings: settings, CurrentAvailable: 0, DecisionAvailable: 0, Now: now, InterruptionEligible: true,
	})
	if quantity != 3 || reason != "projected_interruption" {
		t.Fatalf("empty window = %d/%q, want 3/projected_interruption", quantity, reason)
	}
	quantity, reason = calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings: settings, CurrentAvailable: 20, DecisionAvailable: 0, Now: now, InterruptionEligible: true,
	})
	if quantity != 10 || reason != "projected_interruption" {
		t.Fatalf("window above limit = %d/%q, want 10/projected_interruption", quantity, reason)
	}
}

func TestCalculateAutoReplenishQuantityTakesMaxOfIndependentTriggers(t *testing.T) {
	now := time.Date(2026, time.August, 19, 12, 0, 0, 0, time.UTC)
	settings := CustomerAutoReplenishSettings{
		ReplenishLimit: 10, ReplenishMinimum: 3,
		ProjectedInterruptionEnabled: true,
		UtilizationTriggerEnabled:    true,
		UtilizationThresholdPercent:  80,
	}
	full := 100
	quantity, reason := calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings: settings, CurrentAvailable: 4, DecisionAvailable: 0, Now: now,
		UtilizationPercent: &full, InterruptionEligible: true,
	})
	if quantity != 10 || reason != "utilization_threshold" {
		t.Fatalf("max of interruption and full utilization = %d/%q, want 10/utilization_threshold", quantity, reason)
	}
	quantity, reason = calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings: settings, CurrentAvailable: 0, DecisionAvailable: 0, Now: now,
		InterruptionEligible: false, UtilizationPercent: &full,
	})
	if quantity != 10 || reason != "utilization_threshold" {
		t.Fatalf("approximate curve still uses utilization = %d/%q, want 10/utilization_threshold", quantity, reason)
	}
	quantity, reason = calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings: settings, CurrentAvailable: 0, DecisionAvailable: 0, Now: now,
		InterruptionEligible: false,
	})
	if quantity != 0 || reason != "utilization_unavailable" {
		t.Fatalf("approximate curve without utilization = %d/%q, want 0/utilization_unavailable", quantity, reason)
	}
}

func TestCalculateAutoReplenishQuantityScheduleNotDueUsesNeutralReason(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	next := now.Add(time.Hour)
	settings := CustomerAutoReplenishSettings{
		ReplenishLimit: 20, ReplenishOnSchedule: true,
		ScheduleQuantity: 2, NextScheduleAt: &next,
	}
	quantity, reason := calculateAutoReplenishQuantity(settings, 8, now)
	if quantity != 0 || reason != "schedule_not_due" {
		t.Fatalf("not-due schedule = %d/%q, want 0/schedule_not_due", quantity, reason)
	}
}

func TestNormalizeAutoReplenishSettingsKeepsIndependentTriggersIndependent(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	saved, err := normalizeAutoReplenishSettings(CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: "team-sub2", ReplenishLimit: 10, ReplenishMinimum: 2,
		ProjectedInterruptionEnabled: true, InterruptionLeadMinutes: 15,
		UtilizationThresholdPercent: 80, ForecastLeadMinutes: 30,
		ReplenishOnSchedule: false, ScheduleIntervalMinutes: 60, ScheduleQuantity: 2,
		PollIntervalSeconds: 60, ExecutionMode: "shadow", TargetWatermark: 5,
		CooldownMinutes: 15, FreshWindowMinutes: 20,
	}, now)
	if err != nil {
		t.Fatalf("independent projected trigger rejected: %v", err)
	}
	if saved.ReplenishOnSchedule {
		t.Fatal("projected-only policy silently enabled the legacy schedule trigger")
	}
	if saved.TriggerMode == autoReplenishTriggerSchedule {
		t.Fatalf("projected-only policy synthesized legacy schedule mode: %q", saved.TriggerMode)
	}
	if !saved.ProjectedInterruptionEnabled || saved.ReplenishMinimum != 2 {
		t.Fatalf("independent values lost: projected=%v minimum=%d", saved.ProjectedInterruptionEnabled, saved.ReplenishMinimum)
	}
}

func TestNormalizeAutoReplenishSettingsUtilizationOnlyDoesNotFallBackToSchedule(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	saved, err := normalizeAutoReplenishSettings(CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: "team-sub2", ReplenishLimit: 10, ReplenishMinimum: 2,
		UtilizationTriggerEnabled: true, UtilizationThresholdPercent: 80,
		ReplenishOnETA: false, ReplenishOnSchedule: false,
		ForecastLeadMinutes: 30, InterruptionLeadMinutes: 10,
		ScheduleIntervalMinutes: 60, ScheduleQuantity: 2, PollIntervalSeconds: 60,
		ExecutionMode: "shadow", TargetWatermark: 5, CooldownMinutes: 15,
		FreshWindowMinutes: 20,
	}, now)
	if err != nil {
		t.Fatalf("utilization-only trigger rejected: %v", err)
	}
	if saved.ReplenishOnSchedule || saved.TriggerMode != "" {
		t.Fatalf("utilization-only policy schedule=%v mode=%q, want false/empty", saved.ReplenishOnSchedule, saved.TriggerMode)
	}
}

func TestDefaultAutoReplenishSettingsUseProjectedInterruption(t *testing.T) {
	settings := defaultCustomerAutoReplenishSettings(time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC))
	if !settings.ProjectedInterruptionEnabled || !settings.ReplenishOnETA || settings.ReplenishOnSchedule {
		t.Fatalf("new default trigger state projected=%v eta=%v schedule=%v, want true/true/false", settings.ProjectedInterruptionEnabled, settings.ReplenishOnETA, settings.ReplenishOnSchedule)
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
	if !strings.Contains(saved.ExecutionNote, "硬间隔") || !strings.Contains(saved.ExecutionNote, "到点释放未完成采购") {
		t.Fatalf("schedule execution note = %q, want hard-clock copy", saved.ExecutionNote)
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

func TestAutoReplenishLiveDeliveredQuantityPrefersOrderWhileRunIsZero(t *testing.T) {
	if got := autoReplenishLiveDeliveredQuantity(0, 137); got != 137 {
		t.Fatalf("in-flight delivered=%d, want 137", got)
	}
	if got := autoReplenishLiveDeliveredQuantity(200, 200); got != 200 {
		t.Fatalf("closed delivered=%d, want 200", got)
	}
	if got := autoReplenishLiveDeliveredQuantity(26, 0); got != 26 {
		t.Fatalf("stored delivered must not drop to 0, got %d", got)
	}
	source, err := os.ReadFile("customer_auto_replenish_executor.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	if !strings.Contains(text, "GREATEST(run.delivered_quantity, COALESCE(pickup.delivered_quantity, 0))") {
		t.Fatal("run list API must expose live pickup delivered_quantity while procurement is open")
	}
	if !strings.Contains(text, "delivered_quantity=GREATEST(delivered_quantity, $5)") &&
		!strings.Contains(text, "delivered_quantity=GREATEST(delivered_quantity, $4)") {
		t.Fatal("in-flight AR ticks must copy order delivered_quantity onto the run")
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

func TestAutoReplenishPushingEnqueuesInsteadOfCallingHub(t *testing.T) {
	payload, err := os.ReadFile("customer_auto_replenish_executor.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(payload)
	if !strings.Contains(text, `repository.enqueueAutoReplenishPushJobs`) ||
		!strings.Contains(text, `EnqueuePickupPushJob(ctx, principal, orderPublicID, target.PublicID, "auto_replenish", now)`) {
		t.Fatal("AR pushing must enqueue one job for every selected Hub")
	}
	if strings.Contains(text, "PushPickupOrderToHub(") {
		t.Fatal("AR tick must not call Hub import inline")
	}
	if !strings.Contains(text, "if client != nil") || !strings.Contains(text, "ProcessPickupPushRound") {
		t.Fatal("production AR worker must leave queue drain to the pickup-push worker")
	}
}

func TestAutoReplenishCaughtUpSkipsHeavyPush(t *testing.T) {
	// Decision matrix used by pushing/retryable/blocked_hub before enqueue.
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

func TestHubRunningLeaseTimeoutDefaultAllowsLongSub2AndCPAImport(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_RUNNING_TIMEOUT", "")
	if got := hubRunningLeaseTimeout(); got != 10*time.Minute {
		t.Fatalf("hub running timeout = %s, want 10m so Sub2/CPA imports are not swept mid-POST", got)
	}
	if got := pickupPushRunningTimeout(); got != 10*time.Minute {
		t.Fatalf("pickup push running timeout = %s, want the same 10m default", got)
	}
	t.Setenv("CODEXFLOW_HUB_RUNNING_TIMEOUT", "5m")
	if got := hubRunningLeaseTimeout(); got != 5*time.Minute {
		t.Fatalf("hub running timeout override = %s, want 5m", got)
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

func TestEnqueueAutoReplenishTargetsDoesNotBlockLaterHubs(t *testing.T) {
	targets := []autoReplenishHubTarget{
		{InternalID: "internal-a", PublicID: "hub_a"},
		{InternalID: "internal-b", PublicID: "hub_b"},
		{InternalID: "internal-c", PublicID: "hub_c"},
	}
	calls := make([]string, 0, len(targets))
	err := enqueueAutoReplenishTargets(
		targets,
		func(target autoReplenishHubTarget) (int, error) {
			if target.PublicID == "hub_a" {
				return 0, errors.New("first Hub count unavailable")
			}
			return 1, nil
		},
		func(target autoReplenishHubTarget) error {
			calls = append(calls, target.PublicID)
			if target.PublicID == "hub_b" {
				return errors.New("second Hub enqueue unavailable")
			}
			return nil
		},
	)
	if err == nil {
		t.Fatal("per-Hub failures must be reported after all targets are visited")
	}
	if len(calls) != 2 || calls[0] != "hub_b" || calls[1] != "hub_c" {
		t.Fatalf("enqueue calls = %#v, want later Hubs visited after earlier failures", calls)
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

func TestManualPickupPathsDoNotWriteScheduleInterval(t *testing.T) {
	forbidden := []string{
		"customer_shelf_order.go",
		"customer_server.go",
		"customer_pickup_take.go",
		"customer_pickup_fulfillment.go",
		"customer_pickup_repository.go",
		"customer_pickup_worker.go",
		"customer_pickup_push_queue.go",
		"customer_pickup_push_worker.go",
		"customer_pickup_artifact.go",
	}
	for _, file := range forbidden {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(source)
		if strings.Contains(text, "UPDATE customer_auto_replenish_settings") {
			t.Fatalf("%s writes auto-replenish settings; manual pickup/reserve must not record the schedule interval", file)
		}
		for _, column := range []string{
			"next_schedule_at",
			"schedule_cycle_started_at",
			"schedule_remaining_quantity",
			"last_execution_at",
			"last_order_public_id",
		} {
			if strings.Contains(text, "SET "+column) || strings.Contains(text, column+"=") && strings.Contains(text, "customer_auto_replenish_settings") {
				t.Fatalf("%s mutates schedule column %s; auto interval only records its own clock", file, column)
			}
		}
		if file == "customer_shelf_order.go" &&
			!strings.Contains(text, "Manual/ops pickup is outside the hard-clock schedule") {
			t.Fatal("manual pickup must document that it does not record the schedule interval")
		}
	}

	for _, file := range []string{
		"customer_pickup_delivery.go",
		"customer_hub_workspace_kill.go",
	} {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(source)
		if !strings.Contains(text, "JOIN customer_auto_replenish_runs") &&
			!strings.Contains(text, "FROM customer_auto_replenish_runs") {
			t.Fatalf("%s may restore schedule remaining only through an auto-replenish run", file)
		}
		if strings.Contains(text, "next_schedule_at=") || strings.Contains(text, "last_execution_at=") ||
			strings.Contains(text, "last_order_public_id=") {
			t.Fatalf("%s must not move the auto interval clock or last auto order", file)
		}
	}
}

func TestScheduleDeadlineReleaseUsesShortTransactionsAndProcurementCAS(t *testing.T) {
	source, err := os.ReadFile("customer_auto_replenish_executor.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	for _, required := range []string{
		"func (repository *CustomerRepository) releaseDueAutoReplenishScheduleCycles",
		"FOR UPDATE OF settings SKIP LOCKED",
		"schedule_cycle_released",
		"last_execution_at=statement_timestamp()",
		"procurement_completed_at IS NULL",
		"Never settings→run",
		"Adopt the locked generation",
		"closeUnstartedAutoReplenishRunAtDeadline",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("deadline release missing %q", required)
		}
	}
	if !strings.Contains(text, "CancelPickupOrder") {
		t.Fatal("deadline release must cancel outstanding pickup without holding settings")
	}
	releaseAt := strings.Index(text, "releaseDueAutoReplenishScheduleCycles(ctx, now, limit)")
	claimAt := strings.Index(text, "claimDueAutoReplenishPolicies(ctx, now, limit)")
	if releaseAt < 0 || claimAt < 0 || releaseAt > claimAt {
		t.Fatal("deadline release must run before claiming due policies")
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
	if !strings.Contains(text, `manualReview := false`) {
		t.Fatal("B-BUY-04: failed finish must not latch policy_state=manual_review")
	}
	if strings.Contains(text, `case "failed":
		policyState = "manual_review"`) {
		t.Fatal("B-BUY-04: AR failed must not write policy_state=manual_review")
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
