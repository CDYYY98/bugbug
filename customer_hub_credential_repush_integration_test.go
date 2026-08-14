package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCredentialRepushAppliesLatestFingerprintAndStaysReadyOnReupdate(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "0")
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY", "16")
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
		productCode  = "repush-sub2"
		email        = "repush@example.test"
		workspaceID  = "workspace-credential-repush"
		hubAPIKey    = "repush-hub-key"
		hubAccountID = int64(88)
		refresh1     = "refresh-token-v1"
		refresh2     = "refresh-token-v2"
		refresh3     = "refresh-token-v3"
		id1          = "id-token-v1"
		id2          = "id-token-v2"
		id3          = "id-token-v3"
	)
	access1 := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	access2 := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	access3 := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(3 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	fp1 := supplyCredentialFingerprint(access1, refresh1, id1)
	fp2 := supplyCredentialFingerprint(access2, refresh2, id2)
	fp3 := supplyCredentialFingerprint(access3, refresh3, id3)

	hub := &credentialRepushIntegrationHub{
		email: email, workspaceID: workspaceID, apiKey: hubAPIKey, accountID: hubAccountID,
	}
	hubServer := httptest.NewTLSServer(http.HandlerFunc(hub.serveHTTP))
	defer hubServer.Close()

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Repush Integration",
		Email:            "repush-customer@example.test",
		DisplayName:      "Repush Customer",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Repush Sub2", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "repush_integration",
	}, now); err != nil {
		t.Fatal(err)
	}
	seedWarrantySub2Inventory(t, database, store, productCode, workspaceID, email, access1, refresh1, id1, fp1, now)

	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "repush-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	enabled := true
	hubConn, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "repush-hub", BaseURL: hubServer.URL,
		APIKey: hubAPIKey, GroupIDs: []int{7}, AccountConcurrency: 8,
		UpdateExisting: &enabled, LivePushEnabled: &enabled,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	push, err := repository.PushPickupOrderToHub(ctx, principal, order.PublicID, hubConn.PublicID, now.Add(4*time.Second), hubServer.Client())
	if err != nil || push.State != "succeeded" || push.Succeeded != 1 {
		t.Fatalf("initial push = %#v err=%v", push, err)
	}
	if _, err := repository.syncDeliveryWarranties(ctx, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: productCode, LowWatermark: 1, TargetWatermark: 5,
		ReplenishLimit: 10, ReplenishOnETA: true, ForecastLeadMinutes: 30,
		ScheduleIntervalMinutes: 50, ScheduleQuantity: 1, PollIntervalSeconds: 60,
		ExecutionMode: "live", HubID: hubConn.PublicID, LivePush: true,
		MaxBudgetFen: 5000, PreferFreshQueue: true, FreshWindowMinutes: 20,
		AutoRepushOnCredentialUpdate: true, CooldownMinutes: 15,
	}, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}

	var identityID string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text FROM supply_identities
		WHERE workspace_external_id=$1 AND canonical_email_normalized=$2`, workspaceID, email).Scan(&identityID); err != nil {
		t.Fatal(err)
	}

	rotateRepushCredential(t, ctx, database, store, identityID, workspaceID, email, access2, refresh2, id2, fp2, now.Add(7*time.Second))
	enqueued, err := repository.EnqueueCredentialRepushForUpdatedIdentities(ctx, []credentialRepushIdentity{
		{IdentityID: identityID, Fingerprint: fp2},
	}, "", now.Add(8*time.Second))
	if err != nil || enqueued != 1 {
		t.Fatalf("enqueue fp2 = %d err=%v", enqueued, err)
	}
	processed, err := repository.ProcessCredentialRepushRound(ctx, now.Add(9*time.Second), hubServer.Client())
	if err != nil || processed < 1 {
		t.Fatalf("process fp2 processed=%d err=%v", processed, err)
	}
	assertRepushJobState(t, ctx, database, fp2, "succeeded")
	assertWarrantyFingerprint(t, ctx, database, fp2)
	if applies, _ := hub.snapshot(); applies != 1 {
		t.Fatalf("hub applies=%d want 1", applies)
	}

	again, err := repository.EnqueueCredentialRepushForUpdatedIdentities(ctx, []credentialRepushIdentity{
		{IdentityID: identityID, Fingerprint: fp2},
	}, "", now.Add(10*time.Second))
	if err != nil || again != 0 {
		t.Fatalf("re-enqueue same fp = %d err=%v", again, err)
	}

	rotateRepushCredential(t, ctx, database, store, identityID, workspaceID, email, access3, refresh3, id3, fp3, now.Add(11*time.Second))
	enqueued, err = repository.EnqueueCredentialRepushForUpdatedIdentities(ctx, []credentialRepushIdentity{
		{IdentityID: identityID, Fingerprint: fp3},
	}, "", now.Add(12*time.Second))
	if err != nil || enqueued != 1 {
		t.Fatalf("enqueue fp3 = %d err=%v", enqueued, err)
	}
	processed, err = repository.ProcessCredentialRepushRound(ctx, now.Add(13*time.Second), hubServer.Client())
	if err != nil || processed < 1 {
		t.Fatalf("process fp3 processed=%d err=%v", processed, err)
	}
	assertRepushJobState(t, ctx, database, fp3, "succeeded")
	assertWarrantyFingerprint(t, ctx, database, fp3)
	if applies, _ := hub.snapshot(); applies != 2 {
		t.Fatalf("hub applies=%d want 2 after second re-auth", applies)
	}
}

func TestCredentialRepushReimportsWhenSub2AccountGone(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "0")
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
		productCode = "repush-gone-sub2"
		email       = "gone-repush@example.test"
		workspaceID = "workspace-credential-repush-gone"
		hubAPIKey   = "repush-gone-hub-key"
		refresh1    = "refresh-token-gone-v1"
		refresh2    = "refresh-token-gone-v2"
		id1         = "id-token-gone-v1"
		id2         = "id-token-gone-v2"
	)
	access1 := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	access2 := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	fp1 := supplyCredentialFingerprint(access1, refresh1, id1)
	fp2 := supplyCredentialFingerprint(access2, refresh2, id2)

	hub := &credentialRepushGoneHub{email: email, workspaceID: workspaceID, apiKey: hubAPIKey}
	hubServer := httptest.NewTLSServer(http.HandlerFunc(hub.serveHTTP))
	defer hubServer.Close()

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Repush Gone",
		Email:            "repush-gone-customer@example.test",
		DisplayName:      "Repush Gone Customer",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Repush Gone Sub2", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "repush_gone",
	}, now); err != nil {
		t.Fatal(err)
	}
	seedWarrantySub2Inventory(t, database, store, productCode, workspaceID, email, access1, refresh1, id1, fp1, now)

	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "repush-gone-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	enabled := true
	hubConn, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "repush-gone-hub", BaseURL: hubServer.URL,
		APIKey: hubAPIKey, GroupIDs: []int{7}, AccountConcurrency: 8,
		UpdateExisting: &enabled, LivePushEnabled: &enabled,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	push, err := repository.PushPickupOrderToHub(ctx, principal, order.PublicID, hubConn.PublicID, now.Add(4*time.Second), hubServer.Client())
	if err != nil || push.State != "succeeded" || push.Succeeded != 1 {
		t.Fatalf("initial push = %#v err=%v", push, err)
	}
	if _, err := repository.syncDeliveryWarranties(ctx, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: productCode, LowWatermark: 1, TargetWatermark: 5,
		ReplenishLimit: 10, ReplenishOnETA: true, ForecastLeadMinutes: 30,
		ScheduleIntervalMinutes: 50, ScheduleQuantity: 1, PollIntervalSeconds: 60,
		ExecutionMode: "live", HubID: hubConn.PublicID, LivePush: true,
		MaxBudgetFen: 5000, PreferFreshQueue: true, FreshWindowMinutes: 20,
		AutoRepushOnCredentialUpdate: true, CooldownMinutes: 15,
	}, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	hub.deleteLive()

	var identityID string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text FROM supply_identities
		WHERE workspace_external_id=$1 AND canonical_email_normalized=$2`, workspaceID, email).Scan(&identityID); err != nil {
		t.Fatal(err)
	}
	rotateRepushCredential(t, ctx, database, store, identityID, workspaceID, email, access2, refresh2, id2, fp2, now.Add(7*time.Second))
	enqueued, err := repository.EnqueueCredentialRepushForUpdatedIdentities(ctx, []credentialRepushIdentity{
		{IdentityID: identityID, Fingerprint: fp2},
	}, "", now.Add(8*time.Second))
	if err != nil || enqueued != 1 {
		t.Fatalf("enqueue fp2 = %d err=%v", enqueued, err)
	}
	processed, err := repository.ProcessCredentialRepushRound(ctx, now.Add(9*time.Second), hubServer.Client())
	if err != nil || processed < 1 {
		t.Fatalf("process gone-account processed=%d err=%v", processed, err)
	}
	assertRepushJobState(t, ctx, database, fp2, "retryable")
	var confirmations int
	if err := database.pool.QueryRow(ctx, `
		SELECT not_found_confirmations
		FROM customer_hub_credential_repush
		WHERE fingerprint=$1`, strings.ToLower(fp2)).Scan(&confirmations); err != nil {
		t.Fatal(err)
	}
	if confirmations != 1 {
		t.Fatalf("first complete absence confirmation=%d, want 1", confirmations)
	}
	processed, err = repository.ProcessCredentialRepushRound(ctx, now.Add(11*time.Second), hubServer.Client())
	if err != nil || processed < 1 {
		t.Fatalf("confirm gone-account processed=%d err=%v", processed, err)
	}
	assertRepushJobState(t, ctx, database, fp2, "succeeded")
	assertWarrantyFingerprint(t, ctx, database, fp2)
	assertWarrantyHubAccountID(t, ctx, database, "99")
	imports, applies := hub.snapshot()
	if imports != 2 || applies != 0 {
		t.Fatalf("expected import-then-reimport without apply, imports=%d applies=%d", imports, applies)
	}
}

