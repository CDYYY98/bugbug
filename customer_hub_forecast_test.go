package main

import (
	"testing"
	"time"
)

func TestBuildCustomerHubTokenTrendUsesActualAndConservativeRates(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	trend := buildCustomerHubTokenTrend([]customerHubUsageBucket{
		{BucketAt: now.Add(-3 * time.Hour), Requests: 10, TotalTokens: 6000},
		{BucketAt: now.Add(-2 * time.Hour), Requests: 20, TotalTokens: 12000},
		{BucketAt: now.Add(-time.Hour), Requests: 30, TotalTokens: 18000},
		{BucketAt: now.Truncate(time.Hour), Requests: 40, TotalTokens: 12000},
	}, now)

	if trend.State != "ready" || trend.Scope != "hub_instance" || trend.Confidence != "normal" {
		t.Fatalf("trend state/scope/confidence = %q/%q/%q", trend.State, trend.Scope, trend.Confidence)
	}
	if trend.SampleHours != 4 || len(trend.Points) != 4 {
		t.Fatalf("samples=%d points=%d want 4", trend.SampleHours, len(trend.Points))
	}
	if trend.ActualTokensPerMinute != 400 {
		t.Fatalf("current partial-hour rate=%v want 400", trend.ActualTokensPerMinute)
	}
	if trend.ConservativeTokensPerMinute < trend.ActualTokensPerMinute {
		t.Fatalf("conservative rate=%v below actual=%v", trend.ConservativeTokensPerMinute, trend.ActualTokensPerMinute)
	}
}

func TestBuildCustomerHubTokenTrendKeepsSuccessfulEmptySampleDistinctFromStale(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	trend := buildCustomerHubTokenTrend(nil, now)
	if trend.State != "ready" || trend.Confidence != "cold_start" || trend.Reason != "no_usage_samples" {
		t.Fatalf("empty successful trend=%+v", trend)
	}
	if trend.ActualTokensPerMinute != 0 || len(trend.Points) != 0 {
		t.Fatalf("empty successful trend contains invented usage: %+v", trend)
	}
	persisted, err := marshalCustomerHubUsage(&trend)
	if err != nil || len(persisted) == 0 {
		t.Fatalf("successful empty usage must persist as measured zero, bytes=%d err=%v", len(persisted), err)
	}
	loaded := unmarshalCustomerHubUsage(persisted)
	if loaded == nil || loaded.State != "ready" || loaded.Reason != "no_usage_samples" || len(loaded.Points) != 0 {
		t.Fatalf("persisted empty usage=%+v", loaded)
	}
}

func TestBuildCustomerHubTokenTrendUsesLatestBucketEndAndMarksOldDataStale(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	trend := buildCustomerHubTokenTrend([]customerHubUsageBucket{{
		BucketAt: now.Add(-2 * time.Hour), Requests: 5, TotalTokens: 600,
	}}, now)
	wantEnd := time.Date(2026, time.August, 16, 11, 0, 0, 0, time.UTC)
	if trend.State != "stale" || trend.Reason != "latest_bucket_stale" {
		t.Fatalf("old latest bucket state=%q reason=%q", trend.State, trend.Reason)
	}
	if !trend.ObservedAt.Equal(wantEnd) || !trend.WindowEnd.Equal(wantEnd) {
		t.Fatalf("observed/window end=%s/%s want %s", trend.ObservedAt, trend.WindowEnd, wantEnd)
	}
}

func TestBuildCustomerHubSupplyForecastDropsExpiredAccountsConservatively(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 2, 0, 0, time.UTC)
	lead := 30 * time.Minute
	forecast := buildCustomerHubSupplyForecast(now, lead, 3, []time.Time{
		now.Add(11 * time.Minute),
		now.Add(29 * time.Minute),
		now.Add(2 * time.Hour),
	}, true)

	if forecast.State != "ready" || forecast.ProjectedSchedulableAtLead == nil || *forecast.ProjectedSchedulableAtLead != 1 {
		t.Fatalf("forecast=%+v want one account at lead", forecast)
	}
	if len(forecast.Points) < 4 {
		t.Fatalf("supply points=%d want start, two drops, horizon", len(forecast.Points))
	}
	firstDrop := forecast.Points[1]
	if firstDrop.At.Minute()%5 != 0 || firstDrop.At.After(now.Add(11*time.Minute)) {
		t.Fatalf("first drop=%s must be rounded conservatively", firstDrop.At)
	}
	if firstDrop.SchedulableAccounts != 2 {
		t.Fatalf("first drop availability=%d want 2", firstDrop.SchedulableAccounts)
	}
}

