package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// Defaults sized for multi-seat CPA import waves. The old 30s worker
	// lease/tick cancelled in-flight Hub POSTs (context canceled → 502).
	defaultAutoReplenishWorkerLease   = 5 * time.Minute
	defaultAutoReplenishWorkerTick    = 5 * time.Minute
	defaultAutoReplenishPushTimeout   = 5 * time.Minute
	autoReplenishRetryBase            = 10 * time.Second
	autoReplenishBatchLimit           = 50
	autoReplenishMaxPushWavesPerClaim = 8
	autoReplenishPushBacklogDefault   = 3000
)

func autoReplenishWorkerLease() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_AR_WORKER_LEASE", defaultAutoReplenishWorkerLease),
		30*time.Second,
		30*time.Minute,
	)
}

func autoReplenishWorkerTick() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_AR_WORKER_TICK", defaultAutoReplenishWorkerTick),
		30*time.Second,
		30*time.Minute,
	)
}

func autoReplenishPushTimeout() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_AR_PUSH_TIMEOUT", defaultAutoReplenishPushTimeout),
		30*time.Second,
		30*time.Minute,
	)
}

var ErrAutoReplenishLeaseLost = errors.New("auto-replenish run lease lost")

// Test hooks make transaction split points deterministic. They are nil
// outside integration tests.
var autoReplenishBeforeRunInsertTestHook func(liveAutoReplenishPolicy)
var autoReplenishBeforeOrderingDeferTestHook func(CustomerAutoReplenishRun)
var autoReplenishBeforePartialPushRefreshTestHook func(CustomerAutoReplenishRun)

func autoReplenishPushBacklogLimit() int {
	return clampInt(
		supplyEnvIntDefault("CODEXFLOW_AUTO_REPLENISH_PUSH_BACKLOG_LIMIT", autoReplenishPushBacklogDefault),
		1,
		100000,
	)
}

func requireAutoReplenishRunLease(command pgconn.CommandTag, err error) error {
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return ErrAutoReplenishLeaseLost
	}
	return nil
}

// EvaluateAutoReplenishPreview is the customer-facing, read-only policy test.
// It always observes the selected Hub, even when the saved policy is in shadow
// mode or live push is disabled. A manual “test” must answer the question the
// customer asked (what the Hub has now), without creating a run, mutating Hub
// groups, or touching a wallet.
func (repository *CustomerRepository) EvaluateAutoReplenishPreview(ctx context.Context, principal CustomerPrincipal, now time.Time, client *http.Client) (AutoReplenishEvaluation, error) {
	settings, err := repository.AutoReplenishSettings(ctx, principal, now)
	if err != nil {
		return AutoReplenishEvaluation{}, err
	}
	return repository.evaluateAutoReplenishPreviewWithSettings(ctx, principal, settings, now, client)
}

// evaluateAutoReplenishPreviewWithSettings shares the same read-only Hub
// observation with a saved policy and an unsaved customer draft. It never
// creates runs, locks wallet funds, or writes policy state.
func (repository *CustomerRepository) evaluateAutoReplenishPreviewWithSettings(ctx context.Context, principal CustomerPrincipal, settings CustomerAutoReplenishSettings, now time.Time, client *http.Client) (AutoReplenishEvaluation, error) {
	result := AutoReplenishEvaluation{
		OrganizationPublicID:    principal.OrganizationPublic,
		Enabled:                 settings.Enabled,
		ProductCode:             settings.ProductCode,
		LowWatermark:            settings.LowWatermark,
		ExecutionMode:           "preview",
		ConfiguredExecutionMode: settings.ExecutionMode,
		AvailableSource:         "customer_hub",
		UtilizationStatus:       "disabled",
		EvaluatedAt:             now.UTC(),
	}
	if !settings.Enabled {
		result.Reason = "disabled"
		return result, nil
	}
	if settings.ProductCode == "" {
		result.Reason = "missing_product"
		return result, nil
	}
	if !customerHubLiveReadAllowed() {
		result.Reason = "hub_live_read_disabled"
		return result, nil
	}
	if len(settings.TargetHubIDs) == 0 {
		result.Reason = "hub_not_selected"
		return result, nil
	}
	configs, err := repository.loadAutoReplenishHubAdapterConfigs(ctx, principal)
	if err != nil {
		result.Reason = "hub_not_available"
		return result, nil
	}
	var (
		effectiveSet              bool
		currentSet                bool
		projectedSet              bool
		limitingDecisionAvailable int
		limitingCurrentAvailable  int
		forecastTriggered         bool
		utilizationPercent        *int
	)
	for _, config := range configs {
		adapter, err := NewCustomerHubHTTPAdapter(config, client)
		if err != nil {
			result.Reason = "hub_not_available"
			return result, nil
		}
		// Preview is GET-only and must never bootstrap a monitor group. Use the
		// same forecast lead and decision helper as the live worker so a preview
		// cannot disagree with the eventual replenishment decision.
		forecastLead := customerHubForecastLead(settings)
		var snapshot CustomerHubCapacitySnapshot
		if config.HubType == "sub2api" {
			// Token trends are sampled by the status worker. A policy preview only
			// needs capacity and expiry data, so it must not add another metrics
			// request to the customer-facing test action.
			snapshot, err = adapter.snapshotSub2CapacityForStatus(ctx, now, forecastLead, false)
		} else {
			snapshot, err = snapshotCustomerHubReadOnlyCapacityAtLead(ctx, adapter, now, forecastLead)
		}
		if err != nil {
			result.Reason = "hub_capacity_unavailable"
			return result, nil
		}
		currentAvailable := customerHubObservedAvailable(snapshot, 0)
		if !currentSet || currentAvailable < result.HubSchedulable {
			result.HubSchedulable = currentAvailable
			currentSet = true
		}
		if customerHubCapacityRequiredForPolicy(settings) && customerHubCapacityDataIncomplete(snapshot) {
			if !autoReplenishAllowsApproximateCapacity(settings) {
				result.Reason = "hub_capacity_approximate"
				return result, nil
			}
			if settings.UtilizationTriggerEnabled {
				if concurrency, concurrencyErr := adapter.SnapshotConcurrency(ctx, now); concurrencyErr == nil {
					percent := concurrency.UtilizationPercent
					if utilizationPercent == nil || percent > *utilizationPercent {
						utilizationPercent = &percent
					}
				}
			}
			continue
		}
		if snapshot.SupplyForecast != nil && snapshot.SupplyForecast.ProjectedSchedulableAtLead != nil {
			projectedAvailable := *snapshot.SupplyForecast.ProjectedSchedulableAtLead
			if !projectedSet || projectedAvailable < *result.ProjectedSchedulable {
				result.ProjectedSchedulable = &projectedAvailable
				projectedSet = true
			}
		}
		pushBacklog, err := repository.countAutoReplenishPushBacklog(ctx, principal.OrganizationID, config.HubID)
		if err != nil {
			result.Reason = "push_backlog_unavailable"
			return result, nil
		}
		decisionAvailable, hubForecastTriggered := customerHubForecastDecision(
			snapshot, pushBacklog, customerHubForecastThreshold(settings), settings.ProjectedInterruptionEnabled,
		)
		forecastTriggered = forecastTriggered || hubForecastTriggered
		targetAvailable := decisionAvailable
		if !effectiveSet || targetAvailable < result.EffectiveAvailable {
			result.EffectiveAvailable = targetAvailable
			result.PendingPushBacklog = pushBacklog
			limitingDecisionAvailable = decisionAvailable
			limitingCurrentAvailable = customerHubObservedAvailable(snapshot, pushBacklog)
			effectiveSet = true
		}
		if settings.UtilizationTriggerEnabled {
			// Trigger when any selected Hub reaches the configured threshold.
			if concurrency, concurrencyErr := adapter.SnapshotConcurrency(ctx, now); concurrencyErr == nil {
				percent := concurrency.UtilizationPercent
				if utilizationPercent == nil || percent > *utilizationPercent {
					utilizationPercent = &percent
				}
			}
		}
	}
	result.Available = result.EffectiveAvailable
	if settings.UtilizationTriggerEnabled {
		if utilizationPercent == nil {
			result.UtilizationStatus = "unavailable"
		} else {
			result.UtilizationPercent = utilizationPercent
			result.UtilizationStatus = "available"
		}
	}
	scheduleCatchup := settings.ReplenishOnSchedule && settings.ScheduleRemaining > 0
	if !scheduleCatchup && settings.LastExecutionAt != nil && now.Before(settings.LastExecutionAt.Add(time.Duration(settings.CooldownMinutes)*time.Minute)) {
		result.Reason = "cooldown"
		return result, nil
	}
	quantity, reason := calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings:             settings,
		CurrentAvailable:     limitingCurrentAvailable,
		DecisionAvailable:    result.EffectiveAvailable,
		Now:                  now,
		UtilizationPercent:   utilizationPercent,
		InterruptionEligible: !settings.ProjectedInterruptionEnabled || effectiveSet,
	})
	if forecastTriggered && reason == "low_watermark" {
		reason = "forecast_watermark"
	}
	result.WouldTrigger = quantity > 0
	result.SuggestedQuantity = quantity
	if quantity == 0 {
		if settings.ProjectedInterruptionEnabled && limitingDecisionAvailable == 0 && result.PendingPushBacklog > 0 {
			result.Reason = "pending_push_backlog"
			return result, nil
		}
		if settings.UtilizationTriggerEnabled && reason == "utilization_unavailable" {
			result.Reason = "hub_concurrency_unavailable"
			return result, nil
		}
		result.Reason = reason
	} else {
		result.Reason = reason
	}
	return result, nil
}

func (repository *CustomerRepository) EvaluateAllAutoReplenishPreview(ctx context.Context, now time.Time, limit int, client *http.Client) ([]AutoReplenishEvaluation, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT organization.public_id, organization.id,
		       user_account.id, user_account.login_normalized, user_account.email_normalized,
		       user_account.display_name, user_account.role_code
		FROM customer_auto_replenish_settings settings
		JOIN customer_organizations organization ON organization.id = settings.organization_id
		JOIN LATERAL (
			SELECT * FROM customer_users
			WHERE organization_id = settings.organization_id AND status = 'active'
			ORDER BY created_at, id LIMIT 1
		) user_account ON TRUE
		WHERE settings.enabled = TRUE
		ORDER BY settings.updated_at ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AutoReplenishEvaluation, 0, limit)
	for rows.Next() {
		var principal CustomerPrincipal
		if err := rows.Scan(&principal.OrganizationPublic, &principal.OrganizationID,
			&principal.UserID, &principal.Account, &principal.Email, &principal.DisplayName,
			&principal.Role); err != nil {
			return nil, err
		}
		item, err := repository.EvaluateAutoReplenishPreview(ctx, principal, now, client)
		if err != nil {
			continue
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type CustomerAutoReplenishRun struct {
	PublicID                 string     `json:"run_id"`
	OrganizationID           string     `json:"organization_id,omitempty"`
	HubID                    string     `json:"hub_id"`
	ProductCode              string     `json:"product_code"`
	TriggerReason            string     `json:"trigger_reason"`
	HubAvailable             int        `json:"hub_available_before"`
	RequestedQuantity        int        `json:"requested_quantity"`
	QuotedTotalFen           int64      `json:"quoted_total_fen"`
	MaxBudgetFen             int64      `json:"max_budget_fen"`
	PickupOrderID            string     `json:"pickup_order_id,omitempty"`
	State                    string     `json:"state"`
	AttemptCount             int        `json:"attempt_count"`
	NextAttemptAt            *time.Time `json:"next_attempt_at,omitempty"`
	LastError                string     `json:"last_error,omitempty"`
	CreatedAt                time.Time  `json:"created_at"`
	UpdatedAt                time.Time  `json:"updated_at"`
	CompletedAt              *time.Time `json:"completed_at,omitempty"`
	ProcurementCompletedAt   *time.Time `json:"procurement_completed_at,omitempty"`
	DeliveredQuantity        int        `json:"delivered_quantity"`
	ScheduleCycleStartedAt   *time.Time `json:"schedule_cycle_started_at,omitempty"`
	ScheduleDebitQuantity    int        `json:"schedule_debit_quantity"`
	ScheduleRestoredQuantity int        `json:"schedule_restored_quantity"`

	InternalID      string            `json:"-"`
	SettingsVersion int64             `json:"-"`
	RunVersion      int64             `json:"-"`
	AutoPush        bool              `json:"auto_push_enabled"`
	Sub2ProxyID     *int64            `json:"sub2_proxy_id,omitempty"`
	Principal       CustomerPrincipal `json:"-"`
}

type liveAutoReplenishPolicy struct {
	Principal                    CustomerPrincipal
	SettingsVersion              int64
	HubInternalID                string
	HubPublicID                  string
	ProductCode                  string
	LowWatermark                 int
	TargetWatermark              int
	ReplenishLimit               int
	ReplenishMinimum             int
	ReplenishOnETA               bool
	ForecastLeadMinutes          int
	ProjectedInterruptionEnabled bool
	InterruptionLeadMinutes      int
	UtilizationTriggerEnabled    bool
	UtilizationThresholdPercent  int
	ReplenishOnSchedule          bool
	ScheduleIntervalMinutes      int
	ScheduleQuantity             int
	ScheduleRemaining            int
	NextScheduleAt               *time.Time
	ScheduleCycleStartedAt       *time.Time
	PollIntervalSeconds          int
	CooldownMinutes              int
	MaxBudgetFen                 int64
	AutoPush                     bool
	Sub2ProxyID                  *int64
	LastExecutionAt              *time.Time
}

type autoReplenishQuantityInput struct {
	Settings             CustomerAutoReplenishSettings
	CurrentAvailable     int
	DecisionAvailable    int
	Now                  time.Time
	UtilizationPercent   *int
	InterruptionEligible bool
}

func calculateAutoReplenishQuantity(settings CustomerAutoReplenishSettings, available int, now time.Time) (int, string) {
	return calculateAutoReplenishQuantityWithUtilization(settings, available, now, nil)
}

// calculateAutoReplenishQuantityWithUtilization combines independent triggers.
// A projected interruption is deliberately not a water-level refill: it fires
// only when the monitored Hub has zero usable OAuth accounts at the selected
// safety horizon. The old watermark branch remains only for pre-050 callers
// until their migration has backfilled the projected trigger.
func calculateAutoReplenishQuantityWithUtilization(settings CustomerAutoReplenishSettings, available int, now time.Time, utilizationPercent *int) (int, string) {
	return calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings:             settings,
		CurrentAvailable:     available,
		DecisionAvailable:    available,
		Now:                  now,
		UtilizationPercent:   utilizationPercent,
		InterruptionEligible: true,
	})
}

