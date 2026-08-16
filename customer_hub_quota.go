package main

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	customerHubQuotaCacheMaxEntries     = 50_000
	customerHubQuotaCacheTTL            = 2 * time.Hour
	customerHubQuotaCacheSweepInterval  = 10 * time.Minute
	customerHubQuotaSampleMinSpan       = 30 * time.Second
	customerHubQuotaSampleMaxSpan       = 30 * time.Minute
	customerHubQuotaSampleMaxAge        = 10 * time.Minute
	customerHubQuotaBlockMaxAge         = 2 * time.Hour
	customerHubQuotaClockSkewAllowance  = 2 * time.Minute
	customerHubQuotaSlopeSafetyFactor   = 1.15
	customerHubQuotaImmediatePrediction = time.Nanosecond
	customerHubQuotaMaxResetAfter       = 30 * 24 * time.Hour
)

// Quota history is an optional, process-local accelerator. Keeping it off the
// Redis/SQL hot path means a cache miss or process restart only disables slope
// prediction for one sample; current exhaustion and the expiry curve still
// work. Replicas warm independently without distributed locks.
var sharedCustomerHubQuotaCache = newCustomerHubQuotaCache(customerHubQuotaCacheMaxEntries, customerHubQuotaCacheTTL)

type customerHubQuotaWindowKind uint8

const (
	customerHubQuotaWindow5h customerHubQuotaWindowKind = iota
	customerHubQuotaWindow7d
	customerHubQuotaWindowCount
)

type customerHubQuotaCacheKey struct {
	HubID          string
	AccountID      string
	QuotaDimension string
}

type customerHubQuotaWindowSample struct {
	UsedPercent float64
	ResetAt     time.Time
	ObservedAt  time.Time
	HasObserved bool
}

type customerHubQuotaObservation struct {
	Key     customerHubQuotaCacheKey
	Windows [customerHubQuotaWindowCount]*customerHubQuotaWindowSample
}

type customerHubQuotaAssessment struct {
	Observed  bool
	Blocked   bool
	Predicted bool
	ExhaustAt *time.Time
	Intervals []customerHubQuotaInterval
}

type customerHubQuotaInterval struct {
	Start time.Time
	End   time.Time
}

type customerHubSupplyEvent struct {
	At    time.Time
	Delta int
}

type customerHubQuotaSummary struct {
	AccountsObserved  int
	AccountsBlocked   int
	AccountsPredicted int
	AccountsUnknown   int
	NextExhaustionAt  *time.Time
}

func mergeCustomerHubQuotaSummary(target *customerHubQuotaSummary, source customerHubQuotaSummary) {
	if target == nil {
		return
	}
	target.AccountsObserved += source.AccountsObserved
	target.AccountsBlocked += source.AccountsBlocked
	target.AccountsPredicted += source.AccountsPredicted
	target.AccountsUnknown += source.AccountsUnknown
	if source.NextExhaustionAt != nil && (target.NextExhaustionAt == nil || source.NextExhaustionAt.Before(*target.NextExhaustionAt)) {
		value := source.NextExhaustionAt.UTC()
		target.NextExhaustionAt = &value
	}
}

func (summary *customerHubQuotaSummary) add(assessment customerHubQuotaAssessment) {
	if summary == nil {
		return
	}
	if assessment.Observed {
		summary.AccountsObserved++
	} else {
		summary.AccountsUnknown++
	}
	if assessment.Blocked {
		summary.AccountsBlocked++
	}
	// An account that is already blocked by one window is counted as blocked,
	// even if another window also has a projected exhaustion time. Keeping the
	// categories exclusive prevents the aggregate from double-counting one
	// account and keeps the next-exhaustion metric actionable.
	if assessment.Predicted && !assessment.Blocked && assessment.ExhaustAt != nil {
		summary.AccountsPredicted++
		if summary.NextExhaustionAt == nil || assessment.ExhaustAt.Before(*summary.NextExhaustionAt) {
			value := assessment.ExhaustAt.UTC()
			summary.NextExhaustionAt = &value
		}
	}
}

func (summary customerHubQuotaSummary) state() string {
	if summary.AccountsObserved == 0 {
		return "unavailable"
	}
	if summary.AccountsUnknown > 0 {
		return "partial"
	}
	return "ready"
}

