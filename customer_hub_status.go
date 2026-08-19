package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// The actual per-Hub interval is stored on customer_hub_connections. This
	// small worker tick only makes the shortest supported five-second interval
	// observable without turning every connection into a five-second poll.
	customerHubStatusWorkerTick      = 5 * time.Second
	customerHubStatusStaleMultiplier = 3
	customerHubStatusRequestTimeout  = 15 * time.Second
	customerHubStatusRoundTimeout    = 45 * time.Second
	customerHubStatusRoundLimit      = 50
	customerHubStatusMaxConcurrent   = 8
	customerHubUsageSampleInterval   = time.Minute
	customerHubUsageStaleAfter       = 3 * customerHubUsageSampleInterval
	customerHubProjectionInterval    = time.Minute
	customerHubProjectionStaleAfter  = 3 * customerHubProjectionInterval
)

// CustomerHubStatus is the customer-safe projection of a Hub capacity sample.
// It deliberately has no endpoint, key, group id, account identity, or raw
// Hub error text. A nil account/capacity value is different from zero: it means
// the Hub did not return a usable sample.
type CustomerHubStatus struct {
	HubID                  string                     `json:"hub_id"`
	HubType                string                     `json:"hub_type"`
	Label                  string                     `json:"label"`
	LivePushEnabled        bool                       `json:"live_push_enabled"`
	State                  string                     `json:"state"`
	ObservedAt             *time.Time                 `json:"observed_at,omitempty"`
	SchedulableAccounts    *int64                     `json:"schedulable_accounts,omitempty"`
	AccountConcurrency     int                        `json:"account_concurrency"`
	ConfiguredCapacity     *int64                     `json:"configured_capacity,omitempty"`
	ExpiredAccounts        int64                      `json:"expired_accounts"`
	ExpiryOverrideAccounts int64                      `json:"expiry_override_accounts"`
	NonNormalAccounts      int64                      `json:"non_normal_accounts"`
	TemporarilyUnavailable int64                      `json:"temporarily_unavailable_accounts"`
	UnknownExpiryAccounts  int64                      `json:"unknown_expiry_accounts"`
	ExpiringWithin24Hours  int64                      `json:"expiring_within_24_hours"`
	CoverageUntilAt        *time.Time                 `json:"coverage_until_at,omitempty"`
	CoverageWatermark      int                        `json:"coverage_watermark"`
	CoverageHorizonOpen    bool                       `json:"coverage_horizon_open_ended"`
	CoverageHorizonUnknown bool                       `json:"coverage_horizon_unknown"`
	CoverageBelowWatermark bool                       `json:"coverage_below_watermark"`
	UsageObservedAt        *time.Time                 `json:"usage_observed_at,omitempty"`
	UsageWindowStart       *time.Time                 `json:"usage_window_start,omitempty"`
	UsageWindowEnd         *time.Time                 `json:"usage_window_end,omitempty"`
	UsageRequestCount      *int64                     `json:"usage_request_count,omitempty"`
	UsageTokenConsumed     *int64                     `json:"usage_token_consumed,omitempty"`
	MonitorIntervalSeconds int                        `json:"monitor_interval_seconds"`
	Approximate            bool                       `json:"approximate"`
	ErrorCode              string                     `json:"error_code,omitempty"`
	MonitorGroupConfigured bool                       `json:"monitor_group_configured"`
	Usage                  *CustomerHubTokenTrend     `json:"usage,omitempty"`
	Supply                 *CustomerHubSupplyForecast `json:"supply,omitempty"`
}

type customerHubStatusTarget struct {
	ConnectionID        string
	OrganizationID      string
	HubID               string
	APIKeyConfigured    bool
	UsageCheckedAt      *time.Time
	ProjectionCheckedAt *time.Time
	LivePushEnabled     bool
	CoverageWatermark   int
	ForecastLeadMinutes int
	PolicySettings      CustomerAutoReplenishSettings
}

type customerHubStatusSample struct {
	State                  string
	ObservedAt             time.Time
	SchedulableAccounts    *int64
	AccountConcurrency     int
	ConfiguredCapacity     *int64
	ExpiredAccounts        int64
	ExpiryOverrideAccounts int64
	NonNormalAccounts      int64
	TemporarilyUnavailable int64
	UnknownExpiryAccounts  int64
	ExpiringWithin24Hours  int64
	CoverageUntilAt        *time.Time
	CoverageWatermark      int
	CoverageHorizonOpen    bool
	CoverageHorizonUnknown bool
	CoverageBelowWatermark bool
	UsageCheckedAt         *time.Time
	ProjectionCheckedAt    *time.Time
	Usage                  *CustomerHubUsageSnapshot
	UsageTrend             *CustomerHubTokenTrend
	Supply                 *CustomerHubSupplyForecast
	Approximate            bool
	ErrorCode              string
	disabledSignals        []workspaceDisabledSignal
	disabledScanErr        error
	hubType                string
}

func customerHubLiveReadAllowed() bool {
	// A working live-delivery policy already has explicit authorization for
	// outbound Hub traffic. Let its read-only capacity sampler work by default
	// so a newly deployed status panel cannot silently remain blank just because
	// a second, otherwise redundant environment variable was omitted. Operators
	// can still disable all periodic status reads explicitly.
	switch strings.TrimSpace(strings.ToLower(os.Getenv("CODEXFLOW_HUB_LIVE_READ"))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return customerHubLiveAllowed()
	}
}

