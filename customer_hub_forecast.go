package main

import (
	"math"
	"sort"
	"strings"
	"time"
)

const (
	customerHubForecastDefaultLead = 30 * time.Minute
	customerHubForecastMinHorizon  = time.Hour
	customerHubForecastMaxHorizon  = 48 * time.Hour
	customerHubExpiryBucket        = 5 * time.Minute
)

// CustomerHubTokenTrend contains sanitized Hub-wide traffic aggregates. It is
// deliberately separate from OAuth supply: Sub2 does not expose a trustworthy
// conversion from billed tokens to remaining OAuth quota.
type CustomerHubTokenTrend struct {
	State                       string                       `json:"state"`
	Scope                       string                       `json:"scope"`
	ObservedAt                  time.Time                    `json:"observed_at"`
	WindowStart                 time.Time                    `json:"window_start"`
	WindowEnd                   time.Time                    `json:"window_end"`
	Granularity                 string                       `json:"granularity"`
	Points                      []CustomerHubTokenTrendPoint `json:"points"`
	CurrentHourTokens           int64                        `json:"current_hour_tokens"`
	ActualTokensPerMinute       float64                      `json:"actual_tokens_per_minute"`
	ConservativeTokensPerMinute float64                      `json:"conservative_tokens_per_minute"`
	SampleHours                 int                          `json:"sample_hours"`
	Confidence                  string                       `json:"confidence"`
	Reason                      string                       `json:"reason,omitempty"`
}

type CustomerHubTokenTrendPoint struct {
	BucketAt                    time.Time `json:"bucket_at"`
	Requests                    int64     `json:"requests"`
	InputTokens                 int64     `json:"input_tokens"`
	OutputTokens                int64     `json:"output_tokens"`
	CacheCreationTokens         int64     `json:"cache_creation_tokens"`
	CacheReadTokens             int64     `json:"cache_read_tokens"`
	TotalTokens                 int64     `json:"total_tokens"`
	ActualTokensPerMinute       float64   `json:"actual_tokens_per_minute"`
	ConservativeTokensPerMinute float64   `json:"conservative_tokens_per_minute"`
}

type CustomerHubSupplyForecast struct {
	State                        string     `json:"state"`
	ObservedAt                   time.Time  `json:"observed_at"`
	LeadMinutes                  int        `json:"lead_minutes"`
	AvailableNow                 int        `json:"available_now"`
	ProjectedSchedulableAtLead   *int       `json:"projected_schedulable_at_lead,omitempty"`
	MinimumSchedulableWithinLead *int       `json:"minimum_schedulable_within_lead,omitempty"`
	QuotaState                   string     `json:"quota_state,omitempty"`
	QuotaAccountsObserved        int        `json:"quota_accounts_observed,omitempty"`
	QuotaAccountsBlocked         int        `json:"quota_accounts_blocked,omitempty"`
	QuotaAccountsPredicted       int        `json:"quota_accounts_predicted,omitempty"`
	QuotaAccountsUnknown         int        `json:"quota_accounts_unknown,omitempty"`
	QuotaNextExhaustionAt        *time.Time `json:"quota_next_exhaustion_at,omitempty"`
	// DepletionAt is derived from the normal-account supply event curve,
	// including quota blocks and recoveries. Pending push inventory is excluded
	// until its Hub import completes.
	DepletionAt        *time.Time `json:"depletion_at,omitempty"`
	LowWatermark       *int       `json:"low_watermark,omitempty"`
	TargetWatermark    *int       `json:"target_watermark,omitempty"`
	PushBacklog        *int       `json:"push_backlog,omitempty"`
	EffectiveAvailable *int       `json:"effective_available,omitempty"`
	WouldTrigger       *bool      `json:"would_trigger,omitempty"`
	SuggestedQuantity  *int       `json:"suggested_quantity,omitempty"`
	// WatermarkAt is the first effective-supply point at or below the low
	// watermark. ReplenishAt subtracts the configured lead from that point.
	// TriggerAt is retained only as a compatibility alias for WatermarkAt.
	WatermarkAt  *time.Time               `json:"watermark_at,omitempty"`
	ReplenishAt  *time.Time               `json:"replenish_at,omitempty"`
	TriggerAt    *time.Time               `json:"trigger_at,omitempty"`
	PolicyReason string                   `json:"policy_reason,omitempty"`
	Points       []CustomerHubSupplyPoint `json:"points"`
	Confidence   string                   `json:"confidence"`
	Reason       string                   `json:"reason,omitempty"`
}