type customerHubQuotaWindowHistory struct {
	Previous    customerHubQuotaWindowSample
	Latest      customerHubQuotaWindowSample
	HasPrevious bool
	HasLatest   bool
}

type customerHubQuotaAccountHistory struct {
	LastSeenAt time.Time
	Windows    [customerHubQuotaWindowCount]customerHubQuotaWindowHistory
}

type customerHubQuotaCache struct {
	mu          sync.Mutex
	entries     map[customerHubQuotaCacheKey]customerHubQuotaAccountHistory
	maxEntries  int
	ttl         time.Duration
	lastSweepAt time.Time
}

func newCustomerHubQuotaCache(maxEntries int, ttl time.Duration) *customerHubQuotaCache {
	if maxEntries < 1 {
		maxEntries = 1
	}
	if ttl <= 0 {
		ttl = customerHubQuotaCacheTTL
	}
	return &customerHubQuotaCache{
		entries:    make(map[customerHubQuotaCacheKey]customerHubQuotaAccountHistory),
		maxEntries: maxEntries,
		ttl:        ttl,
	}
}

func (cache *customerHubQuotaCache) assess(observation customerHubQuotaObservation, now time.Time) customerHubQuotaAssessment {
	now = now.UTC()
	assessment := customerHubQuotaAssessment{Intervals: []customerHubQuotaInterval{}}
	usable := [customerHubQuotaWindowCount]bool{}
	for kind, sample := range observation.Windows {
		if !customerHubQuotaSampleUsable(sample, now) {
			continue
		}
		usable[kind] = true
		assessment.Observed = true
	}

	var history customerHubQuotaAccountHistory
	hasHistory := false
	if assessment.Observed && cache != nil && observation.Key.HubID != "" && observation.Key.AccountID != "" {
		cache.mu.Lock()
		cache.sweepLocked(now)
		stored, exists := cache.entries[observation.Key]
		if exists || len(cache.entries) < cache.maxEntries {
			history = stored
			history.LastSeenAt = now
			for kind, sample := range observation.Windows {
				if !usable[kind] {
					continue
				}
				updateCustomerHubQuotaWindowHistory(&history.Windows[kind], *sample)
			}
			cache.entries[observation.Key] = history
			hasHistory = true
		}
		cache.mu.Unlock()
	}

	for kind, sample := range observation.Windows {
		if !usable[kind] {
			continue
		}
		start := time.Time{}
		if sample.UsedPercent >= 100 {
			assessment.Blocked = true
			start = now
		} else if hasHistory {
			if predictedAt, ok := predictCustomerHubQuotaExhaustion(history.Windows[kind], now); ok {
				start = predictedAt
				assessment.Predicted = true
				if assessment.ExhaustAt == nil || predictedAt.Before(*assessment.ExhaustAt) {
					value := predictedAt.UTC()
					assessment.ExhaustAt = &value
				}
			}
		}
		if !start.IsZero() && sample.ResetAt.After(start) {
			assessment.Intervals = append(assessment.Intervals, customerHubQuotaInterval{Start: start.UTC(), End: sample.ResetAt.UTC()})
		}
	}
	assessment.Intervals = mergeCustomerHubQuotaIntervals(assessment.Intervals)
	return assessment
}

func customerHubQuotaSampleUsable(sample *customerHubQuotaWindowSample, now time.Time) bool {
	if sample == nil || !sample.ResetAt.After(now) {
		return false
	}
	if sample.UsedPercent < 100 {
		return customerHubQuotaSampleFresh(sample, now, customerHubQuotaBlockMaxAge)
	}
	// Once a quota window is exhausted, Sub2 stops scheduling the account and
	// its usage timestamp may remain unchanged for days. The future reset is the
	// validity boundary for that hard block; freshness remains mandatory only
	// for slope-based predictions below 100%.
	if !sample.HasObserved {
		return true
	}
	return !sample.ObservedAt.IsZero() &&
		!sample.ObservedAt.After(now.Add(customerHubQuotaClockSkewAllowance)) &&
		sample.ObservedAt.Before(sample.ResetAt)
}

func customerHubQuotaSampleFresh(sample *customerHubQuotaWindowSample, now time.Time, maxAge time.Duration) bool {
	if sample == nil || !sample.HasObserved || sample.ObservedAt.IsZero() || !sample.ResetAt.After(now) {
		return false
	}
	if sample.ObservedAt.After(now.Add(customerHubQuotaClockSkewAllowance)) {
		return false
	}
	age := now.Sub(sample.ObservedAt)
	return age < maxAge
}

