package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDeliveryWarrantyRepairsDeliveredSub2AccountEndToEnd(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_DELIVERY_WARRANTY_ENABLED", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))

	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		productCode  = "warranty-sub2"
		email        = "warranty-repair@example.test"
		workspaceID  = "workspace-warranty-repair"
		oldRefresh   = "old-refresh-token"
		newRefresh   = "rotated-refresh-token"
		oldIDToken   = "old-id-token"
		newIDToken   = "new-id-token"
		hubAPIKey    = "hub-management-key"
		hubAccountID = int64(71)
	)
	oldAccess := supplyUploadTestJWT(t, map[string]any{
		"email": email,
		"exp":   now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": workspaceID,
		},
	})
	newAccess := supplyUploadTestJWT(t, map[string]any{
		"email": email,
		"exp":   now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": workspaceID,
		},
	})
	oldFingerprint := supplyCredentialFingerprint(oldAccess, oldRefresh, oldIDToken)
	newFingerprint := supplyCredentialFingerprint(newAccess, newRefresh, newIDToken)

	hubState := &deliveryWarrantyIntegrationHub{
		email:       email,
		workspaceID: workspaceID,
		apiKey:      hubAPIKey,
		accountID:   hubAccountID,
		oldAccess:   oldAccess,
		newAccess:   newAccess,
		oldRefresh:  oldRefresh,
		newRefresh:  newRefresh,
		newIDToken:  newIDToken,
	}
	hubServer := httptest.NewTLSServer(http.HandlerFunc(hubState.serveHTTP))
	defer hubServer.Close()

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Warranty Integration",
		Email:            "warranty-customer@example.test",
		DisplayName:      "Warranty Customer",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Warranty Sub2", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "warranty_integration_test",
	}, now); err != nil {
		t.Fatal(err)
	}
	seedWarrantySub2Inventory(t, database, store, productCode, workspaceID, email, oldAccess, oldRefresh, oldIDToken, oldFingerprint, now)

	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "warranty-delivery-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	taken, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if taken.Status != "completed" || taken.Order.State != "completed" || taken.ChargedFen <= 0 {
		t.Fatalf("delivered order = %#v", taken)
	}

	enabled := true
	hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "warranty-hub", BaseURL: hubServer.URL,
		APIKey: hubAPIKey, GroupIDs: []int{7}, AccountConcurrency: 1,
		UpdateExisting: &enabled, LivePushEnabled: &enabled,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	push, err := repository.PushPickupOrderToHub(ctx, principal, order.PublicID, hub.PublicID, now.Add(4*time.Second), hubServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	if push.State != "succeeded" || push.Succeeded != 1 {
		t.Fatalf("initial Hub push = %#v", push)
	}

	var balanceBefore int64
	var ledgerBefore, captureBefore int
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, principal.OrganizationID).Scan(&balanceBefore); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_wallet_ledger ledger JOIN customer_wallets wallet ON wallet.id=ledger.wallet_id WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&ledgerBefore); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_wallet_ledger ledger JOIN customer_wallets wallet ON wallet.id=ledger.wallet_id WHERE wallet.organization_id=$1 AND ledger.kind='capture'`, principal.OrganizationID).Scan(&captureBefore); err != nil {
		t.Fatal(err)
	}

	refresher := NewCodexRefreshClient(hubServer.Client(), hubServer.URL+"/oauth/token")
	processed, err := repository.ProcessDeliveryWarrantyRound(ctx, now.Add(5*time.Second), hubServer.Client(), refresher)
	if err != nil {
		t.Fatal(err)
	}
	if processed != 1 {
		t.Fatalf("processed warranties = %d, want 1", processed)
	}

	state := hubState.snapshot()
	if state.failure != "" {
		t.Fatal(state.failure)
	}
	if state.imports != 1 || state.applyCredentials != 1 || state.tests != 2 || state.details < 2 || state.refreshes != 1 {
		t.Fatalf("Hub/OAuth calls imports=%d apply_credentials=%d tests=%d details=%d refreshes=%d", state.imports, state.applyCredentials, state.tests, state.details, state.refreshes)
	}
	if state.repairCredentialType != "oauth" || state.repairAccessToken != newAccess || state.repairRefreshToken != newRefresh || state.repairIDToken != newIDToken || normalizedEmail(state.repairEmail) != email || state.repairWorkspaceID != workspaceID {
		t.Fatalf("repair credential payload type=%q access=%v refresh=%v id=%v email=%q workspace=%q", state.repairCredentialType, state.repairAccessToken == newAccess, state.repairRefreshToken == newRefresh, state.repairIDToken == newIDToken, state.repairEmail, state.repairWorkspaceID)
	}

	secrets, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(workspaceID, email)})
	if err != nil {
		t.Fatal(err)
	}
	if len(secrets) != 1 {
		t.Fatalf("stored repaired accounts = %d, want 1", len(secrets))
	}
	for key, want := range map[string]string{
		"access_token":  newAccess,
		"refresh_token": newRefresh,
		"id_token":      newIDToken,
	} {
		got, err := sub2AccountCredentialString(secrets[0].Account, key)
		if err != nil || got != want {
			t.Fatalf("stored %s = %q, err=%v", key, got, err)
		}
	}

	var oldRevokedAt *time.Time
	if err := database.pool.QueryRow(ctx, `SELECT revoked_at FROM supply_credential_revisions WHERE fingerprint=$1`, oldFingerprint).Scan(&oldRevokedAt); err != nil {
		t.Fatal(err)
	}
	if oldRevokedAt == nil {
		t.Fatal("old credential revision was not revoked")
	}
	var activeFingerprint string
	var activeRevisionCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT min(fingerprint), count(*)
		FROM supply_credential_revisions revision
		JOIN supply_identities identity ON identity.id=revision.identity_id
		WHERE identity.workspace_external_id=$1 AND revision.kind='session' AND revision.revoked_at IS NULL`, workspaceID).Scan(&activeFingerprint, &activeRevisionCount); err != nil {
		t.Fatal(err)
	}
	if activeRevisionCount != 1 || activeFingerprint != newFingerprint {
		t.Fatalf("active credential revisions=%d fingerprint=%s, want 1/%s", activeRevisionCount, activeFingerprint, newFingerprint)
	}

	var warrantyState, warrantyEmail, warrantyWorkspace, warrantyFingerprint string
	var repairCount, unauthorizedCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT state, email_normalized, workspace_external_id,
		       COALESCE(current_credential_fingerprint,''), repair_count, consecutive_unauthorized
		FROM customer_delivery_warranties`).Scan(
		&warrantyState, &warrantyEmail, &warrantyWorkspace, &warrantyFingerprint, &repairCount, &unauthorizedCount,
	); err != nil {
		t.Fatal(err)
	}
	if warrantyState != "healthy" || warrantyEmail != email || warrantyWorkspace != workspaceID || warrantyFingerprint != newFingerprint || repairCount != 1 || unauthorizedCount != 0 {
		t.Fatalf("warranty state=%s email=%s workspace=%s fingerprint=%s repairs=%d unauthorized=%d", warrantyState, warrantyEmail, warrantyWorkspace, warrantyFingerprint, repairCount, unauthorizedCount)
	}
	var repairState, sourceFingerprint, targetFingerprint string
	var repairCompletedAt *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT state, source_credential_fingerprint, COALESCE(target_credential_fingerprint,''), completed_at
		FROM customer_delivery_warranty_repairs`).Scan(&repairState, &sourceFingerprint, &targetFingerprint, &repairCompletedAt); err != nil {
		t.Fatal(err)
	}
	if repairState != "succeeded" || sourceFingerprint != oldFingerprint || targetFingerprint != newFingerprint || repairCompletedAt == nil {
		t.Fatalf("repair state=%s source=%s target=%s completed=%v", repairState, sourceFingerprint, targetFingerprint, repairCompletedAt)
	}

	var balanceAfter int64
	var ledgerAfter, captureAfter int
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, principal.OrganizationID).Scan(&balanceAfter); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_wallet_ledger ledger JOIN customer_wallets wallet ON wallet.id=ledger.wallet_id WHERE wallet.organization_id=$1`, principal.OrganizationID).Scan(&ledgerAfter); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_wallet_ledger ledger JOIN customer_wallets wallet ON wallet.id=ledger.wallet_id WHERE wallet.organization_id=$1 AND ledger.kind='capture'`, principal.OrganizationID).Scan(&captureAfter); err != nil {
		t.Fatal(err)
	}
	if balanceAfter != balanceBefore || ledgerAfter != ledgerBefore || captureAfter != captureBefore {
		t.Fatalf("warranty repair charged customer: balance %d->%d ledger %d->%d capture %d->%d", balanceBefore, balanceAfter, ledgerBefore, ledgerAfter, captureBefore, captureAfter)
	}

	var warrantyID string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text
		FROM customer_delivery_warranties
		LIMIT 1`).Scan(&warrantyID); err != nil {
		t.Fatal(err)
	}
	delayedAt := now.Add(10 * time.Second)
	const delayedLeaseToken = "00000000-0000-4000-8000-000000000071"
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_delivery_warranty_repairs
		SET state='verifying', target_credential_fingerprint=$2,
		    updated_at=$3, completed_at=NULL
		WHERE warranty_id=$1::uuid`, warrantyID, newFingerprint, delayedAt.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_delivery_warranties
		SET state='verifying', lease_token=$2::uuid, lease_until=$3,
		    updated_at=$4, version=version+1
		WHERE id=$1::uuid`, warrantyID, delayedLeaseToken, delayedAt.Add(-time.Second), delayedAt.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := repository.completeActiveWarrantyRepair(ctx, warrantyID, fmt.Sprint(hubAccountID), delayedAt); err != nil {
		t.Fatal(err)
	}
	var delayedRepairState string
	var remainingLeaseToken *string
	var remainingLeaseUntil *time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT repair.state, warranty.lease_token::text, warranty.lease_until
		FROM customer_delivery_warranties warranty
		JOIN customer_delivery_warranty_repairs repair ON repair.warranty_id=warranty.id
		WHERE warranty.id=$1::uuid`, warrantyID).Scan(&delayedRepairState, &remainingLeaseToken, &remainingLeaseUntil); err != nil {
		t.Fatal(err)
	}
	if delayedRepairState != "succeeded" || remainingLeaseToken != nil || remainingLeaseUntil != nil {
		t.Fatalf("delayed completion state=%s lease_token=%v lease_until=%v", delayedRepairState, remainingLeaseToken, remainingLeaseUntil)
	}
	if err := repository.markDeliveryWarranty(
		ctx, warrantyID, "healthy", fmt.Sprint(hubAccountID), "", http.StatusOK,
		delayedAt.Add(deliveryWarrantyPollInterval), delayedAt, true,
	); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM customer_delivery_warranties WHERE id=$1::uuid`, warrantyID).Scan(&warrantyState); err != nil {
		t.Fatal(err)
	}
	if warrantyState != "healthy" {
		t.Fatalf("warranty state after delayed completion=%s, want healthy", warrantyState)
	}

	// A callback waiting for the account mutation lock must not hold the
	// warranty row lock. Manual propagation takes these locks in the opposite
	// direction, so taking FOR UPDATE first would deadlock both paths.
	lockConnection, err := database.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockConnection.Release()
	mutationKey := supplyAccountMutationLockKey(workspaceID, email)
	if _, err := lockConnection.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1,0))`, mutationKey); err != nil {
		t.Fatal(err)
	}
	lockHeld := true
	defer func() {
		if lockHeld {
			_, _ = lockConnection.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1,0))`, mutationKey)
		}
	}()
	completionCtx, cancelCompletion := context.WithTimeout(ctx, 10*time.Second)
	defer cancelCompletion()
	completionDone := make(chan error, 1)
	go func() {
		completionDone <- repository.completeActiveWarrantyRepair(
			completionCtx, warrantyID, fmt.Sprint(hubAccountID), delayedAt.Add(time.Second),
		)
	}()

	waitingForAdvisory := false
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		if err := database.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE pid<>pg_backend_pid()
				  AND wait_event_type='Lock'
				  AND wait_event='advisory'
				  AND query ILIKE '%pg_advisory_xact_lock%'
			)`).Scan(&waitingForAdvisory); err != nil {
			t.Fatal(err)
		}
		if waitingForAdvisory {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var rowUpdateErr error
	if waitingForAdvisory {
		updateCtx, cancelUpdate := context.WithTimeout(ctx, 2*time.Second)
		_, rowUpdateErr = database.pool.Exec(updateCtx, `
			UPDATE customer_delivery_warranties
			SET updated_at=updated_at
			WHERE id=$1::uuid`, warrantyID)
		cancelUpdate()
	}
	_, unlockErr := lockConnection.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1,0))`, mutationKey)
	lockHeld = false
	completionErr := <-completionDone
	if !waitingForAdvisory {
		t.Fatal("warranty completion did not wait on the account mutation advisory lock")
	}
	if rowUpdateErr != nil {
		t.Fatalf("warranty callback held the row lock while waiting for advisory lock: %v", rowUpdateErr)
	}
	if unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if completionErr != nil {
		t.Fatal(completionErr)
	}
}

func TestDeliveryWarrantyRefreshIsClaimableWhenHubApplyFails(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_DELIVERY_WARRANTY_ENABLED", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))

	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		productCode = "warranty-recovery-before-hub"
		email       = "warranty-hub-failure@example.test"
		workspaceID = "workspace-warranty-hub-failure"
		oldRefresh  = "hub-failure-old-refresh"
		newRefresh  = "hub-failure-new-refresh"
		oldIDToken  = "hub-failure-old-id"
		newIDToken  = "hub-failure-new-id"
		hubAPIKey   = "hub-failure-management-key"
	)
	oldAccess := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"exp":                         now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	newAccess := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"exp":                         now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	oldFingerprint := supplyCredentialFingerprint(oldAccess, oldRefresh, oldIDToken)
	hubState := &deliveryWarrantyIntegrationHub{
		email: email, workspaceID: workspaceID, apiKey: hubAPIKey, accountID: 72,
		oldAccess: oldAccess, newAccess: newAccess,
		oldRefresh: oldRefresh, newRefresh: newRefresh, newIDToken: newIDToken,
		failApply: true,
	}
	hubServer := httptest.NewTLSServer(http.HandlerFunc(hubState.serveHTTP))
	defer hubServer.Close()

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Warranty Hub Failure", Email: "hub-failure-owner@example.test",
		DisplayName: "Hub Failure Owner", Password: "hub-failure-integration-password",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Warranty Hub Failure", FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "warranty_hub_failure",
	}, now); err != nil {
		t.Fatal(err)
	}
	seedWarrantySub2Inventory(
		t, database, store, productCode, workspaceID, email,
		oldAccess, oldRefresh, oldIDToken, oldFingerprint, now,
	)
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "warranty-hub-failure-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	enabled := true
	hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "hub-failure", BaseURL: hubServer.URL,
		APIKey: hubAPIKey, GroupIDs: []int{7}, AccountConcurrency: 1,
		UpdateExisting: &enabled, LivePushEnabled: &enabled,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if pushed, err := repository.PushPickupOrderToHub(
		ctx, principal, order.PublicID, hub.PublicID, now.Add(4*time.Second), hubServer.Client(),
	); err != nil || pushed.State != "succeeded" {
		t.Fatalf("initial Hub push=%#v err=%v", pushed, err)
	}
	refresher := NewCodexRefreshClient(hubServer.Client(), hubServer.URL+"/oauth/token")
	processed, processErr := repository.ProcessDeliveryWarrantyRound(
		ctx, now.Add(5*time.Second), hubServer.Client(), refresher,
	)
	if processed != 1 || processErr != nil {
		t.Fatalf("Hub apply failure processed=%d err=%v, want 1/nil after retry scheduling", processed, processErr)
	}
	if snapshot := hubState.snapshot(); snapshot.applyCredentials != 1 || snapshot.tests != 1 {
		t.Fatalf("Hub failure calls apply/tests=%d/%d, want 1/1", snapshot.applyCredentials, snapshot.tests)
	}
	page, err := repository.ListCredentialRecoveries(
		ctx, principal, "claimable", "", 50, now.Add(6*time.Second),
	)
	if err != nil || len(page.Recoveries) != 1 || page.Recoveries[0].ClaimTicket == "" {
		t.Fatalf("claimable after Hub failure page=%#v err=%v", page, err)
	}
	claimed, err := repository.ClaimCredentialRecovery(
		ctx, principal, page.Recoveries[0].RecoveryID, page.Recoveries[0].ClaimTicket,
		"claim-before-hub-retry", now.Add(7*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	var document Sub2Document
	if err := json.Unmarshal(claimed.Payload, &document); err != nil || len(document.Accounts) != 1 {
		t.Fatalf("claimed payload accounts=%d err=%v", len(document.Accounts), err)
	}
	claimedRefresh, err := sub2AccountCredentialString(document.Accounts[0], "refresh_token")
	if err != nil || claimedRefresh != newRefresh {
		t.Fatalf("claim before Hub retry refresh=%q err=%v", claimedRefresh, err)
	}
}

type deliveryWarrantyIntegrationHub struct {
	mu sync.Mutex

	email, workspaceID, apiKey                string
	oldAccess, newAccess                      string
	oldRefresh, newRefresh                    string
	newIDToken                                string
	accountID                                 int64
	imports, applyCredentials, tests, details int
	refreshes                                 int
	repairCredentialType                      string
	repairAccessToken                         string
	repairRefreshToken                        string
	repairIDToken                             string
	repairEmail                               string
	repairWorkspaceID                         string
	failApply                                 bool
	failure                                   string
}

type deliveryWarrantyIntegrationHubSnapshot struct {
	imports, applyCredentials, tests, details, refreshes int
	repairCredentialType                                 string
	repairAccessToken                                    string
	repairRefreshToken                                   string
	repairIDToken                                        string
	repairEmail                                          string
	repairWorkspaceID                                    string
	failure                                              string
}

func (hub *deliveryWarrantyIntegrationHub) snapshot() deliveryWarrantyIntegrationHubSnapshot {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return deliveryWarrantyIntegrationHubSnapshot{
		imports: hub.imports, applyCredentials: hub.applyCredentials, tests: hub.tests, details: hub.details, refreshes: hub.refreshes,
		repairCredentialType: hub.repairCredentialType, repairAccessToken: hub.repairAccessToken,
		repairRefreshToken: hub.repairRefreshToken, repairIDToken: hub.repairIDToken,
		repairEmail: hub.repairEmail, repairWorkspaceID: hub.repairWorkspaceID, failure: hub.failure,
	}
}

func (hub *deliveryWarrantyIntegrationHub) fail(format string, args ...any) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.failure == "" {
		hub.failure = fmt.Sprintf(format, args...)
	}
}

func (hub *deliveryWarrantyIntegrationHub) serveHTTP(w http.ResponseWriter, request *http.Request) {
	if request.URL.Path != "/oauth/token" && request.Header.Get("x-api-key") != hub.apiKey {
		hub.fail("Hub request %s %s used wrong x-api-key", request.Method, request.URL.Path)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case serveSub2MonitorGroupAPI(w, request):
		return
	case request.Method == http.MethodPost && request.URL.Path == sub2ImportPath:
		hub.handleImport(w, request)
	case request.Method == http.MethodPost && request.URL.Path == fmt.Sprintf("%s/%d/apply-oauth-credentials", sub2HealthPath, hub.accountID):
		hub.handleApplyOAuthCredentials(w, request)
	case request.Method == http.MethodPost && request.URL.Path == fmt.Sprintf("%s/%d/schedulable", sub2HealthPath, hub.accountID):
		hub.handleEnableSchedulable(w, request)
	case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":{"items":[{"id":%d,"name":%q,"status":"error","schedulable":false,"email":%q,"error_message":"API returned 401: Unauthorized","has_refresh_token":true}],"total":1,"pages":1}}`, hub.accountID, hub.email, hub.email)
	case request.Method == http.MethodGet && request.URL.Path == fmt.Sprintf("%s/%d", sub2HealthPath, hub.accountID):
		hub.mu.Lock()
		hub.details++
		hub.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":{"id":%d,"name":%q,"status":"error","schedulable":false,"email":%q,"workspace_id":%q,"error_message":"API returned 401: Unauthorized","has_refresh_token":true}}`, hub.accountID, hub.email, hub.email, hub.workspaceID)
	case request.Method == http.MethodPost && request.URL.Path == fmt.Sprintf("%s/%d%s", sub2HealthPath, hub.accountID, sub2AccountTestPathSuffix):
		hub.mu.Lock()
		hub.tests++
		testNumber := hub.tests
		hub.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if testNumber == 1 {
			_, _ = fmt.Fprint(w, "data: {\"type\":\"error\",\"error\":{\"message\":\"API returned 401: Unauthorized\"}}\n\ndata: {\"type\":\"test_complete\",\"success\":false}\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"type\":\"test_complete\",\"success\":true}\n\n")
	case request.Method == http.MethodPut && strings.HasPrefix(request.URL.Path, sub2HealthPath+"/"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	case request.Method == http.MethodPost && request.URL.Path == "/oauth/token":
		hub.handleRefresh(w, request)
	default:
		hub.fail("unexpected Hub/OAuth request %s %s", request.Method, request.URL.Path)
		http.NotFound(w, request)
	}
}