func TestBuildCustomerHubSupplyForecastClampsCurrentExpiryBucket(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 2, 0, 0, time.UTC)
	forecast := buildCustomerHubSupplyForecast(now, 30*time.Minute, 1, []time.Time{
		now.Add(2 * time.Minute),
	}, true)
	if forecast.DepletionAt == nil || !forecast.DepletionAt.Equal(now) {
		t.Fatalf("depletion_at=%v want %s", forecast.DepletionAt, now)
	}
	for index, point := range forecast.Points {
		if point.At.Before(now) {
			t.Fatalf("point[%d]=%s precedes observed_at %s", index, point.At, now)
		}
		if index > 0 && point.At.Before(forecast.Points[index-1].At) {
			t.Fatalf("point[%d]=%s is before point[%d]=%s", index, point.At, index-1, forecast.Points[index-1].At)
		}
	}
}

func TestCustomerHubSupplyForecastSeparatesCoverageWatermarkAndReplenish(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	forecast := buildCustomerHubSupplyForecast(now, 30*time.Minute, 2, []time.Time{
		now.Add(50 * time.Minute),
		now.Add(60 * time.Minute),
	}, true)
	if forecast.DepletionAt == nil || !forecast.DepletionAt.Equal(now.Add(60*time.Minute)) {
		t.Fatalf("depletion_at=%v want %s", forecast.DepletionAt, now.Add(60*time.Minute))
	}
	settings := CustomerAutoReplenishSettings{
		Enabled: true, ReplenishOnETA: true, LowWatermark: 1,
		TargetWatermark: 4, ReplenishLimit: 10,
	}
	available, quantity, reason := applyCustomerHubSupplyPolicy(&forecast, settings, 0, now)
	if available != 2 || quantity != 0 || reason != "above_watermark" {
		t.Fatalf("policy available=%d quantity=%d reason=%q", available, quantity, reason)
	}
	if forecast.WatermarkAt == nil || !forecast.WatermarkAt.Equal(now.Add(50*time.Minute)) {
		t.Fatalf("watermark_at=%v want %s", forecast.WatermarkAt, now.Add(50*time.Minute))
	}
	if forecast.ReplenishAt == nil || !forecast.ReplenishAt.Equal(now.Add(20*time.Minute)) {
		t.Fatalf("replenish_at=%v want %s", forecast.ReplenishAt, now.Add(20*time.Minute))
	}
	if forecast.TriggerAt == nil || !forecast.TriggerAt.Equal(now.Add(50*time.Minute)) {
		t.Fatalf("compat trigger_at=%v want %s", forecast.TriggerAt, now.Add(50*time.Minute))
	}
	if forecast.WouldTrigger == nil || *forecast.WouldTrigger {
		t.Fatalf("would_trigger=%v want false", forecast.WouldTrigger)
	}
}

func TestCustomerHubForecastDecisionRequiresCompleteSupplyData(t *testing.T) {
	current := 3
	projected := 1
	unknown := &CustomerHubSupplyForecast{
		State: "unknown", AvailableNow: current, ProjectedSchedulableAtLead: &projected,
	}
	available, triggered := customerHubForecastDecision(CustomerHubCapacitySnapshot{
		Available: projected, CurrentAvailable: &current, SupplyForecast: unknown,
	}, 0, 1)
	if available != 3 || triggered {
		t.Fatalf("unknown expiry data selected available=%d trigger=%v", available, triggered)
	}

	unknown.State = "ready"
	available, triggered = customerHubForecastDecision(CustomerHubCapacitySnapshot{
		Available: projected, CurrentAvailable: &current, SupplyForecast: unknown,
	}, 0, 1)
	if available != 1 || !triggered {
		t.Fatalf("ready forecast selected available=%d trigger=%v", available, triggered)
	}
}

func TestCustomerHubCapacityPolicyRejectsUnsupportedOrApproximateForecasts(t *testing.T) {
	unsupported := CustomerHubCapacitySnapshot{
		Available: 3,
		SupplyForecast: &CustomerHubSupplyForecast{
			State: "unsupported", AvailableNow: 3,
		},
	}
	if !customerHubCapacityDataIncomplete(unsupported) {
		t.Fatal("unsupported supply forecast was treated as complete")
	}
	unsupported.SupplyForecast.State = "ready"
	unsupported.Approximate = true
	if !customerHubCapacityDataIncomplete(unsupported) {
		t.Fatal("approximate capacity was treated as complete")
	}
	if customerHubCapacityRequiredForPolicy(CustomerAutoReplenishSettings{ReplenishOnSchedule: true}) {
		t.Fatal("pure schedule unexpectedly requires an expiry forecast")
	}
	if !customerHubCapacityRequiredForPolicy(CustomerAutoReplenishSettings{ReplenishOnETA: true}) {
		t.Fatal("ETA policy did not require an expiry forecast")
	}
}

func TestCustomerHubSupplyPolicySettingsApplyOnlyToSelectedTarget(t *testing.T) {
	settings := CustomerAutoReplenishSettings{
		Enabled:      true,
		TargetHubIDs: []string{"hub-a", "hub-b"},
	}
	if selected := customerHubSupplyPolicySettingsForTarget(settings, "hub-b"); !selected.Enabled {
		t.Fatal("selected Hub lost the organization policy")
	}
	if unselected := customerHubSupplyPolicySettingsForTarget(settings, "hub-c"); unselected.Enabled {
		t.Fatal("unselected Hub inherited the organization policy")
	}
	legacy := settings
	legacy.TargetHubIDs = nil
	legacy.HubID = "hub-legacy"
	if selected := customerHubSupplyPolicySettingsForTarget(legacy, "hub-legacy"); !selected.Enabled {
		t.Fatal("legacy primary Hub lost its compatibility policy")
	}
}