func calculateAutoReplenishQuantityInput(input autoReplenishQuantityInput) (int, string) {
	settings := input.Settings
	projectedInterruptionTrigger := input.InterruptionEligible && settings.ProjectedInterruptionEnabled && input.DecisionAvailable == 0
	legacyWatermarkTrigger := !settings.ProjectedInterruptionEnabled && settings.ReplenishOnETA && input.DecisionAvailable <= settings.LowWatermark
	utilizationTrigger := settings.UtilizationTriggerEnabled && input.UtilizationPercent != nil && *input.UtilizationPercent >= settings.UtilizationThresholdPercent
	scheduleTrigger := settings.ReplenishOnSchedule &&
		(settings.ScheduleRemaining > 0 || settings.NextScheduleAt == nil || !input.Now.Before(*settings.NextScheduleAt))
	if !projectedInterruptionTrigger && !legacyWatermarkTrigger && !utilizationTrigger && !scheduleTrigger {
		return 0, autoReplenishNoTriggerReason(settings, input.UtilizationPercent, input.InterruptionEligible)
	}
	quantity := 0
	reason := "scheduled"
	if scheduleTrigger {
		quantity = settings.ScheduleRemaining
		if quantity < 1 {
			quantity = settings.ScheduleQuantity
		}
	}
	if legacyWatermarkTrigger {
		reason = "low_watermark"
		if gap := settings.TargetWatermark - input.DecisionAvailable; gap > quantity {
			quantity = gap
		}
	}
	if projectedInterruptionTrigger {
		replace := interruptionReplenishQuantity(settings, input.CurrentAvailable)
		if replace >= quantity {
			quantity = replace
			reason = "projected_interruption"
		}
	}
	if utilizationTrigger {
		utilQuantity := utilizationReplenishQuantity(settings, *input.UtilizationPercent)
		if utilQuantity > quantity {
			quantity = utilQuantity
			reason = "utilization_threshold"
		}
	}
	if reason != "scheduled" {
		quantity = max(quantity, settings.ReplenishMinimum)
	}
	quantity = min(quantity, settings.ReplenishLimit, customerOrderQuantityMax)
	if quantity < 1 {
		return 0, "no_replenishment_gap"
	}
	return quantity, reason
}

func autoReplenishQuantityBounds(settings CustomerAutoReplenishSettings) (minQuantity, maxQuantity int) {
	minQuantity = max(settings.ReplenishMinimum, 1)
	maxQuantity = settings.ReplenishLimit
	if maxQuantity < minQuantity {
		maxQuantity = minQuantity
	}
	return minQuantity, min(maxQuantity, customerOrderQuantityMax)
}

func clampAutoReplenishQuantity(settings CustomerAutoReplenishSettings, quantity int) int {
	minQuantity, maxQuantity := autoReplenishQuantityBounds(settings)
	if quantity < minQuantity {
		return minQuantity
	}
	if quantity > maxQuantity {
		return maxQuantity
	}
	return quantity
}

// interruptionReplenishQuantity replaces seats that disappear inside the lead
// window. A window that is already empty cannot infer a gap, so it buys the
// configured minimum.
func interruptionReplenishQuantity(settings CustomerAutoReplenishSettings, currentAvailable int) int {
	if currentAvailable < 1 {
		minQuantity, _ := autoReplenishQuantityBounds(settings)
		return minQuantity
	}
	return clampAutoReplenishQuantity(settings, currentAvailable)
}

// utilizationReplenishQuantity uses coarse occupancy bands so one extra
// concurrent seat cannot swing the order size. 80–89% buys the minimum,
// 90–99% the midpoint, and 100% the limit.
func utilizationReplenishQuantity(settings CustomerAutoReplenishSettings, percent int) int {
	minQuantity, maxQuantity := autoReplenishQuantityBounds(settings)
	if percent >= 100 {
		return maxQuantity
	}
	if percent >= 90 {
		return max(minQuantity, (minQuantity+maxQuantity)/2)
	}
	if percent >= settings.UtilizationThresholdPercent {
		return minQuantity
	}
	return 0
}

func autoReplenishAllowsApproximateCapacity(settings CustomerAutoReplenishSettings) bool {
	return settings.UtilizationTriggerEnabled || settings.ReplenishOnSchedule
}

// autoReplenishNoTriggerReason uses the customer-visible vocabulary for the
// active trigger. "above_watermark" is retained only for pre-050 policies
// that actually use the legacy watermark control.
func autoReplenishNoTriggerReason(settings CustomerAutoReplenishSettings, utilizationPercent *int, interruptionEligible bool) string {
	if !settings.ProjectedInterruptionEnabled && settings.ReplenishOnETA {
		return "above_watermark"
	}
	if settings.ProjectedInterruptionEnabled && interruptionEligible {
		return "projected_capacity_available"
	}
	if settings.UtilizationTriggerEnabled {
		if utilizationPercent == nil {
			return "utilization_unavailable"
		}
		return "utilization_below_threshold"
	}
	if settings.ProjectedInterruptionEnabled && !interruptionEligible {
		return "hub_capacity_approximate"
	}
	if settings.ReplenishOnSchedule {
		return "schedule_not_due"
	}
	return "no_trigger_enabled"
}

func nextFixedAutoReplenishSchedule(anchor time.Time, intervalMinutes int, now time.Time) time.Time {
	interval := time.Duration(max(intervalMinutes, 1)) * time.Minute
	next := anchor.UTC().Add(interval)
	for !next.After(now.UTC()) {
		next = next.Add(interval)
	}
	return next
}

type dueScheduleCycleRelease struct {
	Principal      CustomerPrincipal
	NextScheduleAt time.Time
	PickupOrderID  string
	HasOpenRun     bool
}

// releaseDueAutoReplenishScheduleCycles turns a due schedule cycle into a fresh
// task. Lock order is split across short transactions: settings (discover) →
// pickup/hold (cancel outstanding) → run then settings (complete procurement)
// → settings (roll remaining to schedule_quantity). Never settings→run,
// settings→pickup, or workspace/pickup_push advisory.
func (repository *CustomerRepository) releaseDueAutoReplenishScheduleCycles(ctx context.Context, now time.Time, limit int) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, nil
	}
	if limit < 1 || limit > autoReplenishBatchLimit {
		limit = autoReplenishBatchLimit
	}
	due, err := repository.claimDueScheduleCycleReleases(ctx, now, limit)
	if err != nil {
		return 0, err
	}
	released := 0
	var releaseErrors []error
	for _, item := range due {
		if err := repository.releaseDueScheduleCycleProcurement(ctx, item, now); err != nil {
			releaseErrors = append(releaseErrors, fmt.Errorf("release schedule procurement %s: %w", item.Principal.OrganizationID, err))
			continue
		}
		rolled, err := repository.rollDueAutoReplenishScheduleCycle(ctx, item.Principal.OrganizationID, item.NextScheduleAt, now)
		if err != nil {
			releaseErrors = append(releaseErrors, fmt.Errorf("roll schedule cycle %s: %w", item.Principal.OrganizationID, err))
			continue
		}
		if rolled {
			released++
		}
	}
	return released, errors.Join(releaseErrors...)
}

func (repository *CustomerRepository) claimDueScheduleCycleReleases(ctx context.Context, now time.Time, limit int) ([]dueScheduleCycleRelease, error) {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT organization.id, organization.public_id, organization.display_name,
		       user_account.id, user_account.login_normalized, user_account.email_normalized,
		       user_account.display_name, user_account.role_code,
		       settings.next_schedule_at,
		       COALESCE(open_run.pickup_order_public_id, ''),
		       open_run.id IS NOT NULL
		FROM customer_auto_replenish_settings settings
		JOIN customer_organizations organization ON organization.id = settings.organization_id
		JOIN LATERAL (
			SELECT * FROM customer_users
			WHERE organization_id = settings.organization_id AND status = 'active'
			ORDER BY created_at, id LIMIT 1
		) user_account ON TRUE
		LEFT JOIN customer_auto_replenish_runs open_run
		  ON open_run.organization_id = settings.organization_id
		 AND open_run.procurement_completed_at IS NULL
		WHERE settings.enabled = TRUE
		  AND settings.execution_mode = 'live'
		  AND settings.replenish_on_schedule = TRUE
		  AND organization.status = 'active'
		  AND settings.policy_state IS DISTINCT FROM 'manual_review'
		  AND settings.next_schedule_at IS NOT NULL
		  AND settings.next_schedule_at <= $1
		  AND (
		    settings.schedule_remaining_quantity > 0
		    OR open_run.id IS NOT NULL
		  )
		ORDER BY settings.next_schedule_at NULLS FIRST, settings.organization_id
		FOR UPDATE OF settings SKIP LOCKED
		LIMIT $2`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("claim due schedule cycle releases: %w", err)
	}
	items := make([]dueScheduleCycleRelease, 0, limit)
	for rows.Next() {
		var item dueScheduleCycleRelease
		principal := &item.Principal
		if err := rows.Scan(
			&principal.OrganizationID, &principal.OrganizationPublic, &principal.OrganizationName,
			&principal.UserID, &principal.Account, &principal.Email, &principal.DisplayName, &principal.Role,
			&item.NextScheduleAt, &item.PickupOrderID, &item.HasOpenRun,
		); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return items, nil
}

func (repository *CustomerRepository) releaseDueScheduleCycleProcurement(ctx context.Context, item dueScheduleCycleRelease, now time.Time) error {
	if item.PickupOrderID != "" {
		if _, err := repository.CancelPickupOrder(ctx, item.Principal, item.PickupOrderID, now); err != nil {
			return err
		}
	}
	if !item.HasOpenRun && item.PickupOrderID == "" {
		return nil
	}
	return repository.completeOpenAutoReplenishProcurement(ctx, item.Principal)
}

func (repository *CustomerRepository) completeOpenAutoReplenishProcurement(ctx context.Context, principal CustomerPrincipal) error {
	run, ok, err := repository.loadOpenAutoReplenishProcurementRun(ctx, principal)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if run.PickupOrderID == "" {
		return repository.closeUnstartedAutoReplenishRunAtDeadline(ctx, run)
	}
	order, err := repository.PickupOrder(ctx, principal, run.PickupOrderID)
	if err != nil {
		return err
	}
	_, err = repository.completeAutoReplenishProcurement(ctx, run, order)
	return err
}

func (repository *CustomerRepository) loadOpenAutoReplenishProcurementRun(ctx context.Context, principal CustomerPrincipal) (CustomerAutoReplenishRun, bool, error) {
	var run CustomerAutoReplenishRun
	run.Principal = principal
	err := repository.database.pool.QueryRow(ctx, `
		SELECT run.id, run.public_id, hub.public_id, run.product_code,
		       COALESCE(run.pickup_order_public_id, ''), run.run_version, run.settings_version,
		       run.requested_quantity, run.auto_push_enabled, run.schedule_cycle_started_at,
		       run.max_budget_fen
		FROM customer_auto_replenish_runs run
		JOIN customer_hub_connections hub ON hub.id = run.hub_connection_id
		WHERE run.organization_id=$1
		  AND run.procurement_completed_at IS NULL
		ORDER BY run.created_at
		LIMIT 1`, principal.OrganizationID).Scan(
		&run.InternalID, &run.PublicID, &run.HubID, &run.ProductCode,
		&run.PickupOrderID, &run.RunVersion, &run.SettingsVersion,
		&run.RequestedQuantity, &run.AutoPush, &run.ScheduleCycleStartedAt,
		&run.MaxBudgetFen,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerAutoReplenishRun{}, false, nil
	}
	if err != nil {
		return CustomerAutoReplenishRun{}, false, err
	}
	return run, true, nil
}

func (repository *CustomerRepository) closeUnstartedAutoReplenishRunAtDeadline(ctx context.Context, run CustomerAutoReplenishRun) error {
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	_, err := repository.database.pool.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET state='cancelled', next_attempt_at=NULL,
		    last_error='schedule cycle released at deadline',
		    completed_at=clock_timestamp(), procurement_completed_at=clock_timestamp(),
		    delivered_quantity=0, updated_at=clock_timestamp(),
		    run_version=run_version+1
		WHERE id=$1 AND organization_id=$2
		  AND pickup_order_public_id IS NULL
		  AND procurement_completed_at IS NULL
		  AND completed_at IS NULL`,
		run.InternalID, run.Principal.OrganizationID)
	return err
}

