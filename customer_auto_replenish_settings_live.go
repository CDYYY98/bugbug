package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type autoReplenishHubTarget struct {
	InternalID string
	PublicID   string
}

type autoReplenishHubTargetQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func (repository *CustomerRepository) autoReplenishHubTargets(ctx context.Context, principal CustomerPrincipal) ([]autoReplenishHubTarget, error) {
	return loadAutoReplenishHubTargets(ctx, repository.database.pool, principal.OrganizationID)
}

func loadAutoReplenishHubTargets(ctx context.Context, store autoReplenishHubTargetQuerier, organizationID string) ([]autoReplenishHubTarget, error) {
	rows, err := store.Query(ctx, `
		SELECT id::text, public_id
		FROM customer_hub_connections
		WHERE organization_id=$1 AND live_push_enabled=TRUE
		ORDER BY created_at, id`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list auto-replenish Hub targets: %w", err)
	}
	defer rows.Close()
	targets := make([]autoReplenishHubTarget, 0, 2)
	for rows.Next() {
		var target autoReplenishHubTarget
		if err := rows.Scan(&target.InternalID, &target.PublicID); err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

func applyAutoReplenishHubTargets(settings *CustomerAutoReplenishSettings, targets []autoReplenishHubTarget) *autoReplenishHubTarget {
	settings.TargetHubIDs = make([]string, 0, len(targets))
	var primary *autoReplenishHubTarget
	for index := range targets {
		target := &targets[index]
		settings.TargetHubIDs = append(settings.TargetHubIDs, target.PublicID)
		if target.PublicID == settings.HubID {
			primary = target
		}
	}
	if primary == nil && len(targets) > 0 {
		primary = &targets[0]
	}
	settings.HubID = ""
	if primary != nil {
		settings.HubID = primary.PublicID
	}
	return primary
}

func (repository *CustomerRepository) AutoReplenishSettings(ctx context.Context, principal CustomerPrincipal, now time.Time) (CustomerAutoReplenishSettings, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerAutoReplenishSettings{}, errors.New("customer repository is not initialized")
	}
	settings := defaultCustomerAutoReplenishSettings(now)
	err := repository.database.pool.QueryRow(ctx, `
		SELECT settings.enabled, settings.product_code, settings.low_watermark, settings.replenish_limit,
		       settings.replenish_minimum, settings.projected_interruption_enabled,
		       settings.interruption_lead_minutes, settings.utilization_trigger_enabled,
		       settings.utilization_threshold_percent,
		       settings.replenish_on_eta, settings.forecast_lead_minutes,
		       settings.replenish_on_schedule, settings.schedule_interval_minutes,
		       settings.schedule_quantity, settings.poll_interval_seconds,
		       settings.policy_state, settings.last_trigger_reason, settings.last_evaluated_at,
		       settings.updated_at, settings.execution_mode, COALESCE(hub.public_id, ''),
		       settings.auto_push_enabled, settings.target_watermark, settings.cooldown_minutes,
		       settings.max_budget_fen, settings.last_hub_available,
		       COALESCE(settings.last_order_public_id, ''), settings.last_execution_at,
		       settings.next_evaluation_at, settings.last_error,
		       COALESCE(settings.prefer_fresh_queue, TRUE), COALESCE(settings.fresh_window_minutes, 20),
		       COALESCE(settings.auto_repush_on_credential_update, TRUE),
		       COALESCE(settings.delete_cpa_on_ttl, TRUE),
		       COALESCE(settings.delete_cpa_ws_on_402, TRUE),
		       settings.next_schedule_at, settings.schedule_cycle_started_at,
		       COALESCE(settings.schedule_remaining_quantity, 0),
		       COALESCE(settings.sub2_proxy_mode, 'none'), settings.sub2_proxy_id,
		       COALESCE(settings.sub2_proxy_name, ''), COALESCE(settings.sub2_proxy_fingerprint, '')
		FROM customer_auto_replenish_settings settings
		LEFT JOIN customer_hub_connections hub ON hub.id = settings.hub_connection_id
		WHERE settings.organization_id = $1`, principal.OrganizationID).Scan(
		&settings.Enabled, &settings.ProductCode, &settings.LowWatermark, &settings.ReplenishLimit,
		&settings.ReplenishMinimum, &settings.ProjectedInterruptionEnabled,
		&settings.InterruptionLeadMinutes, &settings.UtilizationTriggerEnabled,
		&settings.UtilizationThresholdPercent,
		&settings.ReplenishOnETA, &settings.ForecastLeadMinutes,
		&settings.ReplenishOnSchedule, &settings.ScheduleIntervalMinutes,
		&settings.ScheduleQuantity, &settings.PollIntervalSeconds,
		&settings.PolicyState, &settings.LastTriggerReason, &settings.LastEvaluatedAt,
		&settings.UpdatedAt, &settings.ExecutionMode, &settings.HubID,
		&settings.LivePush, &settings.TargetWatermark, &settings.CooldownMinutes,
		&settings.MaxBudgetFen, &settings.LastHubAvailable, &settings.LastOrderID,
		&settings.LastExecutionAt, &settings.NextEvaluationAt, &settings.LastError,
		&settings.PreferFreshQueue, &settings.FreshWindowMinutes,
		&settings.AutoRepushOnCredentialUpdate,
		&settings.DeleteCPAOnTTL, &settings.DeleteCPAWsOn402,
		&settings.NextScheduleAt, &settings.ScheduleCycleStartedAt,
		&settings.ScheduleRemaining, &settings.Sub2ProxyMode, &settings.Sub2ProxyID,
		&settings.Sub2ProxyName, &settings.Sub2ProxyFingerprint,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		targets, targetErr := repository.autoReplenishHubTargets(ctx, principal)
		if targetErr != nil {
			return CustomerAutoReplenishSettings{}, targetErr
		}
		applyAutoReplenishHubTargets(&settings, targets)
		settings.TriggerMode = resolveAutoReplenishTriggerMode(settings)
		settings.ExecutionNote = autoReplenishExecutionNote(settings)
		return settings, nil
	}
	if err != nil {
		return CustomerAutoReplenishSettings{}, fmt.Errorf("load auto replenish settings: %w", err)
	}
	// TriggerMode is not persisted. Clear the legacy default before deriving it
	// from the independent trigger switches loaded above.
	settings.TriggerMode = ""
	targets, err := repository.autoReplenishHubTargets(ctx, principal)
	if err != nil {
		return CustomerAutoReplenishSettings{}, err
	}
	applyAutoReplenishHubTargets(&settings, targets)
	settings.TriggerMode = resolveAutoReplenishTriggerMode(settings)
	settings.Sub2ProxyConfigured = settings.Sub2ProxyID != nil && *settings.Sub2ProxyID > 0
	settings.ExecutionNote = autoReplenishExecutionNote(settings)
	return settings, nil
}

// SaveAutoReplenishSettings serializes the complete read/resolve/write cycle
// per organization. Proxy resolution may call the remote Sub2API management
// API, so the lock must cover that call as well as the final database write.
func (repository *CustomerRepository) SaveAutoReplenishSettings(ctx context.Context, principal CustomerPrincipal, input CustomerAutoReplenishSettings, now time.Time) (CustomerAutoReplenishSettings, error) {
	if strings.TrimSpace(principal.OrganizationID) == "" {
		return repository.saveAutoReplenishSettingsUnlocked(ctx, principal, input, now)
	}
	var saved CustomerAutoReplenishSettings
	err := repository.withAutoReplenishSub2ProxyLock(ctx, principal.OrganizationID, "", func(lockCtx context.Context) error {
		var err error
		saved, err = repository.saveAutoReplenishSettingsUnlocked(lockCtx, principal, input, now)
		return err
	})
	if err != nil {
		return CustomerAutoReplenishSettings{}, err
	}
	return saved, nil
}

func (repository *CustomerRepository) saveAutoReplenishSettingsUnlocked(ctx context.Context, principal CustomerPrincipal, input CustomerAutoReplenishSettings, now time.Time) (CustomerAutoReplenishSettings, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerAutoReplenishSettings{}, errors.New("customer repository is not initialized")
	}
	settings, err := normalizeAutoReplenishSettings(input, now)
	if err != nil {
		return CustomerAutoReplenishSettings{}, err
	}
	if settings.ProductCode != "" {
		var enabled bool
		if err := repository.database.pool.QueryRow(ctx, `SELECT enabled FROM customer_products WHERE code = $1`, settings.ProductCode).Scan(&enabled); err != nil || !enabled {
			return CustomerAutoReplenishSettings{}, ErrCustomerSettings
		}
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerAutoReplenishSettings{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "customer-hub-selection:"+principal.OrganizationID); err != nil {
		return CustomerAutoReplenishSettings{}, fmt.Errorf("lock Hub selection: %w", err)
	}
	targets, err := loadAutoReplenishHubTargets(ctx, tx, principal.OrganizationID)
	if err != nil {
		return CustomerAutoReplenishSettings{}, err
	}
	primary := applyAutoReplenishHubTargets(&settings, targets)
	if settings.Enabled && settings.ExecutionMode == "live" && primary == nil {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	var hubConnectionID *string
	hubType := ""
	if primary != nil {
		hubConnectionID = &primary.InternalID
		if err := tx.QueryRow(ctx, `SELECT hub_type FROM customer_hub_connections WHERE id=$1::uuid`, primary.InternalID).Scan(&hubType); err != nil {
			return CustomerAutoReplenishSettings{}, ErrCustomerSettings
		}
	}
	if settings.Sub2ProxyMode != autoReplenishSub2ProxyNone {
		hubInternalID := ""
		if hubConnectionID != nil {
			hubInternalID = *hubConnectionID
		}
		if err := repository.resolveAutoReplenishSub2Proxy(ctx, principal, &settings, hubInternalID, hubType, nil); err != nil {
			return CustomerAutoReplenishSettings{}, err
		}
	}

	if settings.Enabled {
		settings.PolicyState = "monitoring"
		settings.LastTriggerReason = "settings_saved_" + settings.ExecutionMode
	} else {
		settings.PolicyState = "disabled"
		settings.LastTriggerReason = "disabled_by_customer"
	}
	evaluatedAt := now.UTC()
	settings.LastEvaluatedAt = &evaluatedAt
	settings.UpdatedAt = now.UTC()
	settings.NextEvaluationAt = &evaluatedAt
	var nextScheduleAt *time.Time
	if settings.ReplenishOnSchedule {
		// A newly enabled (or materially changed) schedule starts its first
		// cycle after a complete configured interval. Independent projected or
		// utilization triggers may still fire earlier; only the timed trigger
		// waits for this slot.
		dueAt := evaluatedAt.Add(time.Duration(settings.ScheduleIntervalMinutes) * time.Minute)
		nextScheduleAt = &dueAt
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_auto_replenish_settings(
			organization_id, enabled, product_code, low_watermark, replenish_limit,
			replenish_minimum, projected_interruption_enabled, interruption_lead_minutes,
			utilization_trigger_enabled, utilization_threshold_percent,
			replenish_on_eta, forecast_lead_minutes, replenish_on_schedule,
			schedule_interval_minutes, schedule_quantity, poll_interval_seconds,
			policy_state, last_trigger_reason, last_evaluated_at, updated_at, version,
			execution_mode, hub_connection_id, auto_push_enabled, target_watermark,
			cooldown_minutes, max_budget_fen, next_evaluation_at, last_error,
			prefer_fresh_queue, fresh_window_minutes, auto_repush_on_credential_update,
			delete_cpa_on_ttl, delete_cpa_ws_on_402,
			sub2_proxy_mode, sub2_proxy_id, sub2_proxy_name, sub2_proxy_fingerprint,
			next_schedule_at, schedule_cycle_started_at, schedule_remaining_quantity
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,1,
			$21,$22,$23,$24,$25,$26,$27,'',$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,NULL,0
		)
		ON CONFLICT (organization_id) DO UPDATE SET
			enabled = EXCLUDED.enabled,
			product_code = EXCLUDED.product_code,
			low_watermark = EXCLUDED.low_watermark,
			replenish_limit = EXCLUDED.replenish_limit,
			replenish_minimum = EXCLUDED.replenish_minimum,
			projected_interruption_enabled = EXCLUDED.projected_interruption_enabled,
			interruption_lead_minutes = EXCLUDED.interruption_lead_minutes,
			utilization_trigger_enabled = EXCLUDED.utilization_trigger_enabled,
			utilization_threshold_percent = EXCLUDED.utilization_threshold_percent,
			replenish_on_eta = EXCLUDED.replenish_on_eta,
			forecast_lead_minutes = EXCLUDED.forecast_lead_minutes,
			replenish_on_schedule = EXCLUDED.replenish_on_schedule,
			schedule_interval_minutes = EXCLUDED.schedule_interval_minutes,
			schedule_quantity = EXCLUDED.schedule_quantity,
			poll_interval_seconds = EXCLUDED.poll_interval_seconds,
			policy_state = EXCLUDED.policy_state,
			last_trigger_reason = EXCLUDED.last_trigger_reason,
			last_evaluated_at = EXCLUDED.last_evaluated_at,
			execution_mode = EXCLUDED.execution_mode,
			hub_connection_id = EXCLUDED.hub_connection_id,
			auto_push_enabled = EXCLUDED.auto_push_enabled,
			target_watermark = EXCLUDED.target_watermark,
			cooldown_minutes = EXCLUDED.cooldown_minutes,
			max_budget_fen = EXCLUDED.max_budget_fen,
			next_evaluation_at = EXCLUDED.next_evaluation_at,
			last_error = '',
			prefer_fresh_queue = EXCLUDED.prefer_fresh_queue,
			fresh_window_minutes = EXCLUDED.fresh_window_minutes,
			auto_repush_on_credential_update = EXCLUDED.auto_repush_on_credential_update,
			delete_cpa_on_ttl = EXCLUDED.delete_cpa_on_ttl,
			delete_cpa_ws_on_402 = EXCLUDED.delete_cpa_ws_on_402,
			sub2_proxy_mode = EXCLUDED.sub2_proxy_mode,
			sub2_proxy_id = EXCLUDED.sub2_proxy_id,
			sub2_proxy_name = EXCLUDED.sub2_proxy_name,
			sub2_proxy_fingerprint = EXCLUDED.sub2_proxy_fingerprint,
			next_schedule_at = CASE
			  WHEN customer_auto_replenish_settings.enabled IS DISTINCT FROM EXCLUDED.enabled
			    OR customer_auto_replenish_settings.product_code IS DISTINCT FROM EXCLUDED.product_code
			    OR customer_auto_replenish_settings.hub_connection_id IS DISTINCT FROM EXCLUDED.hub_connection_id
			    OR customer_auto_replenish_settings.replenish_on_schedule IS DISTINCT FROM EXCLUDED.replenish_on_schedule
			    OR customer_auto_replenish_settings.schedule_interval_minutes IS DISTINCT FROM EXCLUDED.schedule_interval_minutes
			    OR customer_auto_replenish_settings.schedule_quantity IS DISTINCT FROM EXCLUDED.schedule_quantity
			  THEN EXCLUDED.next_schedule_at
			  ELSE customer_auto_replenish_settings.next_schedule_at
			END,
			schedule_cycle_started_at = CASE
			  WHEN customer_auto_replenish_settings.enabled IS DISTINCT FROM EXCLUDED.enabled
			    OR customer_auto_replenish_settings.product_code IS DISTINCT FROM EXCLUDED.product_code
			    OR customer_auto_replenish_settings.hub_connection_id IS DISTINCT FROM EXCLUDED.hub_connection_id
			    OR customer_auto_replenish_settings.replenish_on_schedule IS DISTINCT FROM EXCLUDED.replenish_on_schedule
			    OR customer_auto_replenish_settings.schedule_interval_minutes IS DISTINCT FROM EXCLUDED.schedule_interval_minutes
			    OR customer_auto_replenish_settings.schedule_quantity IS DISTINCT FROM EXCLUDED.schedule_quantity
			  THEN NULL
			  ELSE customer_auto_replenish_settings.schedule_cycle_started_at
			END,
			schedule_remaining_quantity = CASE
			  WHEN customer_auto_replenish_settings.enabled IS DISTINCT FROM EXCLUDED.enabled
			    OR customer_auto_replenish_settings.product_code IS DISTINCT FROM EXCLUDED.product_code
			    OR customer_auto_replenish_settings.hub_connection_id IS DISTINCT FROM EXCLUDED.hub_connection_id
			    OR customer_auto_replenish_settings.replenish_on_schedule IS DISTINCT FROM EXCLUDED.replenish_on_schedule
			    OR customer_auto_replenish_settings.schedule_interval_minutes IS DISTINCT FROM EXCLUDED.schedule_interval_minutes
			    OR customer_auto_replenish_settings.schedule_quantity IS DISTINCT FROM EXCLUDED.schedule_quantity
			  THEN 0
			  ELSE customer_auto_replenish_settings.schedule_remaining_quantity
			END,
			updated_at = EXCLUDED.updated_at,
			version = customer_auto_replenish_settings.version + 1`,
		principal.OrganizationID, settings.Enabled, settings.ProductCode,
		settings.LowWatermark, settings.ReplenishLimit,
		settings.ReplenishMinimum, settings.ProjectedInterruptionEnabled,
		settings.InterruptionLeadMinutes, settings.UtilizationTriggerEnabled,
		settings.UtilizationThresholdPercent,
		settings.ReplenishOnETA, settings.ForecastLeadMinutes,
		settings.ReplenishOnSchedule, settings.ScheduleIntervalMinutes,
		settings.ScheduleQuantity, settings.PollIntervalSeconds,
		settings.PolicyState, settings.LastTriggerReason,
		settings.LastEvaluatedAt, settings.UpdatedAt,
		settings.ExecutionMode, hubConnectionID, settings.LivePush,
		settings.TargetWatermark, settings.CooldownMinutes,
		settings.MaxBudgetFen, settings.NextEvaluationAt,
		settings.PreferFreshQueue, settings.FreshWindowMinutes,
		settings.AutoRepushOnCredentialUpdate,
		settings.DeleteCPAOnTTL, settings.DeleteCPAWsOn402,
		settings.Sub2ProxyMode, settings.Sub2ProxyID,
		settings.Sub2ProxyName, settings.Sub2ProxyFingerprint,
		nextScheduleAt,
	); err != nil {
		return CustomerAutoReplenishSettings{}, fmt.Errorf("save auto replenish settings: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerAutoReplenishSettings{}, err
	}
	return repository.AutoReplenishSettings(ctx, principal, now)
}

func (repository *CustomerRepository) updateAutoReplenishSettings(
	ctx context.Context,
	principal CustomerPrincipal,
	now time.Time,
	patch func(*CustomerAutoReplenishSettings) error,
) (CustomerAutoReplenishSettings, error) {
	if patch == nil {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	var saved CustomerAutoReplenishSettings
	err := repository.withAutoReplenishSub2ProxyLock(ctx, principal.OrganizationID, "", func(lockCtx context.Context) error {
		current, err := repository.AutoReplenishSettings(lockCtx, principal, now)
		if err != nil {
			return err
		}
		if err := patch(&current); err != nil {
			return err
		}
		saved, err = repository.saveAutoReplenishSettingsUnlocked(lockCtx, principal, current, now)
		return err
	})
	if err != nil {
		return CustomerAutoReplenishSettings{}, err
	}
	return saved, nil
}

func normalizeAutoReplenishSettings(input CustomerAutoReplenishSettings, now time.Time) (CustomerAutoReplenishSettings, error) {
	settings := defaultCustomerAutoReplenishSettings(now)
	settings.Enabled = input.Enabled
	settings.ProductCode = strings.ToLower(strings.TrimSpace(input.ProductCode))
	settings.LowWatermark = input.LowWatermark
	settings.ReplenishLimit = input.ReplenishLimit
	settings.ReplenishMinimum = input.ReplenishMinimum
	settings.ReplenishOnETA = input.ReplenishOnETA
	settings.ForecastLeadMinutes = input.ForecastLeadMinutes
	settings.ProjectedInterruptionEnabled = input.ProjectedInterruptionEnabled
	settings.InterruptionLeadMinutes = input.InterruptionLeadMinutes
	settings.UtilizationTriggerEnabled = input.UtilizationTriggerEnabled
	settings.UtilizationThresholdPercent = input.UtilizationThresholdPercent
	settings.ReplenishOnSchedule = input.ReplenishOnSchedule
	settings.ScheduleIntervalMinutes = input.ScheduleIntervalMinutes
	settings.ScheduleQuantity = input.ScheduleQuantity
	settings.PollIntervalSeconds = input.PollIntervalSeconds
	settings.ExecutionMode = strings.ToLower(strings.TrimSpace(input.ExecutionMode))
	if settings.ExecutionMode == "" {
		settings.ExecutionMode = "shadow"
	}
	settings.HubID = strings.TrimSpace(input.HubID)
	settings.LivePush = input.LivePush
	settings.TargetWatermark = input.TargetWatermark
	settings.CooldownMinutes = input.CooldownMinutes
	settings.MaxBudgetFen = input.MaxBudgetFen
	settings.PreferFreshQueue = input.PreferFreshQueue
	settings.FreshWindowMinutes = input.FreshWindowMinutes
	settings.AutoRepushOnCredentialUpdate = input.AutoRepushOnCredentialUpdate
	settings.DeleteCPAOnTTL = input.DeleteCPAOnTTL
	settings.DeleteCPAWsOn402 = input.DeleteCPAWsOn402
	settings.Sub2ProxyMode = strings.ToLower(strings.TrimSpace(input.Sub2ProxyMode))
	if settings.Sub2ProxyMode == "" {
		settings.Sub2ProxyMode = autoReplenishSub2ProxyNone
	}
	if input.Sub2ProxyID != nil {
		proxyID := *input.Sub2ProxyID
		settings.Sub2ProxyID = &proxyID
	}
	settings.Sub2ProxyName = strings.TrimSpace(input.Sub2ProxyName)
	settings.Sub2ProxyFingerprint = strings.TrimSpace(input.Sub2ProxyFingerprint)
	settings.Sub2ProxyURL = strings.TrimSpace(input.Sub2ProxyURL)
	if settings.Sub2ProxyMode == autoReplenishSub2ProxyNone {
		settings.Sub2ProxyID = nil
		settings.Sub2ProxyName = ""
		settings.Sub2ProxyFingerprint = ""
		settings.Sub2ProxyURL = ""
	}
	legacyTriggerMode := strings.ToLower(strings.TrimSpace(input.TriggerMode))
	switch legacyTriggerMode {
	case autoReplenishTriggerSchedule, autoReplenishTriggerWatermark, autoReplenishTriggerBoth:
		// A legacy client explicitly selected one of the old exclusive modes.
		// Honor it, while leaving the new independent trigger booleans intact.
		applyAutoReplenishTriggerMode(&settings, legacyTriggerMode)
	default:
		// New clients do not send trigger_mode. Do not manufacture the old
		// schedule default here: that would silently enable a timed trigger
		// when a customer selected only projected interruption or utilization.
		settings.TriggerMode = ""
		settings.TriggerMode = resolveAutoReplenishTriggerMode(settings)
	}
	if settings.FreshWindowMinutes == 0 {
		settings.FreshWindowMinutes = 20
	}
	if settings.ReplenishMinimum == 0 {
		settings.ReplenishMinimum = 1
	}
	if settings.InterruptionLeadMinutes == 0 {
		settings.InterruptionLeadMinutes = 10
	}
	if settings.UtilizationThresholdPercent == 0 {
		settings.UtilizationThresholdPercent = 80
	}
	if settings.TargetWatermark == 0 {
		settings.TargetWatermark = max(settings.LowWatermark+1, 5)
	}
	if settings.CooldownMinutes == 0 {
		settings.CooldownMinutes = 15
	}
	// Schedule mode does not use watermarks; keep a valid stored pair so old
	// readers and later mode switches do not trip hard validation.
	if settings.ReplenishOnSchedule && settings.TargetWatermark <= settings.LowWatermark {
		settings.TargetWatermark = settings.LowWatermark + 1
	}
	if settings.ReplenishOnSchedule && settings.ScheduleQuantity > settings.ReplenishLimit {
		settings.ReplenishLimit = settings.ScheduleQuantity
	}
	// The projected-interruption trigger is not a low-watermark refill. It
	// fires when the selected Hub has no schedulable OAuth at the configured
	// safety horizon, so it does not require a target-watermark relationship.
	watermarkRequired := !settings.ProjectedInterruptionEnabled && settings.ReplenishOnETA
	if settings.LowWatermark < 0 || settings.LowWatermark > 999 ||
		settings.ReplenishLimit < 1 || settings.ReplenishLimit > customerOrderQuantityMax ||
		settings.ReplenishMinimum < 1 || settings.ReplenishMinimum > settings.ReplenishLimit ||
		settings.ForecastLeadMinutes < 1 || settings.ForecastLeadMinutes > 1440 ||
		settings.InterruptionLeadMinutes < 1 || settings.InterruptionLeadMinutes > 1440 ||
		settings.UtilizationThresholdPercent < 1 || settings.UtilizationThresholdPercent > 100 ||
		settings.ScheduleIntervalMinutes < 5 || settings.ScheduleIntervalMinutes > 10080 ||
		settings.ScheduleQuantity < 1 || settings.ScheduleQuantity > customerOrderQuantityMax ||
		(settings.ReplenishOnSchedule && settings.ScheduleQuantity < settings.ReplenishMinimum) ||
		settings.PollIntervalSeconds < 5 || settings.PollIntervalSeconds > 3600 ||
		settings.TargetWatermark < 1 || settings.TargetWatermark > customerWatermarkMax ||
		(watermarkRequired && settings.TargetWatermark <= settings.LowWatermark) ||
		settings.CooldownMinutes < 1 || settings.CooldownMinutes > 10080 ||
		settings.MaxBudgetFen < 0 ||
		settings.FreshWindowMinutes < 1 || settings.FreshWindowMinutes > 60 ||
		(settings.Sub2ProxyMode != autoReplenishSub2ProxyNone &&
			settings.Sub2ProxyMode != autoReplenishSub2ProxyCustom &&
			settings.Sub2ProxyMode != autoReplenishSub2ProxyHub) ||
		(settings.Sub2ProxyID != nil && *settings.Sub2ProxyID <= 0) ||
		(settings.ExecutionMode != "shadow" && settings.ExecutionMode != "live") {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.Enabled && (settings.ProductCode == "" || (!settings.ProjectedInterruptionEnabled && !settings.UtilizationTriggerEnabled && !settings.ReplenishOnETA && !settings.ReplenishOnSchedule)) {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.Enabled && settings.ExecutionMode == "live" {
		if !settings.LivePush || settings.MaxBudgetFen <= 0 {
			return CustomerAutoReplenishSettings{}, ErrCustomerSettings
		}
	}
	settings.ExecutionNote = autoReplenishExecutionNote(settings)
	return settings, nil
}

func autoReplenishExecutionNote(settings CustomerAutoReplenishSettings) string {
	triggerHints := make([]string, 0, 3)
	if settings.ProjectedInterruptionEnabled {
		triggerHints = append(triggerHints, "预计供给中断触发：安全窗口内可调度 OAuth 归零时补货。")
	} else if settings.ReplenishOnETA {
		// Only pre-migration policies use the legacy watermark semantics.
		triggerHints = append(triggerHints, "水位补齐：可用账号跌破触发水位时补到目标水位。")
	}
	if settings.UtilizationTriggerEnabled {
		triggerHints = append(triggerHints, "并发利用率触发：Hub 返回的真实利用率达到阈值时补货。")
	}
	if settings.ReplenishOnSchedule {
		triggerHints = append(triggerHints, "定时触发：从开车时刻起按硬间隔补指定数量；到点释放未完成采购，已交付继续异步推送。")
	}
	if len(triggerHints) == 0 {
		triggerHints = append(triggerHints, "未配置自动补池触发条件。")
	}
	modeHint := strings.Join(triggerHints, " ")
	if settings.ExecutionMode == "live" {
		if settings.AutoRepushOnCredentialUpdate {
			return modeHint + " 实时模式已启用：补池推送后，供货重授权会自动 Apply 最新令牌到已推 Hub 账号（高并发；Test 抽检异步）。"
		}
		return modeHint + " 实时模式已启用：系统会监测已选 Hub，按单次预算锁款下单，库存履约后自动推送到全部已选连接；凭据自动重推已关闭。"
	}
	return modeHint + " 影子模式只评估并记录触发条件，不创建订单、不锁款、不访问外部 Hub。"
}