func TestApplyCustomerHubSupplyPolicyFailsClosedWhenForecastUnsupported(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	forecast := &CustomerHubSupplyForecast{State: "unsupported", AvailableNow: 0}
	settings := CustomerAutoReplenishSettings{
		Enabled: true, ProjectedInterruptionEnabled: true,
		ReplenishMinimum: 1, ReplenishLimit: 10,
	}
	available, quantity, reason := applyCustomerHubSupplyPolicy(forecast, settings, 0, now)
	if available != 0 || quantity != 0 || reason != "supply_forecast_unsupported" {
		t.Fatalf("unsupported forecast available=%d quantity=%d reason=%q", available, quantity, reason)
	}
}

func TestApplyCustomerHubSupplyPolicyMatchesWatermarkQuantity(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	projected := 1
	forecast := &CustomerHubSupplyForecast{
		State: "ready", ObservedAt: now, LeadMinutes: 30, AvailableNow: 3,
		ProjectedSchedulableAtLead: &projected,
		Points: []CustomerHubSupplyPoint{
			{At: now, SchedulableAccounts: 3},
			{At: now.Add(20 * time.Minute), SchedulableAccounts: 1},
		},
	}
	settings := CustomerAutoReplenishSettings{
		Enabled: true, ReplenishOnETA: true, LowWatermark: 1,
		TargetWatermark: 5, ReplenishLimit: 10,
	}
	available, quantity, reason := applyCustomerHubSupplyPolicy(forecast, settings, 0, now)
	if available != 1 || quantity != 4 || reason != "forecast_watermark" {
		t.Fatalf("policy available=%d quantity=%d reason=%q", available, quantity, reason)
	}
	if forecast.TriggerAt == nil || !forecast.TriggerAt.Equal(now.Add(20*time.Minute)) {
		t.Fatalf("trigger_at=%v want %s", forecast.TriggerAt, now.Add(20*time.Minute))
	}
	if forecast.ReplenishAt == nil || !forecast.ReplenishAt.Equal(now) {
		t.Fatalf("replenish_at=%v want current evaluation time %s", forecast.ReplenishAt, now)
	}
	if forecast.PolicyReason != "forecast_watermark" {
		t.Fatalf("policy_reason=%q want forecast_watermark", forecast.PolicyReason)
	}
}

func TestCustomerHubProjectionSanitizersDownsampleAndKeepEndpoints(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	usage := &CustomerHubTokenTrend{State: "ready", ObservedAt: now, WindowStart: now, WindowEnd: now, Points: make([]CustomerHubTokenTrendPoint, 120)}
	for index := range usage.Points {
		usage.Points[index] = CustomerHubTokenTrendPoint{BucketAt: now.Add(time.Duration(index) * time.Hour), TotalTokens: int64(index)}
	}
	sanitizedUsage := sanitizeCustomerHubUsage(usage)
	if len(sanitizedUsage.Points) != customerHubPersistedUsagePointLimit ||
		!sanitizedUsage.Points[0].BucketAt.Equal(usage.Points[0].BucketAt) ||
		!sanitizedUsage.Points[len(sanitizedUsage.Points)-1].BucketAt.Equal(usage.Points[len(usage.Points)-1].BucketAt) {
		t.Fatalf("usage downsample endpoints=%d first=%s last=%s", len(sanitizedUsage.Points), sanitizedUsage.Points[0].BucketAt, sanitizedUsage.Points[len(sanitizedUsage.Points)-1].BucketAt)
	}

	supply := &CustomerHubSupplyForecast{
		State: "ready", ObservedAt: now, PolicyReason: "hub_capacity_approximate",
		Points: make([]CustomerHubSupplyPoint, 600),
	}
	for index := range supply.Points {
		supply.Points[index] = CustomerHubSupplyPoint{At: now.Add(time.Duration(index) * time.Minute), SchedulableAccounts: 600 - index}
	}
	sanitizedSupply := sanitizeCustomerHubSupply(supply)
	if len(sanitizedSupply.Points) != customerHubPersistedSupplyPointLimit ||
		!sanitizedSupply.Points[0].At.Equal(supply.Points[0].At) ||
		!sanitizedSupply.Points[len(sanitizedSupply.Points)-1].At.Equal(supply.Points[len(supply.Points)-1].At) ||
		sanitizedSupply.PolicyReason != "hub_capacity_approximate" {
		t.Fatalf("supply downsample endpoints=%d first=%s last=%s", len(sanitizedSupply.Points), sanitizedSupply.Points[0].At, sanitizedSupply.Points[len(sanitizedSupply.Points)-1].At)
	}
}
