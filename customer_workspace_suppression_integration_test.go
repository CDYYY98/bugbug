package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExplicitWorkspaceSuppressionRequiresExactDeliveryBinding(t *testing.T) {
	database, repository, principal, sourceHubID := openWorkspaceSuppressionTestRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	sourceTarget := customerHubStatusTarget{
		ConnectionID: sourceHubID, OrganizationID: principal.OrganizationID,
		HubID: "hub-suppression-test",
	}

	unboundWorkspace := "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff10"
	activated, err := repository.suppressExplicitDisabledWorkspace(ctx, sourceTarget, "sub2api", workspaceDisabledSignal{
		WorkspaceID: unboundWorkspace, ReasonCode: "401", Reason: "disabled", RemoteReference: "910",
	}, now)
	if err != nil || activated {
		t.Fatalf("unbound Sub2 signal activated=%v err=%v", activated, err)
	}
	assertWorkspaceSuppressionMissing(t, database, unboundWorkspace)

	otherHubID := insertWorkspaceSuppressionTestHub(t, database, principal.OrganizationID, "sub2api", "hub-suppression-other", now)
	boundWorkspace := "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff11"
	seedWorkspaceSuppressionWarrantyBinding(t, database, principal.OrganizationID, sourceHubID, boundWorkspace, "911", now)
	activated, err = repository.suppressExplicitDisabledWorkspace(ctx, sourceTarget, "sub2api", workspaceDisabledSignal{
		WorkspaceID: boundWorkspace, ReasonCode: "401", Reason: "wrong remote reference", RemoteReference: "912",
	}, now.Add(500*time.Millisecond))
	if err != nil || activated {
		t.Fatalf("wrong remote reference activated=%v err=%v", activated, err)
	}
	assertWorkspaceSuppressionMissing(t, database, boundWorkspace)
	wrongPublicTarget := sourceTarget
	wrongPublicTarget.HubID = "hub-suppression-wrong-public-id"
	activated, err = repository.suppressExplicitDisabledWorkspace(ctx, wrongPublicTarget, "sub2api", workspaceDisabledSignal{
		WorkspaceID: boundWorkspace, ReasonCode: "401", Reason: "wrong public id", RemoteReference: "911",
	}, now.Add(750*time.Millisecond))
	if err != nil || activated {
		t.Fatalf("wrong Hub public id activated=%v err=%v", activated, err)
	}
	assertWorkspaceSuppressionMissing(t, database, boundWorkspace)
	wrongOrganizationID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	wrongOrganizationTarget := sourceTarget
	wrongOrganizationTarget.OrganizationID = wrongOrganizationID
	activated, err = repository.suppressExplicitDisabledWorkspace(ctx, wrongOrganizationTarget, "sub2api", workspaceDisabledSignal{
		WorkspaceID: boundWorkspace, ReasonCode: "401", Reason: "wrong organization", RemoteReference: "911",
	}, now.Add(time.Second))
	if err != nil || activated {
		t.Fatalf("wrong organization activated=%v err=%v", activated, err)
	}
	assertWorkspaceSuppressionMissing(t, database, boundWorkspace)
	otherTarget := customerHubStatusTarget{
		ConnectionID: otherHubID, OrganizationID: principal.OrganizationID,
		HubID: "hub-suppression-other",
	}
	activated, err = repository.suppressExplicitDisabledWorkspace(ctx, otherTarget, "sub2api", workspaceDisabledSignal{
		WorkspaceID: boundWorkspace, ReasonCode: "401", Reason: "disabled", RemoteReference: "911",
	}, now.Add(time.Second))
	if err != nil || activated {
		t.Fatalf("cross-Hub Sub2 signal activated=%v err=%v", activated, err)
	}
	assertWorkspaceSuppressionMissing(t, database, boundWorkspace)
	activated, err = repository.suppressExplicitDisabledWorkspace(ctx, sourceTarget, "sub2api", workspaceDisabledSignal{
		WorkspaceID: boundWorkspace, ReasonCode: "401", Reason: "disabled", RemoteReference: "911",
	}, now.Add(2*time.Second))
	if err != nil || !activated {
		t.Fatalf("bound Sub2 signal activated=%v err=%v", activated, err)
	}

	cpaHubID := insertWorkspaceSuppressionTestHub(t, database, principal.OrganizationID, "cpa", "hub-suppression-cpa", now)
	cpaTarget := customerHubStatusTarget{
		ConnectionID: cpaHubID, OrganizationID: principal.OrganizationID,
		HubID: "hub-suppression-cpa",
	}
	activated, err = repository.suppressExplicitDisabledWorkspace(ctx, cpaTarget, "cpa", workspaceDisabledSignal{
		ReasonCode: "429", Reason: "disabled", RemoteReference: "unbound-auth.json",
	}, now.Add(3*time.Second))
	if err != nil || activated {
		t.Fatalf("unbound CPA signal activated=%v err=%v", activated, err)
	}
	cpaWorkspace := "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff12"
	seedWorkspaceSuppressionWarrantyBinding(t, database, principal.OrganizationID, cpaHubID, cpaWorkspace, "bound-auth.json", now)
	activated, err = repository.suppressExplicitDisabledWorkspace(ctx, cpaTarget, "cpa", workspaceDisabledSignal{
		ReasonCode: "429", Reason: "disabled", RemoteReference: "bound-auth.json",
	}, now.Add(4*time.Second))
	if err != nil || !activated {
		t.Fatalf("bound CPA signal activated=%v err=%v", activated, err)
	}
}

