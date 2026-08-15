package main

import (
	"context"
	"fmt"
	"time"
)

type AutoReplenishEvaluation struct {
	OrganizationPublicID string `json:"organization_id,omitempty"`
	Enabled              bool   `json:"enabled"`
	ProductCode          string `json:"product_code"`
	// Available remains the backwards-compatible effective availability used
	// by the decision. The three fields below expose its composition so a zero
	// Hub count is never hidden behind an opaque “no refill needed” result.
	Available               int       `json:"available"`
	HubSchedulable          int       `json:"hub_schedulable"`
	PendingPushBacklog      int       `json:"pending_push_backlog"`
	EffectiveAvailable      int       `json:"effective_available"`
	ProjectedSchedulable    *int      `json:"projected_schedulable,omitempty"`
	LowWatermark            int       `json:"low_watermark"`
	WouldTrigger            bool      `json:"would_trigger"`
	SuggestedQuantity       int       `json:"suggested_quantity"`
	Reason                  string    `json:"reason"`
	ExecutionMode           string    `json:"execution_mode"`
	ConfiguredExecutionMode string    `json:"configured_execution_mode,omitempty"`
	AvailableSource         string    `json:"available_source,omitempty"`
	UtilizationPercent      *int      `json:"utilization_percent,omitempty"`
	UtilizationStatus       string    `json:"utilization_status,omitempty"`
	EvaluatedAt             time.Time `json:"evaluated_at"`
}

// EvaluateAutoReplenishShadow decides whether a policy *would* fire.
// It never creates orders, never charges wallets, and never calls external hubs.
func (repository *CustomerRepository) EvaluateAutoReplenishShadow(ctx context.Context, principal CustomerPrincipal, now time.Time) (AutoReplenishEvaluation, error) {
	settings, err := repository.AutoReplenishSettings(ctx, principal, now)
	if err != nil {
		return AutoReplenishEvaluation{}, err
	}
	result := AutoReplenishEvaluation{
		OrganizationPublicID: principal.OrganizationPublic,
		Enabled:              settings.Enabled,
		ProductCode:          settings.ProductCode,
		LowWatermark:         settings.LowWatermark,
		ExecutionMode:        "shadow",
		EvaluatedAt:          now.UTC(),
	}
	if !settings.Enabled {
		result.Reason = "disabled"
		_ = repository.touchAutoReplenishEvaluation(ctx, principal.OrganizationID, "disabled", now)
		return result, nil
	}
	if settings.ProductCode == "" {
		result.Reason = "missing_product"
		_ = repository.touchAutoReplenishEvaluation(ctx, principal.OrganizationID, result.Reason, now)
		return result, nil
	}
	inventory, err := repository.PickupInventoryEx(ctx, settings.ProductCode, 1, nil, func() float64 {
		rate := 1.0
		_ = repository.database.pool.QueryRow(ctx, `SELECT COALESCE(rate::float8, 1) FROM customer_organizations WHERE id=$1`, principal.OrganizationID).Scan(&rate)
		if rate <= 0 {
			return 1.0
		}
		return rate
	}(), now)
	if err != nil {
		result.Reason = "product_unavailable"
		_ = repository.touchAutoReplenishEvaluation(ctx, principal.OrganizationID, result.Reason, now)
		return result, nil
	}
	result.Available = inventory.Available
	if inventory.Available > settings.LowWatermark {
		result.Reason = "above_watermark"
		_ = repository.touchAutoReplenishEvaluation(ctx, principal.OrganizationID, result.Reason, now)
		return result, nil
	}
	need := settings.LowWatermark - inventory.Available + 1
	if need < 1 {
		need = 1
	}
	if need > settings.ReplenishLimit {
		need = settings.ReplenishLimit
	}
	if settings.ReplenishOnSchedule && settings.ScheduleQuantity > 0 && settings.ScheduleQuantity < need {
		// Prefer configured schedule quantity when schedule mode is on.
		need = settings.ScheduleQuantity
	}
	result.WouldTrigger = true
	result.SuggestedQuantity = need
	result.Reason = fmt.Sprintf("shadow_would_create_qty_%d_for_%s", need, settings.ProductCode)
	_ = repository.touchAutoReplenishEvaluation(ctx, principal.OrganizationID, result.Reason, now)
	return result, nil
}

func (repository *CustomerRepository) touchAutoReplenishEvaluation(ctx context.Context, organizationID, reason string, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil || organizationID == "" {
		return nil
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET last_trigger_reason = $2, last_evaluated_at = $3, updated_at = $3, version = version + 1
		WHERE organization_id = $1`, organizationID, reason, now.UTC())
	return err
}

func (repository *CustomerRepository) EvaluateAllAutoReplenishShadow(ctx context.Context, now time.Time, limit int) ([]AutoReplenishEvaluation, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, nil
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT o.public_id, u.id, s.organization_id
		FROM customer_auto_replenish_settings s
		JOIN customer_organizations o ON o.id = s.organization_id
		JOIN LATERAL (
			SELECT id FROM customer_users WHERE organization_id = s.organization_id ORDER BY created_at ASC LIMIT 1
		) u ON TRUE
		WHERE s.enabled = TRUE AND s.execution_mode = 'shadow'
		ORDER BY s.updated_at ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AutoReplenishEvaluation, 0)
	for rows.Next() {
		var orgPublic, userID, orgID string
		if err := rows.Scan(&orgPublic, &userID, &orgID); err != nil {
			return nil, err
		}
		principal := CustomerPrincipal{OrganizationID: orgID, OrganizationPublic: orgPublic, UserID: userID}
		item, err := repository.EvaluateAutoReplenishShadow(ctx, principal, now)
		if err != nil {
			continue
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
