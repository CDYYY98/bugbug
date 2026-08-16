package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpdateSupplyAccountCredentialsHidesForeignOperatorIdentity(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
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
	resetSupplyUploadIntegrationData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyUploadIntegrationData(t, database)
	}()
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH", "0")

	now := time.Now().UTC().Truncate(time.Microsecond)
	productID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	const productCode = "test-identity-owner-filter"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, enabled, created_at, updated_at)
		VALUES ($1,$2,'Owner filter integration','sub2_bundle_v1',500,TRUE,$3,$3)`, productID, productCode, now); err != nil {
		t.Fatal(err)
	}

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	alice := AdminActor{Username: "alice", Role: adminRoleOperator}
	bob := AdminActor{Username: "bob", Role: adminRoleOperator}
	const workspaceID = "workspace-owner-filter"
	const email = "owner-filter@example.test"
	batch, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "owner.json",
		ServiceExpiresAt: now.Add(time.Hour),
		Payload:          supplyUploadIntegrationPayload(t, workspaceID, email, "original"),
	}, now)
	if err != nil || batch.Inserted != 1 {
		t.Fatalf("import batch=%#v err=%v", batch, err)
	}
	accounts, err := repository.loadCentralSupplyAccountsByTargets(ctx, AdminActor{Username: "root", Role: adminRoleAdmin}, []supplyAccountTarget{{WorkspaceID: workspaceID, Email: email}}, true)
	if err != nil || len(accounts) != 1 {
		t.Fatalf("loaded accounts=%#v err=%v", accounts, err)
	}
	if err := repository.recordSupplyAccountHealth(ctx, accounts[0], alice.Username, "unauthorized", http.StatusUnauthorized, "integration 401", now); err != nil {
		t.Fatal(err)
	}
	accessToken := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	replacement, err := json.Marshal(map[string]any{"credentials": map[string]any{
		"access_token": accessToken, "refresh_token": "replacement-refresh", "id_token": "replacement-id", "email": email,
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = repository.UpdateSupplyAccountCredentials(ctx, bob, workspaceID, email, replacement, now.Add(time.Second))
	if !errors.Is(err, ErrSupplyAccountNotFound) {
		t.Fatalf("foreign operator error = %v, want opaque not-found", err)
	}
	if errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("foreign operator received enumerable forbidden error: %v", err)
	}

	const brokenWorkspaceID = "workspace-broken-secret"
	const brokenEmail = "broken-secret@example.test"
	brokenBatch, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "broken.json",
		ServiceExpiresAt: now.Add(time.Hour),
		Payload:          supplyUploadIntegrationPayload(t, brokenWorkspaceID, brokenEmail, "broken"),
	}, now.Add(2*time.Second))
	if err != nil || brokenBatch.Inserted != 1 {
		t.Fatalf("broken-secret import batch=%#v err=%v", brokenBatch, err)
	}
	scanAccounts, err := repository.loadCentralSupplyAccountsByTargets(ctx, AdminActor{Username: "root", Role: adminRoleAdmin}, []supplyAccountTarget{
		{WorkspaceID: workspaceID, Email: email},
		{WorkspaceID: brokenWorkspaceID, Email: brokenEmail},
	}, true)
	if err != nil || len(scanAccounts) != 2 {
		t.Fatalf("scan accounts=%#v err=%v", scanAccounts, err)
	}
	// Parallel ingest stores versioned secret_refs; delete the active revision key
	// (and the person-key mirror) so the scan path surfaces a partial credential miss.
	for _, account := range scanAccounts {
		if account.WorkspaceID != brokenWorkspaceID {
			continue
		}
		keys := []string{store.key("sub2:workspace:" + brokenWorkspaceID + sub2PersonEmailMarker + brokenEmail)}
		if workspace, emailValue, fingerprint, parseErr := parseSub2VersionedSecretRef(account.SecretRef); parseErr == nil {
			keys = append(keys, store.versionedSub2RedisKey(workspace, emailValue, fingerprint))
		}
		if err := store.client.Del(ctx, keys...).Err(); err != nil {
			t.Fatal(err)
		}
	}
	var probes int32
	probeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/backend-api/wham/usage" {
			t.Fatalf("scan probe = %s %s", r.Method, r.URL.Path)
		}
		atomic.AddInt32(&probes, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rate_limit":{"allowed":true}}`))
	}))
	defer probeServer.Close()
	scanResults, scanErr := repository.ScanSupplyAccountsLoaded(ctx, alice, scanAccounts, now.Add(3*time.Second), probeServer.Client(), probeServer.URL)
	if scanErr == nil {
		t.Fatal("broken Redis secret did not produce a partial scan error")
	}
	if len(scanResults) != 2 || scanResults[0].State != "healthy" || scanResults[1].State != "manual_review" {
		t.Fatalf("partial scan results=%#v err=%v", scanResults, scanErr)
	}
	if got := atomic.LoadInt32(&probes); got != 1 {
		t.Fatalf("probe requests=%d, want only the healthy stored secret probed", got)
	}
}