func (repository *CustomerRepository) rollDueAutoReplenishScheduleCycle(ctx context.Context, organizationID string, discoveredNext, now time.Time) (bool, error) {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var intervalMinutes, quantity int
	var nextScheduleAt time.Time
	err = tx.QueryRow(ctx, `
		SELECT settings.schedule_interval_minutes, settings.schedule_quantity, settings.next_schedule_at
		FROM customer_auto_replenish_settings settings
		WHERE settings.organization_id=$1
		  AND settings.enabled=TRUE
		  AND settings.execution_mode='live'
		  AND settings.replenish_on_schedule=TRUE
		  AND settings.next_schedule_at IS NOT DISTINCT FROM $2
		  AND settings.next_schedule_at <= $3
		  AND NOT EXISTS (
		    SELECT 1 FROM customer_auto_replenish_runs open_run
		    WHERE open_run.organization_id=settings.organization_id
		      AND open_run.procurement_completed_at IS NULL
		  )
		FOR UPDATE OF settings`,
		organizationID, discoveredNext, now,
	).Scan(&intervalMinutes, &quantity, &nextScheduleAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, tx.Commit(ctx)
	}
	if err != nil {
		return false, err
	}
	started := nextScheduleAt.UTC()
	next := nextFixedAutoReplenishSchedule(started, intervalMinutes, now)
	command, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET schedule_remaining_quantity=$2,
		    schedule_cycle_started_at=$3,
		    next_schedule_at=$4,
		    next_evaluation_at=$5,
		    last_execution_at=statement_timestamp(),
		    last_trigger_reason='schedule_cycle_released',
		    policy_state='monitoring',
		    last_error='',
		    updated_at=clock_timestamp(),
		    version=version+1
		WHERE organization_id=$1
		  AND next_schedule_at IS NOT DISTINCT FROM $6
		  AND replenish_on_schedule=TRUE
		  AND NOT EXISTS (
		    SELECT 1 FROM customer_auto_replenish_runs open_run
		    WHERE open_run.organization_id=$1
		      AND open_run.procurement_completed_at IS NULL
		  )`,
		organizationID, quantity, started, next, now, discoveredNext,
	)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return command.RowsAffected() == 1, nil
}

// ProcessAutoReplenishRound first evaluates due live policies and then advances
// claimed runs. Every order uses a run-derived idempotency key. External Hub
// calls happen only after the short claim transaction has committed.
func (repository *CustomerRepository) ProcessAutoReplenishRound(ctx context.Context, now time.Time, limit int, client *http.Client) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > autoReplenishBatchLimit {
		limit = autoReplenishBatchLimit
	}
	if err := repository.database.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return 0, err
	}
	var processErrors []error
	if _, err := repository.sweepStaleHubImportOperations(ctx, now); err != nil {
		// Sweeper must not stop claiming/advancing runs (fail-open).
		processErrors = append(processErrors, fmt.Errorf("sweep stale hub import operations: %w", err))
	}
	if err := repository.healStaleAutoReplenishPushing(ctx, now); err != nil {
		processErrors = append(processErrors, err)
	}
	if err := repository.healStaleAutoReplenishManualReview(ctx, now); err != nil {
		processErrors = append(processErrors, err)
	}
	released, releaseErr := repository.releaseDueAutoReplenishScheduleCycles(ctx, now, limit)
	if releaseErr != nil {
		processErrors = append(processErrors, releaseErr)
	}
	policies, err := repository.claimDueAutoReplenishPolicies(ctx, now, limit)
	if err != nil {
		return 0, errors.Join(append(processErrors, err)...)
	}
	progressed := released
	for _, policy := range policies {
		created, evalErr := repository.evaluateLiveAutoReplenishPolicy(ctx, policy, now, client)
		if evalErr != nil {
			processErrors = append(processErrors, evalErr)
			continue
		}
		if created {
			progressed++
		}
	}

	runs, err := repository.claimDueAutoReplenishRuns(ctx, now, limit)
	if err != nil {
		processErrors = append(processErrors, err)
		return progressed, errors.Join(processErrors...)
	}
	for _, run := range runs {
		if err := repository.advanceAutoReplenishRun(ctx, run, now, client); err != nil {
			processErrors = append(processErrors, fmt.Errorf("advance auto-replenish run %s: %w", run.PublicID, err))
			continue
		}
		progressed++
	}
	// Tests pass a Hub client and expect the same round to finish import.
	// Production AR worker passes nil; the dedicated pickup-push worker drains the queue.
	if client != nil {
		if _, pushErr := repository.ProcessPickupPushRound(ctx, now, client); pushErr != nil {
			processErrors = append(processErrors, pushErr)
		}
	}
	return progressed, errors.Join(processErrors...)
}

func (repository *CustomerRepository) claimDueAutoReplenishPolicies(ctx context.Context, now time.Time, limit int) ([]liveAutoReplenishPolicy, error) {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT organization.id, organization.public_id, organization.display_name,
		       user_account.id, user_account.login_normalized, user_account.email_normalized,
		       user_account.display_name, user_account.role_code,
		       settings.version, hub.id, hub.public_id, settings.product_code,
		       settings.low_watermark, settings.target_watermark, settings.replenish_limit,
		       settings.replenish_minimum, settings.replenish_on_eta, settings.forecast_lead_minutes,
		       settings.projected_interruption_enabled, settings.interruption_lead_minutes,
		       settings.utilization_trigger_enabled, settings.utilization_threshold_percent,
		       settings.replenish_on_schedule,
		       settings.schedule_interval_minutes, settings.schedule_quantity,
		       settings.schedule_remaining_quantity, settings.next_schedule_at,
		       settings.schedule_cycle_started_at,
		       settings.poll_interval_seconds, settings.cooldown_minutes,
		       settings.max_budget_fen, settings.auto_push_enabled, settings.sub2_proxy_id,
		       settings.last_execution_at
		FROM customer_auto_replenish_settings settings
		JOIN customer_organizations organization ON organization.id = settings.organization_id
		JOIN customer_hub_connections hub ON hub.id = settings.hub_connection_id
		JOIN LATERAL (
			SELECT * FROM customer_users
			WHERE organization_id = settings.organization_id AND status = 'active'
			ORDER BY created_at, id LIMIT 1
		) user_account ON TRUE
		WHERE settings.enabled = TRUE
		  AND settings.execution_mode = 'live'
		  AND organization.status = 'active'
		  AND settings.policy_state IS DISTINCT FROM 'manual_review'
		  AND (settings.next_evaluation_at IS NULL OR settings.next_evaluation_at <= $1)
		  AND NOT EXISTS (
			SELECT 1 FROM customer_auto_replenish_runs active_run
			WHERE active_run.organization_id = settings.organization_id
			  AND active_run.procurement_completed_at IS NULL
		  )
		ORDER BY settings.next_evaluation_at NULLS FIRST, settings.organization_id
		FOR UPDATE OF settings SKIP LOCKED
		LIMIT $2`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("claim due auto-replenish policies: %w", err)
	}
	policies := make([]liveAutoReplenishPolicy, 0, limit)
	for rows.Next() {
		var policy liveAutoReplenishPolicy
		principal := &policy.Principal
		if err := rows.Scan(
			&principal.OrganizationID, &principal.OrganizationPublic, &principal.OrganizationName,
			&principal.UserID, &principal.Account, &principal.Email, &principal.DisplayName, &principal.Role,
			&policy.SettingsVersion, &policy.HubInternalID, &policy.HubPublicID, &policy.ProductCode,
			&policy.LowWatermark, &policy.TargetWatermark, &policy.ReplenishLimit,
			&policy.ReplenishMinimum, &policy.ReplenishOnETA, &policy.ForecastLeadMinutes,
			&policy.ProjectedInterruptionEnabled, &policy.InterruptionLeadMinutes,
			&policy.UtilizationTriggerEnabled, &policy.UtilizationThresholdPercent,
			&policy.ReplenishOnSchedule,
			&policy.ScheduleIntervalMinutes, &policy.ScheduleQuantity,
			&policy.ScheduleRemaining, &policy.NextScheduleAt,
			&policy.ScheduleCycleStartedAt,
			&policy.PollIntervalSeconds, &policy.CooldownMinutes,
			&policy.MaxBudgetFen, &policy.AutoPush, &policy.Sub2ProxyID, &policy.LastExecutionAt,
		); err != nil {
			rows.Close()
			return nil, err
		}
		policies = append(policies, policy)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for index := range policies {
		policy := &policies[index]
		if policy.ReplenishOnSchedule && policy.ScheduleRemaining == 0 &&
			(policy.NextScheduleAt == nil || !now.Before(*policy.NextScheduleAt)) {
			cycleStartedAt := now.UTC()
			if policy.NextScheduleAt != nil {
				cycleStartedAt = policy.NextScheduleAt.UTC()
			}
			nextScheduleAt := nextFixedAutoReplenishSchedule(
				cycleStartedAt, policy.ScheduleIntervalMinutes, now,
			)
			policy.ScheduleRemaining = policy.ScheduleQuantity
			policy.ScheduleCycleStartedAt = &cycleStartedAt
			policy.NextScheduleAt = &nextScheduleAt
		}
		next := now.Add(time.Duration(policy.PollIntervalSeconds) * time.Second)
		if _, err := tx.Exec(ctx, `
			UPDATE customer_auto_replenish_settings
			SET last_evaluated_at=$2, next_evaluation_at=$3, updated_at=$2,
			    last_trigger_reason='live_evaluating', last_error='',
			    schedule_remaining_quantity=$4,
			    schedule_cycle_started_at=$5,
			    next_schedule_at=$6,
			    version=version+1
			WHERE organization_id=$1`,
			policy.Principal.OrganizationID, now, next, policy.ScheduleRemaining,
			policy.ScheduleCycleStartedAt, policy.NextScheduleAt,
		); err != nil {
			return nil, err
		}
		// Work after this claim transaction belongs to the version just
		// published above, not to the pre-claim version selected by the query.
		policy.SettingsVersion++
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return policies, nil
}

func (repository *CustomerRepository) evaluateLiveAutoReplenishPolicy(ctx context.Context, policy liveAutoReplenishPolicy, now time.Time, client *http.Client) (bool, error) {
	if !policy.AutoPush || !customerHubLiveAllowed() {
		repository.setAutoReplenishPolicyStatusForHubLiveState(ctx, policy, "blocked_hub", "live_push_gate_disabled", "全局或策略自动推送开关未启用", nil, now, nil)
		return false, nil
	}
	configs, err := repository.loadAutoReplenishHubAdapterConfigs(ctx, policy.Principal)
	if err != nil {
		repository.setAutoReplenishPolicyStatusForHubLiveState(ctx, policy, "blocked_hub", "hub_not_live_enabled", redactedAutoReplenishError(err, "Hub 未启用实时推送"), nil, now, nil)
		return false, nil
	}
	settings := CustomerAutoReplenishSettings{
		ReplenishOnETA: policy.ReplenishOnETA, ReplenishOnSchedule: policy.ReplenishOnSchedule,
		ProjectedInterruptionEnabled: policy.ProjectedInterruptionEnabled,
		InterruptionLeadMinutes:      policy.InterruptionLeadMinutes,
		ForecastLeadMinutes:          policy.ForecastLeadMinutes,
		UtilizationTriggerEnabled:    policy.UtilizationTriggerEnabled,
		UtilizationThresholdPercent:  policy.UtilizationThresholdPercent,
		LowWatermark:                 policy.LowWatermark, TargetWatermark: policy.TargetWatermark,
		ReplenishLimit: policy.ReplenishLimit, ReplenishMinimum: policy.ReplenishMinimum,
		ScheduleIntervalMinutes: policy.ScheduleIntervalMinutes,
		ScheduleQuantity:        policy.ScheduleQuantity, ScheduleRemaining: policy.ScheduleRemaining,
		NextScheduleAt: policy.NextScheduleAt, LastExecutionAt: policy.LastExecutionAt,
	}
	lead := customerHubForecastLead(settings)
	forecastThreshold := customerHubForecastThreshold(settings)
	available := 0
	availableSet := false
	currentAvailable := 0
	capacityUnavailable := false
	approximate := false
	forecastTriggered := false
	var utilizationPercent *int
	for _, config := range configs {
		adapter, adapterErr := NewCustomerHubHTTPAdapter(config, client)
		if adapterErr != nil {
			repository.setAutoReplenishPolicyStatus(ctx, policy, "blocked_hub", "hub_adapter_invalid", redactedAutoReplenishError(adapterErr, "Hub 配置不可用"), nil, now)
			return false, nil
		}
		var snapshot CustomerHubCapacitySnapshot
		var snapshotErr error
		if config.HubType == "sub2api" {
			// The live worker may bootstrap legacy monitor groups. Token trends are
			// observational and belong to the minute-limited status sampler, not
			// the replenishment decision loop.
			snapshot, snapshotErr = adapter.snapshotSub2CapacityForWorker(ctx, now, lead, false)
		} else {
			snapshot, snapshotErr = adapter.SnapshotCapacity(ctx, now, lead)
		}
		if snapshotErr != nil {
			capacityUnavailable = true
			approximate = true
			// A pure timed schedule does not depend on Hub capacity. Every other
			// trigger fails closed when any selected Hub cannot be observed.
			if !policy.ReplenishOnSchedule || policy.ProjectedInterruptionEnabled || policy.ReplenishOnETA {
				repository.setAutoReplenishPolicyStatus(ctx, policy, "blocked_hub", "hub_capacity_unavailable", redactedAutoReplenishError(snapshotErr, "Hub 水位读取失败"), nil, now)
				return false, nil
			}
			snapshot = CustomerHubCapacitySnapshot{
				Available: 0, ObservedAt: now.UTC(), Status: "unavailable",
				Note: redactedAutoReplenishError(snapshotErr, "Hub 水位读取失败"), Approximate: true,
			}
		}
		if customerHubCapacityRequiredForPolicy(settings) && customerHubCapacityDataIncomplete(snapshot) {
			if !autoReplenishAllowsApproximateCapacity(settings) {
				repository.setAutoReplenishPolicyStatus(
					ctx, policy, "blocked_hub", "hub_capacity_approximate",
					"Hub 容量或账号有效期数据不完整，已暂停容量预测型补池", nil, now,
				)
				return false, nil
			}
			approximate = true
			if policy.UtilizationTriggerEnabled {
				if concurrency, concurrencyErr := adapter.SnapshotConcurrency(ctx, now); concurrencyErr == nil {
					percent := concurrency.UtilizationPercent
					if utilizationPercent == nil || percent > *utilizationPercent {
						utilizationPercent = &percent
					}
				}
			}
			continue
		}
		pushBacklog, backlogErr := repository.countAutoReplenishPushBacklog(ctx, policy.Principal.OrganizationID, config.HubID)
		if backlogErr != nil {
			repository.setAutoReplenishPolicyStatus(ctx, policy, "blocked_hub", "push_backlog_unavailable", redactedAutoReplenishError(backlogErr, "待推送库存统计失败"), &available, now)
			return false, nil
		}
		decisionAvailable, hubForecastTriggered := customerHubForecastDecision(
			snapshot, pushBacklog, forecastThreshold, policy.ProjectedInterruptionEnabled,
		)
		forecastTriggered = forecastTriggered || hubForecastTriggered
		targetAvailable := decisionAvailable
		observedAvailable := customerHubObservedAvailable(snapshot, pushBacklog)
		if !availableSet || targetAvailable < available {
			available = targetAvailable
			currentAvailable = observedAvailable
			availableSet = true
		}
		approximate = approximate || snapshot.Approximate
		if policy.UtilizationTriggerEnabled {
			if concurrency, concurrencyErr := adapter.SnapshotConcurrency(ctx, now); concurrencyErr == nil {
				percent := concurrency.UtilizationPercent
				if utilizationPercent == nil || percent > *utilizationPercent {
					utilizationPercent = &percent
				}
			}
		}
	}
	scheduleCatchup := policy.ReplenishOnSchedule && policy.ScheduleRemaining > 0
	if !scheduleCatchup && policy.LastExecutionAt != nil && now.Before(policy.LastExecutionAt.Add(time.Duration(policy.CooldownMinutes)*time.Minute)) {
		repository.setAutoReplenishPolicyStatus(ctx, policy, "cooldown", "cooldown_active", "", &available, now)
		return false, nil
	}
	quantity, reason := calculateAutoReplenishQuantityInput(autoReplenishQuantityInput{
		Settings:             settings,
		CurrentAvailable:     currentAvailable,
		DecisionAvailable:    available,
		Now:                  now,
		UtilizationPercent:   utilizationPercent,
		InterruptionEligible: !policy.ProjectedInterruptionEnabled || availableSet,
	})
	if forecastTriggered && reason == "low_watermark" {
		reason = "forecast_watermark"
	}
	if capacityUnavailable && quantity >= 1 {
		reason = reason + "_capacity_soft"
	}
	if quantity < 1 {
		if policy.UtilizationTriggerEnabled && reason == "utilization_unavailable" {
			reason = "hub_concurrency_unavailable"
		}
		if approximate {
			reason += "_approximate"
		}
		repository.setAutoReplenishPolicyStatus(ctx, policy, "monitoring", reason, "", &available, now)
		return false, nil
	}
	if approximate {
		reason += "_approximate"
	}
	orgRate := 1.0
	_ = repository.database.pool.QueryRow(ctx, `SELECT COALESCE(rate::float8, 1) FROM customer_organizations WHERE id=$1`, policy.Principal.OrganizationID).Scan(&orgRate)
	if orgRate <= 0 {
		orgRate = 1.0
	}
	quote, err := repository.PickupInventoryEx(ctx, policy.ProductCode, quantity, nil, orgRate, now)
	if err != nil {
		repository.setAutoReplenishPolicyStatus(ctx, policy, "blocked_inventory", "quote_failed", redactedAutoReplenishError(err, "商品报价不可用"), &available, now)
		return false, nil
	}
	if policy.MaxBudgetFen <= 0 || quote.HoldTotalFen > policy.MaxBudgetFen {
		repository.setAutoReplenishPolicyStatus(ctx, policy, "blocked_budget", "budget_exceeded", fmt.Sprintf("单次锁款 %d 分超过预算 %d 分", quote.HoldTotalFen, policy.MaxBudgetFen), &available, now)
		return false, nil
	}
	if hook := autoReplenishBeforeRunInsertTestHook; hook != nil {
		hook(policy)
	}
	created, err := repository.insertAutoReplenishRun(ctx, policy, reason, available, quantity, quote.HoldTotalFen, now)
	if err != nil {
		return false, err
	}
	if !created {
		// Do not leave policy stuck on live_evaluating with a silent no-op.
		repository.setAutoReplenishPolicyStatus(ctx, policy, "monitoring", "idempotency_conflict", "本轮补池已有运行记录", &available, now)
	}
	return created, nil
}

// autoReplenishIdempotencyDigest dedupes concurrent evaluators and rate-limits
// failed cycles on a cooldown-sized wall bucket. Binding last_execution_at lets a
// succeeded run unlock the next buy (ops/schedule) without waiting for that bucket
// to roll, while unchanged last_execution_at keeps failure spam inside one bucket.
func autoReplenishIdempotencyDigest(organizationID, hubInternalID, productCode string, lastExecutionAt *time.Time, now time.Time, pollIntervalSeconds, cooldownMinutes int, proxyIDs ...*int64) string {
	lastExecUnix := int64(0)
	if lastExecutionAt != nil {
		lastExecUnix = lastExecutionAt.UTC().Unix()
	}
	bucketSeconds := int64(max(cooldownMinutes*60, pollIntervalSeconds, 1))
	rateBucket := now.UTC().Unix() / bucketSeconds
	seed := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", organizationID, hubInternalID, productCode, lastExecUnix, rateBucket)
	if len(proxyIDs) > 0 && proxyIDs[0] != nil && *proxyIDs[0] > 0 {
		seed += fmt.Sprintf("\x00proxy:%d", *proxyIDs[0])
	}
	return sha256Hex([]byte(seed))
}

func autoReplenishPolicyConfigPredicate(alias string) string {
	return fmt.Sprintf(`%s.enabled=TRUE
		  AND %s.execution_mode='live'
		  AND %s.product_code=$2
		  AND %s.hub_connection_id=$3
		  AND %s.auto_push_enabled=$4
		  AND %s.max_budget_fen=$5
		  AND %s.sub2_proxy_id IS NOT DISTINCT FROM $6
		  AND EXISTS (
		    SELECT 1
		    FROM customer_hub_connections hub
		    WHERE hub.id=%s.hub_connection_id
		      AND hub.organization_id=%s.organization_id
		      AND hub.live_push_enabled=TRUE
		  )`, alias, alias, alias, alias, alias, alias, alias, alias, alias)
}

func (repository *CustomerRepository) insertAutoReplenishRun(ctx context.Context, policy liveAutoReplenishPolicy, reason string, available, quantity int, quote int64, now time.Time) (bool, error) {
	id, err := newSupplyID()
	if err != nil {
		return false, err
	}
	publicSeed, err := newCustomerPublicID()
	if err != nil {
		return false, err
	}
	publicID := "ar_" + strings.TrimPrefix(publicSeed, "cus_")
	digest := autoReplenishIdempotencyDigest(
		policy.Principal.OrganizationID, policy.HubInternalID, policy.ProductCode,
		policy.LastExecutionAt, now, policy.PollIntervalSeconds, policy.CooldownMinutes,
		policy.Sub2ProxyID,
	)
	scheduleCycleStartedAt := policy.ScheduleCycleStartedAt
	if policy.ScheduleRemaining < 1 {
		scheduleCycleStartedAt = nil
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var currentVersion int64
	var compatible bool
	if err := tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT settings.version, (%s)
		FROM customer_auto_replenish_settings settings
		WHERE settings.organization_id=$1
		FOR UPDATE`, autoReplenishPolicyConfigPredicate("settings")),
		policy.Principal.OrganizationID, policy.ProductCode, policy.HubInternalID,
		policy.AutoPush, policy.MaxBudgetFen, policy.Sub2ProxyID,
	).Scan(&currentVersion, &compatible); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if currentVersion != policy.SettingsVersion || !compatible {
		return false, tx.Commit(ctx)
	}
	command, err := tx.Exec(ctx, `
		INSERT INTO customer_auto_replenish_runs(
			id, public_id, organization_id, settings_version, hub_connection_id,
			product_code, trigger_reason, idempotency_key_sha256,
			hub_available_before, requested_quantity, quoted_total_fen,
			max_budget_fen, auto_push_enabled, sub2_proxy_id, schedule_cycle_started_at,
			state, next_attempt_at,
			created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,'queued',$16,$16,$16)
		ON CONFLICT DO NOTHING`, id, publicID, policy.Principal.OrganizationID,
		policy.SettingsVersion+1, policy.HubInternalID, policy.ProductCode, reason,
		digest, available, quantity, quote, policy.MaxBudgetFen, policy.AutoPush,
		policy.Sub2ProxyID, scheduleCycleStartedAt, now)
	if err != nil {
		return false, fmt.Errorf("insert auto-replenish run: %w", err)
	}
	if command.RowsAffected() == 0 {
		return false, tx.Commit(ctx)
	}
	command, err = tx.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state='ordering', last_trigger_reason=$2, last_hub_available=$3,
		    next_evaluation_at=$4, last_error='', updated_at=$4,
		    version=version+1
		WHERE organization_id=$1 AND version=$5`, policy.Principal.OrganizationID,
		"live_"+reason+"_qty_"+fmt.Sprint(quantity), available, now,
		policy.SettingsVersion)
	if err != nil {
		return false, err
	}
	if command.RowsAffected() != 1 {
		return false, ErrAutoReplenishLeaseLost
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (repository *CustomerRepository) claimDueAutoReplenishRuns(ctx context.Context, now time.Time, limit int) ([]CustomerAutoReplenishRun, error) {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT run.id, run.public_id, run.organization_id, organization.public_id,
		       organization.display_name, user_account.id, user_account.login_normalized,
		       user_account.email_normalized, user_account.display_name, user_account.role_code,
		       run.settings_version, hub.public_id, run.product_code, run.trigger_reason,
		       run.hub_available_before, run.requested_quantity, run.quoted_total_fen,
		       run.max_budget_fen, run.auto_push_enabled, run.sub2_proxy_id,
		       COALESCE(run.pickup_order_public_id, ''), run.state, run.attempt_count,
		       run.run_version, run.next_attempt_at, run.last_error,
		       run.created_at, run.updated_at, run.completed_at,
		       run.procurement_completed_at, run.delivered_quantity,
		       run.schedule_cycle_started_at, run.schedule_debit_quantity,
		       run.schedule_restored_quantity
		FROM customer_auto_replenish_runs run
		JOIN customer_organizations organization ON organization.id = run.organization_id
		JOIN customer_hub_connections hub ON hub.id = run.hub_connection_id
		JOIN LATERAL (
			SELECT * FROM customer_users
			WHERE organization_id = run.organization_id
			ORDER BY created_at, id LIMIT 1
		) user_account ON TRUE
		WHERE run.state IN ('queued','ordering','waiting_inventory','pushing','retryable','blocked_balance','blocked_inventory','blocked_hub')
		  AND run.completed_at IS NULL
		  AND run.next_attempt_at IS NOT NULL AND run.next_attempt_at <= clock_timestamp()
		ORDER BY run.next_attempt_at, run.created_at
		FOR UPDATE OF run SKIP LOCKED
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	runs := make([]CustomerAutoReplenishRun, 0, limit)
	for rows.Next() {
		var run CustomerAutoReplenishRun
		principal := &run.Principal
		if err := rows.Scan(
			&run.InternalID, &run.PublicID, &principal.OrganizationID,
			&principal.OrganizationPublic, &principal.OrganizationName,
			&principal.UserID, &principal.Account, &principal.Email,
			&principal.DisplayName, &principal.Role, &run.SettingsVersion,
			&run.HubID, &run.ProductCode, &run.TriggerReason, &run.HubAvailable,
			&run.RequestedQuantity, &run.QuotedTotalFen, &run.MaxBudgetFen,
			&run.AutoPush, &run.Sub2ProxyID, &run.PickupOrderID, &run.State, &run.AttemptCount,
			&run.RunVersion, &run.NextAttemptAt, &run.LastError, &run.CreatedAt,
			&run.UpdatedAt, &run.CompletedAt,
			&run.ProcurementCompletedAt, &run.DeliveredQuantity,
			&run.ScheduleCycleStartedAt, &run.ScheduleDebitQuantity,
			&run.ScheduleRestoredQuantity,
		); err != nil {
			rows.Close()
			return nil, err
		}
		if run.State == "queued" || ((run.State == "retryable" || run.State == "blocked_balance" || run.State == "blocked_inventory") && run.PickupOrderID == "") {
			run.State = "ordering"
		} else if run.State == "retryable" || run.State == "blocked_hub" {
			run.State = "pushing"
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for index := range runs {
		runs[index].AttemptCount++
		if err := tx.QueryRow(ctx, `
			UPDATE customer_auto_replenish_runs
			SET state=$2, attempt_count=attempt_count+1,
			    next_attempt_at=clock_timestamp()+$3::interval,
			    updated_at=clock_timestamp(), run_version=run_version+1
			WHERE id=$1
			RETURNING run_version`,
			runs[index].InternalID, runs[index].State, autoReplenishWorkerLease().String(),
		).Scan(&runs[index].RunVersion); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return runs, nil
}

func (repository *CustomerRepository) advanceAutoReplenishRun(ctx context.Context, run CustomerAutoReplenishRun, now time.Time, client *http.Client) error {
	_ = client
	if err := repository.ensureAutoReplenishRunLease(ctx, run); err != nil {
		return err
	}
	if err := repository.database.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	switch run.State {
	case "ordering":
		order, err := repository.CreatePickupOrderEx(ctx, run.Principal, CreatePickupOrderInput{
			ProductCode:        run.ProductCode,
			Quantity:           run.RequestedQuantity,
			IdempotencyKey:     "auto-replenish:" + run.PublicID,
			Source:             pickupSourceAutoReplenish,
			AutoReplenishGuard: &AutoReplenishOrderGuard{RunID: run.InternalID, RunVersion: run.RunVersion},
		}, now)
		if err != nil {
			switch {
			case errors.Is(err, ErrPickupBalance):
				return repository.deferAutoReplenishOrderingRun(
					ctx, run, "blocked_balance", "run_blocked_balance",
					"余额不足，自动订单未创建", 15*time.Second,
				)
			case errors.Is(err, ErrPickupProduct):
				return repository.deferAutoReplenishOrderingRun(
					ctx, run, "blocked_inventory", "run_blocked_inventory",
					"商品不可用，自动订单未创建", time.Minute,
				)
			case errors.Is(err, ErrPickupBudget):
				return repository.blockAutoReplenishBudget(ctx, run, "当前价格超过本次自动补池预算")
			case errors.Is(err, ErrAutoReplenishConfigChanged):
				return repository.cancelUnstartedAutoReplenishRun(ctx, run, "自动补池配置已变更，旧任务已取消")
			default:
				return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(err, "创建自动订单失败"), now)
			}
		}
		tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		command, err := tx.Exec(ctx, `
			UPDATE customer_auto_replenish_runs
			SET pickup_order_public_id=$2, state='waiting_inventory', next_attempt_at=$3,
			    quoted_total_fen=$5, last_error='', updated_at=$3
			WHERE id=$1 AND organization_id=$6 AND run_version=$4
			  AND state='ordering'
			  AND completed_at IS NULL
			  AND procurement_completed_at IS NULL
			  AND (pickup_order_public_id IS NULL OR pickup_order_public_id=$2)`,
			run.InternalID, order.PublicID, now, run.RunVersion, order.QuotedTotalFen,
			run.Principal.OrganizationID)
		if err := requireAutoReplenishRunLease(command, err); err != nil {
			return err
		}
		var nextSettingsVersion int64
		err = tx.QueryRow(ctx, `
			UPDATE customer_auto_replenish_settings
			SET policy_state='delivering', last_order_public_id=$2,
			    last_trigger_reason='order_created', last_error='', updated_at=$3,
			    version=version+1
			WHERE organization_id=$1
			  AND enabled=TRUE
			  AND execution_mode='live'
			  AND product_code=$4
			  AND max_budget_fen=$8
			  AND hub_connection_id=(
			    SELECT active_run.hub_connection_id
			    FROM customer_auto_replenish_runs active_run
			    WHERE active_run.id=$5 AND active_run.run_version=$6
			  )
			  AND auto_push_enabled=$9
			  AND sub2_proxy_id IS NOT DISTINCT FROM (
			    SELECT active_run.sub2_proxy_id
			    FROM customer_auto_replenish_runs active_run
			    WHERE active_run.id=$5 AND active_run.run_version=$6
			  )
			  AND version=$7
			  AND EXISTS (
			    SELECT 1 FROM customer_hub_connections hub
			    WHERE hub.id=customer_auto_replenish_settings.hub_connection_id
			      AND hub.live_push_enabled=TRUE
			  )
			RETURNING version`,
			run.Principal.OrganizationID, order.PublicID, now, run.ProductCode,
			run.InternalID, run.RunVersion, run.SettingsVersion, run.MaxBudgetFen,
			run.AutoPush,
		).Scan(&nextSettingsVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			// The order transaction already owns wallet/order state. Attach it to
			// the historical run, but never publish that run into newer settings.
			return tx.Commit(ctx)
		}
		if err != nil {
			return err
		}
		if err := updateAutoReplenishRunSettingsVersion(ctx, tx, run, nextSettingsVersion); err != nil {
			return err
		}
		return tx.Commit(ctx)

	case "waiting_inventory":
		order, err := repository.PickupOrder(ctx, run.Principal, run.PickupOrderID)
		if err != nil {
			return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(err, "读取自动订单失败"), now)
		}
		if order.State == "completed" || order.State == "cancelled" {
			run, err = repository.completeAutoReplenishProcurement(ctx, run, order)
			if err != nil {
				return err
			}
		}
		if order.State == "cancelled" && (!run.AutoPush || order.DeliveredQuantity < 1) {
			return repository.finishAutoReplenishRun(ctx, run, "cancelled", "订单保留期已结束，锁款已释放", now)
		}
		waitFor := pickupFulfillmentScanInterval
		if autoReplenishShouldEnterPush(order, run.AutoPush) {
			pending, pendingErr := repository.countUnpushedDeliveredForAutoReplenishTargets(ctx, run.Principal, run.PickupOrderID)
			if pendingErr != nil {
				return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(pendingErr, "统计未推送交付失败"), now)
			}
			if pending > 0 {
				if enqueueErr := repository.enqueueAutoReplenishPushJobs(ctx, run.Principal, run.PickupOrderID, now); enqueueErr != nil {
					if errors.Is(enqueueErr, ErrPickupPushDisabled) || errors.Is(enqueueErr, ErrHubNotFound) || errors.Is(enqueueErr, ErrCustomerHub) || errors.Is(enqueueErr, ErrCustomerHubAuth) {
						return repository.blockAutoReplenishHub(ctx, run, redactedAutoReplenishError(enqueueErr, "Hub 推送被阻止"), now)
					}
					return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(enqueueErr, "Hub 推送入队失败"), now)
				}
				command, err := repository.database.pool.Exec(ctx, `
					UPDATE customer_auto_replenish_runs
					SET state='pushing', next_attempt_at=$2, last_error='', updated_at=$2,
					    delivered_quantity=GREATEST(delivered_quantity, $4)
					WHERE id=$1 AND run_version=$3`,
					run.InternalID, now, run.RunVersion, order.DeliveredQuantity)
				return requireAutoReplenishRunLease(command, err)
			}
			// A cancelled partial order can arrive here after its delivered wave was
			// already pushed. Procurement and schedule accounting were closed above;
			// leaving it in waiting_inventory would retain a 15-second retry forever.
			if finish, finishState := autoReplenishAfterPushOutcome(order); finish {
				message := ""
				if order.State == "cancelled" {
					message = "order reservation ended after all delivered seats were pushed"
				}
				return repository.finishAutoReplenishRun(ctx, run, finishState, message, now)
			}
			// All currently delivered seats are already pushed; wait for the next
			// inventory wave instead of busy-looping PushPickupOrderToHub.
			// Use a longer cadence than fulfillment scan so attempt_count does not
			// climb every 2s while outstanding production is still open.
			waitFor = 15 * time.Second
		}
		if order.State == "completed" && !run.AutoPush {
			return repository.finishAutoReplenishRun(ctx, run, "failed", "自动推送未启用", now)
		}
		if order.State == "completed" && run.AutoPush {
			// Completed with nothing left to push (or push already caught up).
			return repository.finishAutoReplenishRun(ctx, run, "succeeded", "", now)
		}
		command, err := repository.database.pool.Exec(ctx, `
			UPDATE customer_auto_replenish_runs
			SET state='waiting_inventory', next_attempt_at=$2, updated_at=$3,
			    delivered_quantity=GREATEST(delivered_quantity, $5)
			WHERE id=$1 AND run_version=$4`,
			run.InternalID, now.Add(waitFor), now, run.RunVersion, order.DeliveredQuantity)
		return requireAutoReplenishRunLease(command, err)

	case "pushing", "retryable", "blocked_hub":
		// Catch up / finish without re-entering a heavy Push when every delivered
		// seat already has a succeeded import. Otherwise a slow Push + worker
		// context deadline leaves the run stuck in pushing forever (retry cannot
		// persist on a cancelled ctx), and retryable/blocked_hub previously
		// fell through as a no-op.
		order, orderErr := repository.PickupOrder(ctx, run.Principal, run.PickupOrderID)
		if orderErr != nil {
			return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(orderErr, "读取自动订单失败"), now)
		}
		if order.State == "completed" || order.State == "cancelled" {
			run, orderErr = repository.completeAutoReplenishProcurement(ctx, run, order)
			if orderErr != nil {
				return orderErr
			}
		}
		if run.AutoPush {
			pending, pendingErr := repository.countUnpushedDeliveredForAutoReplenishTargets(ctx, run.Principal, run.PickupOrderID)
			if pendingErr != nil {
				return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(pendingErr, "统计未推送交付失败"), now)
			}
			if pending == 0 {
				// Import already finished (dedicated worker or same-round drain).
				// Reuse the post-push refresh so procurement/hook/attempt reset stay aligned.
				return repository.continueAutoReplenishAfterPartialPush(ctx, run, now)
			}
		}
		err := repository.enqueueAutoReplenishPushJobs(ctx, run.Principal, run.PickupOrderID, now)
		if err != nil {
			if errors.Is(err, ErrPickupPushDisabled) || errors.Is(err, ErrHubNotFound) || errors.Is(err, ErrCustomerHub) || errors.Is(err, ErrCustomerHubAuth) {
				return repository.blockAutoReplenishHub(ctx, run, redactedAutoReplenishError(err, "Hub 推送被阻止"), now)
			}
			if isStaleAutoReplenishPushArtifactError(err) {
				if finish, finishState := autoReplenishAfterPushOutcome(order); finish {
					return repository.finishAutoReplenishRun(ctx, run, finishState, "", now)
				}
			}
			return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(err, "Hub 推送入队失败"), now)
		}
		pending, pendingErr := repository.countUnpushedDeliveredForAutoReplenishTargets(ctx, run.Principal, run.PickupOrderID)
		if pendingErr != nil {
			return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(pendingErr, "统计未推送交付失败"), now)
		}
		if pending == 0 {
			return repository.continueAutoReplenishAfterPartialPush(ctx, run, now)
		}
		command, err := repository.database.pool.Exec(ctx, `
			UPDATE customer_auto_replenish_runs
			SET state='pushing', next_attempt_at=$2, last_error='', updated_at=$3,
			    delivered_quantity=GREATEST(delivered_quantity, $5)
			WHERE id=$1 AND run_version=$4`,
			run.InternalID, now.Add(15*time.Second), now, run.RunVersion, order.DeliveredQuantity)
		return requireAutoReplenishRunLease(command, err)
	}
	return nil
}

