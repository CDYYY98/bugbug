package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type SupplyAccountExistsResult struct {
	Exists           bool       `json:"exists"`
	IdentityID       string     `json:"identity_id,omitempty"`
	UnitID           string     `json:"unit_id,omitempty"`
	UnitStatus       string     `json:"unit_status,omitempty"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	Fingerprint      string     `json:"fingerprint,omitempty"`
	SecretRefPresent bool       `json:"secret_ref_present"`
}

func (repository *CustomerRepository) SupplyAccountExists(ctx context.Context, actor AdminActor, workspaceID, email string) (SupplyAccountExistsResult, error) {
	result := SupplyAccountExistsResult{}
	workspaceID = strings.TrimSpace(workspaceID)
	email = strings.ToLower(strings.TrimSpace(email))
	if workspaceID == "" || email == "" {
		return result, errors.New("workspace_id and email are required")
	}
	if !validSupplyWorkspaceID(workspaceID) {
		return result, errors.New("workspace_ids contains an invalid workspace_id")
	}
	if _, _, err := manualSupplyAccountScope(actor, false); err != nil {
		return result, err
	}
	accounts, err := repository.loadCentralSupplyAccountsByTargets(ctx, actor, []supplyAccountTarget{{
		WorkspaceID: workspaceID,
		Email:       email,
	}}, false)
	if errors.Is(err, ErrSupplyAccountNotFound) {
		return result, nil
	}
	if err != nil {
		// Preserve ErrAdminForbidden / other authz failures — do not mask as exists=false.
		return result, err
	}
	if len(accounts) == 0 {
		return result, nil
	}
	account := accounts[0]
	result.Exists = true
	result.IdentityID = account.IdentityID
	result.Fingerprint = account.Fingerprint
	result.SecretRefPresent = strings.TrimSpace(account.SecretRef) != ""
	var unitID, unitStatus string
	var expiresAt time.Time
	err = repository.database.pool.QueryRow(ctx, `
		SELECT id::text, status, expires_at
		FROM supply_units
		WHERE identity_id = $1::uuid AND status <> 'retired'
		ORDER BY created_at DESC
		LIMIT 1`, account.IdentityID).Scan(&unitID, &unitStatus, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.UnitID = unitID
	result.UnitStatus = unitStatus
	expires := expiresAt.UTC()
	result.ExpiresAt = &expires
	return result, nil
}
