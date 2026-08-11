package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSupplyUploadAdminAPIImportsWithoutLeakingCredentials(t *testing.T) {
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
	const productCode = "test-upload-sub2"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, billing_base_seconds, enabled, created_at, updated_at)
		VALUES ($1,$2,'Upload API integration','sub2_bundle_v1',500,3600,true,$3,$3)`, productID, productCode, now); err != nil {
		t.Fatal(err)
	}

	store := openTestStore(t)
	defer store.Close()
	t.Setenv("CODEXFLOW_ADMIN_USERNAME", "")
	t.Setenv("CODEXFLOW_ADMIN_PASSWORD_HASH", "")
	server, err := NewServer(store, database)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	payload := supplyUploadIntegrationPayload(t, "workspace-api-upload", "api-upload@example.com", "api-v1")
	ndjson, count, err := teamSub2PayloadToNDJSON(payload)
	if err != nil {
		t.Fatal(err)
	}
	expires := now.Add(time.Hour).Format(time.RFC3339)
	query := url.Values{
		"product_code":       {productCode},
		"service_expires_at": {expires},
		"source_filename":    {"team-sub2.ndjson"},
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/supply/uploads?"+query.Encode(), bytes.NewReader(ndjson))
	request.Header.Set("Content-Type", "application/x-ndjson")
	request.Header.Set("Idempotency-Key", "admin-api-upload-"+strconv.FormatInt(now.UnixNano(), 10))
	request.Header.Set("X-Declared-Count", strconv.Itoa(count))
	request.Header.Set("X-Declared-Bytes", strconv.Itoa(len(ndjson)))
	request.Header.Set("X-Content-SHA256", contentHashHex(ndjson))
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("upload response = %d %s", response.Code, response.Body.String())
	}
	for _, secret := range []string{"refresh-api-v1", "id-api-v1", "signature-fixture"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("upload response leaked credential %q", secret)
		}
	}
	var created struct {
		Batch SupplyUploadBatch `json:"batch"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	batch, err := server.customers.WaitSupplyUploadBatch(ctx, created.Batch.PublicID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if batch.Inserted != 1 || batch.Operator != "dev" || batch.Operator == "forged-operator" || len(batch.WorkspaceIDs) != 1 || batch.WorkspaceIDs[0] != "workspace-api-upload" {
		t.Fatalf("created batch = %#v", batch)
	}

	listResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(listResponse, httptest.NewRequest(http.MethodGet, "/admin/api/supply/uploads", nil))
	if listResponse.Code != http.StatusOK || !strings.Contains(listResponse.Body.String(), batch.PublicID) {
		t.Fatalf("list response = %d %s", listResponse.Code, listResponse.Body.String())
	}
	if !strings.Contains(listResponse.Body.String(), `"operator":"dev"`) || !strings.Contains(listResponse.Body.String(), `"workspace_ids":["workspace-api-upload"]`) {
		t.Fatalf("list response omitted supplier/workspace metadata: %s", listResponse.Body.String())
	}
	detailResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(detailResponse, httptest.NewRequest(http.MethodGet, "/admin/api/supply/uploads/"+batch.PublicID, nil))
	if detailResponse.Code != http.StatusOK || !strings.Contains(detailResponse.Body.String(), `"operator":"dev"`) || !strings.Contains(detailResponse.Body.String(), `"workspace_ids":["workspace-api-upload"]`) {
		t.Fatalf("detail response omitted supplier/workspace metadata: %d %s", detailResponse.Code, detailResponse.Body.String())
	}
	itemsResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(itemsResponse, httptest.NewRequest(http.MethodGet, "/admin/api/supply/uploads/"+batch.PublicID+"/items?limit=50", nil))
	if itemsResponse.Code != http.StatusOK || !strings.Contains(itemsResponse.Body.String(), `"workspace_id":"workspace-api-upload"`) {
		t.Fatalf("items response omitted workspace metadata: %d %s", itemsResponse.Code, itemsResponse.Body.String())
	}
	for _, secret := range []string{"refresh-api-v1", "id-api-v1", "signature-fixture"} {
		if strings.Contains(detailResponse.Body.String(), secret) || strings.Contains(itemsResponse.Body.String(), secret) {
			t.Fatalf("detail/items response leaked credential %q", secret)
		}
	}
	statsResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(statsResponse, httptest.NewRequest(http.MethodGet, "/admin/api/supply/operators/stats", nil))
	if statsResponse.Code != http.StatusOK || !strings.Contains(statsResponse.Body.String(), `"operator":"dev"`) {
		t.Fatalf("stats response = %d %s", statsResponse.Code, statsResponse.Body.String())
	}
}