func (repository *CustomerRepository) continueAutoReplenishAfterPartialPush(ctx context.Context, run CustomerAutoReplenishRun, now time.Time) error {
	if hook := autoReplenishBeforePartialPushRefreshTestHook; hook != nil {
		hook(run)
	}
	order, orderErr := repository.PickupOrder(ctx, run.Principal, run.PickupOrderID)
	if orderErr != nil {
		return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(orderErr, "推送后读取订单失败"), now)
	}
	if order.State == "completed" || order.State == "cancelled" {
		run, orderErr = repository.completeAutoReplenishProcurement(ctx, run, order)
		if orderErr != nil {
			return orderErr
		}
	}
	if finish, finishState := autoReplenishAfterPushOutcome(order); finish {
		message := ""
		if finishState == "cancelled" {
			message = "订单保留期已结束，已推送已交付部分"
		}
		return repository.finishAutoReplenishRun(ctx, run, finishState, message, now)
	}
	// Partial wave pushed: keep waiting for more inventory (有多少推多少).
	// Reset attempt_count so leftover seats do not inherit exponential backoff
	// from earlier retryable classifications.
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	currentSettings, err := repository.autoReplenishRunConfigCurrent(ctx, tx, run)
	if err != nil {
		return err
	}
	command, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET state='waiting_inventory', next_attempt_at=$2, last_error='',
		    attempt_count=0, updated_at=$3,
		    delivered_quantity=GREATEST(delivered_quantity, $5)
		WHERE id=$1 AND run_version=$4`,
		run.InternalID, now.Add(pickupFulfillmentScanInterval), now, run.RunVersion,
		order.DeliveredQuantity)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	if !currentSettings {
		return tx.Commit(ctx)
	}
	var nextSettingsVersion int64
	err = tx.QueryRow(ctx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state='delivering', last_trigger_reason='partial_hub_push',
		    last_error='', updated_at=$2, version=version+1
		WHERE organization_id=$1 AND version=$3
		  AND last_order_public_id=$4
		RETURNING version`, run.Principal.OrganizationID, now,
		autoReplenishRunSettingsVersion(run), run.PickupOrderID,
	).Scan(&nextSettingsVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	if err := updateAutoReplenishRunSettingsVersion(ctx, tx, run, nextSettingsVersion); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// autoReplenishLiveDeliveredQuantity is the customer-facing in-flight count.
// Procurement accounting still freezes delivered_quantity at close; until then
// the pickup order is the live source and a stored 0 must not hide it.
func autoReplenishLiveDeliveredQuantity(runDelivered, orderDelivered int) int {
	if orderDelivered > runDelivered {
		return orderDelivered
	}
	return runDelivered
}

// autoReplenishShouldEnterPush reports whether delivered seats should be pushed
// now (including partial waves) instead of waiting for full order completion.
// Callers must also check countUnpushedDeliveredForHub so already-pushed waves
// do not re-enter pushing in a tight loop.
func autoReplenishShouldEnterPush(order CustomerPickupOrder, autoPush bool) bool {
	if !autoPush || order.DeliveredQuantity < 1 {
		return false
	}
	switch order.State {
	case "completed", "partial", "cancelled":
		return true
	default:
		return false
	}
}

func (repository *CustomerRepository) countUnpushedDeliveredForAutoReplenishTargets(ctx context.Context, principal CustomerPrincipal, orderPublicID string) (int, error) {
	targets, err := repository.autoReplenishHubTargets(ctx, principal)
	if err != nil {
		return 0, err
	}
	if len(targets) == 0 {
		return 0, ErrHubNotFound
	}
	pending := 0
	for _, target := range targets {
		count, err := repository.countUnpushedDeliveredForHub(ctx, principal, orderPublicID, target.PublicID)
		if err != nil {
			return 0, err
		}
		pending += count
	}
	return pending, nil
}

func (repository *CustomerRepository) enqueueAutoReplenishPushJobs(
	ctx context.Context,
	principal CustomerPrincipal,
	orderPublicID string,
	now time.Time,
) error {
	targets, err := repository.autoReplenishHubTargets(ctx, principal)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return ErrHubNotFound
	}
	return enqueueAutoReplenishTargets(
		targets,
		func(target autoReplenishHubTarget) (int, error) {
			return repository.countUnpushedDeliveredForHub(ctx, principal, orderPublicID, target.PublicID)
		},
		func(target autoReplenishHubTarget) error {
			_, err := repository.EnqueuePickupPushJob(ctx, principal, orderPublicID, target.PublicID, "auto_replenish", now)
			return err
		},
	)
}

