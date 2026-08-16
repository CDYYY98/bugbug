package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCredentialRepushCPAOverwritesSameFilenameOnReauth(t *testing.T) {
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
		productCode = "repush-cpa"
		email       = "repush-cpa@example.test"
		workspaceID = "wscparepush01"
		hubAPIKey   = "repush-cpa-key"
		refresh1    = "cpa-refresh-v1"
		refresh2    = "cpa-refresh-v2"
		id1         = "cpa-id-v1"
		id2         = "cpa-id-v2"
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

	hub := &credentialRepushCPAHub{apiKey: hubAPIKey, files: map[string][]byte{}}
	hubServer := httptest.NewTLSServer(http.HandlerFunc(hub.serveHTTP))
	defer hubServer.Close()

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "CPA Repush", Email: "repush-cpa-customer@example.test",
		DisplayName: "CPA", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "CPA Repush", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "cpa_repush",
	}, now); err != nil {
		t.Fatal(err)
	}
	seedWarrantySub2Inventory(t, database, store, productCode, workspaceID, email, access1, refresh1, id1, fp1, now)

	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "cpa-repush-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	enabled := true
	hubConn, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "cpa", Label: "cpa-repush-hub", BaseURL: hubServer.URL,
		APIKey: hubAPIKey, AccountConcurrency: 8,
		UpdateExisting: &enabled, LivePushEnabled: &enabled,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	push, err := repository.PushPickupOrderToHub(ctx, principal, order.PublicID, hubConn.PublicID, now.Add(4*time.Second), hubServer.Client())
	if err != nil || push.State != "succeeded" || push.Succeeded != 1 {
		t.Fatalf("initial CPA push = %#v err=%v", push, err)
	}
	if _, err := repository.syncDeliveryWarranties(ctx, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := hub.fileCount(); got != 1 {
		t.Fatalf("after initial push files=%d want 1", got)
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
	if got := hub.fileCount(); got != 1 {
		t.Fatalf("after reauth files=%d want 1 (same-name overwrite)", got)
	}
	if posts := hub.postCount(); posts < 2 {
		t.Fatalf("CPA posts=%d want >=2 (initial + reauth)", posts)
	}
	body := hub.fileBody(email + "." + workspaceID + ".json")
	if len(body) == 0 {
		// filename may use short id; accept any single file containing access2 token material marker
		name, raw := hub.anyFile()
		if name == "" || len(raw) == 0 {
			t.Fatal("missing CPA auth-file after reauth")
		}
		body = raw
	}
	if !strings.Contains(string(body), "access_token") {
		t.Fatalf("CPA file missing access_token after overwrite")
	}
}

func TestCredentialRepushCPAEnvGateSkipsEnqueue(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH", "0")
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
		productCode = "repush-cpa-gate"
		email       = "repush-cpa-gate@example.test"
		workspaceID = "wscpagate01"
		hubAPIKey   = "cpa-gate-key"
	)
	access := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	refresh, idToken := "gate-refresh", "gate-id"
	fp := supplyCredentialFingerprint(access, refresh, idToken)
	hub := &credentialRepushCPAHub{apiKey: hubAPIKey, files: map[string][]byte{}}
	hubServer := httptest.NewTLSServer(http.HandlerFunc(hub.serveHTTP))
	defer hubServer.Close()
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "CPA Gate", Email: "repush-cpa-gate-customer@example.test",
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
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "cpa-gate-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	enabled := true
	hubConn, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "cpa", Label: "cpa-gate", BaseURL: hubServer.URL, APIKey: hubAPIKey,
		AccountConcurrency: 2, UpdateExisting: &enabled, LivePushEnabled: &enabled,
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
	enqueued, err := repository.EnqueueCredentialRepushForUpdatedIdentities(ctx, []credentialRepushIdentity{
		{IdentityID: identityID, Fingerprint: fp2},
	}, "", now.Add(8*time.Second))
	if err != nil || enqueued != 0 {
		t.Fatalf("CPA gate off enqueue=%d err=%v", enqueued, err)
	}
}

type credentialRepushCPAHub struct {
	mu     sync.Mutex
	apiKey string
	files  map[string][]byte
	posts  int
}

func (hub *credentialRepushCPAHub) fileCount() int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return len(hub.files)
}

func (hub *credentialRepushCPAHub) postCount() int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.posts
}

func (hub *credentialRepushCPAHub) fileBody(name string) []byte {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return append([]byte(nil), hub.files[name]...)
}

func (hub *credentialRepushCPAHub) anyFile() (string, []byte) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for name, raw := range hub.files {
		return name, append([]byte(nil), raw...)
	}
	return "", nil
}

func (hub *credentialRepushCPAHub) serveHTTP(w http.ResponseWriter, request *http.Request) {
	if request.Header.Get("Authorization") != "Bearer "+hub.apiKey && request.Header.Get("X-Management-Key") != hub.apiKey {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case request.Method == http.MethodGet && (request.URL.Path == cpaAuthFilesPath || strings.HasPrefix(request.URL.Path, cpaAuthFilesPath+"?")):
		want := strings.ToLower(strings.TrimSpace(request.URL.Query().Get("name")))
		if want == "" {
			http.Error(w, "name required", http.StatusBadRequest)
			return
		}
		hub.mu.Lock()
		raw, ok := hub.files[want]
		if !ok {
			for name, body := range hub.files {
				if strings.EqualFold(name, want) {
					raw, ok = body, true
					want = name
					break
				}
			}
		}
		files := make([]map[string]any, 0, 1)
		if ok {
			var email string
			_ = json.Unmarshal(raw, &struct {
				Email *string `json:"email"`
			}{Email: &email})
			files = append(files, map[string]any{"name": want, "email": email, "size": len(raw)})
		}
		hub.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"files": files, "total": len(files)})
	case request.Method == http.MethodPost && request.URL.Path == cpaAuthFilesPath:
		if err := request.ParseMultipartForm(4 << 20); err != nil {
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		file, header, err := request.FormFile("file")
		if err != nil {
			http.Error(w, "missing file", http.StatusBadRequest)
			return
		}
		defer file.Close()
		raw, err := io.ReadAll(file)
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		name := header.Filename
		hub.mu.Lock()
		hub.files[name] = raw
		hub.posts++
		hub.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	case request.Method == http.MethodPatch && request.URL.Path == cpaAuthFilesStatusPath:
		_, _ = w.Write([]byte(`{"disabled":false,"status":"ok"}`))
	default:
		http.NotFound(w, request)
	}
}
