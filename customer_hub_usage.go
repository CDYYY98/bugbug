package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	sub2DashboardSnapshotV2Path = "/api/v1/admin/dashboard/snapshot-v2"
	sub2DashboardTrendPath      = "/api/v1/admin/dashboard/trend"
	sub2CapacityPageSize        = 100
	sub2CapacityMaxPages        = 1000
)

type sub2CapacityInventory struct {
	Current                   int
	NormalAvailable           int
	Total                     int
	Expiries                  []time.Time
	NormalExpiryTimes         []time.Time
	NormalSupplyEvents        []customerHubSupplyEvent
	NonExpiringNormalAccounts int
	ExpiredAccounts           int
	ExpiryOverrideAccounts    int
	NonNormalAccounts         int
	TemporarilyUnavailable    int
	UnknownExpiryAccounts     int
	ExpiringWithin24Hours     int
	NextExpiryAt              *time.Time
	SupplyUntilAt             *time.Time
	SupplyHorizonOpenEnded    bool
	SupplyHorizonUnknown      bool
	Exact                     bool
	Quota                     customerHubQuotaSummary
}

type sub2CapacityPage struct {
	Current                   int
	NormalAvailable           int
	Total                     int
	Pages                     int
	Expiries                  []time.Time
	NormalExpiryTimes         []time.Time
	NormalSupplyEvents        []customerHubSupplyEvent
	NonExpiringNormalAccounts int
	ExpiredAccounts           int
	ExpiryOverrideAccounts    int
	NonNormalAccounts         int
	TemporarilyUnavailable    int
	UnknownExpiryAccounts     int
	ExpiringWithin24Hours     int
	NextExpiryAt              *time.Time
	SupplyUntilAt             *time.Time
	SupplyHorizonOpenEnded    bool
	SupplyHorizonUnknown      bool
	Exact                     bool
	Quota                     customerHubQuotaSummary
}

type sub2UsageTrendWirePoint struct {
	Date                string `json:"date"`
	BucketAt            string `json:"bucket_at"`
	Requests            *int64 `json:"requests"`
	InputTokens         *int64 `json:"input_tokens"`
	OutputTokens        *int64 `json:"output_tokens"`
	CacheCreationTokens *int64 `json:"cache_creation_tokens"`
	CacheReadTokens     *int64 `json:"cache_read_tokens"`
	TotalTokens         *int64 `json:"total_tokens"`
}

func (adapter *CustomerHubHTTPAdapter) snapshotSub2Capacity(ctx context.Context, now time.Time, forecastLead time.Duration) (CustomerHubCapacitySnapshot, error) {
	return adapter.snapshotSub2CapacityWithTrend(ctx, now, forecastLead, true, true)
}

// snapshotSub2CapacityForStatus keeps the required capacity/expiry sample
// usable when the optional Hub-wide trend endpoint is unavailable. Direct
// policy reads remain strict and return the trend error to their caller.
func (adapter *CustomerHubHTTPAdapter) snapshotSub2CapacityForStatus(ctx context.Context, now time.Time, forecastLead time.Duration, includeTrend bool) (CustomerHubCapacitySnapshot, error) {
	return adapter.snapshotSub2CapacityWithTrend(ctx, now, forecastLead, false, includeTrend)
}