// enqueueAutoReplenishTargets always visits every selected Hub. Jobs are
// independently idempotent on (pickup_order_id, hub_id), so one bad target
// cannot prevent later targets from receiving the same purchased batch.
func enqueueAutoReplenishTargets(
	targets []autoReplenishHubTarget,
	countPending func(autoReplenishHubTarget) (int, error),
	enqueue func(autoReplenishHubTarget) error,
) error {
	var targetErrors []error
	for _, target := range targets {
		pending, err := countPending(target)
		if err != nil {
			targetErrors = append(targetErrors, fmt.Errorf("count pending for Hub %s: %w", target.PublicID, err))
			continue
		}
		if pending == 0 {
			continue
		}
		if err := enqueue(target); err != nil {
			targetErrors = append(targetErrors, fmt.Errorf("enqueue push for Hub %s: %w", target.PublicID, err))
		}
	}
	return errors.Join(targetErrors...)
}

// countUnpushedDeliveredForHub counts delivered seats on the pickup order that
// do not yet have a succeeded or cancelled hub import for the configured hub.
// Cancelled covers collapsed-WS skips so AR does not latch one_active_org_uq.
func (repository *CustomerRepository) countUnpushedDeliveredForHub(ctx context.Context, principal CustomerPrincipal, orderPublicID, hubPublicID string) (int, error) {
	orderPublicID = strings.TrimSpace(orderPublicID)
	hubPublicID = strings.TrimSpace(hubPublicID)
	if orderPublicID == "" || hubPublicID == "" {
		return 0, errors.New("pickup order and hub are required")
	}
	var pending int
	err := repository.database.pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM customer_pickup_orders pickup
		JOIN supply_delivery_batches batch ON batch.commerce_order_id = pickup.id
		JOIN supply_delivery_items item ON item.batch_id = batch.id AND item.state = 'delivered'
		JOIN customer_hub_connections hub
		  ON hub.organization_id = pickup.organization_id AND hub.public_id = $3
		WHERE pickup.organization_id = $1
		  AND pickup.public_id = $2
		  AND NOT EXISTS (
			SELECT 1 FROM supply_adapter_operations operation
			WHERE operation.hub_id = hub.id
			  AND operation.delivery_item_id = item.id
			  AND operation.operation = 'import'
			  AND operation.state IN ('succeeded', 'cancelled')
		  )`,
		principal.OrganizationID, orderPublicID, hubPublicID).Scan(&pending)
	if err != nil {
		return 0, err
	}
	return pending, nil
}

func (repository *CustomerRepository) countAutoReplenishPushBacklog(
	ctx context.Context,
	organizationID, hubPublicID string,
) (int, error) {
	var pending int
	err := repository.database.pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM customer_pickup_orders pickup
		JOIN supply_delivery_batches batch ON batch.commerce_order_id=pickup.id
		JOIN supply_delivery_items item
		  ON item.batch_id=batch.id AND item.state='delivered'
		JOIN supply_units unit ON unit.id=item.supply_unit_id
		JOIN customer_auto_replenish_runs run
		  ON run.pickup_order_public_id=pickup.public_id
		JOIN customer_hub_connections hub
		  ON hub.organization_id=pickup.organization_id
		 AND hub.public_id=$2
		WHERE pickup.organization_id=$1
		  AND pickup.source=$3
		  AND run.completed_at IS NULL
		  AND COALESCE(item.expires_at_snapshot, unit.expires_at) > clock_timestamp()
		  AND NOT EXISTS (
		    SELECT 1
		    FROM supply_adapter_operations operation
		    WHERE operation.hub_id=hub.id
		      AND operation.delivery_item_id=item.id
		      AND operation.operation='import'
		      AND operation.state IN ('succeeded', 'cancelled')
		  )`,
		organizationID, hubPublicID, pickupSourceAutoReplenish,
	).Scan(&pending)
	if err != nil {
		return 0, err
	}
	return pending, nil
}

