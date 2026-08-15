package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const customerAPICredentialLifetime = 30 * 24 * time.Hour

var (
	ErrCustomerAPICredential = errors.New("customer api credential is invalid")
	ErrCustomerSettings      = errors.New("customer settings are invalid")
)

type CustomerAPICredential struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

type CustomerAPICredentialCreated struct {
	CustomerAPICredential
	Token string `json:"token"`
}

type CustomerAutoReplenishSettings struct {
	Enabled                      bool       `json:"enabled"`
	ProductCode                  string     `json:"product_code"`
	LowWatermark                 int        `json:"low_watermark"`
	ReplenishLimit               int        `json:"replenish_limit"`
	ReplenishMinimum             int        `json:"replenish_minimum"`
	ReplenishOnETA               bool       `json:"replenish_on_eta"`
	ForecastLeadMinutes          int        `json:"forecast_lead_minutes"`
	ProjectedInterruptionEnabled bool       `json:"projected_interruption_enabled"`
	InterruptionLeadMinutes      int        `json:"interruption_lead_minutes"`
	UtilizationTriggerEnabled    bool       `json:"utilization_trigger_enabled"`
	UtilizationThresholdPercent  int        `json:"utilization_threshold_percent"`
	ReplenishOnSchedule          bool       `json:"replenish_on_schedule"`
	ScheduleIntervalMinutes      int        `json:"schedule_interval_minutes"`
	ScheduleQuantity             int        `json:"schedule_quantity"`
	PollIntervalSeconds          int        `json:"poll_interval_seconds"`
	PolicyState                  string     `json:"policy_state"`
	LastTriggerReason            string     `json:"last_trigger_reason"`
	LastEvaluatedAt              *time.Time `json:"last_evaluated_at,omitempty"`
	UpdatedAt                    time.Time  `json:"updated_at"`
	ExecutionMode                string     `json:"execution_mode"`
	HubID                        string     `json:"hub_id"`
	TargetHubIDs                 []string   `json:"target_hub_ids"`
	LivePush                     bool       `json:"live_push"`
	TargetWatermark              int        `json:"target_watermark"`
	CooldownMinutes              int        `json:"cooldown_minutes"`
	MaxBudgetFen                 int64      `json:"max_budget_fen"`
	LastHubAvailable             *int       `json:"last_hub_available,omitempty"`
	LastOrderID                  string     `json:"last_order_public_id,omitempty"`
	LastExecutionAt              *time.Time `json:"last_execution_at,omitempty"`
	NextEvaluationAt             *time.Time `json:"next_evaluation_at,omitempty"`
	NextScheduleAt               *time.Time `json:"next_schedule_at,omitempty"`
	ScheduleCycleStartedAt       *time.Time `json:"schedule_cycle_started_at,omitempty"`
	ScheduleRemaining            int        `json:"schedule_remaining_quantity"`
	LastError                    string     `json:"last_error,omitempty"`
	ExecutionNote                string     `json:"execution_note"`
	PreferFreshQueue             bool       `json:"prefer_fresh_queue"`
	FreshWindowMinutes           int        `json:"fresh_window_minutes"`
	AutoRepushOnCredentialUpdate bool       `json:"auto_repush_on_credential_update"`
	DeleteCPAOnTTL               bool       `json:"delete_cpa_on_ttl"`
	DeleteCPAWsOn402             bool       `json:"delete_cpa_ws_on_402"`
	Sub2ProxyMode                string     `json:"sub2_proxy_mode"`
	Sub2ProxyID                  *int64     `json:"sub2_proxy_id,omitempty"`
	Sub2ProxyName                string     `json:"sub2_proxy_name,omitempty"`
	Sub2ProxyConfigured          bool       `json:"sub2_proxy_configured"`
	Sub2ProxyURL                 string     `json:"-"`
	Sub2ProxyFingerprint         string     `json:"-"`
	// TriggerMode is retained for legacy clients. New clients configure the
	// independent projected-interruption, utilization, and schedule triggers.
	TriggerMode string `json:"trigger_mode"`
}

const (
	autoReplenishTriggerSchedule  = "schedule"
	autoReplenishTriggerWatermark = "watermark"
	autoReplenishTriggerBoth      = "both"
	autoReplenishSub2ProxyNone    = "none"
	autoReplenishSub2ProxyCustom  = "custom"
	autoReplenishSub2ProxyHub     = "hub"
)

