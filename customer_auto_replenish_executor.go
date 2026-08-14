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

// EvaluateAutoReplenishPreview is read-only. For live settings it observes
// the selected Hub and computes the next quantity, but never creates a run or
// touches the wallet. This keeps the customer/admin preview endpoint safe.
func (repository *CustomerRepository) EvaluateAutoReplenishPreview(ctx context.Context, principal CustomerPrincipal, now time.Time, client *http.Client) (AutoReplenishEvaluation, error) {
	settings, err := repository.AutoReplenishSettings(ctx, principal, now)
	if err != nil {
		return AutoReplenishEvaluation{}, err
	}
	if settings.ExecutionMode != "live" {
		return repository.EvaluateAutoReplenishShadow(ctx, principal, now)
	}
	result := AutoReplenishEvaluation{
		OrganizationPublicID: principal.OrganizationPublic,
		Enabled:              settings.Enabled,
		ProductCode:          settings.ProductCode,
		LowWatermark:         settings.LowWatermark,
		ExecutionMode:        "live",
		AvailableSource:      "customer_hub",
		EvaluatedAt:          now.UTC(),
	}
	if !settings.Enabled {
		result.Reason = "disabled"
		return result, nil
	}
	if !customerHubLiveAllowed() || !settings.LivePush || settings.HubID == "" {
		result.Reason = "blocked_hub"
		return result, nil
	}
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, settings.HubID)
	if err != nil || !config.LivePushEnabled {
		result.Reason = "blocked_hub"
		return result, nil
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		result.Reason = "blocked_hub"
		return result, nil
	}
	lead := time.Duration(0)
	if settings.ReplenishOnETA {
		lead = time.Duration(settings.ForecastLeadMinutes) * time.Minute
	}
	snapshot, err := adapter.SnapshotCapacity(ctx, now, lead)
	if err != nil {
		result.Reason = "hub_capacity_unavailable"
		return result, nil
	}
	result.Available = snapshot.Available
	pushBacklog, err := repository.countAutoReplenishPushBacklog(
		ctx, principal.OrganizationID, settings.HubID,
	)
	if err != nil {
		result.Reason = "push_backlog_unavailable"
		return result, nil
	}
	result.Available += pushBacklog
	if pushBacklog >= autoReplenishPushBacklogLimit() {
		result.Reason = "push_backlog_limit"
		return result, nil
	}
	scheduleCatchup := settings.ReplenishOnSchedule && settings.ScheduleRemaining > 0
	if !scheduleCatchup && settings.LastExecutionAt != nil && now.Before(settings.LastExecutionAt.Add(time.Duration(settings.CooldownMinutes)*time.Minute)) {
		result.Reason = "cooldown"
		return result, nil
	}
	quantity, reason := calculateAutoReplenishQuantity(settings, result.Available, now)
	result.WouldTrigger = quantity > 0
	result.SuggestedQuantity = quantity
	if quantity == 0 {
		result.Reason = reason
	} else {
		result.Reason = "live_would_create_qty_" + fmt.Sprint(quantity)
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
	PublicID               string     `json:"run_id"`
	OrganizationID         string     `json:"organization_id,omitempty"`
	HubID                  string     `json:"hub_id"`
	ProductCode            string     `json:"product_code"`
	TriggerReason          string     `json:"trigger_reason"`
	HubAvailable           int        `json:"hub_available_before"`
	RequestedQuantity      int        `json:"requested_quantity"`
	QuotedTotalFen         int64      `json:"quoted_total_fen"`
	MaxBudgetFen           int64      `json:"max_budget_fen"`
	PickupOrderID          string     `json:"pickup_order_id,omitempty"`
	State                  string     `json:"state"`
	AttemptCount           int        `json:"attempt_count"`
	NextAttemptAt          *time.Time `json:"next_attempt_at,omitempty"`
	LastError              string     `json:"last_error,omitempty"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
	CompletedAt            *time.Time `json:"completed_at,omitempty"`
	ProcurementCompletedAt *time.Time `json:"procurement_completed_at,omitempty"`
	DeliveredQuantity      int        `json:"delivered_quantity"`
	ScheduleCycleStartedAt *time.Time `json:"schedule_cycle_started_at,omitempty"`

	InternalID      string            `json:"-"`
	SettingsVersion int64             `json:"-"`
	RunVersion      int64             `json:"-"`
	AutoPush        bool              `json:"-"`
	Principal       CustomerPrincipal `json:"-"`
}

type liveAutoReplenishPolicy struct {
	Principal               CustomerPrincipal
	SettingsVersion         int64
	HubInternalID           string
	HubPublicID             string
	ProductCode             string
	LowWatermark            int
	TargetWatermark         int
	ReplenishLimit          int
	ReplenishOnETA          bool
	ForecastLeadMinutes     int
	ReplenishOnSchedule     bool
	ScheduleIntervalMinutes int
	ScheduleQuantity        int
	ScheduleRemaining       int
	NextScheduleAt          *time.Time
	ScheduleCycleStartedAt  *time.Time
	PollIntervalSeconds     int
	CooldownMinutes         int
	MaxBudgetFen            int64
	AutoPush                bool
	LastExecutionAt         *time.Time
}

func calculateAutoReplenishQuantity(settings CustomerAutoReplenishSettings, available int, now time.Time) (int, string) {
	watermarkTrigger := settings.ReplenishOnETA && available <= settings.LowWatermark
	scheduleTrigger := settings.ReplenishOnSchedule &&
		(settings.ScheduleRemaining > 0 || settings.NextScheduleAt == nil || !now.Before(*settings.NextScheduleAt))
	if !watermarkTrigger && !scheduleTrigger {
		return 0, "above_watermark"
	}
	quantity := 0
	reason := "scheduled"
	if scheduleTrigger {
		quantity = settings.ScheduleRemaining
		if quantity < 1 {
			quantity = settings.ScheduleQuantity
		}
	}
	if watermarkTrigger {
		reason = "low_watermark"
		if gap := settings.TargetWatermark - available; gap > quantity {
			quantity = gap
		}
	}
	quantity = min(quantity, settings.ReplenishLimit, customerOrderQuantityMax)
	if quantity < 1 {
		return 0, "no_replenishment_gap"
	}
	return quantity, reason
}

func nextFixedAutoReplenishSchedule(anchor time.Time, intervalMinutes int, now time.Time) time.Time {
	interval := time.Duration(max(intervalMinutes, 1)) * time.Minute
	next := anchor.UTC().Add(interval)
	for !next.After(now.UTC()) {
		next = next.Add(interval)
	}
	return next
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
	policies, err := repository.claimDueAutoReplenishPolicies(ctx, now, limit)
	if err != nil {
		return 0, errors.Join(append(processErrors, err)...)
	}
	progressed := 0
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
		       settings.replenish_on_eta, settings.forecast_lead_minutes, settings.replenish_on_schedule,
		       settings.schedule_interval_minutes, settings.schedule_quantity,
		       settings.schedule_remaining_quantity, settings.next_schedule_at,
		       settings.schedule_cycle_started_at,
		       settings.poll_interval_seconds, settings.cooldown_minutes,
		       settings.max_budget_fen, settings.auto_push_enabled, settings.last_execution_at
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
			&policy.ReplenishOnETA, &policy.ForecastLeadMinutes, &policy.ReplenishOnSchedule,
			&policy.ScheduleIntervalMinutes, &policy.ScheduleQuantity,
			&policy.ScheduleRemaining, &policy.NextScheduleAt,
			&policy.ScheduleCycleStartedAt,
			&policy.PollIntervalSeconds, &policy.CooldownMinutes,
			&policy.MaxBudgetFen, &policy.AutoPush, &policy.LastExecutionAt,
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
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return policies, nil
}

func (repository *CustomerRepository) evaluateLiveAutoReplenishPolicy(ctx context.Context, policy liveAutoReplenishPolicy, now time.Time, client *http.Client) (bool, error) {
	if !policy.AutoPush || !customerHubLiveAllowed() {
		repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "blocked_hub", "live_push_gate_disabled", "全局或策略自动推送开关未启用", nil, now)
		return false, nil
	}
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, policy.Principal, policy.HubPublicID)
	if err != nil || !config.LivePushEnabled {
		repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "blocked_hub", "hub_not_live_enabled", redactedAutoReplenishError(err, "Hub 未启用实时推送"), nil, now)
		return false, nil
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "blocked_hub", "hub_adapter_invalid", redactedAutoReplenishError(err, "Hub 配置不可用"), nil, now)
		return false, nil
	}
	lead := time.Duration(0)
	if policy.ReplenishOnETA {
		lead = time.Duration(policy.ForecastLeadMinutes) * time.Minute
	}
	snapshot, err := adapter.SnapshotCapacity(ctx, now, lead)
	available := 0
	capacityUnavailable := err != nil
	if err != nil {
		// Timed schedule does not need Hub watermark math. A flaky CPA list/total
		// probe must not hard-block buying from a full local shelf.
		if !policy.ReplenishOnSchedule || policy.ReplenishOnETA {
			repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "blocked_hub", "hub_capacity_unavailable", redactedAutoReplenishError(err, "Hub 水位读取失败"), nil, now)
			return false, nil
		}
		snapshot = CustomerHubCapacitySnapshot{
			Available: 0, ObservedAt: now.UTC(), Status: "unavailable",
			Note: redactedAutoReplenishError(err, "Hub 水位读取失败"), Approximate: true,
		}
	} else {
		available = snapshot.Available
	}
	pushBacklog, backlogErr := repository.countAutoReplenishPushBacklog(
		ctx, policy.Principal.OrganizationID, policy.HubPublicID,
	)
	if backlogErr != nil {
		repository.setAutoReplenishPolicyStatus(
			ctx, policy.Principal.OrganizationID, "blocked_hub",
			"push_backlog_unavailable",
			redactedAutoReplenishError(backlogErr, "待推送库存统计失败"),
			&available, now,
		)
		return false, nil
	}
	available += pushBacklog
	if pushBacklog >= autoReplenishPushBacklogLimit() {
		repository.setAutoReplenishPolicyStatus(
			ctx, policy.Principal.OrganizationID, "blocked_hub",
			"push_backlog_limit",
			fmt.Sprintf("待推送账号 %d 个达到安全上限", pushBacklog),
			&available, now,
		)
		return false, nil
	}
	scheduleCatchup := policy.ReplenishOnSchedule && policy.ScheduleRemaining > 0
	if !scheduleCatchup && policy.LastExecutionAt != nil && now.Before(policy.LastExecutionAt.Add(time.Duration(policy.CooldownMinutes)*time.Minute)) {
		repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "cooldown", "cooldown_active", "", &available, now)
		return false, nil
	}
	settings := CustomerAutoReplenishSettings{
		ReplenishOnETA: policy.ReplenishOnETA, ReplenishOnSchedule: policy.ReplenishOnSchedule,
		LowWatermark: policy.LowWatermark, TargetWatermark: policy.TargetWatermark,
		ReplenishLimit: policy.ReplenishLimit, ScheduleIntervalMinutes: policy.ScheduleIntervalMinutes,
		ScheduleQuantity: policy.ScheduleQuantity, ScheduleRemaining: policy.ScheduleRemaining,
		NextScheduleAt: policy.NextScheduleAt, LastExecutionAt: policy.LastExecutionAt,
	}
	quantity, reason := calculateAutoReplenishQuantity(settings, available, now)
	if capacityUnavailable && quantity >= 1 {
		reason = reason + "_capacity_soft"
	}
	if quantity < 1 {
		if snapshot.Approximate {
			reason += "_approximate"
		}
		repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "monitoring", reason, "", &available, now)
		return false, nil
	}
	if snapshot.Approximate {
		reason += "_approximate"
	}
	orgRate := 1.0
	_ = repository.database.pool.QueryRow(ctx, `SELECT COALESCE(rate::float8, 1) FROM customer_organizations WHERE id=$1`, policy.Principal.OrganizationID).Scan(&orgRate)
	if orgRate <= 0 {
		orgRate = 1.0
	}
	quote, err := repository.PickupInventoryEx(ctx, policy.ProductCode, quantity, nil, orgRate, now)
	if err != nil {
		repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "blocked_inventory", "quote_failed", redactedAutoReplenishError(err, "商品报价不可用"), &available, now)
		return false, nil
	}
	if policy.MaxBudgetFen <= 0 || quote.HoldTotalFen > policy.MaxBudgetFen {
		repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "blocked_budget", "budget_exceeded", fmt.Sprintf("单次锁款 %d 分超过预算 %d 分", quote.HoldTotalFen, policy.MaxBudgetFen), &available, now)
		return false, nil
	}
	created, err := repository.insertAutoReplenishRun(ctx, policy, reason, available, quantity, quote.HoldTotalFen, now)
	if err != nil {
		return false, err
	}
	if !created {
		// Do not leave policy stuck on live_evaluating with a silent no-op.
		repository.setAutoReplenishPolicyStatus(ctx, policy.Principal.OrganizationID, "monitoring", "idempotency_conflict", "本轮补池已有运行记录", &available, now)
	}
	return created, nil
}

// autoReplenishIdempotencyDigest dedupes concurrent evaluators and rate-limits
// failed cycles on a cooldown-sized wall bucket. Binding last_execution_at lets a
// succeeded run unlock the next buy (ops/schedule) without waiting for that bucket
// to roll, while unchanged last_execution_at keeps failure spam inside one bucket.
func autoReplenishIdempotencyDigest(organizationID, hubInternalID, productCode string, lastExecutionAt *time.Time, now time.Time, pollIntervalSeconds, cooldownMinutes int) string {
	lastExecUnix := int64(0)
	if lastExecutionAt != nil {
		lastExecUnix = lastExecutionAt.UTC().Unix()
	}
	bucketSeconds := int64(max(cooldownMinutes*60, pollIntervalSeconds, 1))
	rateBucket := now.UTC().Unix() / bucketSeconds
	return sha256Hex([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", organizationID, hubInternalID, productCode, lastExecUnix, rateBucket)))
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
	command, err := tx.Exec(ctx, `
		INSERT INTO customer_auto_replenish_runs(
			id, public_id, organization_id, settings_version, hub_connection_id,
			product_code, trigger_reason, idempotency_key_sha256,
			hub_available_before, requested_quantity, quoted_total_fen,
			max_budget_fen, auto_push_enabled, schedule_cycle_started_at,
			state, next_attempt_at,
			created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,'queued',$15,$15,$15)
		ON CONFLICT DO NOTHING`, id, publicID, policy.Principal.OrganizationID,
		policy.SettingsVersion, policy.HubInternalID, policy.ProductCode, reason,
		digest, available, quantity, quote, policy.MaxBudgetFen, policy.AutoPush,
		scheduleCycleStartedAt, now)
	if err != nil {
		return false, fmt.Errorf("insert auto-replenish run: %w", err)
	}
	if command.RowsAffected() == 0 {
		return false, tx.Commit(ctx)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state='ordering', last_trigger_reason=$2, last_hub_available=$3,
		    next_evaluation_at=$4, last_error='', updated_at=$4,
		    version=version+1
		WHERE organization_id=$1`, policy.Principal.OrganizationID,
		"live_"+reason+"_qty_"+fmt.Sprint(quantity), available, now); err != nil {
		return false, err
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
		       run.max_budget_fen, run.auto_push_enabled,
		       COALESCE(run.pickup_order_public_id, ''), run.state, run.attempt_count,
		       run.run_version, run.next_attempt_at, run.last_error,
		       run.created_at, run.updated_at, run.completed_at,
		       run.procurement_completed_at, run.delivered_quantity,
		       run.schedule_cycle_started_at
		FROM customer_auto_replenish_runs run
		JOIN customer_organizations organization ON organization.id = run.organization_id
		JOIN customer_hub_connections hub ON hub.id = run.hub_connection_id
		JOIN LATERAL (
			SELECT * FROM customer_users
			WHERE organization_id = run.organization_id
			ORDER BY created_at, id LIMIT 1
		) user_account ON TRUE
		WHERE run.state IN ('queued','ordering','waiting_inventory','pushing','retryable','blocked_hub')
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
			&run.AutoPush, &run.PickupOrderID, &run.State, &run.AttemptCount,
			&run.RunVersion, &run.NextAttemptAt, &run.LastError, &run.CreatedAt,
			&run.UpdatedAt, &run.CompletedAt,
			&run.ProcurementCompletedAt, &run.DeliveredQuantity,
			&run.ScheduleCycleStartedAt,
		); err != nil {
			rows.Close()
			return nil, err
		}
		if run.State == "queued" || (run.State == "retryable" && run.PickupOrderID == "") {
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
	if err := repository.ensureAutoReplenishRunLease(ctx, run); err != nil {
		return err
	}
	if err := repository.database.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	switch run.State {
	case "ordering":
		order, err := repository.CreatePickupOrderEx(ctx, run.Principal, CreatePickupOrderInput{
			ProductCode:    run.ProductCode,
			Quantity:       run.RequestedQuantity,
			IdempotencyKey: "auto-replenish:" + run.PublicID,
			Source:         pickupSourceAutoReplenish,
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
			    last_error='', updated_at=$3
			WHERE id=$1 AND run_version=$4`,
			run.InternalID, order.PublicID, now, run.RunVersion)
		if err := requireAutoReplenishRunLease(command, err); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `
			UPDATE customer_auto_replenish_settings
			SET policy_state='delivering', last_order_public_id=$2,
			    last_trigger_reason='order_created', last_error='', updated_at=$3,
			    version=version+1
			WHERE organization_id=$1`, run.Principal.OrganizationID, order.PublicID, now); err != nil {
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
			pending, pendingErr := repository.countUnpushedDeliveredForHub(ctx, run.Principal, run.PickupOrderID, run.HubID)
			if pendingErr != nil {
				return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(pendingErr, "统计未推送交付失败"), now)
			}
			if pending > 0 {
				command, err := repository.database.pool.Exec(ctx, `
					UPDATE customer_auto_replenish_runs
					SET state='pushing', next_attempt_at=$2, last_error='', updated_at=$2
					WHERE id=$1 AND run_version=$3`, run.InternalID, now, run.RunVersion)
				return requireAutoReplenishRunLease(command, err)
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
			SET state='waiting_inventory', next_attempt_at=$2, updated_at=$3
			WHERE id=$1 AND run_version=$4`,
			run.InternalID, now.Add(waitFor), now, run.RunVersion)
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
			pending, pendingErr := repository.countUnpushedDeliveredForHub(ctx, run.Principal, run.PickupOrderID, run.HubID)
			if pendingErr != nil {
				return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(pendingErr, "统计未推送交付失败"), now)
			}
			if pending == 0 {
				if finish, finishState := autoReplenishAfterPushOutcome(order); finish {
					message := ""
					if order.State == "cancelled" {
						message = "订单保留期已结束，已推送已交付部分"
					}
					return repository.finishAutoReplenishRun(ctx, run, finishState, message, now)
				}
				command, err := repository.database.pool.Exec(ctx, `
					UPDATE customer_auto_replenish_runs
					SET state='waiting_inventory', next_attempt_at=$2, last_error='', updated_at=$3
					WHERE id=$1 AND run_version=$4`,
					run.InternalID, now.Add(15*time.Second), now, run.RunVersion)
				return requireAutoReplenishRunLease(command, err)
			}
		}
		// Detach Hub import from the worker tick ctx. A short parent deadline
		// used to cancel every in-flight auth-files POST mid-wave.
		var result CustomerPickupPushResult
		for wave := 0; wave < autoReplenishMaxPushWavesPerClaim; wave++ {
			pushCtx, pushCancel := context.WithTimeout(context.Background(), autoReplenishPushTimeout())
			var err error
			result, err = repository.PushPickupOrderToHub(pushCtx, run.Principal, run.PickupOrderID, run.HubID, now, client)
			pushCancel()
			if err != nil {
				if errors.Is(err, ErrPickupPushDisabled) || errors.Is(err, ErrHubNotFound) || errors.Is(err, ErrCustomerHub) {
					return repository.blockAutoReplenishHub(ctx, run, redactedAutoReplenishError(err, "Hub 推送被阻止"), now)
				}
				// Stale push artifacts on an already-complete order (e.g. "delivery item
				// is expired") must not retry forever and block the next schedule claim.
				// Real hub/auth/network errors still retry even when the shelf order is done.
				if isStaleAutoReplenishPushArtifactError(err) {
					if finish, finishState := autoReplenishAfterPushOutcome(order); finish {
						return repository.finishAutoReplenishRun(ctx, run, finishState, "", now)
					}
				}
				return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(err, "Hub 推送失败"), now)
			}
			keepGoing := result.State == "succeeded" || (result.State == "retryable" && result.Succeeded > 0)
			if !keepGoing {
				break
			}
			pending, pendingErr := repository.countUnpushedDeliveredForHub(ctx, run.Principal, run.PickupOrderID, run.HubID)
			if pendingErr != nil {
				return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(pendingErr, "统计未推送交付失败"), now)
			}
			if pending == 0 {
				break
			}
		}
		switch result.State {
		case "succeeded":
			return repository.continueAutoReplenishAfterPartialPush(ctx, run, now)
		case "uncertain":
			// Residual unverifiable seats must not latch the organization forever.
			// Keep reclaimable so reconcile/retry can clear absences; do not finish
			// as terminal uncertain (B2: no permanent manual_review latch).
			return repository.retryAutoReplenishRun(ctx, run, "Hub 部分结果待核实，将自动重试", now)
		case "retryable":
			if result.Succeeded > 0 {
				return repository.continueAutoReplenishAfterPartialPush(ctx, run, now)
			}
			return repository.retryAutoReplenishRun(ctx, run, "Hub 部分项目可重试", now)
		default:
			// in_progress / not_started / unexpected: short retry, never latch manual_review
			return repository.retryAutoReplenishRun(ctx, run, "Hub 推送尚未完成", now)
		}
	}
	return nil
}