func TestCredentialRepushDefersWhenLiveGateClosed(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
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
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)

	const (
		productCode = "repush-gate"
		email       = "repush-gate@example.test"
		workspaceID = "workspace-repush-gate"
		hubAPIKey   = "gate-key"
	)
	access := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	refresh := "gate-refresh"
	idToken := "gate-id"
	fp := supplyCredentialFingerprint(access, refresh, idToken)
	hub := &credentialRepushIntegrationHub{email: email, workspaceID: workspaceID, apiKey: hubAPIKey, accountID: 91}
	hubServer := httptest.NewTLSServer(http.HandlerFunc(hub.serveHTTP))
	defer hubServer.Close()

	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Repush Gate", Email: "repush-gate-customer@example.test",
		DisplayName: "Gate", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Gate", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 2000, Note: "gate"}, now); err != nil {
		t.Fatal(err)
	}
	seedWarrantySub2Inventory(t, database, store, productCode, workspaceID, email, access, refresh, idToken, fp, now)
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "gate-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	enabled := true
	hubConn, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "gate-hub", BaseURL: hubServer.URL,
		APIKey: hubAPIKey, GroupIDs: []int{1}, AccountConcurrency: 1,
		UpdateExisting: &enabled, LivePushEnabled: &enabled,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PushPickupOrderToHub(ctx, principal, order.PublicID, hubConn.PublicID, now.Add(4*time.Second), hubServer.Client()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.syncDeliveryWarranties(ctx, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: productCode, LowWatermark: 1, TargetWatermark: 5,
		ReplenishLimit: 10, ReplenishOnETA: true, ForecastLeadMinutes: 30,
		ScheduleIntervalMinutes: 50, ScheduleQuantity: 1, PollIntervalSeconds: 60,
		ExecutionMode: "live", HubID: hubConn.PublicID, LivePush: true,
		MaxBudgetFen: 2000, PreferFreshQueue: true, FreshWindowMinutes: 20,
		AutoRepushOnCredentialUpdate: true, CooldownMinutes: 15,
	}, now.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	var identityID string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text FROM supply_identities
		WHERE workspace_external_id=$1 AND canonical_email_normalized=$2`, workspaceID, email).Scan(&identityID); err != nil {
		t.Fatal(err)
	}
	fp2 := supplyCredentialFingerprint(access, refresh+"x", idToken)
	rotateRepushCredential(t, ctx, database, store, identityID, workspaceID, email, access, refresh+"x", idToken, fp2, now.Add(7*time.Second))
	if _, err := repository.EnqueueCredentialRepushForUpdatedIdentities(ctx, []credentialRepushIdentity{
		{IdentityID: identityID, Fingerprint: fp2},
	}, "", now.Add(8*time.Second)); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "0")
	if _, err := repository.ProcessCredentialRepushRound(ctx, now.Add(9*time.Second), hubServer.Client()); err != nil {
		t.Fatal(err)
	}
	assertRepushJobState(t, ctx, database, fp2, "deferred")
}

func rotateRepushCredential(
	t *testing.T, ctx context.Context, database *SupplyPostgres, store *Store,
	identityID, workspaceID, email, access, refresh, idToken, fingerprint string, now time.Time,
) {
	t.Helper()
	accountJSON, err := json.Marshal(map[string]any{
		"name": email, "type": "oauth", "platform": "openai",
		"credentials": map[string]any{
			"email": email, "workspace_id": workspaceID, "access_token": access,
			"refresh_token": refresh, "id_token": idToken,
			"expires_at": now.Add(time.Hour).Unix(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, workspaceID, email, accountJSON, now.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_credential_revisions
		SET revoked_at=$2
		WHERE identity_id=$1::uuid AND kind='session' AND revoked_at IS NULL`, identityID, now); err != nil {
		t.Fatal(err)
	}
	revisionID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	secretRef := sub2PersonSecretRef(workspaceID, email)
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_credential_revisions(
			id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, revoked_at, created_at)
		VALUES ($1::uuid, $2::uuid, 'session', $3, $4, $5, $5, NULL, $5)`,
		revisionID, identityID, secretRef, strings.ToLower(fingerprint), now); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_identities
		SET current_fingerprint=$2, current_secret_ref=$3, updated_at=$4, version=version+1
		WHERE id=$1::uuid`, identityID, strings.ToLower(fingerprint), secretRef, now); err != nil {
		t.Fatal(err)
	}
}

