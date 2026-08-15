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
