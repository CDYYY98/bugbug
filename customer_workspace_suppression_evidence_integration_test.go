package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestCustomerHubDisabledWorkspaceSuppressionRequiresRecentCentralEvidence(t *testing.T) {
	database, repository, principal, hubID := openWorkspaceSuppressionTestRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	target := customerHubStatusTarget{
		ConnectionID: hubID, OrganizationID: principal.OrganizationID,
		HubID: "hub-suppression-test",
	}

	tests := []struct {
		name, workspaceID, remoteReference, reasonCode, state string
		status                                                int
	}{
		{
			name: "401", workspaceID: "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff21",
			remoteReference: "921", reasonCode: "401", state: "unauthorized",
			status: http.StatusUnauthorized,
		},
		{
			name: "429", workspaceID: "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff22",
			remoteReference: "922", reasonCode: "429", state: "rate_limited",
			status: http.StatusTooManyRequests,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			seedWorkspaceSuppressionWarrantyBinding(
				t, database, principal.OrganizationID, hubID,
				test.workspaceID, test.remoteReference, now,
			)
			signal := workspaceDisabledSignal{
				WorkspaceID: test.workspaceID, RemoteReference: test.remoteReference,
				ReasonCode: test.reasonCode, Reason: "customer Hub reports disabled",
			}

			activated, err := repository.customerHubDisabledWorkspaceSuppression(ctx, target, "sub2api", signal, now)
			if err != nil || activated {
				t.Fatalf("customer-only signal activated=%v err=%v", activated, err)
			}
			assertWorkspaceSuppressionMissing(t, database, test.workspaceID)

			identityID := seedWorkspaceSuppressionCentralEvidence(
				t, database, test.workspaceID, test.state, test.status,
				now.Add(-customerHubDisabledEvidenceWindow-time.Second),
			)
			activated, err = repository.customerHubDisabledWorkspaceSuppression(ctx, target, "sub2api", signal, now)
			if err != nil || activated {
				t.Fatalf("stale central evidence activated=%v err=%v", activated, err)
			}
			assertWorkspaceSuppressionMissing(t, database, test.workspaceID)

			otherState, otherStatus := "rate_limited", http.StatusTooManyRequests
			if test.reasonCode == "429" {
				otherState, otherStatus = "unauthorized", http.StatusUnauthorized
			}
			if _, err := database.pool.Exec(ctx, `
				UPDATE supply_account_health
				SET state=$2,last_http_status=$3,last_checked_at=$4,updated_at=$4
				WHERE identity_id=$1::uuid`, identityID, otherState, otherStatus, now.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			activated, err = repository.customerHubDisabledWorkspaceSuppression(ctx, target, "sub2api", signal, now)
			if err != nil || activated {
				t.Fatalf("mismatched central evidence activated=%v err=%v", activated, err)
			}
			assertWorkspaceSuppressionMissing(t, database, test.workspaceID)

			if _, err := database.pool.Exec(ctx, `
				UPDATE supply_account_health
				SET state=$2,last_http_status=$3,last_checked_at=$4,updated_at=$4
				WHERE identity_id=$1::uuid`, identityID, test.state, test.status, now.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			confirmed, err := repository.hasRecentOperatorDisabledWorkspaceEvidence(ctx, test.workspaceID, test.reasonCode, now)
			if err != nil || !confirmed {
				t.Fatalf("central evidence precheck confirmed=%v err=%v", confirmed, err)
			}
			if _, err := database.pool.Exec(ctx, `
				UPDATE supply_account_health
				SET state='unknown',last_http_status=NULL,credential_fingerprint=$2,updated_at=$3
				WHERE identity_id=$1::uuid`, identityID, strings.Repeat("b", 64), now); err != nil {
				t.Fatal(err)
			}
			activated, err = repository.suppressWorkspaceSupply(ctx, test.workspaceID, workspaceSuppressionSource{
				HubID: hubID, HubType: "sub2api", OrganizationID: principal.OrganizationID,
				HubPublicID: target.HubID, RemoteReference: test.remoteReference,
				ReasonCode: test.reasonCode, Reason: signal.Reason, RequireCentralEvidence: true,
			}, now)
			if err != nil || activated {
				t.Fatalf("changed evidence activated=%v err=%v", activated, err)
			}
			assertWorkspaceSuppressionMissing(t, database, test.workspaceID)
			if _, err := database.pool.Exec(ctx, `
				UPDATE supply_account_health
				SET state=$2,last_http_status=$3,credential_fingerprint=$4,
				    last_checked_at=$5,updated_at=$5
				WHERE identity_id=$1::uuid`, identityID, test.state, test.status,
				strings.Repeat("a", 64), now.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			activated, err = repository.customerHubDisabledWorkspaceSuppression(ctx, target, "sub2api", signal, now)
			if err != nil || !activated {
				t.Fatalf("matching central evidence activated=%v err=%v", activated, err)
			}
		})
	}
}

func seedWorkspaceSuppressionCentralEvidence(
	t *testing.T,
	database *SupplyPostgres,
	workspaceID, state string,
	status int,
	checkedAt time.Time,
) string {
	t.Helper()
	ctx := context.Background()
	var identityID, email string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text,canonical_email_normalized
		FROM supply_identities
		WHERE lower(btrim(workspace_external_id))=$1
		ORDER BY created_at,id
		LIMIT 1`, normalizeHubWorkspaceID(workspaceID)).Scan(&identityID, &email); err != nil {
		t.Fatal(err)
	}
	fingerprint := strings.Repeat("a", 64)
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_identities
		SET current_fingerprint=$2,updated_at=$3
		WHERE id=$1::uuid`, identityID, fingerprint, checkedAt.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_account_health(
			identity_id,workspace_external_id,email_normalized,owner_operator_username,
			state,credential_fingerprint,last_http_status,last_checked_at,last_checked_by,
			created_at,updated_at
		) VALUES($1::uuid,$2,$3,'operator',$4,$5,$6,$7,'operator',$7,$7)`,
		identityID, normalizeHubWorkspaceID(workspaceID), email, state, fingerprint, status, checkedAt.UTC()); err != nil {
		t.Fatal(err)
	}
	return identityID
}
