package main

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

const (
	customerHubPersistedUsagePointLimit  = 168
	customerHubPersistedSupplyPointLimit = 600
	customerHubPersistedJSONLimit        = 1 << 20
)

// Rebuild persisted projections field by field. This prevents future live
// response additions from becoming customer-visible or entering the database.
func sanitizeCustomerHubUsage(value *CustomerHubTokenTrend) *CustomerHubTokenTrend {
	if value == nil {
		return nil
	}
	result := &CustomerHubTokenTrend{
		State:                       sanitizeCustomerHubCode(value.State, "unavailable", "ready", "stale", "unknown", "unavailable", "unsupported"),
		Scope:                       sanitizeCustomerHubCode(value.Scope, "", "hub_instance"),
		ObservedAt:                  value.ObservedAt.UTC(),
		WindowStart:                 value.WindowStart.UTC(),
		WindowEnd:                   value.WindowEnd.UTC(),
		Granularity:                 sanitizeCustomerHubCode(value.Granularity, "", "hour"),
		CurrentHourTokens:           nonNegativeCustomerHubInt64(value.CurrentHourTokens),
		ActualTokensPerMinute:       nonNegativeCustomerHubRate(value.ActualTokensPerMinute),
		ConservativeTokensPerMinute: nonNegativeCustomerHubRate(value.ConservativeTokensPerMinute),
		SampleHours:                 clampCustomerHubInt(value.SampleHours, 0, customerHubPersistedUsagePointLimit),
		Confidence:                  sanitizeCustomerHubCode(value.Confidence, "low", "cold_start", "low", "normal", "exact", "high"),
		Reason:                      sanitizeCustomerHubReason(value.Reason),
		Points:                      make([]CustomerHubTokenTrendPoint, 0, min(len(value.Points), customerHubPersistedUsagePointLimit)),
	}
	for _, point := range value.Points {
		if len(result.Points) >= customerHubPersistedUsagePointLimit || point.BucketAt.IsZero() {
			continue
		}
		result.Points = append(result.Points, CustomerHubTokenTrendPoint{
			BucketAt:                    point.BucketAt.UTC(),
			Requests:                    nonNegativeCustomerHubInt64(point.Requests),
			InputTokens:                 nonNegativeCustomerHubInt64(point.InputTokens),
			OutputTokens:                nonNegativeCustomerHubInt64(point.OutputTokens),
			CacheCreationTokens:         nonNegativeCustomerHubInt64(point.CacheCreationTokens),
			CacheReadTokens:             nonNegativeCustomerHubInt64(point.CacheReadTokens),
			TotalTokens:                 nonNegativeCustomerHubInt64(point.TotalTokens),
			ActualTokensPerMinute:       nonNegativeCustomerHubRate(point.ActualTokensPerMinute),
			ConservativeTokensPerMinute: nonNegativeCustomerHubRate(point.ConservativeTokensPerMinute),
		})
	}
	if result.SampleHours > len(result.Points) {
		result.SampleHours = len(result.Points)
	}
	return result
}

func sanitizeCustomerHubSupply(value *CustomerHubSupplyForecast) *CustomerHubSupplyForecast {
	if value == nil {
		return nil
	}
	result := &CustomerHubSupplyForecast{
		State:                      sanitizeCustomerHubCode(value.State, "unknown", "ready", "stale", "unknown", "unavailable", "unsupported", "disabled"),
		ObservedAt:                 value.ObservedAt.UTC(),
		LeadMinutes:                clampCustomerHubInt(value.LeadMinutes, 0, 48*60),
		AvailableNow:               nonNegativeCustomerHubInt(value.AvailableNow),
		ProjectedSchedulableAtLead: sanitizeCustomerHubOptionalInt(value.ProjectedSchedulableAtLead),
		DepletionAt:                sanitizeCustomerHubOptionalTime(value.DepletionAt),
		LowWatermark:               sanitizeCustomerHubOptionalInt(value.LowWatermark),
		TargetWatermark:            sanitizeCustomerHubOptionalInt(value.TargetWatermark),
		PushBacklog:                sanitizeCustomerHubOptionalInt(value.PushBacklog),
		EffectiveAvailable:         sanitizeCustomerHubOptionalInt(value.EffectiveAvailable),
		WouldTrigger:               sanitizeCustomerHubOptionalBool(value.WouldTrigger),
		SuggestedQuantity:          sanitizeCustomerHubOptionalInt(value.SuggestedQuantity),
		WatermarkAt:                sanitizeCustomerHubOptionalTime(value.WatermarkAt),
		ReplenishAt:                sanitizeCustomerHubOptionalTime(value.ReplenishAt),
		TriggerAt:                  sanitizeCustomerHubOptionalTime(value.TriggerAt),
		PolicyReason:               sanitizeCustomerHubReason(value.PolicyReason),
		Confidence:                 sanitizeCustomerHubCode(value.Confidence, "low", "cold_start", "low", "normal", "exact", "high"),
		Reason:                     sanitizeCustomerHubReason(value.Reason),
		Points:                     make([]CustomerHubSupplyPoint, 0, min(len(value.Points), customerHubPersistedSupplyPointLimit)),
	}
	for _, point := range value.Points {
		if len(result.Points) >= customerHubPersistedSupplyPointLimit || point.At.IsZero() {
			continue
		}
		result.Points = append(result.Points, CustomerHubSupplyPoint{
			At:                  point.At.UTC(),
			SchedulableAccounts: nonNegativeCustomerHubInt(point.SchedulableAccounts),
			EffectiveAvailable:  sanitizeCustomerHubOptionalInt(point.EffectiveAvailable),
		})
	}
	return result
}

