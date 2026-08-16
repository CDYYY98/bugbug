package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Customer-managed Hubs are not a trusted source for platform-wide inventory
// mutations. Their disabled signal must agree with a recent central probe that
// was run by an authenticated back-office operator.
const customerHubDisabledEvidenceWindow = 15 * time.Minute

func (repository *CustomerRepository) customerHubDisabledWorkspaceSuppression(
	ctx context.Context,
	target customerHubStatusTarget,
	hubType string,
	signal workspaceDisabledSignal,
	now time.Time,
) (bool, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return false, errors.New("customer repository is not initialized")
	}
	workspaceID, source, ok, err := repository.resolveExplicitDisabledWorkspaceSource(ctx, target, hubType, signal)
	if err != nil || !ok {
		return false, err
	}
	bound, err := repository.workspaceSuppressionSourceBound(ctx, workspaceID, source)
	if err != nil || !bound {
		return false, err
	}
	confirmed, err := repository.hasRecentOperatorDisabledWorkspaceEvidence(ctx, workspaceID, source.ReasonCode, now)
	if err != nil || !confirmed {
		return false, err
	}
	source.RequireCentralEvidence = true
	return repository.suppressWorkspaceSupply(ctx, workspaceID, source, now)
}

type workspaceSuppressionEvidenceQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (repository *CustomerRepository) hasRecentOperatorDisabledWorkspaceEvidence(
	ctx context.Context,
	workspaceID, reasonCode string,
	now time.Time,
) (bool, error) {
	return hasRecentOperatorDisabledWorkspaceEvidence(
		ctx, repository.database.pool, workspaceID, reasonCode, now,
	)
}

func hasRecentOperatorDisabledWorkspaceEvidence(
	ctx context.Context,
	querier workspaceSuppressionEvidenceQuerier,
	workspaceID, reasonCode string,
	now time.Time,
) (bool, error) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	reasonCode = strings.TrimSpace(reasonCode)
	if querier == nil || workspaceID == "" || (reasonCode != "401" && reasonCode != "429") || now.IsZero() {
		return false, nil
	}
	state := "unauthorized"
	status := http.StatusUnauthorized
	if reasonCode == "429" {
		state = "rate_limited"
		status = http.StatusTooManyRequests
	}
	var confirmed bool
	err := querier.QueryRow(ctx, `
		SELECT TRUE
		FROM supply_account_health health
		JOIN supply_identities identity ON identity.id=health.identity_id
		WHERE lower(btrim(health.workspace_external_id))=$1
		  AND lower(btrim(COALESCE(identity.workspace_external_id,'')))=$1
		  AND identity.status<>'retired'
		  AND health.state=$2
		  AND health.last_http_status=$3
		  AND health.last_checked_at IS NOT NULL
		  AND health.last_checked_at>=$4::timestamptz
		  AND health.last_checked_at<=$5::timestamptz
		  AND btrim(COALESCE(health.last_checked_by,''))<>''
		  AND health.credential_fingerprint IS NOT NULL
		  AND identity.current_fingerprint IS NOT NULL
		  AND lower(health.credential_fingerprint)=lower(identity.current_fingerprint)
		ORDER BY health.last_checked_at DESC,health.identity_id
		LIMIT 1
		FOR SHARE OF health,identity`, workspaceID, state, status,
		now.UTC().Add(-customerHubDisabledEvidenceWindow), now.UTC()).Scan(&confirmed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("validate central workspace health evidence: %w", err)
	}
	return confirmed, nil
}