func normalizeCustomerHubConcurrency(value int) int {
	if value < 1 {
		return 20
	}
	return value
}

func customerHubConfiguredCapacity(available int, concurrency int) *int64 {
	if available < 0 {
		return nil
	}
	capacity := int64(available) * int64(normalizeCustomerHubConcurrency(concurrency))
	if capacity < 0 {
		return nil
	}
	return &capacity
}

func customerHubUsageDue(lastChecked *time.Time, now time.Time) bool {
	if lastChecked == nil {
		return true
	}
	return !now.UTC().Before(lastChecked.UTC().Add(customerHubUsageSampleInterval))
}

func customerHubProjectionDue(lastChecked *time.Time, now time.Time) bool {
	if lastChecked == nil {
		return true
	}
	return !now.UTC().Before(lastChecked.UTC().Add(customerHubProjectionInterval))
}

func customerHubExplicitDisabledScanDue(hubType string, projectionDue bool) bool {
	_ = projectionDue
	return strings.EqualFold(strings.TrimSpace(hubType), "cpa")
}

type customerHubStatusTargetScanner interface {
	Scan(dest ...any) error
}

func scanCustomerHubStatusTarget(scanner customerHubStatusTargetScanner, target *customerHubStatusTarget) error {
	if target == nil {
		return errors.New("Hub status target is nil")
	}
	settings := &target.PolicySettings
	if err := scanner.Scan(
		&target.ConnectionID, &target.OrganizationID, &target.HubID, &target.APIKeyConfigured,
		&target.UsageCheckedAt, &target.ProjectionCheckedAt, &target.LivePushEnabled,
		&settings.Enabled, &settings.LowWatermark, &settings.TargetWatermark,
		&settings.ReplenishLimit, &settings.ReplenishMinimum,
		&settings.ReplenishOnETA, &settings.ForecastLeadMinutes,
		&settings.ProjectedInterruptionEnabled, &settings.InterruptionLeadMinutes,
		&settings.UtilizationTriggerEnabled, &settings.UtilizationThresholdPercent,
		&settings.ReplenishOnSchedule, &settings.ScheduleQuantity,
		&settings.ScheduleRemaining, &settings.NextScheduleAt,
		&settings.CooldownMinutes, &settings.LastExecutionAt,
	); err != nil {
		return err
	}
	target.CoverageWatermark = max(settings.LowWatermark, 0)
	lead := customerHubForecastLead(*settings)
	if lead <= 0 {
		lead = customerHubForecastDefaultLead
	}
	target.ForecastLeadMinutes = int(lead / time.Minute)
	if target.LivePushEnabled {
		settings.TargetHubIDs = []string{target.HubID}
	}
	target.PolicySettings = customerHubSupplyPolicySettingsForTarget(*settings, target.HubID)
	return nil
}

// customerHubCoverageFromExpiry calculates the first point at which the
// current normal supply reaches the policy low watermark. New Sub2 snapshots
// include account expiry and quota reset events; legacy callers fall back to
// their expiry-only list.
func customerHubCoverageFromExpiry(snapshot CustomerHubCapacitySnapshot, watermark int) (until *time.Time, openEnded, unknown, belowWatermark bool) {
	if watermark < 0 {
		watermark = 0
	}
	if snapshot.Approximate || snapshot.SupplyHorizonUnknown {
		return nil, false, true, false
	}
	remaining := snapshot.NormalAvailable
	if remaining <= watermark {
		return nil, false, false, true
	}
	if snapshot.NormalSupplyEvents != nil {
		deltas := make(map[time.Time]int, len(snapshot.NormalSupplyEvents))
		for _, event := range snapshot.NormalSupplyEvents {
			if event.At.IsZero() || event.At.Before(snapshot.ObservedAt.UTC()) {
				continue
			}
			deltas[event.At.UTC()] += event.Delta
		}
		times := make([]time.Time, 0, len(deltas))
		for at := range deltas {
			times = append(times, at)
		}
		sort.Slice(times, func(left, right int) bool { return times[left].Before(times[right]) })
		for _, at := range times {
			remaining = max(0, remaining+deltas[at])
			if remaining <= watermark {
				value := at.UTC()
				return &value, false, false, false
			}
		}
		return nil, true, false, false
	}
	expiries := append([]time.Time(nil), snapshot.NormalExpiryTimes...)
	sort.Slice(expiries, func(left, right int) bool { return expiries[left].Before(expiries[right]) })
	for index := 0; index < len(expiries); {
		expiresAt := expiries[index].UTC()
		for index < len(expiries) && expiries[index].UTC().Equal(expiresAt) {
			remaining--
			index++
		}
		if remaining <= watermark {
			return &expiresAt, false, false, false
		}
	}
	// At least one normal account has no fixed expiry (or all finite expiries
	// still leave more than the low watermark), so the known account TTLs do
	// not predict a supply interruption.
	return nil, true, false, false
}

// snapshotCustomerHubReadOnlyCapacity intentionally bypasses
// SnapshotCapacity for Sub2. SnapshotCapacity bootstraps a monitor group when
// one is absent, which is a write. The monitoring path must be GET-only.
func snapshotCustomerHubReadOnlyCapacity(ctx context.Context, adapter *CustomerHubHTTPAdapter, now time.Time) (CustomerHubCapacitySnapshot, error) {
	return snapshotCustomerHubReadOnlyCapacityAtLead(ctx, adapter, now, 0)
}