func defaultCustomerAutoReplenishSettings(now time.Time) CustomerAutoReplenishSettings {
	return CustomerAutoReplenishSettings{
		Enabled:          false,
		ProductCode:      "",
		LowWatermark:     1,
		ReplenishLimit:   10,
		ReplenishMinimum: 1,
		// New, unsaved policies default to the projected-interruption trigger.
		// Persisted rows are always loaded from the database and are unaffected.
		ReplenishOnETA:               true,
		ForecastLeadMinutes:          30,
		ProjectedInterruptionEnabled: true,
		InterruptionLeadMinutes:      10,
		UtilizationTriggerEnabled:    false,
		UtilizationThresholdPercent:  80,
		ReplenishOnSchedule:          false,
		ScheduleIntervalMinutes:      50,
		ScheduleQuantity:             1,
		PollIntervalSeconds:          60,
		PolicyState:                  "disabled",
		LastTriggerReason:            "",
		UpdatedAt:                    now.UTC(),
		TargetWatermark:              5,
		CooldownMinutes:              15,
		ExecutionMode:                "shadow",
		PreferFreshQueue:             true,
		FreshWindowMinutes:           20,
		AutoRepushOnCredentialUpdate: true,
		DeleteCPAOnTTL:               true,
		DeleteCPAWsOn402:             true,
		Sub2ProxyMode:                autoReplenishSub2ProxyNone,
		TriggerMode:                  autoReplenishTriggerWatermark,
		ExecutionNote:                "策略可保存并回读；当前不会自动创建订单或访问外部 Hub。",
	}
}

func resolveAutoReplenishTriggerMode(input CustomerAutoReplenishSettings) string {
	mode := strings.ToLower(strings.TrimSpace(input.TriggerMode))
	switch mode {
	case autoReplenishTriggerSchedule, autoReplenishTriggerWatermark, autoReplenishTriggerBoth:
		return mode
	}
	if input.ReplenishOnSchedule && input.ReplenishOnETA {
		return autoReplenishTriggerBoth
	}
	if input.ReplenishOnSchedule {
		return autoReplenishTriggerSchedule
	}
	if input.ReplenishOnETA {
		return autoReplenishTriggerWatermark
	}
	// A new independent trigger (notably utilization-only) must not be
	// reinterpreted as the old timed mode. Returning schedule here would make
	// a later save silently enable a trigger the customer never selected.
	return ""
}

func applyAutoReplenishTriggerMode(settings *CustomerAutoReplenishSettings, mode string) {
	if settings == nil {
		return
	}
	switch mode {
	case autoReplenishTriggerSchedule:
		settings.ReplenishOnSchedule = true
		settings.ReplenishOnETA = false
		settings.TriggerMode = autoReplenishTriggerSchedule
	case autoReplenishTriggerWatermark:
		settings.ReplenishOnSchedule = false
		settings.ReplenishOnETA = true
		settings.TriggerMode = autoReplenishTriggerWatermark
	case autoReplenishTriggerBoth:
		settings.ReplenishOnSchedule = true
		settings.ReplenishOnETA = true
		settings.TriggerMode = autoReplenishTriggerBoth
	default:
		settings.ReplenishOnSchedule = true
		settings.ReplenishOnETA = false
		settings.TriggerMode = autoReplenishTriggerSchedule
	}
}

func (repository *CustomerRepository) ListAPICredentials(ctx context.Context, principal CustomerPrincipal) ([]CustomerAPICredential, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return nil, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT id, label, token_prefix, created_at, last_used_at, expires_at, revoked_at
		FROM customer_api_credentials
		WHERE organization_id = $1
		ORDER BY created_at DESC`, principal.OrganizationID)
	if err != nil {
		return nil, fmt.Errorf("list api credentials: %w", err)
	}
	defer rows.Close()
	items := make([]CustomerAPICredential, 0)
	for rows.Next() {
		var item CustomerAPICredential
		if err := rows.Scan(&item.ID, &item.Label, &item.Prefix, &item.CreatedAt, &item.LastUsedAt, &item.ExpiresAt, &item.RevokedAt); err != nil {
			return nil, fmt.Errorf("scan api credential: %w", err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (repository *CustomerRepository) CreateAPICredential(ctx context.Context, principal CustomerPrincipal, label string, now time.Time) (CustomerAPICredentialCreated, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || principal.UserID == "" {
		return CustomerAPICredentialCreated{}, errors.New("customer repository is not initialized")
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "default"
	}
	if len(label) > 64 {
		return CustomerAPICredentialCreated{}, ErrCustomerAPICredential
	}
	id, err := newSupplyID()
	if err != nil {
		return CustomerAPICredentialCreated{}, err
	}
	token, err := newCustomerAPIToken()
	if err != nil {
		return CustomerAPICredentialCreated{}, err
	}
	prefix := token[:12]
	expiresAt := now.UTC().Add(customerAPICredentialLifetime)
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO customer_api_credentials(id, organization_id, label, token_prefix, token_sha256, created_by_user_id, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		id, principal.OrganizationID, label, prefix, customerTokenDigest(token), principal.UserID, now.UTC(), expiresAt); err != nil {
		return CustomerAPICredentialCreated{}, fmt.Errorf("create api credential: %w", err)
	}
	return CustomerAPICredentialCreated{
		CustomerAPICredential: CustomerAPICredential{
			ID:        id,
			Label:     label,
			Prefix:    prefix,
			CreatedAt: now.UTC(),
			ExpiresAt: expiresAt,
		},
		Token: token,
	}, nil
}

func (repository *CustomerRepository) RevokeAPICredential(ctx context.Context, principal CustomerPrincipal, credentialID string, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || credentialID == "" {
		return ErrCustomerAPICredential
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_api_credentials
		SET revoked_at = $3
		WHERE id = $1 AND organization_id = $2 AND revoked_at IS NULL`, credentialID, principal.OrganizationID, now.UTC())
	if err != nil {
		return fmt.Errorf("revoke api credential: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrCustomerAPICredential
	}
	return nil
}