func (repository *CustomerRepository) continueAutoReplenishAfterPartialPush(ctx context.Context, run CustomerAutoReplenishRun, now time.Time) error {
	order, orderErr := repository.PickupOrder(ctx, run.Principal, run.PickupOrderID)
	if orderErr != nil {
		return repository.retryAutoReplenishRun(ctx, run, redactedAutoReplenishError(orderErr, "推送后读取订单失败"), now)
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
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET state='waiting_inventory', next_attempt_at=$2, last_error='',
		    attempt_count=0, updated_at=$3
		WHERE id=$1 AND run_version=$4`,
		run.InternalID, now.Add(pickupFulfillmentScanInterval), now, run.RunVersion)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	_, _ = repository.database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state='delivering', last_trigger_reason='partial_hub_push',
		    last_error='', updated_at=$2, version=version+1
		WHERE organization_id=$1`, run.Principal.OrganizationID, now)
	return nil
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
		  ON hub.id=run.hub_connection_id
		 AND hub.organization_id=pickup.organization_id
		 AND hub.public_id=$2
		WHERE pickup.organization_id=$1
		  AND pickup.source=$3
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
	var currentVersion int64
	if err := tx.QueryRow(persistCtx, `
		SELECT run_version
		FROM customer_auto_replenish_runs
		WHERE id=$1
		FOR UPDATE`, run.InternalID).Scan(&currentVersion); err != nil {
		return run, err
	}
	if currentVersion != run.RunVersion {
		return run, ErrAutoReplenishLeaseLost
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

	var completedAt time.Time
	command, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET procurement_completed_at=clock_timestamp(),
		    delivered_quantity=$2,
		    updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$3
		  AND procurement_completed_at IS NULL`,
		run.InternalID, delivered, run.RunVersion,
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

	if run.ScheduleCycleStartedAt != nil {
		if _, err := tx.Exec(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET schedule_remaining_quantity=GREATEST(schedule_remaining_quantity-$3, 0),
			    schedule_cycle_started_at=CASE
			      WHEN schedule_remaining_quantity > $3
			        THEN schedule_cycle_started_at
			      ELSE NULL
			    END,
			    policy_state=CASE
			      WHEN schedule_remaining_quantity > $3 THEN 'monitoring'
			      ELSE 'cooldown'
			    END,
			    last_trigger_reason=CASE
			      WHEN schedule_remaining_quantity > $3 THEN 'schedule_catchup_pending'
			      ELSE 'schedule_cycle_fulfilled'
			    END,
			    last_error='',
			    last_execution_at=clock_timestamp(),
			    next_evaluation_at=CASE
			      WHEN schedule_remaining_quantity > $3
			        THEN clock_timestamp()+make_interval(secs => GREATEST(poll_interval_seconds, 5))
			      ELSE COALESCE(next_schedule_at,
			        clock_timestamp()+make_interval(secs => GREATEST(poll_interval_seconds, 5)))
			    END,
			    updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1
			  AND last_order_public_id=$2
			  AND schedule_cycle_started_at IS NOT DISTINCT FROM $4`,
			run.Principal.OrganizationID, order.PublicID, scheduleDelivered,
			run.ScheduleCycleStartedAt,
		); err != nil {
			return run, err
		}
	} else {
		if _, err := tx.Exec(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET policy_state='cooldown',
			    last_trigger_reason='procurement_completed',
			    last_error='',
			    last_execution_at=clock_timestamp(),
			    next_evaluation_at=clock_timestamp()+make_interval(mins => cooldown_minutes),
			    updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1
			  AND last_order_public_id=$2`,
			run.Principal.OrganizationID, order.PublicID,
		); err != nil {
			return run, err
		}
	}
	if err := tx.Commit(persistCtx); err != nil {
		return run, err
	}
	run.ProcurementCompletedAt = &completedAt
	run.DeliveredQuantity = delivered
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
	tx, err := repository.database.pool.BeginTx(persistCtx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(persistCtx) }()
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
		SET state='retryable',
		    next_attempt_at=clock_timestamp()+$2::interval,
		    last_error=$3,
		    updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$4
		  AND pickup_order_public_id IS NULL
		  AND procurement_completed_at IS NULL`,
		run.InternalID, delay.String(), message, run.RunVersion,
	)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	if _, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state=$2,
		    last_trigger_reason=$3,
		    last_error=$4,
		    next_evaluation_at=clock_timestamp()+$5::interval,
		    updated_at=clock_timestamp(),
		    version=version+1
		WHERE organization_id=$1`,
		run.Principal.OrganizationID, policyState, trigger, message, delay.String(),
	); err != nil {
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
		if _, err := tx.Exec(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET last_trigger_reason='detached_push_retry',
			    last_error=$3,
			    next_evaluation_at=LEAST(
			      COALESCE(next_evaluation_at, clock_timestamp()),
			      clock_timestamp()+make_interval(secs => GREATEST(poll_interval_seconds, 5))
			    ),
			    updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1
			  AND last_order_public_id=$2`,
			run.Principal.OrganizationID, run.PickupOrderID, message,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET policy_state='delivering', last_trigger_reason='retry_scheduled',
			    last_error=$2, updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1`, run.Principal.OrganizationID, message); err != nil {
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
		if _, err := tx.Exec(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET last_trigger_reason='detached_push_blocked',
			    last_error=$3,
			    next_evaluation_at=LEAST(
			      COALESCE(next_evaluation_at, clock_timestamp()),
			      clock_timestamp()+make_interval(secs => GREATEST(poll_interval_seconds, 5))
			    ),
			    updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1
			  AND last_order_public_id=$2`,
			run.Principal.OrganizationID, run.PickupOrderID, message,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(persistCtx, `
			UPDATE customer_auto_replenish_settings
			SET policy_state='blocked_hub', last_trigger_reason='hub_push_blocked',
			    last_error=$2, updated_at=clock_timestamp(), version=version+1
			WHERE organization_id=$1`, run.Principal.OrganizationID, message); err != nil {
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
		policyState = "manual_review"
	case "uncertain":
		// Legacy terminal path: completed_at is set; do not enter manual_review latch.
		policyState = "cooldown"
	}
	tx, err := repository.database.pool.BeginTx(persistCtx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(persistCtx) }()
	command, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET state=$2, next_attempt_at=NULL, last_error=$3,
		    completed_at=CASE WHEN $2 = 'blocked_hub' THEN NULL ELSE clock_timestamp() END,
		    updated_at=clock_timestamp()
		WHERE id=$1 AND run_version=$4`,
		run.InternalID, state, message, run.RunVersion)
	if err := requireAutoReplenishRunLease(command, err); err != nil {
		return err
	}
	if run.ProcurementCompletedAt != nil {
		if state == "succeeded" {
			if _, err := tx.Exec(persistCtx, `
				UPDATE customer_auto_replenish_settings
				SET last_error='',
				    updated_at=clock_timestamp(), version=version+1
				WHERE organization_id=$1
				  AND last_order_public_id=$2`,
				run.Principal.OrganizationID, run.PickupOrderID,
			); err != nil {
				return err
			}
		}
		return tx.Commit(persistCtx)
	}
	// Runs that fail before procurement closes still use the legacy retry/cooloff
	// policy. Closed procurement returns above: its fixed schedule/catch-up timing
	// was already persisted independently from the Hub push outcome.
	manualReview := state == "failed"
	if _, err := tx.Exec(persistCtx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state=$2, last_trigger_reason=$3, last_error=$4,
		    last_execution_at=CASE WHEN $5 THEN clock_timestamp() ELSE last_execution_at END,
		    next_evaluation_at=CASE
		      WHEN $5 THEN clock_timestamp() + make_interval(mins => cooldown_minutes)
		      WHEN $6 THEN clock_timestamp() + interval '15 minutes'
		      ELSE clock_timestamp() + make_interval(secs => GREATEST(poll_interval_seconds, 5))
		    END,
		    updated_at=clock_timestamp(), version=version+1
		WHERE organization_id=$1`,
		run.Principal.OrganizationID, policyState, trigger, message, state == "succeeded", manualReview); err != nil {
		return err
	}
	return tx.Commit(persistCtx)
}

func (repository *CustomerRepository) setAutoReplenishPolicyStatus(ctx context.Context, organizationID, state, reason, message string, available *int, now time.Time) {
	_, _ = repository.database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state=$2, last_trigger_reason=$3, last_error=$4,
		    last_hub_available=COALESCE($5,last_hub_available), updated_at=$6,
		    version=version+1
		WHERE organization_id=$1`, organizationID, state, reason, message, available, now)
}

func hubRunningLeaseTimeout() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_HUB_RUNNING_TIMEOUT", 2*time.Minute),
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
		  AND (next_attempt_at IS NULL OR next_attempt_at > $1::timestamptz)`,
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
		       run.max_budget_fen, COALESCE(run.pickup_order_public_id, ''), run.state,
		       run.attempt_count, run.next_attempt_at, run.last_error,
		       run.created_at, run.updated_at, run.completed_at
		FROM customer_auto_replenish_runs run
		JOIN customer_hub_connections hub ON hub.id = run.hub_connection_id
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
			&item.QuotedTotalFen, &item.MaxBudgetFen, &item.PickupOrderID,
			&item.State, &item.AttemptCount, &item.NextAttemptAt, &item.LastError,
			&item.CreatedAt, &item.UpdatedAt, &item.CompletedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
