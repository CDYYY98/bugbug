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

func TestBuildCustomerHubSupplyForecastRejectsExpiredOrInexactInputs(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 2, 0, 0, time.UTC)
	tests := []struct {
		name   string
		exact  bool
		expiry time.Time
		reason string
	}{
		{name: "inexact_precedes_expiry_validation", exact: false, expiry: now.Add(-time.Minute), reason: "expiry_data_incomplete"},
		{name: "expires_now", exact: true, expiry: now, reason: "expired_schedulable_account"},
		{name: "expired", exact: true, expiry: now.Add(-time.Minute), reason: "expired_schedulable_account"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			forecast := buildCustomerHubSupplyForecast(now, 30*time.Minute, 1, []time.Time{test.expiry}, test.exact)
			if forecast.State != "unknown" || forecast.Reason != test.reason || len(forecast.Points) != 0 {
				t.Fatalf("forecast=%+v", forecast)
			}
		})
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
	available, quantity, reason := applyCustomerHubSupplyPolicy(&forecast, settings, 0, nil, now)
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
	}, 0, 1, false)
	if available != 3 || triggered {
		t.Fatalf("unknown expiry data selected available=%d trigger=%v", available, triggered)
	}

	unknown.State = "ready"
	available, triggered = customerHubForecastDecision(CustomerHubCapacitySnapshot{
		Available: projected, CurrentAvailable: &current, SupplyForecast: unknown,
	}, 0, 1, false)
	if available != 1 || !triggered {
		t.Fatalf("ready forecast selected available=%d trigger=%v", available, triggered)
	}
}