func (hub *deliveryWarrantyIntegrationHub) handleImport(w http.ResponseWriter, request *http.Request) {
	var payload struct {
		Content        string `json:"content"`
		UpdateExisting bool   `json:"update_existing"`
	}
	if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
		hub.fail("decode import payload: %v", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	var account struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Email        string `json:"email"`
	}
	if err := json.Unmarshal([]byte(payload.Content), &account); err != nil {
		hub.fail("decode imported account: %v", err)
		http.Error(w, "bad account", http.StatusBadRequest)
		return
	}
	hub.mu.Lock()
	hub.imports++
	importNumber := hub.imports
	hub.mu.Unlock()
	if !payload.UpdateExisting {
		hub.fail("import %d omitted update_existing=true", importNumber)
	}
	if normalizedEmail(account.Email) != normalizedEmail(hub.email) {
		hub.fail("import %d email=%q, want %q", importNumber, account.Email, hub.email)
	}
	if importNumber == 1 && account.AccessToken != hub.oldAccess {
		hub.fail("initial import did not contain old access token")
	}
	if importNumber != 1 {
		hub.fail("repair unexpectedly reused codex-session import; import number=%d", importNumber)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"data":{"created":1,"updated":0,"failed":0,"account_id":%d}}`, hub.accountID)
}

func (hub *deliveryWarrantyIntegrationHub) handleApplyOAuthCredentials(w http.ResponseWriter, request *http.Request) {
	var payload struct {
		Type        string `json:"type"`
		Credentials struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			IDToken      string `json:"id_token"`
			Email        string `json:"email"`
			WorkspaceID  string `json:"workspace_id"`
		} `json:"credentials"`
	}
	if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
		hub.fail("decode apply-oauth-credentials payload: %v", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	hub.mu.Lock()
	hub.applyCredentials++
	hub.repairCredentialType = payload.Type
	hub.repairAccessToken = payload.Credentials.AccessToken
	hub.repairRefreshToken = payload.Credentials.RefreshToken
	hub.repairIDToken = payload.Credentials.IDToken
	hub.repairEmail = payload.Credentials.Email
	hub.repairWorkspaceID = payload.Credentials.WorkspaceID
	failApply := hub.failApply
	hub.mu.Unlock()
	if failApply {
		http.Error(w, "temporary Hub apply failure", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"data":{"id":%d,"updated":true}}`, hub.accountID)
}