type CustomerHubSupplyPoint struct {
	At                  time.Time `json:"at"`
	SchedulableAccounts int       `json:"schedulable_accounts"`
	EffectiveAvailable  *int      `json:"effective_available,omitempty"`
}

type customerHubUsageBucket struct {
	BucketAt            time.Time
	Requests            int64
	InputTokens         int64
	OutputTokens        int64
	CacheCreationTokens int64
	CacheReadTokens     int64
	TotalTokens         int64
}

func buildCustomerHubTokenTrend(buckets []customerHubUsageBucket, observedAt time.Time) CustomerHubTokenTrend {
	now := observedAt.UTC()
	windowStart := now.Add(-24 * time.Hour)
	trend := CustomerHubTokenTrend{
		State:       "ready",
		Scope:       "hub_instance",
		ObservedAt:  now,
		WindowStart: windowStart,
		WindowEnd:   now,
		Granularity: "hour",
		Points:      make([]CustomerHubTokenTrendPoint, 0, len(buckets)),
		Confidence:  "cold_start",
	}

	sort.Slice(buckets, func(i, j int) bool { return buckets[i].BucketAt.Before(buckets[j].BucketAt) })
	filtered := make([]customerHubUsageBucket, 0, len(buckets))
	for _, bucket := range buckets {
		bucket.BucketAt = bucket.BucketAt.UTC().Truncate(time.Hour)
		if bucket.BucketAt.Before(windowStart.Truncate(time.Hour)) || bucket.BucketAt.After(now) {
			continue
		}
		if bucket.TotalTokens < 0 || bucket.Requests < 0 {
			continue
		}
		filtered = append(filtered, bucket)
	}
	if len(filtered) == 0 {
		trend.Reason = "no_usage_samples"
		return trend
	}

	rates := make([]float64, 0, len(filtered))
	ewma := 0.0
	for index, bucket := range filtered {
		minutes := 60.0
		if bucket.BucketAt.Equal(now.Truncate(time.Hour)) {
			minutes = math.Max(1, math.Min(60, now.Sub(bucket.BucketAt).Minutes()))
		}
		actualRate := float64(bucket.TotalTokens) / minutes
		if index == 0 {
			ewma = actualRate
		} else {
			ewma = 0.35*actualRate + 0.65*ewma
		}
		rates = append(rates, actualRate)
		recent := rates[max(0, len(rates)-6):]
		conservative := math.Max(actualRate, math.Max(ewma*1.15, percentileFloat64(recent, 0.75)))
		trend.Points = append(trend.Points, CustomerHubTokenTrendPoint{
			BucketAt: bucket.BucketAt, Requests: bucket.Requests,
			InputTokens: bucket.InputTokens, OutputTokens: bucket.OutputTokens,
			CacheCreationTokens: bucket.CacheCreationTokens, CacheReadTokens: bucket.CacheReadTokens,
			TotalTokens: bucket.TotalTokens, ActualTokensPerMinute: actualRate,
			ConservativeTokensPerMinute: conservative,
		})
	}

	last := trend.Points[len(trend.Points)-1]
	latestBucketEnd := last.BucketAt.Add(time.Hour)
	if latestBucketEnd.After(now) {
		latestBucketEnd = now
	}
	trend.ObservedAt = latestBucketEnd
	trend.WindowEnd = latestBucketEnd
	trend.CurrentHourTokens = last.TotalTokens
	trend.ActualTokensPerMinute = last.ActualTokensPerMinute
	trend.ConservativeTokensPerMinute = last.ConservativeTokensPerMinute
	trend.SampleHours = len(trend.Points)
	if len(trend.Points) >= 4 {
		trend.Confidence = "normal"
	} else {
		trend.Confidence = "low"
		trend.Reason = "insufficient_history"
	}
	if now.Sub(latestBucketEnd) > customerHubUsageStaleAfter {
		trend.State = "stale"
		trend.Confidence = "low"
		trend.Reason = "latest_bucket_stale"
	}
	return trend
}

