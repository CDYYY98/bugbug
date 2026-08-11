package main

import (
	"context"
	"encoding/json"
	"errors"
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
	resetSupplyUploadIntegrationData(t, database)
	defer resetSupplyUploadIntegrationData(t, database)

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
	probeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&probes, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.created\"}\n\n"))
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