func sanitizeCustomerHubCode(value, fallback string, allowed ...string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	for _, candidate := range allowed {
		if normalized == candidate {
			return normalized
		}
	}
	return fallback
}

func sanitizeCustomerHubReason(value string) string {
	return sanitizeCustomerHubCode(value, "",
		"no_usage_samples", "latest_bucket_stale", "insufficient_history",
		"expiry_data_incomplete", "expired_schedulable_account", "expiry_curve_ready",
		"supply_forecast_unavailable", "supply_forecast_unsupported", "usage_unavailable",
		"sub2_usage_unavailable", "cpa_usage_unavailable", "unsupported_hub_type",
		"cpa_usage_endpoint_unsupported", "cpa_supply_forecast_unsupported",
		"disabled", "above_watermark", "scheduled", "low_watermark", "forecast_watermark",
		"projected_interruption", "projected_capacity_available", "no_replenishment_gap",
		"live_read_disabled", "monitor_group_required", "hub_not_configured", "timeout",
		"unauthorized", "forbidden", "not_found", "rate_limited", "protocol_error",
		"configuration_error", "hub_unavailable", "hub_capacity_unavailable",
		"push_backlog_unavailable", "push_backlog_limit", "pending_push_backlog",
		"hub_concurrency_unavailable", "utilization_unavailable", "utilization_below_threshold",
		"schedule_not_due", "no_trigger_enabled")
}

func nonNegativeCustomerHubInt64(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

func nonNegativeCustomerHubInt(value int) int {
	if value < 0 {
		return 0
	}
	return value
}

func nonNegativeCustomerHubRate(value float64) float64 {
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

func clampCustomerHubInt(value, low, high int) int {
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}

func sanitizeCustomerHubOptionalInt(value *int) *int {
	if value == nil {
		return nil
	}
	result := nonNegativeCustomerHubInt(*value)
	return &result
}

func sanitizeCustomerHubOptionalBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	result := *value
	return &result
}

func sanitizeCustomerHubOptionalTime(value *time.Time) *time.Time {
	if value == nil || value.IsZero() {
		return nil
	}
	result := value.UTC()
	return &result
}

func marshalCustomerHubUsage(value *CustomerHubTokenTrend) ([]byte, error) {
	value = sanitizeCustomerHubUsage(value)
	if value != nil && value.State == "unsupported" {
		return json.Marshal(value)
	}
	// A successful empty window is meaningful; failed samples keep last good.
	if value == nil || (value.State != "ready" && value.State != "stale") {
		return nil, nil
	}
	if len(value.Points) == 0 && !(value.State == "ready" && value.Reason == "no_usage_samples") {
		return nil, nil
	}
	return json.Marshal(value)
}

func marshalCustomerHubSupply(value *CustomerHubSupplyForecast) ([]byte, error) {
	value = sanitizeCustomerHubSupply(value)
	if value != nil && value.State == "unsupported" {
		return json.Marshal(value)
	}
	if value == nil || (value.State != "ready" && value.State != "stale") {
		return nil, nil
	}
	// Keep an exact empty curve valid when the Hub reports zero normal accounts.
	if len(value.Points) == 0 && value.State == "ready" && value.AvailableNow > 0 {
		return nil, nil
	}
	return json.Marshal(value)
}

func unmarshalCustomerHubUsage(raw []byte) *CustomerHubTokenTrend {
	if len(raw) == 0 || len(raw) > customerHubPersistedJSONLimit {
		return nil
	}
	var value CustomerHubTokenTrend
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return sanitizeCustomerHubUsage(&value)
}

func unmarshalCustomerHubSupply(raw []byte) *CustomerHubSupplyForecast {
	if len(raw) == 0 || len(raw) > customerHubPersistedJSONLimit {
		return nil
	}
	var value CustomerHubSupplyForecast
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return sanitizeCustomerHubSupply(&value)
}