func percentileFloat64(values []float64, percentile float64) float64 {
	if len(values) == 0 {
		return 0
	}
	copyValues := append([]float64(nil), values...)
	sort.Float64s(copyValues)
	percentile = math.Max(0, math.Min(1, percentile))
	position := percentile * float64(len(copyValues)-1)
	lower := int(math.Floor(position))
	upper := int(math.Ceil(position))
	if lower == upper {
		return copyValues[lower]
	}
	weight := position - float64(lower)
	return copyValues[lower]*(1-weight) + copyValues[upper]*weight
}

func buildCustomerHubSupplyForecast(now time.Time, lead time.Duration, availableNow int, expiries []time.Time, exact bool, quota ...customerHubQuotaSummary) CustomerHubSupplyForecast {
	now = now.UTC()
	var summary customerHubQuotaSummary
	if len(quota) > 0 {
		summary = quota[0]
	}
	if !exact {
		return buildCustomerHubSupplyForecastWithEvents(now, lead, availableNow, nil, false, summary)
	}
	events := make([]customerHubSupplyEvent, 0, len(expiries))
	for _, expiry := range expiries {
		expiry = expiry.UTC()
		if !expiry.After(now) {
			forecast := buildCustomerHubSupplyForecastWithEvents(now, lead, availableNow, nil, false, summary)
			forecast.Reason = "expired_schedulable_account"
			return forecast
		}
		events = append(events, customerHubSupplyEvent{At: customerHubSupplyEventFloor(expiry, now), Delta: -1})
	}
	return buildCustomerHubSupplyForecastWithEvents(now, lead, availableNow, events, exact, summary)
}

func buildCustomerHubSupplyForecastWithEvents(now time.Time, lead time.Duration, availableNow int, supplyEvents []customerHubSupplyEvent, exact bool, quota customerHubQuotaSummary) CustomerHubSupplyForecast {
	now = now.UTC()
	if lead < 0 {
		lead = 0
	}
	forecast := CustomerHubSupplyForecast{
		State:        "unknown",
		ObservedAt:   now,
		LeadMinutes:  int(math.Ceil(lead.Minutes())),
		AvailableNow: max(availableNow, 0),
		Points:       []CustomerHubSupplyPoint{},
		Confidence:   "low",
		Reason:       "expiry_data_incomplete",
	}
	if !exact {
		return forecast
	}

	horizon := max(customerHubForecastMinHorizon, lead*2)
	horizon = min(horizon, customerHubForecastMaxHorizon)
	if horizon < lead {
		horizon = lead
	}
	end := now.Add(horizon)
	events := make(map[time.Time]int)
	for _, event := range supplyEvents {
		at := event.At.UTC()
		if event.Delta == 0 {
			continue
		}
		if at.Before(now) {
			forecast.Reason = "expired_schedulable_account"
			return forecast
		}
		events[at] += event.Delta
	}
	times := make([]time.Time, 0, len(events))
	for at := range events {
		if !at.After(end) {
			times = append(times, at)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })

	remaining := max(availableNow, 0)
	forecast.Points = append(forecast.Points, CustomerHubSupplyPoint{At: now, SchedulableAccounts: remaining})
	if remaining == 0 {
		at := now
		forecast.DepletionAt = &at
	}
	for _, at := range times {
		remaining = max(0, remaining+events[at])
		forecast.Points = append(forecast.Points, CustomerHubSupplyPoint{At: at, SchedulableAccounts: remaining})
		if remaining == 0 && forecast.DepletionAt == nil {
			depletionAt := at.UTC()
			forecast.DepletionAt = &depletionAt
		}
	}
	if forecast.Points[len(forecast.Points)-1].At.Before(end) {
		forecast.Points = append(forecast.Points, CustomerHubSupplyPoint{At: end, SchedulableAccounts: remaining})
	}
	projected := max(availableNow, 0)
	minimum := projected
	cutoff := now.Add(lead)
	for _, at := range times {
		if at.After(cutoff) {
			break
		}
		projected = max(0, projected+events[at])
		if projected < minimum {
			minimum = projected
		}
	}
	forecast.ProjectedSchedulableAtLead = &projected
	forecast.MinimumSchedulableWithinLead = &minimum
	forecast.State = "ready"
	forecast.Confidence = "exact"
	forecast.Reason = "expiry_curve_ready"
	if quota.AccountsObserved > 0 || quota.AccountsUnknown > 0 {
		forecast.QuotaState = quota.state()
		forecast.QuotaAccountsObserved = max(quota.AccountsObserved, 0)
		forecast.QuotaAccountsBlocked = max(quota.AccountsBlocked, 0)
		forecast.QuotaAccountsPredicted = max(quota.AccountsPredicted, 0)
		forecast.QuotaAccountsUnknown = max(quota.AccountsUnknown, 0)
		if quota.NextExhaustionAt != nil {
			value := quota.NextExhaustionAt.UTC()
			forecast.QuotaNextExhaustionAt = &value
		}
		if forecast.QuotaAccountsBlocked > 0 || forecast.QuotaAccountsPredicted > 0 {
			forecast.Reason = "quota_curve_ready"
			if forecast.QuotaAccountsPredicted > 0 {
				forecast.Confidence = "normal"
			}
		}
		if forecast.QuotaState == "unavailable" || forecast.QuotaState == "partial" {
			forecast.Confidence = "low"
		}
	}
	return forecast
}

