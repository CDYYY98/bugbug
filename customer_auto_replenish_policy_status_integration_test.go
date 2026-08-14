package main

import (
	"context"
	"testing"
	"time"
)

func TestAutoReplenishGlobalGateBlockPersistsWhenHubLivePushDisabled(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "global-gate-hub-disabled", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(
		ctx,
		principal,
		liveAutoReplenishTestSettings("auto-replenish-global-gate-hub-disabled", hub.PublicID, 500),
		now,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET live_push_enabled=FALSE, updated_at=clock_timestamp()
		WHERE public_id=$1 AND organization_id=$2`, hub.PublicID, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "0")

	progressed, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client())
	if err != nil {
		t.Fatal(err)
	}
	if progressed != 0 {
		t.Fatalf("global-gate block progressed=%d, want 0", progressed)
	}
	state, reason, _, _ := readAutoReplenishPolicyStatus(t, database, principal.OrganizationID)
	if state != "blocked_hub" || reason != "live_push_gate_disabled" {
		t.Fatalf("global-gate policy state/reason=%q/%q, want blocked_hub/live_push_gate_disabled", state, reason)
	}
	var runCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 0 {
		t.Fatalf("global-gate block created %d runs, want 0", runCount)
	}
}

func TestAutoReplenishDisabledHubStatusCASPreservesGenerationAndIdentityFences(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "disabled-hub-status-cas", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(
		ctx,
		principal,
		liveAutoReplenishTestSettings("auto-replenish-disabled-hub-status-cas", hub.PublicID, 500),
		now,
	); err != nil {
		t.Fatal(err)
	}

	policies, err := repository.claimDueAutoReplenishPolicies(ctx, now.Add(time.Second), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(policies) != 1 {
		t.Fatalf("claimed policies=%d, want 1", len(policies))
	}
	policy := policies[0]
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET live_push_enabled=FALSE, updated_at=clock_timestamp()
		WHERE id=$1 AND organization_id=$2`, policy.HubInternalID, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}

	created, err := repository.evaluateLiveAutoReplenishPolicy(ctx, policy, now.Add(2*time.Second), hub.Client())
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("disabled Hub evaluation created a run")
	}
	state, reason, _, currentVersion := readAutoReplenishPolicyStatus(t, database, principal.OrganizationID)
	if state != "blocked_hub" || reason != "hub_not_live_enabled" {
		t.Fatalf("disabled-Hub policy state/reason=%q/%q, want blocked_hub/hub_not_live_enabled", state, reason)
	}
	if currentVersion != policy.SettingsVersion+1 {
		t.Fatalf("disabled-Hub status version=%d, want %d", currentVersion, policy.SettingsVersion+1)
	}

	var sentinelVersion int64
	if err := database.pool.QueryRow(ctx, `
		UPDATE customer_auto_replenish_settings
		SET policy_state='monitoring', last_trigger_reason='status_cas_sentinel',
		    last_error='', version=version+1, updated_at=clock_timestamp()
		WHERE organization_id=$1
		RETURNING version`, principal.OrganizationID).Scan(&sentinelVersion); err != nil {
		t.Fatal(err)
	}
	disabled := false
	repository.setAutoReplenishPolicyStatusForHubLiveState(
		ctx, policy, "blocked_hub", "stale_generation", "must not persist", nil,
		now.Add(3*time.Second), &disabled,
	)
	assertAutoReplenishPolicyStatusUnchanged(t, database, principal.OrganizationID, sentinelVersion)

	currentPolicy := policy
	currentPolicy.SettingsVersion = sentinelVersion
	wrongHubID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if wrongHubID == currentPolicy.HubInternalID {
		t.Fatal("generated wrong Hub identity unexpectedly matched the configured Hub")
	}
	currentPolicy.HubInternalID = wrongHubID
	repository.setAutoReplenishPolicyStatusForHubLiveState(
		ctx, currentPolicy, "blocked_hub", "wrong_hub_identity", "must not persist", nil,
		now.Add(4*time.Second), &disabled,
	)
	assertAutoReplenishPolicyStatusUnchanged(t, database, principal.OrganizationID, sentinelVersion)

	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET live_push_enabled=TRUE, updated_at=clock_timestamp()
		WHERE id=$1 AND organization_id=$2`, policy.HubInternalID, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	currentPolicy.HubInternalID = policy.HubInternalID
	repository.setAutoReplenishPolicyStatusForHubLiveState(
		ctx, currentPolicy, "blocked_hub", "stale_hub_switch", "must not persist", nil,
		now.Add(5*time.Second), &disabled,
	)
	assertAutoReplenishPolicyStatusUnchanged(t, database, principal.OrganizationID, sentinelVersion)
}

func readAutoReplenishPolicyStatus(t *testing.T, database *SupplyPostgres, organizationID string) (state, reason, message string, version int64) {
	t.Helper()
	if err := database.pool.QueryRow(context.Background(), `
		SELECT policy_state, last_trigger_reason, last_error, version
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, organizationID).Scan(&state, &reason, &message, &version); err != nil {
		t.Fatal(err)
	}
	return state, reason, message, version
}

func assertAutoReplenishPolicyStatusUnchanged(t *testing.T, database *SupplyPostgres, organizationID string, wantVersion int64) {
	t.Helper()
	state, reason, message, version := readAutoReplenishPolicyStatus(t, database, organizationID)
	if state != "monitoring" || reason != "status_cas_sentinel" || message != "" || version != wantVersion {
		t.Fatalf(
			"fenced status changed policy state/reason/error/version=%q/%q/%q/%d, want monitoring/status_cas_sentinel/empty/%d",
			state, reason, message, version, wantVersion,
		)
	}
}