// snapshotSub2CapacityForWorker is the live-worker counterpart to the
// read-only status sampler. It may bootstrap and persist the dedicated monitor
// group for legacy Hub connections, then keeps the optional usage trend
// non-fatal just like the status path.
func (adapter *CustomerHubHTTPAdapter) snapshotSub2CapacityForWorker(ctx context.Context, now time.Time, forecastLead time.Duration, includeTrend bool) (CustomerHubCapacitySnapshot, error) {
	if adapter == nil {
		return CustomerHubCapacitySnapshot{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType != "sub2api" {
		return adapter.SnapshotCapacity(ctx, now, forecastLead)
	}
	if adapter.config.MonitorGroupID <= 0 {
		if _, err := adapter.EnsureMonitorGroup(ctx); err != nil {
			return CustomerHubCapacitySnapshot{}, err
		}
	}
	return adapter.snapshotSub2CapacityWithTrend(ctx, now, forecastLead, false, includeTrend)
}

func (adapter *CustomerHubHTTPAdapter) snapshotSub2CapacityWithTrend(ctx context.Context, now time.Time, forecastLead time.Duration, trendRequired, includeTrend bool) (CustomerHubCapacitySnapshot, error) {
	if adapter == nil {
		return CustomerHubCapacitySnapshot{}, errors.New("hub adapter is nil")
	}
	now = now.UTC()
	inventory, err := adapter.readSub2CapacityInventory(ctx, now)
	if err != nil {
		return CustomerHubCapacitySnapshot{}, err
	}
	var usage *CustomerHubTokenTrend
	if forecastLead > 0 && includeTrend {
		buckets, err := adapter.readSub2UsageBuckets(ctx, now)
		if err != nil {
			if trendRequired {
				return CustomerHubCapacitySnapshot{}, err
			}
		} else {
			built := buildCustomerHubTokenTrend(buckets, now)
			usage = &built
		}
	}
	// Keep the native schedulable count for compatibility, but expose the
	// stricter normal count as the current value used by customer-facing
	// forecast decisions. Expiry overrides remain visible in the breakdown and
	// never enter the normal supply curve.
	exactForecast := inventory.Exact && !inventory.SupplyHorizonUnknown
	supply := buildCustomerHubSupplyForecastWithEvents(now, forecastLead, inventory.NormalAvailable, inventory.NormalSupplyEvents, exactForecast, inventory.Quota)
	current := inventory.NormalAvailable
	note := fmt.Sprintf(
		"live sub2 monitor_group=%d active_schedulable_unexpired=%d total_active=%d quota_observed=%d quota_blocked=%d quota_predicted=%d",
		adapter.config.MonitorGroupID,
		current,
		inventory.Total,
		inventory.Quota.AccountsObserved,
		inventory.Quota.AccountsBlocked,
		inventory.Quota.AccountsPredicted,
	)
	if !inventory.Exact {
		note += " (approximate: schedulable or expiry data is incomplete)"
	}
	return CustomerHubCapacitySnapshot{
		Available:                 inventory.Current,
		CurrentAvailable:          &current,
		NormalAvailable:           inventory.NormalAvailable,
		ExpiredAccounts:           inventory.ExpiredAccounts,
		ExpiryOverrideAccounts:    inventory.ExpiryOverrideAccounts,
		NonNormalAccounts:         inventory.NonNormalAccounts,
		TemporarilyUnavailable:    inventory.TemporarilyUnavailable,
		UnknownExpiryAccounts:     inventory.UnknownExpiryAccounts,
		ExpiringWithin24Hours:     inventory.ExpiringWithin24Hours,
		NextExpiryAt:              inventory.NextExpiryAt,
		SupplyUntilAt:             inventory.SupplyUntilAt,
		SupplyHorizonOpenEnded:    inventory.SupplyHorizonOpenEnded,
		SupplyHorizonUnknown:      inventory.SupplyHorizonUnknown,
		NormalExpiryTimes:         inventory.NormalExpiryTimes,
		NormalSupplyEvents:        inventory.NormalSupplyEvents,
		NonExpiringNormalAccounts: inventory.NonExpiringNormalAccounts,
		UsageTrend:                usage,
		ObservedAt:                now,
		Status:                    "available",
		Note:                      note,
		Approximate:               !inventory.Exact,
		SupplyForecast:            &supply,
	}, nil
}

func (adapter *CustomerHubHTTPAdapter) readSub2CapacityInventory(ctx context.Context, now time.Time) (sub2CapacityInventory, error) {
	monitorGroupID := adapter.config.MonitorGroupID
	if monitorGroupID <= 0 {
		return sub2CapacityInventory{}, errors.New(errSub2MonitorGroupNotReady)
	}

	inventory := sub2CapacityInventory{
		Exact: true, Expiries: []time.Time{}, NormalExpiryTimes: []time.Time{}, NormalSupplyEvents: []customerHubSupplyEvent{},
	}
	pages := 1
	for page := 1; page <= pages; page++ {
		query := url.Values{}
		query.Set("page", strconv.Itoa(page))
		query.Set("page_size", strconv.Itoa(sub2CapacityPageSize))
		query.Set("group", strconv.Itoa(monitorGroupID))
		query.Set("status", "active")
		request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2HealthPath+"?"+query.Encode(), nil)
		if err != nil {
			return sub2CapacityInventory{}, err
		}
		response, body, err := adapter.do(request)
		if err != nil {
			return sub2CapacityInventory{}, err
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return sub2CapacityInventory{}, fmt.Errorf("hub capacity http_%d", response.StatusCode)
		}
		parsed, err := parseSub2CapacityInventoryPageWithQuota(
			body,
			now,
			customerHubQuotaCacheHubID(adapter.config),
			sharedCustomerHubQuotaCache,
		)
		if err != nil {
			return sub2CapacityInventory{}, err
		}
		if page == 1 {
			inventory.Total = parsed.Total
			pages = parsed.Pages
			if pages < 1 {
				pages = max(1, (parsed.Total+sub2CapacityPageSize-1)/sub2CapacityPageSize)
			}
			if pages > sub2CapacityMaxPages {
				return sub2CapacityInventory{}, errors.New("hub capacity pagination exceeds safety limit")
			}
		}
		inventory.Current += parsed.Current
		inventory.NormalAvailable += parsed.NormalAvailable
		inventory.Expiries = append(inventory.Expiries, parsed.Expiries...)
		inventory.NormalExpiryTimes = append(inventory.NormalExpiryTimes, parsed.NormalExpiryTimes...)
		inventory.NormalSupplyEvents = append(inventory.NormalSupplyEvents, parsed.NormalSupplyEvents...)
		inventory.NonExpiringNormalAccounts += parsed.NonExpiringNormalAccounts
		inventory.ExpiredAccounts += parsed.ExpiredAccounts
		inventory.ExpiryOverrideAccounts += parsed.ExpiryOverrideAccounts
		inventory.NonNormalAccounts += parsed.NonNormalAccounts
		inventory.TemporarilyUnavailable += parsed.TemporarilyUnavailable
		inventory.UnknownExpiryAccounts += parsed.UnknownExpiryAccounts
		inventory.ExpiringWithin24Hours += parsed.ExpiringWithin24Hours
		inventory.SupplyHorizonOpenEnded = inventory.SupplyHorizonOpenEnded || parsed.SupplyHorizonOpenEnded
		inventory.SupplyHorizonUnknown = inventory.SupplyHorizonUnknown || parsed.SupplyHorizonUnknown
		mergeCustomerHubQuotaSummary(&inventory.Quota, parsed.Quota)
		if parsed.NextExpiryAt != nil && (inventory.NextExpiryAt == nil || parsed.NextExpiryAt.Before(*inventory.NextExpiryAt)) {
			value := parsed.NextExpiryAt.UTC()
			inventory.NextExpiryAt = &value
		}
		if parsed.SupplyUntilAt != nil && (inventory.SupplyUntilAt == nil || parsed.SupplyUntilAt.After(*inventory.SupplyUntilAt)) {
			value := parsed.SupplyUntilAt.UTC()
			inventory.SupplyUntilAt = &value
		}
		inventory.Exact = inventory.Exact && parsed.Exact
	}
	return inventory, nil
}

func parseSub2CapacityInventoryPage(body []byte, now time.Time) (sub2CapacityPage, error) {
	return parseSub2CapacityInventoryPageWithQuota(body, now, "", nil)
}

func parseSub2CapacityInventoryPageWithQuota(body []byte, now time.Time, hubID string, quotaCache *customerHubQuotaCache) (sub2CapacityPage, error) {
	now = now.UTC()
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return sub2CapacityPage{}, fmt.Errorf("decode sub2 capacity response: %w", err)
	}
	data := decoded
	if nested, ok := decoded["data"].(map[string]any); ok {
		data = nested
	}

	total, totalOK := nonNegativeIntFromAny(data["total"])
	if !totalOK {
		total, totalOK = nonNegativeIntFromAny(data["total_count"])
	}
	if !totalOK {
		return sub2CapacityPage{}, errors.New("sub2 capacity response did not include data.total")
	}
	pages, _ := nonNegativeIntFromAny(data["pages"])
	if pages == 0 {
		pages, _ = nonNegativeIntFromAny(data["total_pages"])
	}
	if pages > sub2CapacityMaxPages {
		return sub2CapacityPage{}, errors.New("hub capacity pagination exceeds safety limit")
	}
	items, ok := data["items"].([]any)
	if !ok {
		return sub2CapacityPage{}, errors.New("sub2 capacity response did not include data.items")
	}

	parsed := sub2CapacityPage{
		Total: total, Pages: pages, Exact: true,
		Expiries: make([]time.Time, 0, len(items)),
	}
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			parsed.Exact = false
			parsed.NonNormalAccounts++
			continue
		}
		// The request is already filtered with status=active. Keep the explicit
		// check so a broken or older Hub cannot inflate the watermark.
		if status := strings.ToLower(strings.TrimSpace(stringFromAny(item["status"]))); status != "" && status != "active" {
			parsed.NonNormalAccounts++
			continue
		}
		schedulable, exists := boolFromAny(item["schedulable"])
		if !exists {
			parsed.Exact = false
			parsed.NonNormalAccounts++
			continue
		}
		if !schedulable {
			parsed.NonNormalAccounts++
			continue
		}
		blocked, blockExact := sub2AccountTemporarilyBlockedAt(item, now)
		if !blockExact {
			parsed.Exact = false
		}
		if blocked {
			parsed.TemporarilyUnavailable++
			continue
		}
		expiresRaw, expiryPresent := item["expires_at"]
		if !expiryPresent {
			parsed.Exact = false
			parsed.UnknownExpiryAccounts++
			parsed.SupplyHorizonUnknown = true
			continue
		}
		var expiresAt *time.Time
		if expiresRaw != nil {
			expiresAt = hubExpiryTime(expiresRaw)
			if expiresAt == nil {
				parsed.Exact = false
				parsed.UnknownExpiryAccounts++
				parsed.SupplyHorizonUnknown = true
				continue
			}
			autoPause, autoPauseKnown := boolFromAny(item["auto_pause_on_expired"])
			if !autoPauseKnown {
				// Sub2 defaults this control to true. The health endpoint historically
				// omitted the field, so use the documented default without degrading
				// an otherwise complete account page.
				autoPause = true
			}
			if !expiresAt.After(now) && autoPause {
				parsed.ExpiredAccounts++
				continue
			}
		}
		if expiresAt != nil && !expiresAt.After(now) {
			// The Hub can be configured to keep an expired account schedulable.
			// Preserve its native count, but exclude it from the normal supply
			// curve and make the horizon explicitly unknown.
			parsed.Current++
			parsed.ExpiryOverrideAccounts++
			parsed.SupplyHorizonUnknown = true
			continue
		}

		parsed.Current++
		quotaAssessment := quotaCache.assess(parseCustomerHubQuotaObservation(item, hubID), now)
		quotaAssessment = limitCustomerHubQuotaAssessmentToExpiry(quotaAssessment, expiresAt)
		parsed.Quota.add(quotaAssessment)
		initialAvailable, supplyEvents := buildCustomerHubQuotaAccountSupplyEvents(now, expiresAt, quotaAssessment)
		parsed.NormalSupplyEvents = append(parsed.NormalSupplyEvents, supplyEvents...)
		if !initialAvailable {
			// Keep this local to the forecast. Do not PATCH schedulable or
			// rate_limit_reset_at in Sub2: the Hub owns those state transitions.
			parsed.TemporarilyUnavailable++
		} else {
			parsed.NormalAvailable++
		}
		if expiresAt != nil {
			expiry := expiresAt.UTC()
			parsed.Expiries = append(parsed.Expiries, expiry)
			parsed.NormalExpiryTimes = append(parsed.NormalExpiryTimes, expiry)
			if expiresAt.Before(now.Add(24*time.Hour)) || expiresAt.Equal(now.Add(24*time.Hour)) {
				parsed.ExpiringWithin24Hours++
			}
			if parsed.NextExpiryAt == nil || expiresAt.Before(*parsed.NextExpiryAt) {
				value := expiresAt.UTC()
				parsed.NextExpiryAt = &value
			}
			if parsed.SupplyUntilAt == nil || expiresAt.After(*parsed.SupplyUntilAt) {
				value := expiresAt.UTC()
				parsed.SupplyUntilAt = &value
			}
		} else {
			parsed.SupplyHorizonOpenEnded = true
			if initialAvailable {
				parsed.NonExpiringNormalAccounts++
			}
		}
	}
	return parsed, nil
}