func customerHubSupplyWatermarkAt(forecast *CustomerHubSupplyForecast, backlog, low int) *time.Time {
	if forecast == nil || forecast.State != "ready" {
		return nil
	}
	for _, point := range forecast.Points {
		if point.At.IsZero() || point.SchedulableAccounts+max(backlog, 0) > low {
			continue
		}
		at := point.At.UTC()
		return &at
	}
	return nil
}

func customerHubSupplyReplenishAt(watermarkAt *time.Time, lead time.Duration, now time.Time) *time.Time {
	if watermarkAt == nil {
		return nil
	}
	at := watermarkAt.UTC().Add(-max(lead, 0))
	now = now.UTC()
	if at.Before(now) {
		at = now
	}
	return &at
}

func customerHubSupplyAt(forecast *CustomerHubSupplyForecast, at time.Time) (int, bool) {
	if forecast == nil || forecast.State != "ready" || len(forecast.Points) == 0 {
		return 0, false
	}
	at = at.UTC()
	value := forecast.Points[0].SchedulableAccounts
	seen := false
	for _, point := range forecast.Points {
		if point.At.IsZero() || point.At.After(at) {
			break
		}
		value = point.SchedulableAccounts
		seen = true
	}
	if !seen && forecast.Points[0].At.After(at) {
		return 0, false
	}
	return max(value, 0), true
}

func customerHubMinimumSupplyUntil(forecast *CustomerHubSupplyForecast, until time.Time) (int, bool) {
	if forecast == nil || forecast.State != "ready" || len(forecast.Points) == 0 {
		return 0, false
	}
	until = until.UTC()
	minimum := forecast.Points[0].SchedulableAccounts
	seen := false
	for _, point := range forecast.Points {
		if point.At.IsZero() || point.At.After(until) {
			break
		}
		seen = true
		if point.SchedulableAccounts < minimum {
			minimum = point.SchedulableAccounts
		}
	}
	return max(minimum, 0), seen
}

func customerHubForecastLead(settings CustomerAutoReplenishSettings) time.Duration {
	if settings.ProjectedInterruptionEnabled {
		return time.Duration(max(settings.InterruptionLeadMinutes, 0)) * time.Minute
	}
	if settings.ReplenishOnETA {
		return time.Duration(max(settings.ForecastLeadMinutes, 0)) * time.Minute
	}
	return 0
}

func customerHubForecastThreshold(settings CustomerAutoReplenishSettings) int {
	if settings.ProjectedInterruptionEnabled {
		return 0
	}
	return max(settings.LowWatermark, 0)
}