func (hub *deliveryWarrantyIntegrationHub) handleEnableSchedulable(w http.ResponseWriter, request *http.Request) {
	var payload map[string]any
	if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
		hub.fail("decode enable-schedulable payload: %v", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	if payload["schedulable"] != true {
		hub.fail("enable-schedulable omitted schedulable=true: %#v", payload)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"data":{"id":%d,"schedulable":true}}`, hub.accountID)
}

func (hub *deliveryWarrantyIntegrationHub) handleRefresh(w http.ResponseWriter, request *http.Request) {
	if err := request.ParseForm(); err != nil {
		hub.fail("parse OAuth refresh form: %v", err)
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	hub.mu.Lock()
	hub.refreshes++
	hub.mu.Unlock()
	if request.Form.Get("grant_type") != "refresh_token" || request.Form.Get("refresh_token") != hub.oldRefresh {
		hub.fail("OAuth refresh form=%s", url.Values(request.Form).Encode())
		http.Error(w, "invalid_grant", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": hub.newAccess, "refresh_token": hub.newRefresh,
		"id_token": hub.newIDToken, "token_type": "Bearer", "expires_in": 3600,
	})
}

func seedWarrantySub2Inventory(t *testing.T, database *SupplyPostgres, store *Store, productCode, workspaceID, email, accessToken, refreshToken, idToken, fingerprint string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	accountJSON, err := json.Marshal(map[string]any{
		"name": email, "type": "codex", "platform": "openai",
		"credentials": map[string]any{
			"email": email, "workspace_id": workspaceID, "access_token": accessToken,
			"refresh_token": refreshToken, "id_token": idToken,
			"expires_at": now.Add(time.Hour).Unix(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, workspaceID, email, accountJSON, now.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	identityID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	credentialID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	unitID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_identities(id, provider_code, provider_subject_id, provider_account_id, status,
			canonical_email_normalized, plan_type, workspace_external_id, first_seen_at, created_at, updated_at)
		VALUES ($1,'openai',$2,$2,'ready',$3,'team',$4,$5,$5,$5)`,
		identityID, supplyIdentityProviderSubject(workspaceID, email), normalizedEmail(email), workspaceID, now.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_credential_revisions(id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, created_at)
		VALUES ($1,$2,'session',$3,$4,$5,$6,$6)`, credentialID, identityID, sub2PersonSecretRef(workspaceID, email), strings.ToLower(fingerprint), now.Add(time.Hour).UTC(), now.UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_units(id, identity_id, capability_code, status, effective_from, expires_at, created_at, updated_at)
		VALUES ($1,$2,$3,'ready',$4,$5,$4,$4)`, unitID, identityID, productCode, now.UTC(), now.Add(time.Hour).UTC()); err != nil {
		t.Fatal(err)
	}
}