func TestCustomerHubCPAAuthFileBindingsRequireUniqueFullWorkspace(t *testing.T) {
	database, repository, principal, _ := openWorkspaceSuppressionTestRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	hubID := insertWorkspaceSuppressionTestHub(
		t, database, principal.OrganizationID, "cpa", "hub-cpa-disabled-bindings", now,
	)
	seedWorkspaceSuppressionWarrantyBinding(
		t, database, principal.OrganizationID, hubID,
		"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa", "Unique-A.JSON", now,
	)
	seedWorkspaceSuppressionWarrantyBinding(
		t, database, principal.OrganizationID, hubID,
		"bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb", "unique-b.json", now,
	)
	seedWorkspaceSuppressionWarrantyBinding(
		t, database, principal.OrganizationID, hubID,
		"cccccccc-3333-4333-8333-cccccccccccc", "ambiguous.json", now,
	)
	seedWorkspaceSuppressionWarrantyBinding(
		t, database, principal.OrganizationID, hubID,
		"dddddddd-4444-4444-8444-dddddddddddd", "ambiguous.json", now,
	)

	bindings, err := repository.listCustomerHubCPAAuthFileBindings(ctx, customerHubStatusTarget{
		ConnectionID: hubID, OrganizationID: principal.OrganizationID,
		HubID: "hub-cpa-disabled-bindings",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, binding := range bindings {
		got[binding.Filename] = binding.WorkspaceID
	}
	if len(got) != 2 ||
		got["unique-a.json"] != "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa" ||
		got["unique-b.json"] != "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb" {
		t.Fatalf("CPA bindings=%+v, want only two unique full-workspace mappings", bindings)
	}
	if _, exists := got["ambiguous.json"]; exists {
		t.Fatalf("ambiguous CPA filename was trusted: %+v", bindings)
	}
}

func TestWorkspaceSuppressionKeeps429StickyWithinGeneration(t *testing.T) {
	database, repository, principal, hubID := openWorkspaceSuppressionTestRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	workspaceID := "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff13"
	first := workspaceSuppressionSource{
		HubID: hubID, HubType: "sub2api", OrganizationID: principal.OrganizationID,
		HubPublicID: "hub-suppression-test", RemoteReference: "429-account",
		ReasonCode: "429", Reason: "rate limited",
	}
	if activated, err := repository.suppressWorkspaceSupply(ctx, workspaceID, first, now); err != nil || !activated {
		t.Fatalf("initial 429 suppression activated=%v err=%v", activated, err)
	}
	secondHubID := insertWorkspaceSuppressionTestHub(t, database, principal.OrganizationID, "cpa", "hub-suppression-cpa", now)
	second := first
	second.HubID = secondHubID
	second.HubType = "cpa"
	second.HubPublicID = "hub-suppression-cpa"
	second.RemoteReference = "401-account"
	second.ReasonCode = "401"
	second.Reason = "later unauthorized"
	if activated, err := repository.suppressWorkspaceSupply(ctx, workspaceID, second, now.Add(time.Second)); err != nil || activated {
		t.Fatalf("repeat 401 suppression activated=%v err=%v", activated, err)
	}
	var state, reasonCode, reason, reference, sourceHub, sourceHubType string
	var generation int64
	if err := database.pool.QueryRow(ctx, `
		SELECT state,reason_code,reason,source_reference,source_hub_id::text,source_hub_type,generation
		FROM workspace_supply_suppressions WHERE workspace_id=$1`, workspaceID).
		Scan(&state, &reasonCode, &reason, &reference, &sourceHub, &sourceHubType, &generation); err != nil {
		t.Fatal(err)
	}
	if state != "active" || reasonCode != "429" || reason != first.Reason || reference != first.RemoteReference || sourceHub != first.HubID || sourceHubType != first.HubType || generation != 1 {
		t.Fatalf("sticky suppression state=%s code=%s reason=%q reference=%q source=%s/%s generation=%d", state, reasonCode, reason, reference, sourceHub, sourceHubType, generation)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE workspace_supply_suppressions
		SET state='cleared',cleared_at=$2,updated_at=$2
		WHERE workspace_id=$1`, workspaceID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if activated, err := repository.suppressWorkspaceSupply(ctx, workspaceID, second, now.Add(3*time.Second)); err != nil || !activated {
		t.Fatalf("new-generation 401 suppression activated=%v err=%v", activated, err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT state,reason_code,reason,source_reference,source_hub_id::text,source_hub_type,generation
		FROM workspace_supply_suppressions WHERE workspace_id=$1`, workspaceID).
		Scan(&state, &reasonCode, &reason, &reference, &sourceHub, &sourceHubType, &generation); err != nil {
		t.Fatal(err)
	}
	if state != "active" || reasonCode != "401" || reason != second.Reason || reference != second.RemoteReference || sourceHub != second.HubID || sourceHubType != second.HubType || generation != 2 {
		t.Fatalf("new generation state=%s code=%s reason=%q reference=%q source=%s/%s generation=%d", state, reasonCode, reason, reference, sourceHub, sourceHubType, generation)
	}
	third := second
	third.RemoteReference = "429-again"
	third.ReasonCode = "429"
	third.Reason = "rate limited again"
	if activated, err := repository.suppressWorkspaceSupply(ctx, workspaceID, third, now.Add(4*time.Second)); err != nil || activated {
		t.Fatalf("401 to 429 upgrade activated=%v err=%v", activated, err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT state,reason_code,reason,source_reference,source_hub_id::text,source_hub_type,generation
		FROM workspace_supply_suppressions WHERE workspace_id=$1`, workspaceID).
		Scan(&state, &reasonCode, &reason, &reference, &sourceHub, &sourceHubType, &generation); err != nil {
		t.Fatal(err)
	}
	if state != "active" || reasonCode != "429" || reason != third.Reason || reference != third.RemoteReference || sourceHub != third.HubID || sourceHubType != third.HubType || generation != 2 {
		t.Fatalf("429 upgrade state=%s code=%s reason=%q reference=%q source=%s/%s generation=%d", state, reasonCode, reason, reference, sourceHub, sourceHubType, generation)
	}
}

func TestWorkspaceSuppressionCleanupDoesNotCrossOrganizations(t *testing.T) {
	database, repository, principal, sourceHubID := openWorkspaceSuppressionTestRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	otherPrincipal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Other Suppression Organization",
		Login:            "workspace-suppression-other-owner",
		Email:            "workspace-suppression-other-owner@example.test",
		DisplayName:      "Other Suppression Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	otherHubID := insertWorkspaceSuppressionTestHub(t, database, otherPrincipal.OrganizationID, "sub2api", "hub-suppression-other-org", now)
	workspaceID := "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff14"
	activated, err := repository.suppressWorkspaceSupply(ctx, workspaceID, workspaceSuppressionSource{
		HubID: sourceHubID, HubType: "sub2api", OrganizationID: principal.OrganizationID,
		HubPublicID: "hub-suppression-test", RemoteReference: "914",
		ReasonCode: "401", Reason: "disabled",
	}, now)
	if err != nil || !activated {
		t.Fatalf("activate scoped suppression=%v err=%v", activated, err)
	}
	var sourceJobs, otherJobs int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE hub.organization_id=$2::uuid),
		       count(*) FILTER (WHERE hub.organization_id=$3::uuid)
		FROM workspace_hub_cleanup_jobs job
		JOIN customer_hub_connections hub ON hub.id=job.hub_connection_id
		WHERE job.workspace_id=$1`, workspaceID, principal.OrganizationID, otherPrincipal.OrganizationID).
		Scan(&sourceJobs, &otherJobs); err != nil {
		t.Fatal(err)
	}
	if sourceJobs < 1 || otherJobs != 0 {
		t.Fatalf("cleanup jobs crossed organization boundary: source=%d other=%d hub=%s", sourceJobs, otherJobs, otherHubID)
	}
	// Repeated signals from another organization must not rewrite the active
	// generation's source. Otherwise the next round would trust that new source
	// and move cleanup across the organization boundary.
	for attempt := 0; attempt < 2; attempt++ {
		activated, err = repository.suppressWorkspaceSupply(ctx, workspaceID, workspaceSuppressionSource{
			HubID: otherHubID, HubType: "sub2api", OrganizationID: otherPrincipal.OrganizationID,
			HubPublicID: "hub-suppression-other-org", RemoteReference: "other-914",
			ReasonCode: "401", Reason: "same workspace reported elsewhere",
		}, now.Add(time.Duration(attempt+1)*time.Second))
		if err != nil || activated {
			t.Fatalf("cross-organization repeat %d activated=%v err=%v", attempt+1, activated, err)
		}
	}
	var persistedSource, persistedReference, persistedReason string
	if err := database.pool.QueryRow(ctx, `
		SELECT source_hub_id::text, source_reference, reason
		FROM workspace_supply_suppressions WHERE workspace_id=$1`, workspaceID).
		Scan(&persistedSource, &persistedReference, &persistedReason); err != nil {
		t.Fatal(err)
	}
	if persistedSource != sourceHubID || persistedReference != "914" || persistedReason != "disabled" {
		t.Fatalf("active suppression source drifted across organizations: source=%s reference=%s reason=%q", persistedSource, persistedReference, persistedReason)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM workspace_hub_cleanup_jobs job
		JOIN customer_hub_connections hub ON hub.id=job.hub_connection_id
		WHERE job.workspace_id=$1 AND hub.organization_id=$2::uuid`, workspaceID, otherPrincipal.OrganizationID).
		Scan(&otherJobs); err != nil {
		t.Fatal(err)
	}
	if otherJobs != 0 {
		t.Fatalf("repeated cross-organization signals created %d foreign cleanup jobs", otherJobs)
	}
}

func TestSafeWorkspaceSuppressionTextRedactsCredentialMaterial(t *testing.T) {
	secretValues := []string{
		"bearer-secret-123", "access-secret-456", "refresh-secret-789", "id-secret-000",
		"api-secret-111", "password-secret-222", "cookie-secret-333", "client-secret-444",
		"header-api-secret-555", "header-cookie-secret-666", "assigned-secret-777",
	}
	raw := `Bearer bearer-secret-123 {"access_token":"access-secret-456","api_key":"api-secret-111","password":"password-secret-222","cookie":"cookie-secret-333","client_secret":"client-secret-444"}
refresh_token=refresh-secret-789 id_token:id-secret-000 X-API-Key: header-api-secret-555
Cookie: session=header-cookie-secret-666; Path=/
password='assigned-secret-777'`
	got := safeWorkspaceSuppressionText(raw)
	for _, secret := range secretValues {
		if strings.Contains(got, secret) {
			t.Fatalf("suppression text leaked %q: %q", secret, got)
		}
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("suppression text was not visibly redacted: %q", got)
	}
	if gotErr := safeWorkspaceSuppressionError(errors.New(raw)); gotErr != got {
		t.Fatalf("suppression error redaction=%q, want %q", gotErr, got)
	}
}

func TestWorkspaceCleanupReclaimsExpiredLeaseAndRerunsAfterNewSignal(t *testing.T) {
	database, repository, principal, hubID := openWorkspaceSuppressionTestRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	workspaceID := "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff01"
	oldToken, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO workspace_supply_suppressions(
			workspace_id,state,reason_code,reason,source_hub_id,source_hub_type,
			source_reference,generation,detected_at,last_signal_at,updated_at
		) VALUES($1,'active','401','disabled',$2::uuid,'sub2api','101',1,$3,$3,$3)`,
		workspaceID, hubID, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO workspace_hub_cleanup_jobs(
			workspace_id,hub_connection_id,suppression_generation,state,attempt_count,
			next_attempt_at,lease_until,lease_token,created_at,updated_at
		) VALUES($1,$2::uuid,1,'running',1,$3,$3,$4::uuid,$3,$3)`,
		workspaceID, hubID, now.Add(-time.Minute), oldToken); err != nil {
		t.Fatal(err)
	}

	job, ok, err := repository.claimWorkspaceHubCleanup(ctx, now)
	if err != nil || !ok {
		t.Fatalf("claim stale cleanup ok=%v err=%v", ok, err)
	}
	if job.LeaseToken == oldToken || job.WorkspaceID != workspaceID || job.Generation != 1 {
		t.Fatalf("unexpected reclaimed job: %+v", job)
	}

	activated, err := repository.suppressWorkspaceSupply(ctx, workspaceID, workspaceSuppressionSource{
		HubID: hubID, HubType: "sub2api", OrganizationID: principal.OrganizationID,
		HubPublicID: "hub-suppression-test", RemoteReference: "101",
		ReasonCode: "401", Reason: "disabled again",
	}, now.Add(time.Second))
	if err != nil || activated {
		t.Fatalf("repeat suppression activated=%v err=%v", activated, err)
	}
	var state, leaseToken string
	var rerun bool
	if err := database.pool.QueryRow(ctx, `
		SELECT state,lease_token::text,rerun_requested
		FROM workspace_hub_cleanup_jobs
		WHERE workspace_id=$1 AND hub_connection_id=$2::uuid`, workspaceID, hubID).Scan(&state, &leaseToken, &rerun); err != nil {
		t.Fatal(err)
	}
	if state != "running" || leaseToken != job.LeaseToken || !rerun {
		t.Fatalf("running cleanup state=%q token=%q rerun=%v", state, leaseToken, rerun)
	}

	if err := repository.finishWorkspaceHubCleanup(ctx, job, 2, nil, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var completedAt *time.Time
	var deleted int
	if err := database.pool.QueryRow(ctx, `
		SELECT state,rerun_requested,completed_at,deleted_count
		FROM workspace_hub_cleanup_jobs
		WHERE workspace_id=$1 AND hub_connection_id=$2::uuid`, workspaceID, hubID).Scan(&state, &rerun, &completedAt, &deleted); err != nil {
		t.Fatal(err)
	}
	if state != "queued" || rerun || completedAt != nil || deleted != 2 {
		t.Fatalf("rerun cleanup state=%q rerun=%v completed=%v deleted=%d", state, rerun, completedAt, deleted)
	}
	if _, ok, err := repository.claimWorkspaceHubCleanup(ctx, now.Add(2*time.Second)); err != nil || !ok {
		t.Fatalf("claim requested rerun ok=%v err=%v", ok, err)
	}
}

func TestWorkspaceSuppressionQuarantinesNewSupplyAndRestoresPreviousState(t *testing.T) {
	database, repository, principal, hubID := openWorkspaceSuppressionTestRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	suppressedAt := now.Add(-2 * time.Minute)
	workspaceID := "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeff02"
	productCode := "workspace-suppression-test"
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Workspace Suppression Test", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 100, BillingBaseSeconds: 3600, Enabled: true,
	}, suppressedAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t)
	defer store.Close()
	seedRealSub2Inventory(t, database, store, productCode, workspaceID, "recover@example.test", 3600, suppressedAt.Add(-time.Minute))
	var identityID, fingerprint string
	if err := database.pool.QueryRow(ctx, `
		SELECT identity.id::text,revision.fingerprint
		FROM supply_identities identity
		JOIN supply_credential_revisions revision
		  ON revision.identity_id=identity.id AND revision.kind='session' AND revision.revoked_at IS NULL
		WHERE identity.workspace_external_id=$1
		  AND identity.canonical_email_normalized='recover@example.test'`, workspaceID).Scan(&identityID, &fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_identities SET current_fingerprint=$2,status='verifying'
		WHERE id=$1::uuid`, identityID, fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_units SET status='verifying' WHERE identity_id=$1::uuid`, identityID); err != nil {
		t.Fatal(err)
	}
	activated, err := repository.suppressWorkspaceSupply(ctx, workspaceID, workspaceSuppressionSource{
		HubID: hubID, HubType: "sub2api", OrganizationID: principal.OrganizationID,
		HubPublicID: "hub-suppression-test", RemoteReference: "202",
		ReasonCode: "401", Reason: "disabled",
	}, suppressedAt)
	if err != nil || !activated {
		t.Fatalf("activate suppression=%v err=%v", activated, err)
	}

	newIdentityID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	newUnitID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_identities(
			id,provider_code,provider_subject_id,provider_account_id,status,
			canonical_email_normalized,plan_type,workspace_external_id,first_seen_at,created_at,updated_at
		) VALUES($1,'openai',$2,$2,'ready','new@example.test','team',$3,$4,$4,$4)`,
		newIdentityID, supplyIdentityProviderSubject(workspaceID, "new@example.test"), workspaceID,
		now); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_units(
			id,identity_id,capability_code,status,effective_from,expires_at,created_at,updated_at
		) VALUES($1,$2,$3,'ready',$4,$5,$4,$4)`,
		newUnitID, newIdentityID, productCode, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var newIdentityState, newUnitState string
	if err := database.pool.QueryRow(ctx, `
		SELECT identity.status,unit.status
		FROM supply_identities identity
		JOIN supply_units unit ON unit.identity_id=identity.id
		WHERE identity.id=$1::uuid`, newIdentityID).Scan(&newIdentityState, &newUnitState); err != nil {
		t.Fatal(err)
	}
	if newIdentityState != "quarantined" || newUnitState != "quarantined" {
		t.Fatalf("new supply escaped suppression: identity=%s unit=%s", newIdentityState, newUnitState)
	}

	if _, err := database.pool.Exec(ctx, `
		UPDATE workspace_hub_cleanup_jobs
		SET state='succeeded',lease_until=NULL,lease_token=NULL,rerun_requested=FALSE,
		    completed_at=$3,updated_at=$3
		WHERE workspace_id=$1 AND hub_connection_id=$2::uuid`,
		workspaceID, hubID, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_account_health(
			identity_id,workspace_external_id,email_normalized,owner_operator_username,
			state,credential_fingerprint,last_checked_at,last_checked_by,
			credentials_updated_at,credentials_updated_by,created_at,updated_at
		) VALUES($2::uuid,$1,'recover@example.test','operator','healthy',$3,$4,'operator',$5,'operator',$5,$4)`,
		workspaceID, identityID, fingerprint, now.Add(-10*time.Second), now.Add(-30*time.Second)); err != nil {
		t.Fatal(err)
	}
	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := repository.maybeRestoreWorkspaceSuppressionAfterHealthyTx(ctx, tx, identityID, fingerprint, now)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !restored {
		t.Fatal("healthy 401 identity was not restored")
	}
	var suppressionState, identityState, unitState, reasonCode string
	if err := database.pool.QueryRow(ctx, `
		SELECT suppression.state,identity.status,unit.status
		FROM workspace_supply_suppressions suppression
		JOIN supply_identities identity ON identity.id=$2::uuid
		JOIN supply_units unit ON unit.identity_id=identity.id
		WHERE suppression.workspace_id=$1`, workspaceID, identityID).Scan(&suppressionState, &identityState, &unitState); err != nil {
		t.Fatal(err)
	}
	if suppressionState != "cleared" || identityState != "verifying" || unitState != "verifying" {
		t.Fatalf("restored state suppression=%s identity=%s unit=%s", suppressionState, identityState, unitState)
	}
	if err := database.pool.QueryRow(ctx, `SELECT status FROM supply_identities WHERE id=$1::uuid`, newIdentityID).Scan(&newIdentityState); err != nil {
		t.Fatal(err)
	}
	if newIdentityState != "quarantined" {
		t.Fatalf("unrepaired sibling state=%s, want quarantined", newIdentityState)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_identities SET status='ready',updated_at=$2 WHERE id=$1::uuid`,
		newIdentityID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_units SET status='ready',updated_at=$2 WHERE identity_id=$1::uuid`,
		newIdentityID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var siblingIdentityGeneration, siblingUnitGeneration int64
	if err := database.pool.QueryRow(ctx, `
		SELECT identity.status,identity.workspace_suppression_generation,
		       unit.status,unit.workspace_suppression_generation
		FROM supply_identities identity
		JOIN supply_units unit ON unit.identity_id=identity.id
		WHERE identity.id=$1::uuid`, newIdentityID).Scan(
		&newIdentityState, &siblingIdentityGeneration, &newUnitState, &siblingUnitGeneration,
	); err != nil {
		t.Fatal(err)
	}
	if newIdentityState != "quarantined" || newUnitState != "quarantined" ||
		siblingIdentityGeneration != 1 || siblingUnitGeneration != 1 {
		t.Fatalf("unrepaired sibling escaped tombstone identity=%s/%d unit=%s/%d",
			newIdentityState, siblingIdentityGeneration, newUnitState, siblingUnitGeneration)
	}

	postClearIdentityID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	postClearUnitID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_identities(
			id,provider_code,provider_subject_id,provider_account_id,status,
			canonical_email_normalized,plan_type,workspace_external_id,first_seen_at,created_at,updated_at
		) VALUES($1,'openai',$2,$2,'ready','post-clear@example.test','team',$3,$4,$4,$4)`,
		postClearIdentityID, supplyIdentityProviderSubject(workspaceID, "post-clear@example.test"), workspaceID,
		now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_units(
			id,identity_id,capability_code,status,effective_from,expires_at,created_at,updated_at
		) VALUES($1,$2,$3,'quarantined',$4,$5,$4,$4)`,
		postClearUnitID, postClearIdentityID, productCode, now.Add(2*time.Second), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var postClearIdentityState, postClearIdentityPrevious, postClearUnitState, postClearUnitPrevious string
	var postClearIdentityGeneration, postClearUnitGeneration int64
	if err := database.pool.QueryRow(ctx, `
		SELECT identity.status,identity.workspace_suppression_generation,
		       identity.workspace_suppression_previous_status,
		       unit.status,unit.workspace_suppression_generation,
		       unit.workspace_suppression_previous_status
		FROM supply_identities identity
		JOIN supply_units unit ON unit.identity_id=identity.id
		WHERE identity.id=$1::uuid`, postClearIdentityID).Scan(
		&postClearIdentityState, &postClearIdentityGeneration, &postClearIdentityPrevious,
		&postClearUnitState, &postClearUnitGeneration, &postClearUnitPrevious,
	); err != nil {
		t.Fatal(err)
	}
	if postClearIdentityState != "quarantined" || postClearUnitState != "quarantined" ||
		postClearIdentityGeneration != 1 || postClearUnitGeneration != 1 ||
		postClearIdentityPrevious != "ready" || postClearUnitPrevious != "quarantined" {
		t.Fatalf("post-clear supply escaped tombstone identity=%s/%d/%s unit=%s/%d/%s",
			postClearIdentityState, postClearIdentityGeneration, postClearIdentityPrevious,
			postClearUnitState, postClearUnitGeneration, postClearUnitPrevious)
	}

	reSuppressedAt := now.Add(5 * time.Minute)
	activated, err = repository.suppressWorkspaceSupply(ctx, workspaceID, workspaceSuppressionSource{
		HubID: hubID, HubType: "sub2api", OrganizationID: principal.OrganizationID,
		HubPublicID: "hub-suppression-test", RemoteReference: "203",
		ReasonCode: "429", Reason: "rate limited",
	}, reSuppressedAt)
	if err != nil || !activated {
		t.Fatalf("activate 429 suppression=%v err=%v", activated, err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_account_health
		SET state='healthy',credential_fingerprint=$2,last_checked_at=$3,
			credentials_updated_at=$4,updated_at=$3
		WHERE identity_id=$1::uuid`, identityID, fingerprint, reSuppressedAt.Add(2*time.Second), reSuppressedAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	tx, err = database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restored, err = repository.maybeRestoreWorkspaceSuppressionAfterHealthyTx(ctx, tx, identityID, fingerprint, reSuppressedAt.Add(3*time.Second))
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if restored {
		t.Fatal("healthy identity unexpectedly cleared 429 suppression")
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT suppression.state,suppression.reason_code,identity.status,unit.status
		FROM workspace_supply_suppressions suppression
		JOIN supply_identities identity ON identity.id=$2::uuid
		JOIN supply_units unit ON unit.identity_id=identity.id
		WHERE suppression.workspace_id=$1`, workspaceID, identityID).
		Scan(&suppressionState, &reasonCode, &identityState, &unitState); err != nil {
		t.Fatal(err)
	}
	if suppressionState != "active" || reasonCode != "429" || identityState != "quarantined" || unitState != "quarantined" {
		t.Fatalf("healthy 429 restore changed state suppression=%s reason=%s identity=%s unit=%s", suppressionState, reasonCode, identityState, unitState)
	}
}

func assertWorkspaceSuppressionMissing(t *testing.T, database *SupplyPostgres, workspaceID string) {
	t.Helper()
	var count int
	if err := database.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM workspace_supply_suppressions WHERE workspace_id=$1`,
		normalizeHubWorkspaceID(workspaceID)).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("workspace %s was unexpectedly suppressed", workspaceID)
	}
}

func insertWorkspaceSuppressionTestHub(
	t *testing.T,
	database *SupplyPostgres,
	organizationID, hubType, publicID string,
	now time.Time,
) string {
	t.Helper()
	hubID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(context.Background(), `
		INSERT INTO customer_hub_connections(
			id,organization_id,public_id,hub_type,label,base_url,api_key_cipher,
			live_push_enabled,created_at,updated_at
		) VALUES($1,$2::uuid,$3,$4,$3,'https://hub.example.test',decode('01','hex'),TRUE,$5,$5)`,
		hubID, organizationID, publicID, hubType, now.UTC()); err != nil {
		t.Fatal(err)
	}
	return hubID
}

func seedWorkspaceSuppressionWarrantyBinding(
	t *testing.T,
	database *SupplyPostgres,
	organizationID, hubID, workspaceID, remoteReference string,
	now time.Time,
) {
	t.Helper()
	identityID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	unitID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	batchID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	itemID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	warrantyID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	email := "binding-" + strings.ToLower(identityID) + "@example.test"
	ctx := context.Background()
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_identities(
			id,provider_code,provider_subject_id,provider_account_id,status,
			canonical_email_normalized,plan_type,workspace_external_id,first_seen_at,created_at,updated_at
		) VALUES($1,'openai',$2,$2,'ready',$3,'team',$4,$5,$5,$5)`,
		identityID, supplyIdentityProviderSubject(workspaceID, email), email, workspaceID, now.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_units(
			id,identity_id,capability_code,status,effective_from,expires_at,created_at,updated_at
		) VALUES($1,$2,'workspace-binding-test','delivered',$3,$4,$3,$3)`,
		unitID, identityID, now.UTC(), now.Add(time.Hour).UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_delivery_batches(
			id,public_id,requested_quantity,state,created_at,updated_at
		) VALUES($1,$2,1,'completed',$3,$3)`, batchID, "binding-"+batchID, now.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_delivery_items(
			id,batch_id,ordinal,supply_unit_id,state,effective_seconds,charged_fen,
			workspace_id_snapshot,identity_id_snapshot,created_at,updated_at
		) VALUES($1,$2,1,$3,'delivered',3600,0,$4,$5,$6,$6)`,
		itemID, batchID, unitID, workspaceID, identityID, now.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_delivery_warranties(
			id,delivery_item_id,hub_id,organization_id,hub_account_id,
			email_normalized,workspace_external_id,warranty_expires_at,state,
			next_check_at,created_at,updated_at
		) VALUES($1,$2,$3::uuid,$4::uuid,$5,$6,$7,$8,'healthy',$8,$9,$9)`,
		warrantyID, itemID, hubID, organizationID, remoteReference, email, workspaceID,
		now.Add(time.Hour).UTC(), now.UTC()); err != nil {
		t.Fatal(err)
	}
}

func openWorkspaceSuppressionTestRepository(t *testing.T) (*SupplyPostgres, *CustomerRepository, CustomerPrincipal, string) {
	t.Helper()
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Workspace Suppression Customer",
		Login:            "workspace-suppression-owner",
		Email:            "workspace-suppression-owner@example.test",
		DisplayName:      "Workspace Suppression Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	hubID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_hub_connections(
			id,organization_id,public_id,hub_type,label,base_url,api_key_cipher,
			live_push_enabled,created_at,updated_at
		) VALUES($1,$2,'hub-suppression-test','sub2api','suppression-test',
		         'https://hub.example.test',decode('01','hex'),TRUE,$3,$3)`,
		hubID, principal.OrganizationID, now); err != nil {
		t.Fatal(err)
	}
	return database, repository, principal, hubID
}