func (adapter *CustomerHubHTTPAdapter) readSub2UsageBuckets(ctx context.Context, now time.Time) ([]customerHubUsageBucket, error) {
	query := sub2UsageTrendQuery(now, true)
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2DashboardSnapshotV2Path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed {
		return adapter.readSub2UsageBucketsFallback(ctx, now)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("hub usage http_%d", response.StatusCode)
	}
	return parseSub2UsageBuckets(body)
}

func (adapter *CustomerHubHTTPAdapter) readSub2UsageBucketsFallback(ctx context.Context, now time.Time) ([]customerHubUsageBucket, error) {
	query := sub2UsageTrendQuery(now, false)
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2DashboardTrendPath+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("hub usage fallback http_%d", response.StatusCode)
	}
	return parseSub2UsageBuckets(body)
}

func sub2UsageTrendQuery(now time.Time, snapshotV2 bool) url.Values {
	now = now.UTC()
	query := url.Values{}
	query.Set("start_date", now.Add(-24*time.Hour).Format("2006-01-02"))
	query.Set("end_date", now.Format("2006-01-02"))
	query.Set("granularity", "hour")
	query.Set("timezone", "UTC")
	if snapshotV2 {
		query.Set("include_stats", "false")
		query.Set("include_trend", "true")
		query.Set("include_model_stats", "false")
		query.Set("include_group_stats", "false")
		query.Set("include_users_trend", "false")
	}
	return query
}