func mergeCustomerHubQuotaIntervals(intervals []customerHubQuotaInterval) []customerHubQuotaInterval {
	if len(intervals) < 2 {
		return intervals
	}
	sort.Slice(intervals, func(left, right int) bool {
		if intervals[left].Start.Equal(intervals[right].Start) {
			return intervals[left].End.Before(intervals[right].End)
		}
		return intervals[left].Start.Before(intervals[right].Start)
	})
	merged := make([]customerHubQuotaInterval, 0, len(intervals))
	for _, interval := range intervals {
		if interval.Start.IsZero() || !interval.End.After(interval.Start) {
			continue
		}
		if len(merged) == 0 || interval.Start.After(merged[len(merged)-1].End) {
			merged = append(merged, interval)
			continue
		}
		if interval.End.After(merged[len(merged)-1].End) {
			merged[len(merged)-1].End = interval.End
		}
	}
	return merged
}

func limitCustomerHubQuotaAssessmentToExpiry(assessment customerHubQuotaAssessment, expiresAt *time.Time) customerHubQuotaAssessment {
	if expiresAt == nil || expiresAt.IsZero() {
		return assessment
	}
	expiry := expiresAt.UTC()
	intervals := make([]customerHubQuotaInterval, 0, len(assessment.Intervals))
	for _, interval := range assessment.Intervals {
		if !interval.Start.Before(expiry) {
			continue
		}
		if interval.End.After(expiry) {
			interval.End = expiry
		}
		if interval.End.After(interval.Start) {
			intervals = append(intervals, interval)
		}
	}
	assessment.Intervals = intervals
	if assessment.ExhaustAt != nil && !assessment.ExhaustAt.Before(expiry) {
		assessment.Predicted = false
		assessment.ExhaustAt = nil
	}
	return assessment
}

func customerHubSupplyEventFloor(at, now time.Time) time.Time {
	at = at.UTC().Truncate(customerHubExpiryBucket)
	if at.Before(now.UTC()) {
		return now.UTC()
	}
	return at
}

func customerHubSupplyEventCeil(at time.Time) time.Time {
	at = at.UTC()
	bucket := at.Truncate(customerHubExpiryBucket)
	if bucket.Equal(at) {
		return at
	}
	return bucket.Add(customerHubExpiryBucket)
}

func buildCustomerHubQuotaAccountSupplyEvents(now time.Time, expiresAt *time.Time, assessment customerHubQuotaAssessment) (bool, []customerHubSupplyEvent) {
	now = now.UTC()
	initialAvailable := !assessment.Blocked
	available := initialAvailable
	events := make([]customerHubSupplyEvent, 0, 2*len(assessment.Intervals)+1)
	var expiryEventAt *time.Time
	if expiresAt != nil && expiresAt.After(now) {
		value := customerHubSupplyEventFloor(*expiresAt, now)
		expiryEventAt = &value
	}

	normalized := make([]customerHubQuotaInterval, 0, len(assessment.Intervals))
	for _, interval := range assessment.Intervals {
		start := customerHubSupplyEventFloor(interval.Start, now)
		end := customerHubSupplyEventCeil(interval.End)
		if expiryEventAt != nil {
			if !start.Before(*expiryEventAt) {
				continue
			}
			if !end.Before(*expiryEventAt) {
				end = *expiryEventAt
			}
		}
		if end.After(start) {
			normalized = append(normalized, customerHubQuotaInterval{Start: start, End: end})
		}
	}
	normalized = mergeCustomerHubQuotaIntervals(normalized)

	for _, interval := range normalized {
		if interval.Start.After(now) && available {
			events = append(events, customerHubSupplyEvent{At: interval.Start, Delta: -1})
			available = false
		} else if !interval.Start.After(now) {
			if available {
				events = append(events, customerHubSupplyEvent{At: now, Delta: -1})
			}
			available = false
		}
		if expiryEventAt != nil && !interval.End.Before(*expiryEventAt) {
			// The account expires while quota-blocked. It must never recover.
			return initialAvailable, events
		}
		if interval.End.After(now) && !available {
			events = append(events, customerHubSupplyEvent{At: interval.End, Delta: 1})
			available = true
		}
	}
	if expiryEventAt != nil && available {
		events = append(events, customerHubSupplyEvent{At: *expiryEventAt, Delta: -1})
	}
	return initialAvailable, events
}