func assertRepushJobState(t *testing.T, ctx context.Context, database *SupplyPostgres, fingerprint, want string) {
	t.Helper()
	var state string
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM customer_hub_credential_repush WHERE fingerprint=$1`, strings.ToLower(fingerprint)).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != want {
		t.Fatalf("repush job fingerprint=%s state=%s want %s", fingerprint, state, want)
	}
}

func assertWarrantyFingerprint(t *testing.T, ctx context.Context, database *SupplyPostgres, want string) {
	t.Helper()
	var got string
	if err := database.pool.QueryRow(ctx, `
		SELECT COALESCE(current_credential_fingerprint,'') FROM customer_delivery_warranties`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != strings.ToLower(want) && got != want {
		t.Fatalf("warranty fingerprint=%s want %s", got, want)
	}
}

func assertWarrantyHubAccountID(t *testing.T, ctx context.Context, database *SupplyPostgres, want string) {
	t.Helper()
	var got string
	if err := database.pool.QueryRow(ctx, `
		SELECT COALESCE(hub_account_id,'') FROM customer_delivery_warranties`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Fatalf("warranty hub_account_id=%s want %s", got, want)
	}
}

type credentialRepushIntegrationHub struct {
	mu                 sync.Mutex
	email, workspaceID string
	apiKey             string
	accountID          int64
	applies            int
	tests              int
	failure            string
}

func (hub *credentialRepushIntegrationHub) snapshot() (applies int, failure string) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.applies, hub.failure
}

func (hub *credentialRepushIntegrationHub) serveHTTP(w http.ResponseWriter, request *http.Request) {
	if request.Header.Get("x-api-key") != hub.apiKey {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case serveSub2MonitorGroupAPI(w, request):
		return
	case request.Method == http.MethodPost && request.URL.Path == sub2ImportPath:
		_, _ = fmt.Fprintf(w, `{"data":{"created":1,"updated":0,"failed":0,"account_id":%d,"items":[{"account_id":%d}]}}`, hub.accountID, hub.accountID)
	case request.Method == http.MethodGet && (request.URL.Path == sub2HealthPath || strings.HasPrefix(request.URL.Path, sub2HealthPath+"?")):
		_, _ = fmt.Fprintf(w, `{"data":{"items":[{"id":%d,"email":%q,"status":"active","schedulable":true,"extra":{"chatgpt_account_id":%q}}],"total":1,"pages":1}}`,
			hub.accountID, hub.email, hub.workspaceID)
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, sub2HealthPath+"/"):
		_, _ = fmt.Fprintf(w, `{"data":{"id":%d,"email":%q,"status":"active","schedulable":true,"extra":{"chatgpt_account_id":%q}}}`,
			hub.accountID, hub.email, hub.workspaceID)
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/apply-oauth-credentials"):
		hub.mu.Lock()
		hub.applies++
		hub.mu.Unlock()
		_, _ = w.Write([]byte(`{"success":true}`))
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/test"):
		hub.mu.Lock()
		hub.tests++
		hub.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"test_complete\",\"success\":true}\n\n"))
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/schedulable"):
		_, _ = w.Write([]byte(`{"success":true}`))
	case request.Method == http.MethodPut:
		_, _ = w.Write([]byte(`{"success":true}`))
	default:
		http.NotFound(w, request)
	}
}

type credentialRepushGoneHub struct {
	mu                 sync.Mutex
	email, workspaceID string
	apiKey             string
	accountID          int64
	imports            int
	applies            int
}

func (hub *credentialRepushGoneHub) deleteLive() {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.accountID = 0
}

func (hub *credentialRepushGoneHub) snapshot() (imports, applies int) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.imports, hub.applies
}

func (hub *credentialRepushGoneHub) serveHTTP(w http.ResponseWriter, request *http.Request) {
	if request.Header.Get("x-api-key") != hub.apiKey {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	hub.mu.Lock()
	accountID := hub.accountID
	hub.mu.Unlock()
	switch {
	case serveSub2MonitorGroupAPI(w, request):
		return
	case request.Method == http.MethodPost && request.URL.Path == sub2ImportPath:
		hub.mu.Lock()
		hub.imports++
		if hub.accountID <= 0 {
			if hub.imports == 1 {
				hub.accountID = 88
			} else {
				hub.accountID = 99
			}
		}
		accountID = hub.accountID
		hub.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"data":{"created":1,"updated":0,"failed":0,"account_id":%d,"items":[{"account_id":%d}]}}`, accountID, accountID)
	case request.Method == http.MethodGet && (request.URL.Path == sub2HealthPath || strings.HasPrefix(request.URL.Path, sub2HealthPath+"?")):
		if accountID <= 0 {
			_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"pages":1}}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":{"items":[{"id":%d,"email":%q,"status":"active","schedulable":true,"extra":{"chatgpt_account_id":%q}}],"total":1,"pages":1}}`,
			accountID, hub.email, hub.workspaceID)
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, sub2HealthPath+"/"):
		if accountID <= 0 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"message":"Account not found","reason":"ACCOUNT_NOT_FOUND"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":{"id":%d,"email":%q,"status":"active","schedulable":true,"extra":{"chatgpt_account_id":%q}}}`,
			accountID, hub.email, hub.workspaceID)
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/apply-oauth-credentials"):
		if accountID <= 0 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"message":"Account not found","reason":"ACCOUNT_NOT_FOUND"}`))
			return
		}
		hub.mu.Lock()
		hub.applies++
		hub.mu.Unlock()
		_, _ = w.Write([]byte(`{"success":true}`))
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/test"):
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"test_complete\",\"success\":true}\n\n"))
	case request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/schedulable"):
		_, _ = w.Write([]byte(`{"success":true}`))
	case request.Method == http.MethodPut:
		_, _ = w.Write([]byte(`{"success":true}`))
	default:
		http.NotFound(w, request)
	}
}