func (repository *CustomerRepository) countCancelledDeliveredForHub(
	ctx context.Context,
	tx pgx.Tx,
	organizationID, orderPublicID, hubPublicID string,
) (int, error) {
	var cancelled int
	err := tx.QueryRow(ctx, `
		SELECT count(DISTINCT item.id)::int
		FROM customer_pickup_orders pickup
		JOIN supply_delivery_batches batch ON batch.commerce_order_id=pickup.id
		JOIN supply_delivery_items item
		  ON item.batch_id=batch.id AND item.state='delivered'
		JOIN customer_hub_connections hub
		  ON hub.organization_id=pickup.organization_id AND hub.public_id=$3
		JOIN supply_adapter_operations operation
		  ON operation.hub_id=hub.id
		 AND operation.delivery_item_id=item.id
		 AND operation.operation='import'
		 AND operation.state='cancelled'
		WHERE pickup.organization_id=$1
		  AND pickup.public_id=$2`,
		organizationID, orderPublicID, hubPublicID,
	).Scan(&cancelled)
	if err != nil {
		return 0, err
	}
	return cancelled, nil
}

func (repository *CustomerRepository) completeAutoReplenishProcurement(
	ctx context.Context,
	run CustomerAutoReplenishRun,
	order CustomerPickupOrder,
) (CustomerAutoReplenishRun, error) {
	if run.ProcurementCompletedAt != nil {
		return run, nil
	}
	if order.State != "completed" && order.State != "cancelled" {
		return run, nil
	}
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	tx, err := repository.database.pool.BeginTx(persistCtx, pgx.TxOptions{})
	if err != nil {
		return run, err
	}
	defer func() { _ = tx.Rollback(persistCtx) }()
	var currentVersion, settingsVersion int64
	if err := tx.QueryRow(persistCtx, `
		SELECT run_version, settings_version
		FROM customer_auto_replenish_runs
		WHERE id=$1
		FOR UPDATE`, run.InternalID).Scan(&currentVersion, &settingsVersion); err != nil {
		return run, err
	}
	// Adopt the locked generation so deadline release does not depend on a
	// push worker's stale run_version. The procurement_completed_at CAS below
	// still makes completion exactly-once.
	run.RunVersion = currentVersion
	run.SettingsVersion = settingsVersion
	currentSettings, err := repository.autoReplenishRunConfigCurrent(persistCtx, tx, run)
	if err != nil {
		return run, err
	}
	delivered := min(max(order.DeliveredQuantity, 0), run.RequestedQuantity)
	scheduleDelivered := delivered
	if run.ScheduleCycleStartedAt != nil && delivered > 0 {
		cancelled, err := repository.countCancelledDeliveredForHub(
			persistCtx, tx, run.Principal.OrganizationID, order.PublicID, run.HubID,
		)
		if err != nil {
			return run, err
		}
		scheduleDelivered = max(delivered-cancelled, 0)
	}
	scheduleDebit := 0
	if run.ScheduleCycleStartedAt != nil && scheduleDelivered > 0 {
		err = tx.QueryRow(persistCtx, `
			SELECT LEAST(settings.schedule_remaining_quantity, $6)::int
			FROM customer_auto_replenish_settings settings
			JOIN customer_auto_replenish_runs source_run
			  ON source_run.organization_id=settings.organization_id
			 AND source_run.id=$4
			WHERE settings.organization_id=$1
			  AND settings.replenish_on_schedule
			  AND settings.product_code=$2
			  AND settings.hub_connection_id=source_run.hub_connection_id
			  AND settings.schedule_cycle_started_at IS NOT DISTINCT FROM $3
			  AND settings.schedule_remaining_quantity > 0
			  AND source_run.pickup_order_public_id=$5
			  AND source_run.product_code=$2
			  AND source_run.schedule_cycle_started_at IS NOT DISTINCT FROM $3
			  AND source_run.run_version=$7
			FOR UPDATE OF settings, source_run`,
			run.Principal.OrganizationID, run.ProductCode, run.ScheduleCycleStartedAt,
			run.InternalID, order.PublicID, scheduleDelivered, run.RunVersion,
		).Scan(&scheduleDebit)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return run, err
		}
		if errors.Is(err, pgx.ErrNoRows) {
			scheduleDebit = 0
		}
	}

	var completedAt time.Time
	settingsAdvanced := false
	command, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET procurement_completed_at=clock_timestamp(),
		    delivered_quantity=$2,
		    schedule_debit_quantity=$4,
		    schedule_restored_quantity=0,
		    updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$3
		  AND procurement_completed_at IS NULL`,
		run.InternalID, delivered, run.RunVersion, scheduleDebit,
	)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return run, err
	}
	if err := tx.QueryRow(persistCtx, `
		SELECT procurement_completed_at
		FROM customer_auto_replenish_runs
		WHERE id=$1`, run.InternalID).Scan(&completedAt); err != nil {
		return run, err
	}

	if currentSettings && run.ScheduleCycleStartedAt != nil {
		var nextSettingsVersion int64
		err = tx.QueryRow(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET schedule_remaining_quantity=GREATEST(schedule_remaining_quantity-$3, 0),
			    policy_state=CASE
			      WHEN schedule_remaining_quantity > $3 THEN 'monitoring'
			      ELSE 'cooldown'
			    END,
			    last_trigger_reason=CASE
			      WHEN schedule_remaining_quantity > $3 THEN 'schedule_catchup_pending'
			      ELSE 'schedule_cycle_fulfilled'
			    END,
			    last_error='',
			    last_execution_at=statement_timestamp(),
			    next_evaluation_at=CASE
			      WHEN schedule_remaining_quantity > $3
			        THEN statement_timestamp()+make_interval(secs => GREATEST(poll_interval_seconds, 5))
			      ELSE COALESCE(next_schedule_at,
			        statement_timestamp()+make_interval(secs => GREATEST(poll_interval_seconds, 5)))
			    END,
			    updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1
			  AND last_order_public_id=$2
			  AND schedule_cycle_started_at IS NOT DISTINCT FROM $4
			  AND version=$5
			RETURNING version`,
			run.Principal.OrganizationID, order.PublicID, scheduleDebit,
			run.ScheduleCycleStartedAt, autoReplenishRunSettingsVersion(run),
		).Scan(&nextSettingsVersion)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return run, err
		}
		if err == nil {
			if err := updateAutoReplenishRunSettingsVersion(persistCtx, tx, run, nextSettingsVersion); err != nil {
				return run, err
			}
			settingsAdvanced = true
		}
	} else if run.ScheduleCycleStartedAt != nil && scheduleDebit > 0 {
		// A customer may edit budget, polling or watermark fields after this
		// schedule run has already created its order. That advances settings.version
		// without replacing the active schedule cycle. Account the delivered seats
		// against that same cycle, but do not publish the historical run's policy
		// state, trigger or errors into the customer's newer settings generation.
		// The locked run row and procurement_completed_at transition above make this
		// cycle CAS exactly once for this order.
		if _, err := tx.Exec(persistCtx, `
			UPDATE customer_auto_replenish_settings AS settings
			SET schedule_remaining_quantity=GREATEST(settings.schedule_remaining_quantity-$4, 0),
			    updated_at=clock_timestamp(), version=settings.version+1
			FROM customer_auto_replenish_runs AS source_run
			WHERE source_run.id=$1
			  AND source_run.organization_id=$2
			  AND source_run.pickup_order_public_id=$3
			  AND source_run.run_version=$6
			  AND source_run.procurement_completed_at IS NOT NULL
			  AND source_run.schedule_cycle_started_at IS NOT DISTINCT FROM $5
			  AND settings.organization_id=source_run.organization_id
			  AND settings.product_code=source_run.product_code
			  AND settings.hub_connection_id=source_run.hub_connection_id
			  AND settings.schedule_cycle_started_at IS NOT DISTINCT FROM source_run.schedule_cycle_started_at
			  AND settings.schedule_remaining_quantity > 0`,
			run.InternalID, run.Principal.OrganizationID, order.PublicID,
			scheduleDebit, run.ScheduleCycleStartedAt, run.RunVersion,
		); err != nil {
			return run, err
		}
	} else if currentSettings {
		var nextSettingsVersion int64
		err = tx.QueryRow(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET policy_state='cooldown',
			    last_trigger_reason='procurement_completed',
			    last_error='',
			    last_execution_at=statement_timestamp(),
			    next_evaluation_at=statement_timestamp()+make_interval(mins => cooldown_minutes),
			    updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1
			  AND last_order_public_id=$2
			  AND version=$3
			RETURNING version`,
			run.Principal.OrganizationID, order.PublicID,
			autoReplenishRunSettingsVersion(run),
		).Scan(&nextSettingsVersion)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return run, err
		}
		if err == nil {
			if err := updateAutoReplenishRunSettingsVersion(persistCtx, tx, run, nextSettingsVersion); err != nil {
				return run, err
			}
			settingsAdvanced = true
		}
	}
	if err := tx.Commit(persistCtx); err != nil {
		return run, err
	}
	run.ProcurementCompletedAt = &completedAt
	run.DeliveredQuantity = delivered
	run.ScheduleDebitQuantity = scheduleDebit
	run.ScheduleRestoredQuantity = 0
	if settingsAdvanced {
		run.SettingsVersion++
	}
	return run, nil
}

func isStaleAutoReplenishPushArtifactError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(err.Error()))
	if message == "" {
		return false
	}
	if strings.Contains(message, "delivery item") && strings.Contains(message, "expired") {
		return true
	}
	if strings.Contains(message, "is expired") && strings.Contains(message, "delivery") {
		return true
	}
	return false
}

// autoReplenishAfterPushOutcome decides whether a successful hub push ends the
// run. Partial orders keep the run open so later waves can push asynchronously.
func autoReplenishAfterPushOutcome(order CustomerPickupOrder) (finish bool, finishState string) {
	switch order.State {
	case "completed":
		return true, "succeeded"
	case "cancelled":
		// Remainder released; delivered seats were already pushed.
		return true, "succeeded"
	default:
		return false, ""
	}
}

func (repository *CustomerRepository) ensureAutoReplenishRunLease(ctx context.Context, run CustomerAutoReplenishRun) error {
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()+$4::interval,
		    updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$2 AND state=$3
		  AND next_attempt_at > clock_timestamp()`,
		run.InternalID, run.RunVersion, run.State, autoReplenishWorkerLease().String())
	return requireAutoReplenishRunLease(command, err)
}

func autoReplenishPersistContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// Worker advance may already be cancelled (context deadline) when we still
	// must persist retryable/finish transitions so the run does not stick in
	// pushing with a dead lease.
	if ctx == nil || ctx.Err() != nil {
		return context.WithTimeout(context.Background(), 15*time.Second)
	}
	return context.WithTimeout(ctx, 15*time.Second)
}

func (repository *CustomerRepository) deferAutoReplenishOrderingRun(
	ctx context.Context,
	run CustomerAutoReplenishRun,
	policyState, trigger, message string,
	delay time.Duration,
) error {
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	if delay > 0 && delay < 5*time.Second {
		delay = 5 * time.Second
	}
	if hook := autoReplenishBeforeOrderingDeferTestHook; hook != nil {
		hook(run)
	}
	tx, err := repository.database.pool.BeginTx(persistCtx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(persistCtx) }()
	current, err := repository.autoReplenishRunConfigCurrent(persistCtx, tx, run)
	if err != nil {
		return err
	}
	if !current {
		if err := closeStaleUnstartedAutoReplenishRun(persistCtx, tx, run, "auto-replenish settings generation changed"); err != nil {
			return err
		}
		return tx.Commit(persistCtx)
	}
	if policyState == "blocked_balance" {
		var balance, held int64
		if err := tx.QueryRow(persistCtx, `
			SELECT wallet.posted_balance_fen
			FROM customer_wallets wallet
			WHERE wallet.organization_id=$1
			FOR SHARE`,
			run.Principal.OrganizationID,
		).Scan(&balance); err != nil {
			return err
		}
		if err := tx.QueryRow(persistCtx, `
			SELECT COALESCE(SUM(original_fen-captured_fen-released_fen), 0)
			FROM customer_wallet_holds hold
			JOIN customer_wallets wallet ON wallet.id=hold.wallet_id
			WHERE wallet.organization_id=$1
			  AND hold.state IN ('held','uncertain')
			  AND hold.expires_at > clock_timestamp()`,
			run.Principal.OrganizationID,
		).Scan(&held); err != nil {
			return err
		}
		if balance-held >= run.QuotedTotalFen {
			delay = 0
		}
	}
	command, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET state=$5,
		    next_attempt_at=clock_timestamp()+$2::interval,
		    last_error=$3,
		    updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$4
		  AND pickup_order_public_id IS NULL
		  AND procurement_completed_at IS NULL`,
		run.InternalID, delay.String(), message, run.RunVersion, policyState,
	)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	var nextSettingsVersion int64
	err = tx.QueryRow(persistCtx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state=$2,
		    last_trigger_reason=$3,
		    last_error=$4,
		    next_evaluation_at=clock_timestamp()+$5::interval,
		    updated_at=clock_timestamp(),
		    version=version+1
		WHERE organization_id=$1 AND version=$6
		RETURNING version`,
		run.Principal.OrganizationID, policyState, trigger, message, delay.String(),
		autoReplenishRunSettingsVersion(run),
	).Scan(&nextSettingsVersion)
	if err != nil {
		return err
	}
	if err := updateAutoReplenishRunSettingsVersion(persistCtx, tx, run, nextSettingsVersion); err != nil {
		return err
	}
	return tx.Commit(persistCtx)
}

func autoReplenishRunSettingsVersion(run CustomerAutoReplenishRun) int64 {
	return run.SettingsVersion
}

func updateAutoReplenishRunSettingsVersion(
	ctx context.Context,
	tx pgx.Tx,
	run CustomerAutoReplenishRun,
	settingsVersion int64,
) error {
	command, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET settings_version=$2, updated_at=clock_timestamp()
		WHERE id=$1 AND organization_id=$5 AND run_version=$3
		  AND settings_version=$4`,
		run.InternalID, settingsVersion, run.RunVersion,
		autoReplenishRunSettingsVersion(run), run.Principal.OrganizationID,
	)
	return requireAutoReplenishRunLease(command, err)
}

func (repository *CustomerRepository) autoReplenishRunConfigCurrent(
	ctx context.Context,
	tx pgx.Tx,
	run CustomerAutoReplenishRun,
) (bool, error) {
	var current bool
	err := tx.QueryRow(ctx, `
		SELECT settings.version=$5
		       AND settings.enabled=TRUE
		       AND settings.execution_mode='live'
		       AND settings.product_code=$2
		       AND settings.hub_connection_id=run.hub_connection_id
		       AND settings.auto_push_enabled=$3
		       AND settings.max_budget_fen=$4
		       AND settings.sub2_proxy_id IS NOT DISTINCT FROM run.sub2_proxy_id
		       AND EXISTS (
		         SELECT 1
		         FROM customer_hub_connections hub
		         WHERE hub.id=settings.hub_connection_id
		           AND hub.organization_id=settings.organization_id
		           AND hub.live_push_enabled=TRUE
		       )
		       AND run.run_version=$7
		FROM customer_auto_replenish_settings settings
		JOIN customer_auto_replenish_runs run
		  ON run.organization_id=settings.organization_id AND run.id=$6
		WHERE settings.organization_id=$1
		FOR UPDATE OF run, settings`,
		run.Principal.OrganizationID, run.ProductCode, run.AutoPush,
		run.MaxBudgetFen, autoReplenishRunSettingsVersion(run), run.InternalID, run.RunVersion,
	).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return current, err
}

// updateDetachedAutoReplenishSettings publishes a post-procurement Hub push
// result only while the customer settings still describe the exact generation
// that created the run. Saving, disabling or switching product/Hub must not let
// a historical detached push overwrite the customer's newer policy state.
//
// A successful settings CAS advances the run's settings_version in the same
// transaction. A CAS miss is expected configuration drift: callers still
// persist the historical run transition, but leave current settings untouched.
func (repository *CustomerRepository) updateDetachedAutoReplenishSettings(
	ctx context.Context,
	tx pgx.Tx,
	run CustomerAutoReplenishRun,
	trigger, message string,
	expedite bool,
) (bool, error) {
	var nextSettingsVersion int64
	err := tx.QueryRow(ctx, `
		UPDATE customer_auto_replenish_settings
		SET last_trigger_reason=CASE
		      WHEN $8::text <> '' THEN $8
		      ELSE last_trigger_reason
		    END,
		    last_error=$9,
		    next_evaluation_at=CASE
		      WHEN $10::boolean THEN LEAST(
		        COALESCE(next_evaluation_at, clock_timestamp()),
		        clock_timestamp()+make_interval(secs => GREATEST(poll_interval_seconds, 5))
		      )
		      ELSE next_evaluation_at
		    END,
		    updated_at=clock_timestamp(),
		    version=version+1
		WHERE organization_id=$1
		  AND version=$6
		  AND enabled=TRUE
		  AND execution_mode='live'
		  AND product_code=$2
		  AND hub_connection_id=(
		    SELECT hub.id
		    FROM customer_hub_connections hub
		    WHERE hub.organization_id=$1
		      AND hub.public_id=$3
		      AND hub.live_push_enabled=TRUE
		  )
		  AND auto_push_enabled=$4
		  AND max_budget_fen=$5
		  AND sub2_proxy_id IS NOT DISTINCT FROM $11
		  AND last_order_public_id=$7
		RETURNING version`,
		run.Principal.OrganizationID, run.ProductCode, run.HubID,
		run.AutoPush, run.MaxBudgetFen, autoReplenishRunSettingsVersion(run),
		run.PickupOrderID, trigger, message, expedite, run.Sub2ProxyID,
	).Scan(&nextSettingsVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := updateAutoReplenishRunSettingsVersion(ctx, tx, run, nextSettingsVersion); err != nil {
		return false, err
	}
	return true, nil
}

func closeStaleUnstartedAutoReplenishRun(
	ctx context.Context,
	tx pgx.Tx,
	run CustomerAutoReplenishRun,
	message string,
) error {
	command, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET state='cancelled', next_attempt_at=NULL, last_error=$2,
		    completed_at=clock_timestamp(), procurement_completed_at=clock_timestamp(),
		    delivered_quantity=0, updated_at=clock_timestamp(),
		    run_version=run_version+1
		WHERE id=$1 AND organization_id=$4 AND run_version=$3
		  AND pickup_order_public_id IS NULL
		  AND procurement_completed_at IS NULL
		  AND completed_at IS NULL`,
		run.InternalID, message, run.RunVersion, run.Principal.OrganizationID)
	return requireAutoReplenishRunLease(command, err)
}

// cancelUnstartedAutoReplenishRun terminates a stale procurement run without
// rewriting customer_auto_replenish_settings. The settings row may already
// contain a newer customer choice (for example disabled, another Hub, or a new
// product), so publishing a legacy blocked/cooldown state here would clobber it.
func (repository *CustomerRepository) cancelUnstartedAutoReplenishRun(
	ctx context.Context,
	run CustomerAutoReplenishRun,
	message string,
) error {
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	command, err := repository.database.pool.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET state='cancelled', next_attempt_at=NULL, last_error=$2,
		    completed_at=clock_timestamp(), procurement_completed_at=clock_timestamp(),
		    delivered_quantity=0, updated_at=clock_timestamp(),
		    run_version=run_version+1
		WHERE id=$1 AND organization_id=$4 AND run_version=$3
		  AND state='ordering'
		  AND pickup_order_public_id IS NULL
		  AND procurement_completed_at IS NULL
		  AND completed_at IS NULL`,
		run.InternalID, message, run.RunVersion, run.Principal.OrganizationID,
	)
	return requireAutoReplenishRunLease(command, err)
}

// blockAutoReplenishBudget closes an unstarted procurement generation and
// releases the one-active-procurement slot. Settings are updated only while
// they still describe the generation that produced this run, so a customer
// edit racing the worker is never overwritten by stale budget state.
func (repository *CustomerRepository) blockAutoReplenishBudget(
	ctx context.Context,
	run CustomerAutoReplenishRun,
	message string,
) error {
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	tx, err := repository.database.pool.BeginTx(persistCtx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(persistCtx) }()
	current, err := repository.autoReplenishRunConfigCurrent(persistCtx, tx, run)
	if err != nil {
		return err
	}
	if !current {
		if err := closeStaleUnstartedAutoReplenishRun(persistCtx, tx, run, "auto-replenish settings generation changed"); err != nil {
			return err
		}
		return tx.Commit(persistCtx)
	}
	command, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET state='blocked_budget', next_attempt_at=NULL, last_error=$2,
		    completed_at=clock_timestamp(), procurement_completed_at=clock_timestamp(),
		    delivered_quantity=0, updated_at=clock_timestamp()
		WHERE id=$1 AND organization_id=$4 AND run_version=$3
		  AND state='ordering'
		  AND pickup_order_public_id IS NULL
		  AND procurement_completed_at IS NULL
		  AND completed_at IS NULL`,
		run.InternalID, message, run.RunVersion, run.Principal.OrganizationID,
	)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	var nextSettingsVersion int64
	err = tx.QueryRow(persistCtx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state='blocked_budget',
		    last_trigger_reason='run_blocked_budget',
		    last_error=$6,
		    next_evaluation_at=clock_timestamp()+make_interval(secs => GREATEST(poll_interval_seconds, 5)),
		    updated_at=clock_timestamp(), version=version+1
		WHERE organization_id=$1
		  AND enabled=TRUE
		  AND execution_mode='live'
		  AND product_code=$2
		  AND hub_connection_id=(
		    SELECT hub.id FROM customer_hub_connections hub WHERE hub.public_id=$3
		  )
		  AND auto_push_enabled=$4
		  AND version=$5
		  AND EXISTS (
		    SELECT 1 FROM customer_hub_connections hub
		    WHERE hub.id=customer_auto_replenish_settings.hub_connection_id
		      AND hub.organization_id=customer_auto_replenish_settings.organization_id
		      AND hub.live_push_enabled=TRUE
		  )
		RETURNING version`,
		run.Principal.OrganizationID, run.ProductCode, run.HubID, run.AutoPush,
		run.SettingsVersion, message,
	).Scan(&nextSettingsVersion)
	if err != nil {
		return err
	}
	if err := updateAutoReplenishRunSettingsVersion(persistCtx, tx, run, nextSettingsVersion); err != nil {
		return err
	}
	return tx.Commit(persistCtx)
}

func (repository *CustomerRepository) retryAutoReplenishRun(ctx context.Context, run CustomerAutoReplenishRun, message string, now time.Time) error {
	_ = now
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	delay := autoReplenishRetryBase * time.Duration(1<<min(max(run.AttemptCount-1, 0), 5))
	tx, err := repository.database.pool.BeginTx(persistCtx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(persistCtx) }()
	if run.ProcurementCompletedAt == nil {
		current, err := repository.autoReplenishRunConfigCurrent(persistCtx, tx, run)
		if err != nil {
			return err
		}
		if !current {
			if run.PickupOrderID == "" {
				if err := closeStaleUnstartedAutoReplenishRun(persistCtx, tx, run, "auto-replenish settings generation changed"); err != nil {
					return err
				}
				return tx.Commit(persistCtx)
			}
			// Procurement already exists and owns wallet/order state. Keep its run
			// retryable, but never publish legacy status into newer settings.
			command, err := tx.Exec(persistCtx, `
				UPDATE customer_auto_replenish_runs
				SET state='retryable', next_attempt_at=clock_timestamp()+$2::interval,
				    last_error=$3, updated_at=clock_timestamp()
				WHERE id=$1 AND run_version=$4`,
				run.InternalID, delay.String(), message, run.RunVersion)
			if err := requireAutoReplenishRunLease(command, err); err != nil {
				return err
			}
			return tx.Commit(persistCtx)
		}
	}
	command, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET state='retryable', next_attempt_at=clock_timestamp()+$2::interval,
		    last_error=$3, updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$4`,
		run.InternalID, delay.String(), message, run.RunVersion)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	if run.ProcurementCompletedAt != nil {
		if _, err := repository.updateDetachedAutoReplenishSettings(
			persistCtx, tx, run, "detached_push_retry", message, true,
		); err != nil {
			return err
		}
	} else {
		var nextSettingsVersion int64
		err = tx.QueryRow(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET policy_state='delivering', last_trigger_reason='retry_scheduled',
			    last_error=$2, updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1 AND version=$3
			RETURNING version`, run.Principal.OrganizationID,
			message, autoReplenishRunSettingsVersion(run)).Scan(&nextSettingsVersion)
		if err != nil {
			return err
		}
		if err := updateAutoReplenishRunSettingsVersion(persistCtx, tx, run, nextSettingsVersion); err != nil {
			return err
		}
	}
	return tx.Commit(persistCtx)
}

func (repository *CustomerRepository) blockAutoReplenishHub(ctx context.Context, run CustomerAutoReplenishRun, message string, now time.Time) error {
	_ = now
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	tx, err := repository.database.pool.BeginTx(persistCtx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(persistCtx) }()
	if run.ProcurementCompletedAt == nil {
		current, err := repository.autoReplenishRunConfigCurrent(persistCtx, tx, run)
		if err != nil {
			return err
		}
		if !current {
			if run.PickupOrderID == "" {
				if err := closeStaleUnstartedAutoReplenishRun(persistCtx, tx, run, "auto-replenish settings generation changed"); err != nil {
					return err
				}
				return tx.Commit(persistCtx)
			}
			command, err := tx.Exec(persistCtx, `
				UPDATE customer_auto_replenish_runs
				SET state='blocked_hub', next_attempt_at=clock_timestamp()+interval '1 minute',
				    last_error=$2, updated_at=clock_timestamp()
				WHERE id=$1 AND run_version=$3`, run.InternalID, message, run.RunVersion)
			if err := requireAutoReplenishRunLease(command, err); err != nil {
				return err
			}
			return tx.Commit(persistCtx)
		}
	}
	command, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET state='blocked_hub', next_attempt_at=clock_timestamp()+interval '1 minute',
		    last_error=$2, updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$3`,
		run.InternalID, message, run.RunVersion)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	if run.ProcurementCompletedAt != nil {
		if _, err := repository.updateDetachedAutoReplenishSettings(
			persistCtx, tx, run, "detached_push_blocked", message, true,
		); err != nil {
			return err
		}
	}
	return tx.Commit(persistCtx)
}