func TestCustomerHubForecastDecisionUsesWindowMinimumOnlyForProjectedInterruption(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	current := 1
	projected := 1
	minimum := 0
	forecast := &CustomerHubSupplyForecast{
		State: "ready", AvailableNow: current, ProjectedSchedulableAtLead: &projected,
		MinimumSchedulableWithinLead: &minimum,
		Points: []CustomerHubSupplyPoint{
			{At: now, SchedulableAccounts: 1},
			{At: now.Add(5 * time.Minute), SchedulableAccounts: 0},
			{At: now.Add(12 * time.Minute), SchedulableAccounts: 1},
		},
	}
	snapshot := CustomerHubCapacitySnapshot{Available: current, CurrentAvailable: &current, SupplyForecast: forecast}
	available, triggered := customerHubForecastDecision(snapshot, 0, 0, true)
	if available != 0 || !triggered {
		t.Fatalf("projected interruption decision available=%d triggered=%v", available, triggered)
	}
	available, triggered = customerHubForecastDecision(snapshot, 0, 0, false)
	if available != 1 || triggered {
		t.Fatalf("legacy ETA decision available=%d triggered=%v", available, triggered)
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
	available, quantity, reason := applyCustomerHubSupplyPolicy(forecast, settings, 0, nil, now)
	if available != 0 || quantity != 0 || reason != "supply_forecast_unsupported" {
		t.Fatalf("unsupported forecast available=%d quantity=%d reason=%q", available, quantity, reason)
	}
	settings.UtilizationTriggerEnabled = true
	settings.UtilizationThresholdPercent = 80
	full := 100
	forecast = &CustomerHubSupplyForecast{State: "unsupported", AvailableNow: 0}
	available, quantity, reason = applyCustomerHubSupplyPolicy(forecast, settings, 0, &full, now)
	if available != 0 || quantity != 10 || reason != "utilization_threshold" {
		t.Fatalf("unsupported forecast with utilization available=%d quantity=%d reason=%q", available, quantity, reason)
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
	available, quantity, reason := applyCustomerHubSupplyPolicy(forecast, settings, 0, nil, now)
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

func TestApplyCustomerHubSupplyPolicyUsesActiveForecastThreshold(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	expiries := []time.Time{now.Add(30 * time.Minute)}
	for range 5 {
		expiries = append(expiries, now.Add(60*time.Minute))
	}
	newForecast := func() CustomerHubSupplyForecast {
		return buildCustomerHubSupplyForecast(now, 10*time.Minute, 6, expiries, true)
	}

	projected := CustomerAutoReplenishSettings{
		Enabled: true, ReplenishOnETA: true, ProjectedInterruptionEnabled: true,
		InterruptionLeadMinutes: 10, LowWatermark: 5, TargetWatermark: 8,
		ReplenishMinimum: 2, ReplenishLimit: 10,
	}
	forecast := newForecast()
	available, quantity, reason := applyCustomerHubSupplyPolicy(&forecast, projected, 0, nil, now)
	if available != 6 || quantity != 0 || reason != "projected_capacity_available" {
		t.Fatalf("projected policy available=%d quantity=%d reason=%q", available, quantity, reason)
	}
	if forecast.LowWatermark == nil || *forecast.LowWatermark != 0 ||
		forecast.WatermarkAt == nil || !forecast.WatermarkAt.Equal(now.Add(60*time.Minute)) ||
		forecast.ReplenishAt == nil || !forecast.ReplenishAt.Equal(now.Add(50*time.Minute)) {
		t.Fatalf("projected threshold=%v watermark=%v replenish=%v", forecast.LowWatermark, forecast.WatermarkAt, forecast.ReplenishAt)
	}

	legacy := projected
	legacy.ProjectedInterruptionEnabled = false
	legacy.ForecastLeadMinutes = 10
	forecast = newForecast()
	_, _, _ = applyCustomerHubSupplyPolicy(&forecast, legacy, 0, nil, now)
	if forecast.LowWatermark == nil || *forecast.LowWatermark != 5 ||
		forecast.WatermarkAt == nil || !forecast.WatermarkAt.Equal(now.Add(30*time.Minute)) ||
		forecast.ReplenishAt == nil || !forecast.ReplenishAt.Equal(now.Add(20*time.Minute)) {
		t.Fatalf("legacy threshold=%v watermark=%v replenish=%v", forecast.LowWatermark, forecast.WatermarkAt, forecast.ReplenishAt)
	}

	forecast = newForecast()
	available, quantity, reason = applyCustomerHubSupplyPolicy(&forecast, projected, 1, nil, now)
	if available != 7 || quantity != 0 || reason != "projected_capacity_available" || forecast.WatermarkAt != nil {
		t.Fatalf("backlog policy available=%d quantity=%d reason=%q watermark=%v", available, quantity, reason, forecast.WatermarkAt)
	}
}

func TestApplyCustomerHubSupplyPolicyReplacesLeadWindowSeats(t *testing.T) {
	now := time.Date(2026, time.August, 19, 12, 0, 0, 0, time.UTC)
	forecast := buildCustomerHubSupplyForecast(now, 5*time.Minute, 7, []time.Time{
		now.Add(1 * time.Minute),
		now.Add(2 * time.Minute),
		now.Add(3 * time.Minute),
		now.Add(3*time.Minute + 30*time.Second),
		now.Add(4 * time.Minute),
		now.Add(4*time.Minute + 30*time.Second),
		now.Add(5 * time.Minute),
	}, true)
	settings := CustomerAutoReplenishSettings{
		Enabled: true, ProjectedInterruptionEnabled: true, InterruptionLeadMinutes: 5,
		ReplenishMinimum: 3, ReplenishLimit: 10,
	}
	available, quantity, reason := applyCustomerHubSupplyPolicy(&forecast, settings, 0, nil, now)
	if available != 0 || quantity != 7 || reason != "projected_interruption" {
		t.Fatalf("lead-window policy available=%d quantity=%d reason=%q", available, quantity, reason)
	}
}

func TestApplyCustomerHubSupplyPolicyHonorsWorkerCooldown(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	newForecast := func() CustomerHubSupplyForecast {
		return buildCustomerHubSupplyForecast(now, 10*time.Minute, 0, nil, true)
	}
	lastExecution := now.Add(-5 * time.Minute)
	settings := CustomerAutoReplenishSettings{
		Enabled: true, ProjectedInterruptionEnabled: true, InterruptionLeadMinutes: 10,
		ReplenishMinimum: 2, ReplenishLimit: 10, CooldownMinutes: 10, LastExecutionAt: &lastExecution,
	}
	forecast := newForecast()
	available, quantity, reason := applyCustomerHubSupplyPolicy(&forecast, settings, 0, nil, now)
	if available != 0 || quantity != 0 || reason != "cooldown_active" ||
		forecast.WouldTrigger == nil || *forecast.WouldTrigger ||
		forecast.SuggestedQuantity == nil || *forecast.SuggestedQuantity != 0 ||
		forecast.ReplenishAt == nil || !forecast.ReplenishAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("cooldown overlay available=%d quantity=%d reason=%q forecast=%+v", available, quantity, reason, forecast)
	}

	lastExecution = now.Add(-10 * time.Minute)
	settings.LastExecutionAt = &lastExecution
	forecast = newForecast()
	_, quantity, reason = applyCustomerHubSupplyPolicy(&forecast, settings, 0, nil, now)
	if quantity != 2 || reason != "projected_interruption" {
		t.Fatalf("cooldown boundary quantity=%d reason=%q", quantity, reason)
	}

	lastExecution = now
	settings.LastExecutionAt = &lastExecution
	settings.ReplenishOnSchedule = true
	settings.ScheduleRemaining = 3
	forecast = newForecast()
	_, quantity, reason = applyCustomerHubSupplyPolicy(&forecast, settings, 0, nil, now)
	if quantity != 3 || reason == "cooldown_active" {
		t.Fatalf("schedule catchup quantity=%d reason=%q", quantity, reason)
	}
}

func TestApplyCustomerHubSupplyPolicyUsesSampledUtilization(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	newForecast := func() CustomerHubSupplyForecast {
		return buildCustomerHubSupplyForecast(now, 0, 8, nil, true)
	}
	settings := CustomerAutoReplenishSettings{
		Enabled: true, UtilizationTriggerEnabled: true, UtilizationThresholdPercent: 75,
		ReplenishMinimum: 4, ReplenishLimit: 20,
	}
	below, triggered := 70, 80

	for _, test := range []struct {
		name        string
		utilization *int
		quantity    int
		reason      string
	}{
		{name: "unavailable", quantity: 0, reason: "utilization_unavailable"},
		{name: "below", utilization: &below, quantity: 0, reason: "utilization_below_threshold"},
		{name: "triggered", utilization: &triggered, quantity: 4, reason: "utilization_threshold"},
	} {
		t.Run(test.name, func(t *testing.T) {
			forecast := newForecast()
			available, quantity, reason := applyCustomerHubSupplyPolicy(&forecast, settings, 0, test.utilization, now)
			if available != 8 || quantity != test.quantity || reason != test.reason ||
				forecast.EffectiveAvailable == nil || *forecast.EffectiveAvailable != 8 ||
				forecast.WouldTrigger == nil || *forecast.WouldTrigger != (test.quantity > 0) {
				t.Fatalf("utilization overlay available=%d quantity=%d reason=%q forecast=%+v", available, quantity, reason, forecast)
			}
		})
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

	minimum := 3
	supply := &CustomerHubSupplyForecast{
		State: "ready", ObservedAt: now, PolicyReason: "hub_capacity_approximate",
		MinimumSchedulableWithinLead: &minimum, QuotaState: "partial", QuotaAccountsObserved: 2,
		Points: make([]CustomerHubSupplyPoint, 600),
	}
	for index := range supply.Points {
		supply.Points[index] = CustomerHubSupplyPoint{At: now.Add(time.Duration(index) * time.Minute), SchedulableAccounts: 600 - index}
	}
	sanitizedSupply := sanitizeCustomerHubSupply(supply)
	if len(sanitizedSupply.Points) != customerHubPersistedSupplyPointLimit ||
		!sanitizedSupply.Points[0].At.Equal(supply.Points[0].At) ||
		!sanitizedSupply.Points[len(sanitizedSupply.Points)-1].At.Equal(supply.Points[len(supply.Points)-1].At) ||
		sanitizedSupply.PolicyReason != "hub_capacity_approximate" ||
		sanitizedSupply.MinimumSchedulableWithinLead == nil || *sanitizedSupply.MinimumSchedulableWithinLead != 3 ||
		sanitizedSupply.QuotaState != "partial" || sanitizedSupply.QuotaAccountsObserved != 2 {
		t.Fatalf("supply downsample endpoints=%d first=%s last=%s", len(sanitizedSupply.Points), sanitizedSupply.Points[0].At, sanitizedSupply.Points[len(sanitizedSupply.Points)-1].At)
	}
}

func TestCustomerHubSupplyPolicyReasonsSurvivePersistenceSanitization(t *testing.T) {
	for _, reason := range []string{"cooldown_active", "utilization_threshold"} {
		t.Run(reason, func(t *testing.T) {
			now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
			sanitized := sanitizeCustomerHubSupply(&CustomerHubSupplyForecast{
				State: "ready", ObservedAt: now, PolicyReason: reason,
			})
			if sanitized == nil {
				t.Fatal("sanitized supply is nil")
			}
			if sanitized.PolicyReason != reason {
				t.Fatalf("policy reason after sanitization=%q want %q", sanitized.PolicyReason, reason)
			}
		})
	}
}