func (cache *customerHubQuotaCache) sweepLocked(now time.Time) {
	if cache == nil {
		return
	}
	elapsed := now.Sub(cache.lastSweepAt)
	if !cache.lastSweepAt.IsZero() && elapsed >= 0 && elapsed < customerHubQuotaCacheSweepInterval {
		return
	}
	cutoff := now.Add(-cache.ttl)
	for key, history := range cache.entries {
		if history.LastSeenAt.Before(cutoff) {
			delete(cache.entries, key)
		}
	}
	cache.lastSweepAt = now
}

func (cache *customerHubQuotaCache) size() int {
	if cache == nil {
		return 0
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return len(cache.entries)
}

func updateCustomerHubQuotaWindowHistory(history *customerHubQuotaWindowHistory, sample customerHubQuotaWindowSample) {
	if history == nil || !sample.HasObserved || sample.ObservedAt.IsZero() || !sample.ObservedAt.Before(sample.ResetAt) {
		return
	}
	if !history.HasLatest {
		history.Latest = sample
		history.HasLatest = true
		return
	}
	if !sample.ObservedAt.After(history.Latest.ObservedAt) {
		// Sub2 throttles quota persistence. Re-reading the same source timestamp
		// must not manufacture an extra sample or an artificial slope.
		return
	}
	if sample.ResetAt.Equal(history.Latest.ResetAt) {
		history.Previous = history.Latest
		history.HasPrevious = true
	} else {
		history.Previous = customerHubQuotaWindowSample{}
		history.HasPrevious = false
	}
	history.Latest = sample
	history.HasLatest = true
}

func predictCustomerHubQuotaExhaustion(history customerHubQuotaWindowHistory, now time.Time) (time.Time, bool) {
	if !history.HasPrevious || !history.HasLatest {
		return time.Time{}, false
	}
	previous, latest := history.Previous, history.Latest
	if !previous.ResetAt.Equal(latest.ResetAt) || !latest.ResetAt.After(now) || latest.UsedPercent >= 100 {
		return time.Time{}, false
	}
	if latest.ObservedAt.After(now.Add(customerHubQuotaClockSkewAllowance)) || now.Sub(latest.ObservedAt) > customerHubQuotaSampleMaxAge {
		return time.Time{}, false
	}
	span := latest.ObservedAt.Sub(previous.ObservedAt)
	if span < customerHubQuotaSampleMinSpan || span > customerHubQuotaSampleMaxSpan {
		return time.Time{}, false
	}
	increase := latest.UsedPercent - previous.UsedPercent
	if increase <= 0 || math.IsNaN(increase) || math.IsInf(increase, 0) {
		return time.Time{}, false
	}
	ratePerSecond := (increase / span.Seconds()) * customerHubQuotaSlopeSafetyFactor
	remaining := 100 - latest.UsedPercent
	secondsUntilExhaustion := remaining / ratePerSecond
	secondsUntilReset := latest.ResetAt.Sub(latest.ObservedAt).Seconds()
	if secondsUntilExhaustion <= 0 || secondsUntilExhaustion >= secondsUntilReset ||
		math.IsNaN(secondsUntilExhaustion) || math.IsInf(secondsUntilExhaustion, 0) {
		return time.Time{}, false
	}
	exhaustAt := latest.ObservedAt.Add(time.Duration(secondsUntilExhaustion * float64(time.Second))).UTC()
	if !exhaustAt.Before(latest.ResetAt) {
		return time.Time{}, false
	}
	if !exhaustAt.After(now) {
		exhaustAt = now.Add(customerHubQuotaImmediatePrediction)
	}
	return exhaustAt, true
}

func parseCustomerHubQuotaObservation(item map[string]any, hubID string) customerHubQuotaObservation {
	extra, ok := item["extra"].(map[string]any)
	if !ok {
		return customerHubQuotaObservation{}
	}
	if _, has5h := extra["codex_5h_used_percent"]; !has5h {
		if _, has7d := extra["codex_7d_used_percent"]; !has7d {
			return customerHubQuotaObservation{}
		}
	}
	observation := customerHubQuotaObservation{
		Key: customerHubQuotaCacheKey{
			HubID:          strings.TrimSpace(hubID),
			AccountID:      customerHubQuotaAccountID(item["id"]),
			QuotaDimension: strings.ToLower(strings.TrimSpace(stringFromAny(item["quota_dimension"]))),
		},
	}
	if observation.Key.QuotaDimension == "" {
		observation.Key.QuotaDimension = "default"
	}
	usageObservedAt, hasUsageObservedAt := customerHubQuotaTime(extra["codex_usage_updated_at"])
	for kind, prefix := range []string{"codex_5h_", "codex_7d_"} {
		usedPercent, usedOK := customerHubQuotaPercent(extra[prefix+"used_percent"])
		if !usedOK {
			continue
		}
		resetAt, resetOK := customerHubQuotaResetAt(extra, prefix, usageObservedAt, hasUsageObservedAt)
		if !resetOK {
			continue
		}
		observation.Windows[kind] = &customerHubQuotaWindowSample{
			UsedPercent: usedPercent,
			ResetAt:     resetAt,
			ObservedAt:  usageObservedAt,
			HasObserved: hasUsageObservedAt,
		}
	}
	return observation
}

func customerHubQuotaResetAt(extra map[string]any, prefix string, usageObservedAt time.Time, hasUsageObservedAt bool) (time.Time, bool) {
	if raw, exists := extra[prefix+"reset_at"]; exists && raw != nil {
		return customerHubQuotaTime(raw)
	}
	if !hasUsageObservedAt {
		return time.Time{}, false
	}
	seconds, ok := int64FromAny(extra[prefix+"reset_after_seconds"])
	if !ok || seconds > int64(customerHubQuotaMaxResetAfter/time.Second) {
		return time.Time{}, false
	}
	return usageObservedAt.Add(time.Duration(seconds) * time.Second).UTC(), true
}

func customerHubQuotaTime(value any) (time.Time, bool) {
	if text, ok := value.(string); ok {
		text = strings.TrimSpace(text)
		if parsed, err := time.Parse(time.RFC3339, text); err == nil {
			return parsed.UTC(), true
		}
	}
	seconds, ok := customerHubQuotaTimestamp(value)
	if !ok || seconds <= 0 {
		return time.Time{}, false
	}
	if seconds >= 100_000_000_000 {
		seconds /= 1000
	}
	return time.Unix(seconds, 0).UTC(), true
}

func customerHubQuotaTimestamp(value any) (int64, bool) {
	switch typed := value.(type) {
	case float64:
		if typed <= 0 || typed != math.Trunc(typed) || typed > float64(math.MaxInt64) {
			return 0, false
		}
		return int64(typed), true
	case float32:
		value := float64(typed)
		if value <= 0 || value != math.Trunc(value) {
			return 0, false
		}
		return int64(value), true
	case int:
		return int64(typed), typed > 0
	case int64:
		return typed, typed > 0
	case json.Number:
		parsed, err := typed.Int64()
		return parsed, err == nil && parsed > 0
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		return parsed, err == nil && parsed > 0
	default:
		return 0, false
	}
}

func customerHubQuotaPercent(value any) (float64, bool) {
	var parsed float64
	switch typed := value.(type) {
	case float64:
		parsed = typed
	case float32:
		parsed = float64(typed)
	case int:
		parsed = float64(typed)
	case int64:
		parsed = float64(typed)
	case json.Number:
		value, err := typed.Float64()
		if err != nil {
			return 0, false
		}
		parsed = value
	case string:
		value, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		if err != nil {
			return 0, false
		}
		parsed = value
	default:
		return 0, false
	}
	if parsed < 0 || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, false
	}
	return parsed, true
}

func customerHubQuotaAccountID(value any) string {
	if text := stringFromAny(value); text != "" {
		return text
	}
	parsed, ok := int64FromAny(value)
	if !ok || parsed <= 0 {
		return ""
	}
	return strconv.FormatInt(parsed, 10)
}

func customerHubQuotaCacheHubID(config CustomerHubAdapterConfig) string {
	for _, candidate := range []string{config.InternalID, config.HubID, config.BaseURL} {
		if value := strings.TrimSpace(candidate); value != "" {
			return value
		}
	}
	return ""
}