func (repository *CustomerRepository) finishAutoReplenishRun(ctx context.Context, run CustomerAutoReplenishRun, state, message string, now time.Time) error {
	_ = now
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	policyState := "cooldown"
	trigger := "run_" + state
	switch state {
	case "blocked_balance":
		policyState = "blocked_balance"
	case "blocked_budget":
		policyState = "blocked_budget"
	case "blocked_inventory", "cancelled":
		policyState = "blocked_inventory"
	case "blocked_hub":
		policyState = "blocked_hub"
	case "failed":
		policyState = "cooldown"
	case "uncertain":
		// Legacy terminal path: completed_at is set; do not enter manual_review latch.
		policyState = "cooldown"
	}
	tx, err := repository.database.pool.BeginTx(persistCtx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(persistCtx) }()
	currentSettings := true
	if run.ProcurementCompletedAt == nil {
		currentSettings, err = repository.autoReplenishRunConfigCurrent(persistCtx, tx, run)
		if err != nil {
			return err
		}
		if !currentSettings && run.PickupOrderID == "" {
			if err := closeStaleUnstartedAutoReplenishRun(persistCtx, tx, run, "auto-replenish settings generation changed"); err != nil {
				return err
			}
			return tx.Commit(persistCtx)
		}
	}
	command, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET state=$2, next_attempt_at=NULL, last_error=$3,
		    completed_at=CASE
		      WHEN $2 = 'blocked_hub' AND procurement_completed_at IS NOT NULL THEN NULL
		      ELSE clock_timestamp()
		    END,
		    procurement_completed_at=CASE
		      WHEN procurement_completed_at IS NULL AND pickup_order_public_id IS NULL
		        THEN clock_timestamp()
		      ELSE procurement_completed_at
		    END,
		    delivered_quantity=CASE
		      WHEN procurement_completed_at IS NULL AND pickup_order_public_id IS NULL THEN 0
		      ELSE delivered_quantity
		    END,
		    updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$4`,
		run.InternalID, state, message, run.RunVersion)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	if run.ProcurementCompletedAt != nil {
		if state == "succeeded" {
			if _, err := repository.updateDetachedAutoReplenishSettings(
				persistCtx, tx, run, "", "", false,
			); err != nil {
				return err
			}
		}
		return tx.Commit(persistCtx)
	}
	// Runs that fail before procurement closes still use the legacy retry/cooloff
	// policy. Closed procurement returns above: its fixed schedule/catch-up timing
	// was already persisted independently from the Hub push outcome.
	if !currentSettings {
		// An attached order may outlive the settings generation that created it.
		// Finish the historical run, but leave the customer's newer policy intact.
		return tx.Commit(persistCtx)
	}
	manualReview := false
	var nextSettingsVersion int64
	err = tx.QueryRow(persistCtx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state=$2, last_trigger_reason=$3, last_error=$4,
		    last_execution_at=CASE WHEN $5 THEN statement_timestamp() ELSE last_execution_at END,
		    next_evaluation_at=CASE
		      WHEN $5 THEN statement_timestamp() + make_interval(mins => cooldown_minutes)
		      WHEN $6 THEN clock_timestamp() + interval '15 minutes'
		      ELSE clock_timestamp() + make_interval(secs => GREATEST(poll_interval_seconds, 5))
		    END,
		    updated_at=clock_timestamp(), version=version+1
		WHERE organization_id=$1 AND version=$7
		RETURNING version`,
		run.Principal.OrganizationID, policyState, trigger, message, state == "succeeded", manualReview,
		autoReplenishRunSettingsVersion(run)).Scan(&nextSettingsVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(persistCtx)
	}
	if err != nil {
		return err
	}
	if err := updateAutoReplenishRunSettingsVersion(persistCtx, tx, run, nextSettingsVersion); err != nil {
		return err
	}
	return tx.Commit(persistCtx)
}

func (repository *CustomerRepository) setAutoReplenishPolicyStatus(ctx context.Context, policy liveAutoReplenishPolicy, state, reason, message string, available *int, now time.Time) {
	hubLivePushEnabled := true
	repository.setAutoReplenishPolicyStatusForHubLiveState(
		ctx, policy, state, reason, message, available, now, &hubLivePushEnabled,
	)
}

// setAutoReplenishPolicyStatusForHubLiveState preserves the settings-generation
// and Hub-identity fences while allowing a status whose cause is an observed
// disabled Hub (false), or a global/policy gate independent of that Hub switch
// (nil), to be persisted. A stale worker still cannot update a newer settings
// generation or a policy pointing at a different Hub.
func (repository *CustomerRepository) setAutoReplenishPolicyStatusForHubLiveState(ctx context.Context, policy liveAutoReplenishPolicy, state, reason, message string, available *int, now time.Time, expectedHubLivePush *bool) {
	_, _ = repository.database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state=$2, last_trigger_reason=$3, last_error=$4,
		    last_hub_available=COALESCE($5,last_hub_available), updated_at=$6,
		    version=version+1
		WHERE organization_id=$1
		  AND version=$7
		  AND enabled=TRUE
		  AND execution_mode='live'
		  AND product_code=$8
		  AND hub_connection_id=$9
		  AND auto_push_enabled=$10
		  AND max_budget_fen=$11
		  AND sub2_proxy_id IS NOT DISTINCT FROM $12
		  AND EXISTS (
		    SELECT 1
		    FROM customer_hub_connections hub
		    WHERE hub.id=customer_auto_replenish_settings.hub_connection_id
		      AND hub.organization_id=customer_auto_replenish_settings.organization_id
		      AND ($13::boolean IS NULL OR hub.live_push_enabled=$13)
		  )`,
		policy.Principal.OrganizationID, state, reason, message, available, now,
		policy.SettingsVersion, policy.ProductCode, policy.HubInternalID,
		policy.AutoPush, policy.MaxBudgetFen, policy.Sub2ProxyID, expectedHubLivePush)
}

func hubRunningLeaseTimeout() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_HUB_RUNNING_TIMEOUT", 10*time.Minute),
		30*time.Second,
		30*time.Minute,
	)
}

func (repository *CustomerRepository) sweepStaleHubImportOperations(ctx context.Context, now time.Time) (int64, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, nil
	}
	timeout := hubRunningLeaseTimeout()
	redacted, _ := json.Marshal(map[string]string{"reason": "running_lease_sweeper"})
	secs := int(timeout.Seconds())
	if secs < 1 {
		secs = 1
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE supply_adapter_operations
		SET state='retryable',
		    result_redacted=$1::jsonb,
		    updated_at=$2::timestamptz
		WHERE state='running'
		  AND operation='import'
		  AND updated_at < $2::timestamptz - ($3::int * interval '1 second')
		  AND COALESCE(result_redacted->>'reason', '') NOT LIKE 'ws_killed:%'`,
		redacted, now.UTC(), secs)
	if err != nil {
		return 0, fmt.Errorf("sweep stale hub import operations: %w", err)
	}
	return command.RowsAffected(), nil
}

func (repository *CustomerRepository) healStaleAutoReplenishPushing(ctx context.Context, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil
	}
	lease := autoReplenishWorkerLease()
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp(),
		    last_error='pushing lease expired',
		    updated_at=clock_timestamp(),
		    run_version=run_version+1
		WHERE state='pushing'
		  AND completed_at IS NULL
		  AND updated_at < $1::timestamptz - $2::interval
		  AND (next_attempt_at IS NULL OR next_attempt_at > $1::timestamptz)
		  AND NOT EXISTS (
			SELECT 1
			FROM customer_pickup_push_jobs job
			JOIN customer_pickup_orders pickup ON pickup.id = job.pickup_order_id
			WHERE pickup.public_id = customer_auto_replenish_runs.pickup_order_public_id
			  AND job.hub_id = customer_auto_replenish_runs.hub_connection_id
			  AND job.state IN ('queued', 'running')
		  )`,
		now.UTC(), lease.String())
	if err != nil {
		return fmt.Errorf("heal stale auto-replenish pushing: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) healStaleAutoReplenishManualReview(ctx context.Context, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings settings
		SET policy_state='monitoring',
		    last_trigger_reason='manual_review_timeout_heal',
		    last_error='',
		    next_evaluation_at=$1::timestamptz,
		    updated_at=$1::timestamptz,
		    version=version+1
		WHERE settings.policy_state='manual_review'
		  AND settings.updated_at < $1::timestamptz - interval '15 minutes'
		  AND NOT EXISTS (
			SELECT 1 FROM customer_auto_replenish_runs active_run
			WHERE active_run.organization_id = settings.organization_id
			  AND active_run.completed_at IS NULL
		  )`, now.UTC())
	if err != nil {
		return fmt.Errorf("heal stale auto-replenish manual_review: %w", err)
	}
	return nil
}

func redactedAutoReplenishError(err error, fallback string) string {
	message := fallback
	if err != nil {
		message = strings.TrimSpace(err.Error())
	}
	if len(message) > 240 {
		message = message[:240]
	}
	return message
}

func (repository *CustomerRepository) ListAutoReplenishRuns(ctx context.Context, principal CustomerPrincipal, limit int) ([]CustomerAutoReplenishRun, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return nil, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT run.public_id, hub.public_id, run.product_code, run.trigger_reason,
		       run.hub_available_before, run.requested_quantity, run.quoted_total_fen,
		       run.max_budget_fen, run.auto_push_enabled, run.sub2_proxy_id, COALESCE(run.pickup_order_public_id, ''), run.state,
		       run.attempt_count, run.next_attempt_at, run.last_error,
		       run.created_at, run.updated_at, run.completed_at,
		       run.procurement_completed_at,
		       GREATEST(run.delivered_quantity, COALESCE(pickup.delivered_quantity, 0)),
		       run.schedule_cycle_started_at,
		       run.schedule_debit_quantity, run.schedule_restored_quantity
		FROM customer_auto_replenish_runs run
		JOIN customer_hub_connections hub ON hub.id = run.hub_connection_id
		LEFT JOIN customer_pickup_orders pickup
		  ON pickup.public_id = run.pickup_order_public_id
		 AND pickup.organization_id = run.organization_id
		WHERE run.organization_id=$1
		ORDER BY run.created_at DESC
		LIMIT $2`, principal.OrganizationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]CustomerAutoReplenishRun, 0, limit)
	for rows.Next() {
		var item CustomerAutoReplenishRun
		if err := rows.Scan(&item.PublicID, &item.HubID, &item.ProductCode,
			&item.TriggerReason, &item.HubAvailable, &item.RequestedQuantity,
			&item.QuotedTotalFen, &item.MaxBudgetFen, &item.AutoPush, &item.Sub2ProxyID, &item.PickupOrderID,
			&item.State, &item.AttemptCount, &item.NextAttemptAt, &item.LastError,
			&item.CreatedAt, &item.UpdatedAt, &item.CompletedAt,
			&item.ProcurementCompletedAt, &item.DeliveredQuantity, &item.ScheduleCycleStartedAt,
			&item.ScheduleDebitQuantity, &item.ScheduleRestoredQuantity); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