func TestUpdateSupplyAccountCredentialsCreatesRecoveryOnlyForUnauthorizedAccount(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH", "0")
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
	resetSupplyUploadIntegrationData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyUploadIntegrationData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		productCode = "test-identity-healthy-recovery"
		workspaceID = "workspace-healthy-recovery"
		email       = "healthy-recovery@example.test"
	)
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Healthy Recovery Gate", FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	alice := AdminActor{Username: "alice", Role: adminRoleOperator}
	batch, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "healthy-recovery.json",
		ServiceExpiresAt: now.Add(time.Hour),
		Payload:          supplyUploadIntegrationPayload(t, workspaceID, email, "healthy-recovery-old"),
	}, now)
	if err != nil || batch.Inserted != 1 {
		t.Fatalf("import batch=%#v err=%v", batch, err)
	}
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Healthy Recovery Customer", Email: "healthy-recovery-owner@example.test",
		DisplayName: "Healthy Recovery Owner", Password: "healthy-recovery-password",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "healthy_recovery_gate",
	}, now); err != nil {
		t.Fatal(err)
	}
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "healthy-recovery-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	loaded, err := repository.loadCentralSupplyAccountsByTargets(
		ctx, alice, []supplyAccountTarget{{WorkspaceID: workspaceID, Email: email}}, true,
	)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load owned account=%#v err=%v", loaded, err)
	}
	if err := repository.recordSupplyAccountHealth(
		ctx, loaded[0], alice.Username, "healthy", http.StatusOK, "healthy rotation", now.Add(3*time.Second),
	); err != nil {
		t.Fatal(err)
	}
	firstAccess := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"exp":                         now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	firstReplacement, err := json.Marshal(map[string]any{"credentials": map[string]any{
		"access_token": firstAccess, "refresh_token": "healthy-replacement-refresh",
		"id_token": "healthy-replacement-id", "email": email,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpdateSupplyAccountCredentials(
		ctx, alice, workspaceID, email, firstReplacement, now.Add(4*time.Second),
	); err != nil {
		t.Fatal(err)
	}
	var recoveryCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_delivery_recoveries WHERE identity_id=$1::uuid`, loaded[0].IdentityID).Scan(&recoveryCount); err != nil {
		t.Fatal(err)
	}
	if recoveryCount != 0 {
		t.Fatalf("healthy credential rotation created %d recovery rows", recoveryCount)
	}

	loaded, err = repository.loadCentralSupplyAccountsByTargets(
		ctx, alice, []supplyAccountTarget{{WorkspaceID: workspaceID, Email: email}}, true,
	)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("reload owned account=%#v err=%v", loaded, err)
	}
	if err := repository.recordSupplyAccountHealth(
		ctx, loaded[0], alice.Username, "unauthorized", http.StatusUnauthorized, "confirmed 401", now.Add(5*time.Second),
	); err != nil {
		t.Fatal(err)
	}
	secondAccess := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"exp":                         now.Add(3 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	secondReplacement, err := json.Marshal(map[string]any{"credentials": map[string]any{
		"access_token": secondAccess, "refresh_token": "unauthorized-replacement-refresh",
		"id_token": "unauthorized-replacement-id", "email": email,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpdateSupplyAccountCredentials(
		ctx, alice, workspaceID, email, secondReplacement, now.Add(6*time.Second),
	); err != nil {
		t.Fatal(err)
	}
	var recoveryState string
	var hasTarget bool
	if err := database.pool.QueryRow(ctx, `
		SELECT state, target_revision_id IS NOT NULL
		FROM customer_delivery_recoveries
		WHERE identity_id=$1::uuid`, loaded[0].IdentityID).Scan(&recoveryState, &hasTarget); err != nil {
		t.Fatal(err)
	}
	if recoveryState != "repairing" || !hasTarget {
		t.Fatalf("unauthorized credential rotation recovery state/target=%s/%v", recoveryState, hasTarget)
	}
}