func parseSub2UsageBuckets(body []byte) ([]customerHubUsageBucket, error) {
	trendRaw, err := extractSub2UsageTrend(body)
	if err != nil {
		return nil, err
	}
	var points []sub2UsageTrendWirePoint
	if err := json.Unmarshal(trendRaw, &points); err != nil {
		return nil, fmt.Errorf("decode sub2 usage trend: %w", err)
	}
	buckets := make([]customerHubUsageBucket, 0, len(points))
	for index, point := range points {
		bucketAt, ok := parseSub2UsageBucketTime(firstNonEmptyAny(point.Date, point.BucketAt))
		if !ok {
			return nil, fmt.Errorf("sub2 usage trend point %d has an invalid hour", index)
		}
		if point.Requests == nil || point.InputTokens == nil || point.OutputTokens == nil ||
			point.CacheCreationTokens == nil || point.CacheReadTokens == nil {
			return nil, fmt.Errorf("sub2 usage trend point %d omitted token counters", index)
		}
		values := []int64{
			*point.Requests,
			*point.InputTokens,
			*point.OutputTokens,
			*point.CacheCreationTokens,
			*point.CacheReadTokens,
		}
		for _, value := range values {
			if value < 0 {
				return nil, fmt.Errorf("sub2 usage trend point %d contains a negative counter", index)
			}
		}
		total, ok := sumNonNegativeInt64(values[1:]...)
		if !ok {
			return nil, fmt.Errorf("sub2 usage trend point %d token total overflowed", index)
		}
		buckets = append(buckets, customerHubUsageBucket{
			BucketAt:            bucketAt,
			Requests:            values[0],
			InputTokens:         values[1],
			OutputTokens:        values[2],
			CacheCreationTokens: values[3],
			CacheReadTokens:     values[4],
			TotalTokens:         total,
		})
	}
	return buckets, nil
}