func customerHubStatusStaleAfter(intervalSeconds int) time.Duration {
	intervalSeconds = normalizeCustomerHubMonitorInterval(intervalSeconds)
	configured := time.Duration(customerHubStatusStaleMultiplier*intervalSeconds) * time.Second
	// Default monitor interval is 5s, so 3×interval is 15s. One global sampler
	// lease is 45s and one Hub GET may take 15s. A successful sample must outlive
	// that walk or the dashboard labels it 采样超时 while the worker is still
	// draining the queue.
	floor := customerHubStatusRoundTimeout + customerHubStatusRequestTimeout
	if configured < floor {
		return floor
	}
	return configured
}

// snapshotCustomerHubReadOnlyCapacityAtLead is the GET-only form used by
// policy previews. In particular, it must not call EnsureMonitorGroup: a
// customer pressing “test policy” must not create or mutate Hub resources.
func snapshotCustomerHubReadOnlyCapacityAtLead(ctx context.Context, adapter *CustomerHubHTTPAdapter, now time.Time, forecastLead time.Duration) (CustomerHubCapacitySnapshot, error) {
	if adapter == nil {
		return CustomerHubCapacitySnapshot{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType == "sub2api" {
		if adapter.config.MonitorGroupID <= 0 {
			return CustomerHubCapacitySnapshot{}, errors.New(errSub2MonitorGroupNotReady)
		}
		return adapter.snapshotSub2Capacity(ctx, now, forecastLead)
	}
	return adapter.SnapshotCapacity(ctx, now, forecastLead)
}

func snapshotCustomerHubPolicyUtilization(ctx context.Context, adapter *CustomerHubHTTPAdapter, settings CustomerAutoReplenishSettings, projectionDue bool, now time.Time) *int {
	if adapter == nil || !projectionDue || !settings.Enabled || !settings.UtilizationTriggerEnabled {
		return nil
	}
	concurrency, err := adapter.SnapshotConcurrency(ctx, now)
	if err != nil {
		return nil
	}
	percent := concurrency.UtilizationPercent
	return &percent
}

func (repository *CustomerRepository) listCustomerHubStatusTargets(ctx context.Context, now time.Time, limit int) ([]customerHubStatusTarget, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	if limit < 1 {
		limit = customerHubStatusRoundLimit
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT connection.id::text, connection.organization_id::text, connection.public_id,
		       connection.api_key_cipher IS NOT NULL AND length(connection.api_key_cipher) > 0,
		       status.usage_checked_at, status.projection_checked_at, connection.live_push_enabled,
		       COALESCE(settings.enabled, FALSE), COALESCE(settings.low_watermark, 0),
		       COALESCE(settings.target_watermark, 1), COALESCE(settings.replenish_limit, 1),
		       COALESCE(settings.replenish_minimum, 1), COALESCE(settings.replenish_on_eta, FALSE),
		       COALESCE(settings.forecast_lead_minutes, $3),
		       COALESCE(settings.projected_interruption_enabled, FALSE),
		       COALESCE(settings.interruption_lead_minutes, $3),
		       COALESCE(settings.utilization_trigger_enabled, FALSE),
		       COALESCE(settings.utilization_threshold_percent, 100),
		       COALESCE(settings.replenish_on_schedule, FALSE),
		       COALESCE(settings.schedule_quantity, 1),
		       COALESCE(settings.schedule_remaining_quantity, 0), settings.next_schedule_at,
		       COALESCE(settings.cooldown_minutes, 0), settings.last_execution_at
		FROM customer_hub_connections AS connection
		LEFT JOIN customer_hub_status_latest AS status
		  ON status.hub_connection_id = connection.id
		LEFT JOIN customer_auto_replenish_settings AS settings
		  ON settings.organization_id = connection.organization_id
		WHERE connection.api_key_cipher IS NOT NULL
		  AND length(connection.api_key_cipher) > 0
		  AND (
			status.observed_at IS NULL
			OR status.observed_at <= $1::timestamptz - (
				GREATEST(COALESCE(connection.monitor_interval_seconds, 5), 5) * INTERVAL '1 second'
			)
		  )
		ORDER BY status.observed_at NULLS FIRST, connection.updated_at, connection.id
		LIMIT $2`, now.UTC(), limit, int(customerHubForecastDefaultLead/time.Minute))
	if err != nil {
		return nil, fmt.Errorf("list due Hub status targets: %w", err)
	}
	defer rows.Close()
	targets := make([]customerHubStatusTarget, 0)
	for rows.Next() {
		var target customerHubStatusTarget
		if err := scanCustomerHubStatusTarget(rows, &target); err != nil {
			return nil, fmt.Errorf("scan due Hub status target: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read due Hub status targets: %w", err)
	}
	return targets, nil
}

func (repository *CustomerRepository) loadCustomerHubStatusTarget(ctx context.Context, principal CustomerPrincipal, hubID string) (customerHubStatusTarget, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || strings.TrimSpace(hubID) == "" {
		return customerHubStatusTarget{}, ErrHubNotFound
	}
	var target customerHubStatusTarget
	row := repository.database.pool.QueryRow(ctx, `
		SELECT connection.id::text, connection.organization_id::text, connection.public_id,
		       connection.api_key_cipher IS NOT NULL AND length(connection.api_key_cipher) > 0,
		       status.usage_checked_at, status.projection_checked_at, connection.live_push_enabled,
		       COALESCE(settings.enabled, FALSE), COALESCE(settings.low_watermark, 0),
		       COALESCE(settings.target_watermark, 1), COALESCE(settings.replenish_limit, 1),
		       COALESCE(settings.replenish_minimum, 1), COALESCE(settings.replenish_on_eta, FALSE),
		       COALESCE(settings.forecast_lead_minutes, $3),
		       COALESCE(settings.projected_interruption_enabled, FALSE),
		       COALESCE(settings.interruption_lead_minutes, $3),
		       COALESCE(settings.utilization_trigger_enabled, FALSE),
		       COALESCE(settings.utilization_threshold_percent, 100),
		       COALESCE(settings.replenish_on_schedule, FALSE),
		       COALESCE(settings.schedule_quantity, 1),
		       COALESCE(settings.schedule_remaining_quantity, 0), settings.next_schedule_at,
		       COALESCE(settings.cooldown_minutes, 0), settings.last_execution_at
		FROM customer_hub_connections AS connection
		LEFT JOIN customer_hub_status_latest AS status ON status.hub_connection_id = connection.id
		LEFT JOIN customer_auto_replenish_settings AS settings
		  ON settings.organization_id = connection.organization_id
		WHERE connection.public_id=$1 AND connection.organization_id=$2`, strings.TrimSpace(hubID), principal.OrganizationID,
		int(customerHubForecastDefaultLead/time.Minute))
	err := scanCustomerHubStatusTarget(row, &target)
	if errors.Is(err, pgx.ErrNoRows) {
		return customerHubStatusTarget{}, ErrHubNotFound
	}
	if err != nil {
		return customerHubStatusTarget{}, fmt.Errorf("load Hub status target: %w", err)
	}
	return target, nil
}

func (repository *CustomerRepository) sampleCustomerHubStatus(ctx context.Context, target customerHubStatusTarget, now time.Time, client *http.Client) (sample customerHubStatusSample) {
	projectionDue := customerHubProjectionDue(target.ProjectionCheckedAt, now)
	sample = customerHubStatusSample{
		State:              "unavailable",
		ObservedAt:         now.UTC(),
		AccountConcurrency: 20,
		CoverageWatermark:  max(0, target.CoverageWatermark),
		ErrorCode:          "configuration_error",
	}
	if projectionDue {
		checkedAt := now.UTC()
		sample.ProjectionCheckedAt = &checkedAt
	}
	if !target.APIKeyConfigured {
		sample.State = "pending"
		sample.ErrorCode = "hub_not_configured"
		return sample
	}
	requestContext, cancel := context.WithTimeout(ctx, customerHubStatusRequestTimeout)
	defer cancel()
	config, err := repository.LoadCustomerHubAdapterConfig(requestContext, CustomerPrincipal{OrganizationID: target.OrganizationID}, target.HubID)
	if err != nil {
		sample.ErrorCode = customerHubStatusErrorCode(err)
		return sample
	}
	sample.AccountConcurrency = normalizeCustomerHubConcurrency(config.AccountConcurrency)
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		sample.ErrorCode = customerHubStatusErrorCode(err)
		return sample
	}
	sample.hubType = config.HubType
	// Disabled-account discovery is an independent management read. Capacity
	// may fail because a monitor group is stale or temporarily unavailable, but
	// that must not suppress CPA's named disabled scan. Sub2 no longer does a
	// full ListSub2Accounts disabled sweep on the sampler path (B-ID-02).
	if customerHubExplicitDisabledScanDue(config.HubType, projectionDue) {
		defer func() {
			disabledContext, disabledCancel := context.WithTimeout(ctx, customerHubStatusRequestTimeout)
			defer disabledCancel()
			if !strings.EqualFold(strings.TrimSpace(config.HubType), "cpa") {
				return
			}
			sample.disabledSignals, sample.disabledScanErr = repository.scanCustomerHubCPAExplicitDisabledSignals(
				disabledContext, target, adapter,
			)
		}()
	}
	forecastLead := time.Duration(max(target.ForecastLeadMinutes, 0)) * time.Minute
	if forecastLead <= 0 {
		forecastLead = customerHubForecastDefaultLead
	}
	var snapshot CustomerHubCapacitySnapshot
	if config.HubType == "sub2api" {
		snapshot, err = adapter.snapshotSub2CapacityForStatus(requestContext, now, forecastLead, projectionDue)
	} else {
		snapshot, err = snapshotCustomerHubReadOnlyCapacityAtLead(requestContext, adapter, now, forecastLead)
	}
	if err != nil {
		sample.ErrorCode = customerHubStatusErrorCode(err)
		return sample
	}
	// The page's primary value is deliberately stricter than the Hub's native
	// scheduler count: an explicitly expired account is not called "normal"
	// even if an operator manually disabled Sub2's auto-pause. Replenishment
	// continues to use snapshot.Available elsewhere, so this display policy
	// cannot silently change the live delivery decision.
	// CPA no longer samples the auth-files list. A nil current count means
	// "not sampled", which must not be displayed as zero schedulable seats.
	if snapshot.CurrentAvailable != nil {
		available := int64(*snapshot.CurrentAvailable)
		sample.SchedulableAccounts = &available
		sample.ConfiguredCapacity = customerHubConfiguredCapacity(*snapshot.CurrentAvailable, sample.AccountConcurrency)
	}
	sample.ExpiredAccounts = int64(snapshot.ExpiredAccounts)
	sample.ExpiryOverrideAccounts = int64(snapshot.ExpiryOverrideAccounts)
	sample.NonNormalAccounts = int64(snapshot.NonNormalAccounts)
	sample.TemporarilyUnavailable = int64(snapshot.TemporarilyUnavailable)
	sample.UnknownExpiryAccounts = int64(snapshot.UnknownExpiryAccounts)
	sample.ExpiringWithin24Hours = int64(snapshot.ExpiringWithin24Hours)
	sample.CoverageUntilAt,
		sample.CoverageHorizonOpen,
		sample.CoverageHorizonUnknown,
		sample.CoverageBelowWatermark = customerHubCoverageFromExpiry(snapshot, sample.CoverageWatermark)
	sample.Approximate = snapshot.Approximate
	if projectionDue {
		sample.UsageTrend = snapshot.UsageTrend
		sample.Supply = snapshot.SupplyForecast
		if sample.Supply != nil {
			settings := target.PolicySettings
			capacityReady := !customerHubCapacityRequiredForPolicy(settings) || !customerHubCapacityDataIncomplete(snapshot)
			utilizationPercent := snapshotCustomerHubPolicyUtilization(requestContext, adapter, settings, projectionDue && capacityReady, now)
			backlog := 0
			if settings.Enabled {
				var backlogErr error
				backlog, backlogErr = repository.countAutoReplenishPushBacklog(ctx, target.OrganizationID, target.HubID)
				if backlogErr != nil {
					sample.Supply.PolicyReason = "push_backlog_unavailable"
				} else {
					_, _, _ = applyCustomerHubSupplyPolicy(sample.Supply, settings, backlog, utilizationPercent, now)
				}
			} else {
				_, _, _ = applyCustomerHubSupplyPolicy(sample.Supply, settings, 0, nil, now)
			}
		}
	}
	sample.ErrorCode = ""
	sample.State = "healthy"
	if snapshot.Approximate {
		sample.State = "degraded"
	}
	// Stamp freshness at completion. The round's start clock (and the snapshot
	// ObservedAt copied from it) can already be older than the 15s stale window
	// by the time a later Hub in the same lease finishes.
	sample.ObservedAt = time.Now().UTC()
	// Metrics use a separate, low-frequency read. A metrics endpoint failure
	// is intentionally non-fatal: the capacity sample above remains healthy,
	// and the last successful aggregate remains available until it is stale.
	if config.HubType == "sub2api" && customerHubUsageDue(target.UsageCheckedAt, now) {
		checkedAt := now.UTC()
		sample.UsageCheckedAt = &checkedAt
		if usage, usageErr := adapter.SnapshotUsage(requestContext, now); usageErr == nil {
			sample.Usage = &usage
		}
	}
	return sample
}

func customerHubStatusHTTPErrorCode(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "protocol_error"
	default:
		return "hub_unavailable"
	}
}

func customerHubStatusErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, ErrCustomerHub) {
		return "configuration_error"
	}
	if strings.Contains(strings.ToLower(err.Error()), errSub2MonitorGroupNotReady) {
		return "monitor_group_required"
	}
	var management *CustomerHubManagementError
	if errors.As(err, &management) {
		return customerHubStatusHTTPErrorCode(management.StatusCode)
	}
	var urlError *url.Error
	if errors.As(err, &urlError) && urlError.Timeout() {
		return "timeout"
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "timeout"
	}
	message := strings.ToLower(err.Error())
	for status, code := range map[string]string{
		"http_401": "unauthorized",
		"http_403": "forbidden",
		"http_404": "not_found",
		"http_429": "rate_limited",
	} {
		if strings.Contains(message, status) {
			return code
		}
	}
	if strings.Contains(message, "json") || strings.Contains(message, "response did not include") || strings.Contains(message, "pagination") {
		return "protocol_error"
	}
	if strings.Contains(message, "decrypt") || strings.Contains(message, "master key") || strings.Contains(message, "api key") {
		return "configuration_error"
	}
	return "hub_unavailable"
}

func (repository *CustomerRepository) saveCustomerHubStatus(ctx context.Context, target customerHubStatusTarget, sample customerHubStatusSample, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	if sample.State != "healthy" && sample.State != "degraded" && sample.State != "unavailable" && sample.State != "pending" {
		return errors.New("Hub status state is invalid")
	}
	var usageObservedAt, usageWindowStart, usageWindowEnd any
	var usageRequestCount, usageTokenConsumed any
	if sample.Usage != nil {
		usageObservedAt = sample.Usage.ObservedAt.UTC()
		usageWindowStart = sample.Usage.WindowStart.UTC()
		usageWindowEnd = sample.Usage.WindowEnd.UTC()
		usageRequestCount = sample.Usage.RequestCount
		usageTokenConsumed = sample.Usage.TokenConsumed
	}
	usageJSON, err := marshalCustomerHubUsage(sample.UsageTrend)
	if err != nil {
		return fmt.Errorf("marshal Hub usage trend: %w", err)
	}
	supplyJSON, err := marshalCustomerHubSupply(sample.Supply)
	if err != nil {
		return fmt.Errorf("marshal Hub supply forecast: %w", err)
	}
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO customer_hub_status_latest(
			hub_connection_id, organization_id, state, observed_at,
			schedulable_accounts, account_concurrency, configured_capacity,
			expired_accounts, expiry_override_accounts, non_normal_accounts,
			temporarily_unavailable_accounts, unknown_expiry_accounts, expiring_within_24_hours,
			coverage_until_at, coverage_watermark, coverage_horizon_open_ended,
			coverage_horizon_unknown, coverage_below_watermark,
			usage_checked_at, projection_checked_at,
			usage_observed_at, usage_window_start, usage_window_end,
			usage_request_count, usage_token_consumed,
			usage_json, supply_json,
			approximate, error_code, updated_at
		) VALUES (
			$1::uuid, $2::uuid, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12, $13,
			$14, $15, $16, $17, $18,
			$19, $20, $21, $22, $23, $24, $25,
			$26, $27, $28, $29, $30
		)
		ON CONFLICT (hub_connection_id) DO UPDATE
		SET organization_id=EXCLUDED.organization_id,
			state=EXCLUDED.state,
			observed_at=EXCLUDED.observed_at,
			schedulable_accounts=EXCLUDED.schedulable_accounts,
			account_concurrency=EXCLUDED.account_concurrency,
			configured_capacity=EXCLUDED.configured_capacity,
			expired_accounts=EXCLUDED.expired_accounts,
			expiry_override_accounts=EXCLUDED.expiry_override_accounts,
			non_normal_accounts=EXCLUDED.non_normal_accounts,
			temporarily_unavailable_accounts=EXCLUDED.temporarily_unavailable_accounts,
			unknown_expiry_accounts=EXCLUDED.unknown_expiry_accounts,
			expiring_within_24_hours=EXCLUDED.expiring_within_24_hours,
			coverage_until_at=EXCLUDED.coverage_until_at,
			coverage_watermark=EXCLUDED.coverage_watermark,
			coverage_horizon_open_ended=EXCLUDED.coverage_horizon_open_ended,
			coverage_horizon_unknown=EXCLUDED.coverage_horizon_unknown,
			coverage_below_watermark=EXCLUDED.coverage_below_watermark,
			usage_checked_at=COALESCE(EXCLUDED.usage_checked_at, customer_hub_status_latest.usage_checked_at),
			projection_checked_at=COALESCE(EXCLUDED.projection_checked_at, customer_hub_status_latest.projection_checked_at),
			usage_observed_at=COALESCE(EXCLUDED.usage_observed_at, customer_hub_status_latest.usage_observed_at),
			usage_window_start=COALESCE(EXCLUDED.usage_window_start, customer_hub_status_latest.usage_window_start),
			usage_window_end=COALESCE(EXCLUDED.usage_window_end, customer_hub_status_latest.usage_window_end),
			usage_request_count=COALESCE(EXCLUDED.usage_request_count, customer_hub_status_latest.usage_request_count),
			usage_token_consumed=COALESCE(EXCLUDED.usage_token_consumed, customer_hub_status_latest.usage_token_consumed),
			usage_json=COALESCE(EXCLUDED.usage_json, customer_hub_status_latest.usage_json),
			supply_json=COALESCE(EXCLUDED.supply_json, customer_hub_status_latest.supply_json),
			approximate=EXCLUDED.approximate,
			error_code=EXCLUDED.error_code,
			updated_at=EXCLUDED.updated_at`,
		target.ConnectionID, target.OrganizationID, sample.State, sample.ObservedAt.UTC(),
		sample.SchedulableAccounts, sample.AccountConcurrency, sample.ConfiguredCapacity,
		sample.ExpiredAccounts, sample.ExpiryOverrideAccounts, sample.NonNormalAccounts,
		sample.TemporarilyUnavailable, sample.UnknownExpiryAccounts, sample.ExpiringWithin24Hours,
		sample.CoverageUntilAt, sample.CoverageWatermark, sample.CoverageHorizonOpen,
		sample.CoverageHorizonUnknown, sample.CoverageBelowWatermark,
		sample.UsageCheckedAt, sample.ProjectionCheckedAt,
		usageObservedAt, usageWindowStart, usageWindowEnd,
		usageRequestCount, usageTokenConsumed,
		usageJSON, supplyJSON,
		sample.Approximate, sample.ErrorCode, sample.ObservedAt.UTC()); err != nil {
		return fmt.Errorf("save Hub status: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) reconcileSub2MonitorGroup402ForTarget(ctx context.Context, target customerHubStatusTarget, client *http.Client) (sub2MonitorGroup402CleanupResult, error) {
	config, err := repository.LoadCustomerHubAdapterConfig(
		ctx,
		CustomerPrincipal{OrganizationID: target.OrganizationID},
		target.HubID,
	)
	if err != nil {
		return sub2MonitorGroup402CleanupResult{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(config.HubType), "sub2api") {
		return sub2MonitorGroup402CleanupResult{}, nil
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return sub2MonitorGroup402CleanupResult{}, err
	}
	return adapter.ReconcileSub2MonitorGroup402(ctx)
}

func (repository *CustomerRepository) ProcessCustomerHubStatusRound(ctx context.Context, now time.Time, limit int, client *http.Client) (int, error) {
	if !hubStatusBreaker.allow() {
		return 0, nil
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if !customerHubLiveReadAllowed() {
		return 0, nil
	}
	token, err := newSupplyID()
	if err != nil {
		return 0, err
	}
	locked, err := tryAcquireStatusSamplerLease(ctx, repository.workerPool(), token, now.UTC(), customerHubStatusRoundTimeout)
	if err != nil {
		return 0, fmt.Errorf("acquire Hub status lease: %w", err)
	}
	if !locked {
		return 0, nil
	}
	defer releaseStatusSamplerLease(context.Background(), repository.workerPool(), token)

	targets, err := repository.listCustomerHubStatusTargets(ctx, now, limit)
	if err != nil {
		return 0, err
	}
	workers := min(customerHubStatusMaxConcurrent, len(targets))
	if workers < 1 {
		if _, cleanupErr := repository.ProcessWorkspaceHubCleanupRound(ctx, now, workspaceCleanupLimit, client); cleanupErr != nil {
			log.Printf("hub workspace cleanup: %s", safeWorkspaceSuppressionError(cleanupErr))
		}
		return 0, nil
	}
	targetQueue := make(chan customerHubStatusTarget)
	var workersDone sync.WaitGroup
	var resultMu sync.Mutex
	processed := 0
	failed := false
	for range workers {
		workersDone.Add(1)
		go func() {
			defer workersDone.Done()
			for target := range targetQueue {
				if ctx.Err() != nil {
					return
				}
				sample := repository.sampleCustomerHubStatus(ctx, target, now, client)
				if err := repository.saveCustomerHubStatus(ctx, target, sample, now); err != nil {
					resultMu.Lock()
					failed = true
					resultMu.Unlock()
					continue
				}
				if sample.disabledScanErr != nil {
					// A management request returning 401/429 is not an account-level
					// disabled signal. Keep the valid capacity sample and retry later.
					log.Printf("hub disabled-account scan hub=%s: %s", target.HubID, safeWorkspaceSuppressionError(sample.disabledScanErr))
				} else {
					for _, signal := range sample.disabledSignals {
						if _, suppressErr := repository.customerHubDisabledWorkspaceSuppression(ctx, target, sample.hubType, signal, now); suppressErr != nil {
							log.Printf("hub workspace suppression hub=%s workspace=%s: %s", target.HubID, signal.WorkspaceID, safeWorkspaceSuppressionError(suppressErr))
						}
					}
				}
				// Automatic 402 cleanup is deliberately worker-only. The manual
				// status refresh remains read-only, while the projection cadence
				// limits this mutation scan to roughly once per minute per Hub.
				if sample.ProjectionCheckedAt != nil && strings.EqualFold(strings.TrimSpace(sample.hubType), "sub2api") {
					cleanupContext, cleanupCancel := context.WithTimeout(ctx, customerHubStatusRequestTimeout)
					cleanup, cleanupErr := repository.reconcileSub2MonitorGroup402ForTarget(cleanupContext, target, client)
					cleanupCancel()
					if cleanupErr != nil {
						log.Printf("sub2 monitor-group 402 cleanup hub=%s: %s", target.HubID, safeWorkspaceSuppressionError(cleanupErr))
					} else if cleanup.Accounts > 0 {
						log.Printf("sub2 monitor-group 402 cleanup hub=%s workspaces=%d accounts=%d", target.HubID, cleanup.Workspaces, cleanup.Accounts)
					}
				}
				resultMu.Lock()
				processed++
				resultMu.Unlock()
			}
		}()
	}
enqueue:
	for _, target := range targets {
		select {
		case <-ctx.Done():
			break enqueue
		case targetQueue <- target:
		}
	}
	close(targetQueue)
	workersDone.Wait()
	// The durable cleanup queue shares the existing five-second status worker;
	// this gives failed Hub deletes a real timer and lease-based retry path.
	if _, cleanupErr := repository.ProcessWorkspaceHubCleanupRound(ctx, now, workspaceCleanupLimit, client); cleanupErr != nil {
		log.Printf("hub workspace cleanup: %s", safeWorkspaceSuppressionError(cleanupErr))
	}
	resultMu.Lock()
	resultProcessed, resultFailed := processed, failed
	resultMu.Unlock()
	if ctx.Err() != nil {
		// A full queue that hits the round deadline is not a sampler outage.
		// Tripping the breaker here paused all Hub reads for two minutes and
		// turned every healthy sample into 采样超时.
		if resultProcessed > 0 {
			hubStatusBreaker.success()
			return resultProcessed, nil
		}
		hubStatusBreaker.failure()
		return resultProcessed, ctx.Err()
	}
	if resultFailed {
		hubStatusBreaker.failure()
		return resultProcessed, errors.New("one or more Hub status samples could not be stored")
	}
	hubStatusBreaker.success()
	return resultProcessed, nil
}

func (repository *CustomerRepository) ListCustomerHubStatuses(ctx context.Context, principal CustomerPrincipal, now time.Time) ([]CustomerHubStatus, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return nil, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT connection.public_id, connection.hub_type, connection.label,
		       connection.live_push_enabled,
		       connection.api_key_cipher IS NOT NULL AND length(connection.api_key_cipher) > 0,
		       connection.account_concurrency, COALESCE(connection.monitor_interval_seconds, 5),
		       COALESCE(connection.monitor_group_id, 0),
		       status.state, status.observed_at, status.schedulable_accounts,
		       status.account_concurrency, status.configured_capacity,
		       COALESCE(status.expired_accounts, 0), COALESCE(status.expiry_override_accounts, 0),
		       COALESCE(status.non_normal_accounts, 0), COALESCE(status.temporarily_unavailable_accounts, 0),
		       COALESCE(status.unknown_expiry_accounts, 0), COALESCE(status.expiring_within_24_hours, 0),
		       status.coverage_until_at, COALESCE(status.coverage_watermark, 0),
		       COALESCE(status.coverage_horizon_open_ended, FALSE),
		       COALESCE(status.coverage_horizon_unknown, FALSE),
		       COALESCE(status.coverage_below_watermark, FALSE),
		       status.usage_observed_at, status.usage_window_start, status.usage_window_end,
		       status.usage_request_count, status.usage_token_consumed,
		       status.usage_json, status.supply_json,
		       COALESCE(status.approximate, FALSE), COALESCE(status.error_code, '')
		FROM customer_hub_connections AS connection
		LEFT JOIN customer_hub_status_latest AS status
		  ON status.hub_connection_id=connection.id
		WHERE connection.organization_id=$1
		ORDER BY connection.updated_at DESC, connection.id`, principal.OrganizationID)
	if err != nil {
		return nil, fmt.Errorf("list Hub statuses: %w", err)
	}
	defer rows.Close()
	items := make([]CustomerHubStatus, 0)
	for rows.Next() {
		var item CustomerHubStatus
		var configured bool
		var monitorGroupID int
		var savedState, savedError *string
		var savedConcurrency *int
		var usageJSON, supplyJSON []byte
		if err := rows.Scan(
			&item.HubID, &item.HubType, &item.Label, &item.LivePushEnabled, &configured,
			&item.AccountConcurrency, &item.MonitorIntervalSeconds, &monitorGroupID,
			&savedState, &item.ObservedAt, &item.SchedulableAccounts,
			&savedConcurrency, &item.ConfiguredCapacity,
			&item.ExpiredAccounts, &item.ExpiryOverrideAccounts,
			&item.NonNormalAccounts, &item.TemporarilyUnavailable,
			&item.UnknownExpiryAccounts, &item.ExpiringWithin24Hours,
			&item.CoverageUntilAt, &item.CoverageWatermark,
			&item.CoverageHorizonOpen, &item.CoverageHorizonUnknown, &item.CoverageBelowWatermark,
			&item.UsageObservedAt, &item.UsageWindowStart, &item.UsageWindowEnd,
			&item.UsageRequestCount, &item.UsageTokenConsumed,
			&usageJSON, &supplyJSON,
			&item.Approximate, &savedError,
		); err != nil {
			return nil, fmt.Errorf("scan Hub status: %w", err)
		}
		item.AccountConcurrency = normalizeCustomerHubConcurrency(item.AccountConcurrency)
		item.MonitorIntervalSeconds = normalizeCustomerHubMonitorInterval(item.MonitorIntervalSeconds)
		if savedConcurrency != nil && *savedConcurrency > 0 {
			item.AccountConcurrency = *savedConcurrency
		}
		item.Usage = unmarshalCustomerHubUsage(usageJSON)
		item.Supply = unmarshalCustomerHubSupply(supplyJSON)
		if item.Usage != nil && item.Usage.State == "ready" && !item.Usage.ObservedAt.IsZero() &&
			now.UTC().Sub(item.Usage.ObservedAt.UTC()) > customerHubUsageStaleAfter {
			item.Usage.State = "stale"
		}
		if item.Supply != nil && item.Supply.State == "ready" && !item.Supply.ObservedAt.IsZero() &&
			now.UTC().Sub(item.Supply.ObservedAt.UTC()) > customerHubProjectionStaleAfter {
			item.Supply.State = "stale"
		}
		item.MonitorGroupConfigured = item.HubType != "sub2api" || monitorGroupID > 0
		switch {
		case !configured:
			item.State = "not_configured"
			item.ErrorCode = "hub_not_configured"
		case !item.MonitorGroupConfigured:
			// Sub2 capacity is deliberately scoped to a previously saved monitor
			// group. Expose the actionable state immediately instead of waiting
			// for the next sampler round to report the same condition.
			item.State = "pending"
			item.ErrorCode = "monitor_group_required"
		case savedState == nil:
			item.State = "pending"
			if !customerHubLiveReadAllowed() {
				item.State = "disabled"
				item.ErrorCode = "live_read_disabled"
			}
		default:
			item.State = *savedState
			if savedError != nil {
				item.ErrorCode = *savedError
			}
			if (item.State == "healthy" || item.State == "degraded") && item.ObservedAt != nil && now.UTC().Sub(*item.ObservedAt) > customerHubStatusStaleAfter(item.MonitorIntervalSeconds) {
				item.State = "stale"
			}
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read Hub statuses: %w", err)
	}
	return items, nil
}

// RefreshCustomerHubStatus only performs a read against a saved Hub. It is
// deliberately separate from the dashboard GET and is used by a manager's
// explicit refresh action.
func (repository *CustomerRepository) RefreshCustomerHubStatus(ctx context.Context, principal CustomerPrincipal, hubID string, now time.Time, client *http.Client) (CustomerHubStatus, error) {
	if !customerHubLiveReadAllowed() {
		return CustomerHubStatus{}, ErrCustomerHubLiveReadDisabled
	}
	target, err := repository.loadCustomerHubStatusTarget(ctx, principal, hubID)
	if err != nil {
		return CustomerHubStatus{}, err
	}
	if target.APIKeyConfigured {
		sample := repository.sampleCustomerHubStatus(ctx, target, now, client)
		if err := repository.saveCustomerHubStatus(ctx, target, sample, now); err != nil {
			return CustomerHubStatus{}, err
		}
	}
	items, err := repository.ListCustomerHubStatuses(ctx, principal, now)
	if err != nil {
		return CustomerHubStatus{}, err
	}
	for _, item := range items {
		if item.HubID == target.HubID {
			return item, nil
		}
	}
	return CustomerHubStatus{}, ErrHubNotFound
}