// customerHubSupplyPolicySettingsForTarget keeps the status projection and the
// live worker aligned when an organization has several Hub connections. A
// policy is only meaningful for a Hub selected as an auto-push target; an
// unselected Hub must not inherit the organization's trigger switches.
func customerHubSupplyPolicySettingsForTarget(settings CustomerAutoReplenishSettings, hubID string) CustomerAutoReplenishSettings {
	hubID = strings.TrimSpace(hubID)
	selected := false
	for _, targetID := range settings.TargetHubIDs {
		if strings.TrimSpace(targetID) == hubID && hubID != "" {
			selected = true
			break
		}
	}
	if !selected && len(settings.TargetHubIDs) == 0 && strings.TrimSpace(settings.HubID) == hubID && hubID != "" {
		selected = true
	}
	if !selected {
		settings.Enabled = false
	}
	return settings
}

// customerHubCapacityDataIncomplete identifies a snapshot that must not drive
// an account-count purchase. Sub2 responses with missing expiry/schedulable
// fields are represented as an unknown supply forecast. CPA does not sample
// the auth-files list, so its horizon is always unknown and watermark/ETA
// purchases stay fail-closed.
func customerHubCapacityDataIncomplete(snapshot CustomerHubCapacitySnapshot) bool {
	if snapshot.Approximate || snapshot.UnknownExpiryAccounts > 0 || snapshot.SupplyHorizonUnknown {
		return true
	}
	return snapshot.SupplyForecast == nil || snapshot.SupplyForecast.State != "ready"
}

func customerHubCapacityRequiredForPolicy(settings CustomerAutoReplenishSettings) bool {
	return settings.ProjectedInterruptionEnabled || (!settings.ProjectedInterruptionEnabled && settings.ReplenishOnETA)
}

// customerHubForecastDecision is shared by preview and the live worker. It
// fails closed when the expiry curve is incomplete: only an exact ready curve
// can replace the current normal-account count with its lead-time projection.
func customerHubObservedAvailable(snapshot CustomerHubCapacitySnapshot, backlog int) int {
	current := snapshot.Available
	if snapshot.CurrentAvailable != nil {
		current = *snapshot.CurrentAvailable
	}
	return current + max(backlog, 0)
}

func customerHubForecastDecision(snapshot CustomerHubCapacitySnapshot, backlog, threshold int, useWindowMinimum bool) (available int, forecastTrigger bool) {
	current := customerHubObservedAvailable(snapshot, backlog)
	if current <= threshold {
		return current, false
	}
	if customerHubCapacityDataIncomplete(snapshot) {
		return current, false
	}
	if snapshot.SupplyForecast != nil && snapshot.SupplyForecast.State == "ready" {
		projected := snapshot.SupplyForecast.ProjectedSchedulableAtLead
		if useWindowMinimum && snapshot.SupplyForecast.MinimumSchedulableWithinLead != nil {
			projected = snapshot.SupplyForecast.MinimumSchedulableWithinLead
		}
		if projected != nil {
			projectedAvailable := *projected + max(backlog, 0)
			if projectedAvailable <= threshold {
				return projectedAvailable, true
			}
		}
	}
	return current, false
}