func (repository *CustomerRepository) PrincipalFromAPIToken(ctx context.Context, token string, now time.Time) (CustomerPrincipal, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || token == "" {
		return CustomerPrincipal{}, ErrCustomerUnauthenticated
	}
	now = now.UTC()
	var principal CustomerPrincipal
	var credentialID string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT credential.id, user_account.id, organization.id, organization.public_id, organization.display_name,
			user_account.login_normalized, user_account.email_normalized, user_account.display_name, user_account.role_code,
			COALESCE(organization.rate::float8, 1), COALESCE(organization.is_top_agent, FALSE)
		FROM customer_api_credentials AS credential
		JOIN customer_organizations AS organization ON organization.id = credential.organization_id
		JOIN customer_users AS user_account ON user_account.id = credential.created_by_user_id
		WHERE credential.token_sha256 = $1
			AND credential.revoked_at IS NULL
			AND credential.expires_at > $2
			AND organization.status = 'active'
			AND user_account.status = 'active'`, customerTokenDigest(token), now).Scan(
		&credentialID, &principal.UserID, &principal.OrganizationID, &principal.OrganizationPublic, &principal.OrganizationName,
		&principal.Account, &principal.Email, &principal.DisplayName, &principal.Role,
		&principal.Rate, &principal.IsTopAgent,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerPrincipal{}, ErrCustomerUnauthenticated
		}
		return CustomerPrincipal{}, fmt.Errorf("load api credential: %w", err)
	}
	if _, err := repository.database.pool.Exec(ctx, `UPDATE customer_api_credentials SET last_used_at = $2 WHERE id = $1`, credentialID, now); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("touch api credential: %w", err)
	}
	repository.attachAgentIdentity(ctx, &principal)
	return principal, nil
}

func (repository *CustomerRepository) autoReplenishSettingsShadowLegacy(ctx context.Context, principal CustomerPrincipal, now time.Time) (CustomerAutoReplenishSettings, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerAutoReplenishSettings{}, errors.New("customer repository is not initialized")
	}
	settings := defaultCustomerAutoReplenishSettings(now)
	err := repository.database.pool.QueryRow(ctx, `
		SELECT enabled, product_code, low_watermark, replenish_limit, replenish_on_eta, forecast_lead_minutes,
			replenish_on_schedule, schedule_interval_minutes, schedule_quantity, poll_interval_seconds,
			policy_state, last_trigger_reason, last_evaluated_at, updated_at
		FROM customer_auto_replenish_settings
		WHERE organization_id = $1`, principal.OrganizationID).Scan(
		&settings.Enabled, &settings.ProductCode, &settings.LowWatermark, &settings.ReplenishLimit, &settings.ReplenishOnETA, &settings.ForecastLeadMinutes,
		&settings.ReplenishOnSchedule, &settings.ScheduleIntervalMinutes, &settings.ScheduleQuantity, &settings.PollIntervalSeconds,
		&settings.PolicyState, &settings.LastTriggerReason, &settings.LastEvaluatedAt, &settings.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return settings, nil
	}
	if err != nil {
		return CustomerAutoReplenishSettings{}, fmt.Errorf("load auto replenish settings: %w", err)
	}
	settings.ExecutionMode = "shadow"
	settings.ExecutionNote = "策略可保存并回读；当前不会自动创建订单或访问外部 Hub。"
	return settings, nil
}

func (repository *CustomerRepository) saveAutoReplenishSettingsShadowLegacy(ctx context.Context, principal CustomerPrincipal, input CustomerAutoReplenishSettings, now time.Time) (CustomerAutoReplenishSettings, error) {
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
	if settings.Enabled {
		settings.PolicyState = "monitoring"
		settings.LastTriggerReason = "settings_saved_shadow_mode"
	} else {
		settings.PolicyState = "disabled"
		settings.LastTriggerReason = "disabled_by_customer"
	}
	evaluatedAt := now.UTC()
	settings.LastEvaluatedAt = &evaluatedAt
	settings.UpdatedAt = now.UTC()
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO customer_auto_replenish_settings(
			organization_id, enabled, product_code, low_watermark, replenish_limit, replenish_on_eta, forecast_lead_minutes,
			replenish_on_schedule, schedule_interval_minutes, schedule_quantity, poll_interval_seconds,
			policy_state, last_trigger_reason, last_evaluated_at, updated_at, version
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,1
		)
		ON CONFLICT (organization_id) DO UPDATE SET
			enabled = EXCLUDED.enabled,
			product_code = EXCLUDED.product_code,
			low_watermark = EXCLUDED.low_watermark,
			replenish_limit = EXCLUDED.replenish_limit,
			replenish_on_eta = EXCLUDED.replenish_on_eta,
			forecast_lead_minutes = EXCLUDED.forecast_lead_minutes,
			replenish_on_schedule = EXCLUDED.replenish_on_schedule,
			schedule_interval_minutes = EXCLUDED.schedule_interval_minutes,
			schedule_quantity = EXCLUDED.schedule_quantity,
			poll_interval_seconds = EXCLUDED.poll_interval_seconds,
			policy_state = EXCLUDED.policy_state,
			last_trigger_reason = EXCLUDED.last_trigger_reason,
			last_evaluated_at = EXCLUDED.last_evaluated_at,
			updated_at = EXCLUDED.updated_at,
			version = customer_auto_replenish_settings.version + 1`,
		principal.OrganizationID, settings.Enabled, settings.ProductCode, settings.LowWatermark, settings.ReplenishLimit, settings.ReplenishOnETA, settings.ForecastLeadMinutes,
		settings.ReplenishOnSchedule, settings.ScheduleIntervalMinutes, settings.ScheduleQuantity, settings.PollIntervalSeconds,
		settings.PolicyState, settings.LastTriggerReason, settings.LastEvaluatedAt, settings.UpdatedAt,
	); err != nil {
		return CustomerAutoReplenishSettings{}, fmt.Errorf("save auto replenish settings: %w", err)
	}
	settings.ExecutionMode = "shadow"
	settings.ExecutionNote = "策略已保存。系统处于影子模式：只记录策略，不会自动创建订单。"
	return settings, nil
}