func extractSub2UsageTrend(body []byte) (json.RawMessage, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, fmt.Errorf("decode sub2 usage response: %w", err)
	}
	if raw, ok := root["trend"]; ok && len(raw) > 0 && string(raw) != "null" {
		return raw, nil
	}
	if data, ok := root["data"]; ok && len(data) > 0 && string(data) != "null" {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(data, &nested); err == nil {
			if raw, found := nested["trend"]; found && len(raw) > 0 && string(raw) != "null" {
				return raw, nil
			}
		}
	}
	return nil, errors.New("sub2 usage response did not include data.trend")
}

func parseSub2UsageBucketTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed.UTC().Truncate(time.Hour), true
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02 15",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
	} {
		if parsed, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
			return parsed.UTC().Truncate(time.Hour), true
		}
	}
	return time.Time{}, false
}

func sumNonNegativeInt64(values ...int64) (int64, bool) {
	total := int64(0)
	for _, value := range values {
		if value < 0 || value > math.MaxInt64-total {
			return 0, false
		}
		total += value
	}
	return total, true
}

func customerHubUnsupportedUsageTrend(now time.Time, reason string) *CustomerHubTokenTrend {
	now = now.UTC()
	return &CustomerHubTokenTrend{
		State:       "unsupported",
		Scope:       "hub_instance",
		ObservedAt:  now,
		WindowStart: now.Add(-24 * time.Hour),
		WindowEnd:   now,
		Granularity: "hour",
		Points:      []CustomerHubTokenTrendPoint{},
		Confidence:  "low",
		Reason:      reason,
	}
}

func customerHubUnsupportedSupplyForecast(now time.Time, reason string) *CustomerHubSupplyForecast {
	return &CustomerHubSupplyForecast{
		State:      "unsupported",
		ObservedAt: now.UTC(),
		Points:     []CustomerHubSupplyPoint{},
		Confidence: "low",
		Reason:     reason,
	}
}