func TestSupplyUploadAdminAPIRoleIsolation(t *testing.T) {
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
	const productCode = "test-upload-sub2"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, billing_base_seconds, enabled, created_at, updated_at)
		VALUES ($1,$2,'Upload RBAC integration','sub2_bundle_v1',500,3600,true,$3,$3)`, productID, productCode, now); err != nil {
		t.Fatal(err)
	}

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database)
	root := "upload-rbac-root"
	alice := "upload-rbac-alice"
	bob := "upload-rbac-bob"
	for _, entry := range []struct {
		username string
		role     string
	}{
		{root, adminRoleAdmin}, {alice, adminRoleOperator}, {bob, adminRoleOperator},
	} {
		if err := repository.EnsureAdminOperator(ctx, entry.username, entry.role, "", false); err != nil {
			t.Fatal(err)
		}
	}
	rootActor := AdminActor{Username: root, Role: adminRoleAdmin}
	keyAlice, err := repository.CreateAdminAPICredential(ctx, rootActor, alice, "upload-rbac-alice-key", adminRoleOperator, adminCredentialScopeAdmin, now)
	if err != nil {
		t.Fatal(err)
	}
	keyBob, err := repository.CreateAdminAPICredential(ctx, rootActor, bob, "upload-rbac-bob-key", adminRoleOperator, adminCredentialScopeAdmin, now)
	if err != nil {
		t.Fatal(err)
	}
	keyViewer, err := repository.CreateAdminAPICredential(ctx, rootActor, alice, "upload-rbac-viewer-key", adminRoleViewer, adminCredentialScopeAdmin, now)
	if err != nil {
		t.Fatal(err)
	}
	keyAdmin, err := repository.CreateAdminAPICredential(ctx, rootActor, root, "upload-rbac-admin-key", adminRoleAdmin, adminCredentialScopeAdmin, now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = database.pool.Exec(ctx, `DELETE FROM admin_api_credentials WHERE operator_username LIKE 'upload-rbac-%'`)
		_, _ = database.pool.Exec(ctx, `DELETE FROM admin_operators WHERE username LIKE 'upload-rbac-%'`)
	}()

	aliceBatch, err := repository.ImportSupplyUpload(ctx, store, AdminActor{Username: alice, Role: adminRoleOperator}, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "alice.json", ServiceExpiresAt: now.Add(time.Hour), Payload: supplyUploadIntegrationPayload(t, "workspace-rbac-alice", "alice@example.com", "v1"),
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	bobBatch, err := repository.ImportSupplyUpload(ctx, store, AdminActor{Username: bob, Role: adminRoleOperator}, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "bob.json", ServiceExpiresAt: now.Add(time.Hour), Payload: supplyUploadIntegrationPayload(t, "workspace-rbac-bob", "bob@example.com", "v1"),
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}

	server, err := NewServer(store, database)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	request := func(token, method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Admin-Token", token)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, req)
		return response
	}
	aliceList := request(keyAlice.Token, http.MethodGet, "/admin/api/supply/uploads")
	if aliceList.Code != http.StatusOK || !strings.Contains(aliceList.Body.String(), aliceBatch.PublicID) || strings.Contains(aliceList.Body.String(), bobBatch.PublicID) || !strings.Contains(aliceList.Body.String(), "workspace-rbac-alice") {
		t.Fatalf("alice admin list isolation = %d %s", aliceList.Code, aliceList.Body.String())
	}
	crossDetail := request(keyAlice.Token, http.MethodGet, "/admin/api/supply/uploads/"+bobBatch.PublicID)
	if crossDetail.Code != http.StatusNotFound || strings.Contains(crossDetail.Body.String(), bobBatch.PublicID) {
		t.Fatalf("alice cross detail = %d %s", crossDetail.Code, crossDetail.Body.String())
	}
	aliceStats := request(keyAlice.Token, http.MethodGet, "/admin/api/supply/operators/stats")
	if aliceStats.Code != http.StatusOK || !strings.Contains(aliceStats.Body.String(), alice) || strings.Contains(aliceStats.Body.String(), bob) {
		t.Fatalf("alice stats isolation = %d %s", aliceStats.Code, aliceStats.Body.String())
	}
	viewerList := request(keyViewer.Token, http.MethodGet, "/admin/api/supply/uploads")
	if viewerList.Code != http.StatusOK || !strings.Contains(viewerList.Body.String(), aliceBatch.PublicID) || strings.Contains(viewerList.Body.String(), bobBatch.PublicID) {
		t.Fatalf("viewer compatibility scope = %d %s", viewerList.Code, viewerList.Body.String())
	}
	adminList := request(keyAdmin.Token, http.MethodGet, "/admin/api/supply/uploads")
	if adminList.Code != http.StatusOK || !strings.Contains(adminList.Body.String(), aliceBatch.PublicID) || !strings.Contains(adminList.Body.String(), bobBatch.PublicID) || !strings.Contains(adminList.Body.String(), "workspace-rbac-bob") {
		t.Fatalf("admin global list = %d %s", adminList.Code, adminList.Body.String())
	}
	if keyBob.Token == "" {
		t.Fatal("bob key was not created")
	}
}