func applyCustomerHubSupplyPolicy(forecast *CustomerHubSupplyForecast, settings CustomerAutoReplenishSettings, backlog int, utilizationPercent *int, now time.Time) (available, quantity int, reason string) {
	if forecast == nil {
		forecast = &CustomerHubSupplyForecast{State: "unsupported", Confidence: "low", Reason: "supply_forecast_unavailable"}
	}
	target, queued := settings.TargetWatermark, max(backlog, 0)
	forecast.LowWatermark = nil
	forecast.TargetWatermark = nil
	forecast.PushBacklog = nil
	forecast.EffectiveAvailable = nil
	forecast.WouldTrigger = nil
	forecast.SuggestedQuantity = nil
	forecast.WatermarkAt = nil
	forecast.ReplenishAt = nil
	forecast.TriggerAt = nil
	forecast.PolicyReason = ""
	for index := range forecast.Points {
		forecast.Points[index].EffectiveAvailable = nil
	}
	rawAvailable := max(forecast.AvailableNow, 0) + queued
	if !settings.Enabled {
		wouldTrigger := false
		zero := 0
		forecast.WouldTrigger = &wouldTrigger
		forecast.SuggestedQuantity = &zero
		forecast.PolicyReason = "disabled"
		return rawAvailable, 0, "disabled"
	}

	forecastEnabled := settings.ReplenishOnETA || settings.ProjectedInterruptionEnabled
	available = rawAvailable
	forecast.EffectiveAvailable = &available
	forecastTriggered := false
	if forecastEnabled {
		lead := customerHubForecastLead(settings)
		threshold := customerHubForecastThreshold(settings)
		// A persisted forecast carries the effective lead used to build its
		// curve. Keep previews and older policies aligned when the settings
		// row predates the explicit lead-minute field.
		if lead <= 0 && forecast.LeadMinutes > 0 {
			lead = time.Duration(forecast.LeadMinutes) * time.Minute
		}
		forecast.LowWatermark = &threshold
		forecast.TargetWatermark = &target
		forecast.PushBacklog = &queued
		if forecast.State != "ready" {
			// Unknown expiry/schedulable data must not be interpreted as zero
			// capacity. Utilization and schedule can still fire; interruption
			// stays off until a ready curve exists.
			blockedReason := "hub_capacity_approximate"
			if forecast.State == "unsupported" {
				blockedReason = "supply_forecast_unsupported"
			}
			if !autoReplenishAllowsApproximateCapacity(settings) {
				zero := 0
				wouldTrigger := false
				forecast.EffectiveAvailable = nil
				forecast.WouldTrigger = &wouldTrigger
				forecast.SuggestedQuantity = &zero
				forecast.PolicyReason = blockedReason
				return rawAvailable, 0, forecast.PolicyReason
			}
			forecast.PolicyReason = blockedReason
		} else {
			for index := range forecast.Points {
				effective := forecast.Points[index].SchedulableAccounts + queued
				forecast.Points[index].EffectiveAvailable = &effective
			}
			forecast.WatermarkAt = customerHubSupplyWatermarkAt(forecast, queued, threshold)
			if forecast.WatermarkAt != nil {
				watermarkAt := forecast.WatermarkAt.UTC()
				forecast.TriggerAt = &watermarkAt
				forecast.ReplenishAt = customerHubSupplyReplenishAt(forecast.WatermarkAt, lead, now)
			}
			if projected, ok := customerHubSupplyAt(forecast, now.Add(lead)); ok {
				forecast.ProjectedSchedulableAtLead = &projected
			}
			if minimum, ok := customerHubMinimumSupplyUntil(forecast, now.Add(lead)); ok {
				forecast.MinimumSchedulableWithinLead = &minimum
			}
			snapshot := CustomerHubCapacitySnapshot{
				Available: forecast.AvailableNow, CurrentAvailable: &forecast.AvailableNow, SupplyForecast: forecast,
			}
			available, forecastTriggered = customerHubForecastDecision(snapshot, queued, threshold, settings.ProjectedInterruptionEnabled)
			forecast.EffectiveAvailable = &available
		}
	}
	scheduleCatchup := settings.ReplenishOnSchedule && settings.ScheduleRemaining > 0
	if !scheduleCatchup && settings.LastExecutionAt != nil {
		cooldownUntil := settings.LastExecutionAt.UTC().Add(time.Duration(max(settings.CooldownMinutes, 0)) * time.Minute)
		if now.UTC().Before(cooldownUntil) {
			wouldTrigger := false
			zero := 0
			forecast.WouldTrigger = &wouldTrigger
			forecast.SuggestedQuantity = &zero
			forecast.PolicyReason = "cooldown_active"
			if forecast.ReplenishAt != nil && forecast.ReplenishAt.Before(cooldownUntil) {
				forecast.ReplenishAt = &cooldownUntil
			}
			return available, 0, "cooldown_active"
		}
	}
	quantity, reason = calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings:             settings,
		CurrentAvailable:     rawAvailable,
		DecisionAvailable:    available,
		Now:                  now,
		UtilizationPercent:   utilizationPercent,
		InterruptionEligible: !settings.ProjectedInterruptionEnabled || forecast.State == "ready",
	})
	if forecastTriggered && reason == "low_watermark" {
		reason = "forecast_watermark"
	}
	wouldTrigger := quantity > 0
	forecast.WouldTrigger = &wouldTrigger
	forecast.SuggestedQuantity = &quantity
	forecast.PolicyReason = reason
	return available, quantity, reason
}