func normalizeAutoReplenishSettingsLegacy(input CustomerAutoReplenishSettings, now time.Time) (CustomerAutoReplenishSettings, error) {
	settings := defaultCustomerAutoReplenishSettings(now)
	settings.Enabled = input.Enabled
	settings.ProductCode = strings.TrimSpace(input.ProductCode)
	settings.LowWatermark = input.LowWatermark
	settings.ReplenishLimit = input.ReplenishLimit
	settings.ReplenishOnETA = input.ReplenishOnETA
	settings.ForecastLeadMinutes = input.ForecastLeadMinutes
	settings.ReplenishOnSchedule = input.ReplenishOnSchedule
	settings.ScheduleIntervalMinutes = input.ScheduleIntervalMinutes
	settings.ScheduleQuantity = input.ScheduleQuantity
	settings.PollIntervalSeconds = input.PollIntervalSeconds
	if settings.LowWatermark < 0 || settings.LowWatermark > 1000 {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.ReplenishLimit < 1 || settings.ReplenishLimit > customerOrderQuantityMax {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.ForecastLeadMinutes < 1 || settings.ForecastLeadMinutes > 1440 {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.ScheduleIntervalMinutes < 5 || settings.ScheduleIntervalMinutes > 10080 {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.ScheduleQuantity < 1 || settings.ScheduleQuantity > customerOrderQuantityMax {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.PollIntervalSeconds < 5 || settings.PollIntervalSeconds > 3600 {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.Enabled && settings.ProductCode == "" {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	if settings.Enabled && !settings.ReplenishOnETA && !settings.ReplenishOnSchedule {
		return CustomerAutoReplenishSettings{}, ErrCustomerSettings
	}
	return settings, nil
}

func newCustomerAPIToken() (string, error) {
	payload := make([]byte, 32)
	if _, err := rand.Read(payload); err != nil {
		return "", fmt.Errorf("generate api token: %w", err)
	}
	return "cfk_" + base64.RawURLEncoding.EncodeToString(payload), nil
}
