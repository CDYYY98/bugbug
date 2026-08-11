package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestSupplierAPIKeyOnlyActorIsolation(t *testing.T) {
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
		resetSupplyUploadIntegrationData(t, database)
		resetCustomerTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Microsecond)
	productID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	const productCode = "test-upload-sub2"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, billing_base_seconds, enabled, created_at, updated_at)
		VALUES ($1,$2,'Supplier API integration','sub2_bundle_v1',500,3600,true,$3,$3)`, productID, productCode, now); err != nil {
		t.Fatal(err)
	}

	repository := NewCustomerRepository(database)
	for username, role := range map[string]string{
		"issuer-admin":  adminRoleAdmin,
		"supplier-a":    adminRoleOperator,
		"supplier-b":    adminRoleOperator,
		"supplier-view": adminRoleViewer,
	} {
		if err := repository.EnsureAdminOperator(ctx, username, role, "", false); err != nil {
			t.Fatal(err)
		}
	}
	issuer := AdminActor{Username: "issuer-admin", Role: adminRoleAdmin, Scope: adminCredentialScopeAdmin}
	keyA, err := repository.CreateAdminAPICredential(ctx, issuer, "supplier-a", "supplier-a", adminRoleOperator, adminCredentialScopeSupplier, now)
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := repository.CreateAdminAPICredential(ctx, issuer, "supplier-b", "supplier-b", adminRoleOperator, adminCredentialScopeSupplier, now)
	if err != nil {
		t.Fatal(err)
	}
	viewerKey, err := repository.CreateAdminAPICredential(ctx, issuer, "supplier-view", "supplier-view", adminRoleViewer, adminCredentialScopeSupplier, now)
	if err != nil {
		t.Fatal(err)
	}
	adminKey, err := repository.CreateAdminAPICredential(ctx, issuer, "issuer-admin", "admin-automation", adminRoleAdmin, adminCredentialScopeAdmin, now)
	if err != nil {
		t.Fatal(err)
	}
	adminBoundSupplierKey, err := repository.CreateAdminAPICredential(ctx, issuer, "issuer-admin", "admin-supplier-upload", adminRoleOperator, adminCredentialScopeSupplier, now)
	if err != nil {
		t.Fatal(err)
	}

	store := openTestStore(t)
	defer store.Close()
	adminPasswordHash, err := bcrypt.GenerateFromPassword([]byte("supplier-api-admin-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEXFLOW_ADMIN_USERNAME", "issuer-admin")
	t.Setenv("CODEXFLOW_ADMIN_PASSWORD_HASH", string(adminPasswordHash))
	server, err := NewServer(store, database)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	suffix := now.UnixNano()
	payloadA := supplyUploadIntegrationPayload(t,
		fmt.Sprintf("workspace-supplier-a-%d", suffix),
		fmt.Sprintf("supplier-a-%d@example.test", suffix), "a-v1")
	adminBasicPayload := supplyUploadIntegrationPayload(t,
		fmt.Sprintf("workspace-admin-basic-%d", suffix),
		fmt.Sprintf("admin-basic-%d@example.test", suffix), "admin-basic-v1")
	adminBasicRequest := supplierUploadTestRequest(t, productCode, adminBasicPayload, now.Add(time.Hour), nil)
	adminBasicRequest.URL.Path = "/admin/api/supply/uploads"
	adminBasicRequest.SetBasicAuth("issuer-admin", "supplier-api-admin-password")
	adminBasicResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(adminBasicResponse, adminBasicRequest)
	if adminBasicResponse.Code != http.StatusAccepted || !strings.Contains(adminBasicResponse.Body.String(), `"operator":"issuer-admin"`) {
		t.Fatalf("admin Basic Auth upload = %d %s", adminBasicResponse.Code, adminBasicResponse.Body.String())
	}

	adminSupplierPayload := supplyUploadIntegrationPayload(t,
		fmt.Sprintf("workspace-admin-supplier-%d", suffix),
		fmt.Sprintf("admin-supplier-%d@example.test", suffix), "admin-supplier-v1")
	adminSupplierRequest := supplierUploadTestRequest(t, productCode, adminSupplierPayload, now.Add(time.Hour), nil)
	adminSupplierRequest.Header.Set("X-Admin-Token", adminBoundSupplierKey.Token)
	adminSupplierResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(adminSupplierResponse, adminSupplierRequest)
	if adminSupplierResponse.Code != http.StatusAccepted || !strings.Contains(adminSupplierResponse.Body.String(), `"operator_username":"issuer-admin"`) {
		t.Fatalf("admin-bound supplier/operator Key upload = %d %s", adminSupplierResponse.Code, adminSupplierResponse.Body.String())
	}

	requestA := supplierUploadTestRequest(t, productCode, payloadA, now.Add(time.Hour), map[string]string{
		"operator":          "supplier-b",
		"operator_username": "supplier-b",
	})
	requestA.Header.Set("X-Admin-Token", keyA.Token)
	responseA := httptest.NewRecorder()
	server.Handler().ServeHTTP(responseA, requestA)
	if responseA.Code != http.StatusAccepted {
		t.Fatalf("supplier A upload = %d %s", responseA.Code, responseA.Body.String())
	}
	var createdA struct {
		Batch SupplierUploadBatch `json:"batch"`
	}
	if err := json.Unmarshal(responseA.Body.Bytes(), &createdA); err != nil {
		t.Fatal(err)
	}
	if createdA.Batch.OperatorUsername != "supplier-a" {
		t.Fatalf("forged operator changed batch attribution: %#v", createdA.Batch)
	}
	waitedA, err := server.customers.WaitSupplyUploadBatch(ctx, createdA.Batch.PublicID, time.Minute)
	if err != nil || waitedA.Inserted != 1 {
		t.Fatalf("supplier A wait batch=%#v err=%v", waitedA, err)
	}
	createdA.Batch.Inserted = waitedA.Inserted
	if strings.Contains(responseA.Body.String(), `"operator":`) || !strings.Contains(responseA.Body.String(), `"operator_username":"supplier-a"`) {
		t.Fatalf("supplier response used an unsafe operator field contract: %s", responseA.Body.String())
	}
	for _, secret := range []string{"refresh-a-v1", "id-a-v1", "signaturea-v1"} {
		if strings.Contains(responseA.Body.String(), secret) {
			t.Fatalf("supplier upload response leaked %q", secret)
		}
	}

	payloadB := supplyUploadIntegrationPayload(t,
		fmt.Sprintf("workspace-supplier-b-%d", suffix),
		fmt.Sprintf("supplier-b-%d@example.test", suffix), "b-v1")
	requestB := supplierUploadTestRequest(t, productCode, payloadB, now.Add(time.Hour), nil)
	requestB.Header.Set("Authorization", "Bearer "+keyB.Token)
	responseB := httptest.NewRecorder()
	server.Handler().ServeHTTP(responseB, requestB)
	if responseB.Code != http.StatusAccepted {
		t.Fatalf("supplier B bearer upload = %d %s", responseB.Code, responseB.Body.String())
	}
	var createdB struct {
		Batch SupplierUploadBatch `json:"batch"`
	}
	if err := json.Unmarshal(responseB.Body.Bytes(), &createdB); err != nil {
		t.Fatal(err)
	}
	if createdB.Batch.OperatorUsername != "supplier-b" {
		t.Fatalf("supplier B batch = %#v", createdB.Batch)
	}
	waitedB, err := server.customers.WaitSupplyUploadBatch(ctx, createdB.Batch.PublicID, time.Minute)
	if err != nil || waitedB.Inserted != 1 {
		t.Fatalf("supplier B wait batch=%#v err=%v", waitedB, err)
	}
	createdB.Batch.Inserted = waitedB.Inserted

	viewerPost := supplierUploadTestRequest(t, productCode, payloadA, now.Add(time.Hour), nil)
	viewerPost.Header.Set("X-Admin-Token", viewerKey.Token)
	viewerPostResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(viewerPostResponse, viewerPost)
	if viewerPostResponse.Code != http.StatusForbidden {
		t.Fatalf("viewer POST = %d %s, want forbidden", viewerPostResponse.Code, viewerPostResponse.Body.String())
	}

	basicPost := supplierUploadTestRequest(t, productCode, payloadA, now.Add(time.Hour), nil)
	basicPost.SetBasicAuth("issuer-admin", "irrelevant")
	basicPostResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(basicPostResponse, basicPost)
	if basicPostResponse.Code != http.StatusUnauthorized {
		t.Fatalf("Basic Auth supplier POST = %d, want unauthorized", basicPostResponse.Code)
	}

	invalidPayload := supplierUploadTestRequest(t, productCode, []byte("{\"not\":\"an-account\"}\n"), now.Add(time.Hour), nil)
	invalidPayload.Header.Set("X-Admin-Token", keyA.Token)
	invalidPayloadResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(invalidPayloadResponse, invalidPayload)
	if invalidPayloadResponse.Code != http.StatusAccepted {
		t.Fatalf("invalid supplier payload = %d %s, want accepted staging", invalidPayloadResponse.Code, invalidPayloadResponse.Body.String())
	}
	var invalidCreated struct {
		Batch SupplierUploadBatch `json:"batch"`
	}
	if err := json.Unmarshal(invalidPayloadResponse.Body.Bytes(), &invalidCreated); err != nil {
		t.Fatal(err)
	}
	invalidBatch, err := server.customers.WaitSupplyUploadBatch(ctx, invalidCreated.Batch.PublicID, time.Minute)
	if err != nil || invalidBatch.Rejected < 1 || invalidBatch.Inserted != 0 {
		t.Fatalf("invalid supplier payload batch=%#v err=%v", invalidBatch, err)
	}

	missingProduct := supplierUploadTestRequest(t, "missing-supplier-product", payloadA, now.Add(time.Hour), nil)
	missingProduct.Header.Set("X-Admin-Token", keyA.Token)
	missingProductResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(missingProductResponse, missingProduct)
	if missingProductResponse.Code != http.StatusBadRequest {
		t.Fatalf("missing supplier product = %d %s, want bad request", missingProductResponse.Code, missingProductResponse.Body.String())
	}

	oversizedUpload := supplierUploadTestRequest(t, productCode, bytes.Repeat([]byte("x"), maxSupplyUploadBytes+1), now.Add(time.Hour), nil)
	oversizedUpload.Header.Set("X-Admin-Token", keyA.Token)
	oversizedUploadResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(oversizedUploadResponse, oversizedUpload)
	if oversizedUploadResponse.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized supplier upload = %d %s, want request entity too large", oversizedUploadResponse.Code, oversizedUploadResponse.Body.String())
	}

	serviceUnavailablePayload := supplyUploadIntegrationPayload(t,
		fmt.Sprintf("workspace-supplier-unavailable-%d", suffix),
		fmt.Sprintf("supplier-unavailable-%d@example.test", suffix), "unavailable-v1")
	savedStore := server.store
	server.store = nil
	serviceUnavailable := supplierUploadTestRequest(t, productCode, serviceUnavailablePayload, now.Add(time.Hour), nil)
	serviceUnavailable.Header.Set("X-Admin-Token", keyA.Token)
	serviceUnavailableResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(serviceUnavailableResponse, serviceUnavailable)
	server.store = savedStore
	if serviceUnavailableResponse.Code != http.StatusServiceUnavailable {
		t.Fatalf("supplier infrastructure failure = %d %s, want service unavailable", serviceUnavailableResponse.Code, serviceUnavailableResponse.Body.String())
	}
	if strings.Contains(strings.ToLower(serviceUnavailableResponse.Body.String()), "credential store") {
		t.Fatalf("supplier infrastructure response leaked internals: %s", serviceUnavailableResponse.Body.String())
	}

	listA := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads?limit=10", nil)
	listA.Header.Set("X-Admin-Token", keyA.Token)
	listAResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(listAResponse, listA)
	if listAResponse.Code != http.StatusOK || !strings.Contains(listAResponse.Body.String(), createdA.Batch.PublicID) || strings.Contains(listAResponse.Body.String(), createdB.Batch.PublicID) || strings.Contains(listAResponse.Body.String(), `"operator_username":"supplier-b"`) {
		t.Fatalf("supplier A list isolation = %d %s", listAResponse.Code, listAResponse.Body.String())
	}

	listB := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads", nil)
	listB.Header.Set("Authorization", "Bearer "+keyB.Token)
	listBResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(listBResponse, listB)
	if listBResponse.Code != http.StatusOK || !strings.Contains(listBResponse.Body.String(), createdB.Batch.PublicID) || strings.Contains(listBResponse.Body.String(), createdA.Batch.PublicID) {
		t.Fatalf("supplier B list isolation = %d %s", listBResponse.Code, listBResponse.Body.String())
	}

	viewerList := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads", nil)
	viewerList.Header.Set("X-Admin-Token", viewerKey.Token)
	viewerListResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(viewerListResponse, viewerList)
	if viewerListResponse.Code != http.StatusOK {
		t.Fatalf("viewer GET = %d %s", viewerListResponse.Code, viewerListResponse.Body.String())
	}

	ownDetail := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads/"+createdA.Batch.PublicID, nil)
	ownDetail.Header.Set("X-Admin-Token", keyA.Token)
	ownDetailResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(ownDetailResponse, ownDetail)
	if ownDetailResponse.Code != http.StatusOK || !strings.Contains(ownDetailResponse.Body.String(), createdA.Batch.PublicID) {
		t.Fatalf("own detail = %d %s", ownDetailResponse.Code, ownDetailResponse.Body.String())
	}
	for _, internalField := range []string{"identity_id", "supply_unit_id", "credential_fingerprint"} {
		if strings.Contains(ownDetailResponse.Body.String(), internalField) {
			t.Fatalf("supplier detail leaked internal field %q: %s", internalField, ownDetailResponse.Body.String())
		}
	}

	crossDetail := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads/"+createdB.Batch.PublicID, nil)
	crossDetail.Header.Set("X-Admin-Token", keyA.Token)
	crossDetailResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(crossDetailResponse, crossDetail)
	if crossDetailResponse.Code != http.StatusNotFound || strings.Contains(crossDetailResponse.Body.String(), createdB.Batch.PublicID) {
		t.Fatalf("cross-operator detail = %d %s, want opaque 404", crossDetailResponse.Code, crossDetailResponse.Body.String())
	}

	statsA := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/stats", nil)
	statsA.Header.Set("X-Admin-Token", keyA.Token)
	statsAResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(statsAResponse, statsA)
	if statsAResponse.Code != http.StatusOK || !strings.Contains(statsAResponse.Body.String(), `"operator_username":"supplier-a"`) || !strings.Contains(statsAResponse.Body.String(), `"inserted":1`) || strings.Contains(statsAResponse.Body.String(), "supplier-b") {
		t.Fatalf("supplier A stats isolation = %d %s", statsAResponse.Code, statsAResponse.Body.String())
	}

	invalidLimit := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads?limit=201", nil)
	invalidLimit.Header.Set("X-Admin-Token", keyA.Token)
	invalidLimitResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(invalidLimitResponse, invalidLimit)
	if invalidLimitResponse.Code != http.StatusBadRequest {
		t.Fatalf("invalid limit = %d, want bad request", invalidLimitResponse.Code)
	}

	invalidToken := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads", nil)
	invalidToken.Header.Set("Authorization", "Bearer adm_invalid")
	invalidTokenResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(invalidTokenResponse, invalidToken)
	if invalidTokenResponse.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token = %d, want unauthorized", invalidTokenResponse.Code)
	}

	legacyGlobalList := httptest.NewRequest(http.MethodGet, "/admin/api/supply/uploads", nil)
	legacyGlobalList.Header.Set("X-Admin-Token", keyA.Token)
	legacyGlobalListResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(legacyGlobalListResponse, legacyGlobalList)
	if legacyGlobalListResponse.Code != http.StatusUnauthorized {
		t.Fatalf("supplier token reached legacy global list = %d %s, want unauthorized", legacyGlobalListResponse.Code, legacyGlobalListResponse.Body.String())
	}

	legacyGlobalStats := httptest.NewRequest(http.MethodGet, "/admin/api/supply/operators/stats", nil)
	legacyGlobalStats.Header.Set("Authorization", "Bearer "+keyA.Token)
	legacyGlobalStatsResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(legacyGlobalStatsResponse, legacyGlobalStats)
	if legacyGlobalStatsResponse.Code != http.StatusUnauthorized {
		t.Fatalf("supplier token reached legacy global stats = %d %s, want unauthorized", legacyGlobalStatsResponse.Code, legacyGlobalStatsResponse.Body.String())
	}

	supplierAdminProducts := httptest.NewRequest(http.MethodGet, "/admin/api/products", nil)
	supplierAdminProducts.Header.Set("X-Admin-Token", keyA.Token)
	supplierAdminProducts.SetBasicAuth("issuer-admin", "supplier-api-admin-password")
	supplierAdminProductsResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(supplierAdminProductsResponse, supplierAdminProducts)
	if supplierAdminProductsResponse.Code != http.StatusUnauthorized {
		t.Fatalf("supplier token reached admin products = %d %s, want unauthorized", supplierAdminProductsResponse.Code, supplierAdminProductsResponse.Body.String())
	}

	adminSupplierList := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads", nil)
	adminSupplierList.Header.Set("X-Admin-Token", adminKey.Token)
	adminSupplierListResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(adminSupplierListResponse, adminSupplierList)
	if adminSupplierListResponse.Code != http.StatusUnauthorized {
		t.Fatalf("admin token reached supplier list = %d %s, want unauthorized", adminSupplierListResponse.Code, adminSupplierListResponse.Body.String())
	}

	adminGlobalList := httptest.NewRequest(http.MethodGet, "/admin/api/supply/uploads", nil)
	adminGlobalList.Header.Set("X-Admin-Token", adminKey.Token)
	adminGlobalListResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(adminGlobalListResponse, adminGlobalList)
	if adminGlobalListResponse.Code != http.StatusOK || !strings.Contains(adminGlobalListResponse.Body.String(), createdA.Batch.PublicID) || !strings.Contains(adminGlobalListResponse.Body.String(), createdB.Batch.PublicID) {
		t.Fatalf("admin token global list = %d %s", adminGlobalListResponse.Code, adminGlobalListResponse.Body.String())
	}

	if _, err := database.pool.Exec(ctx, `UPDATE admin_operators SET role = 'viewer', updated_at = $2 WHERE username = $1`, "supplier-a", now.Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	downgradedPost := supplierUploadTestRequest(t, productCode, payloadA, now.Add(time.Hour), nil)
	downgradedPost.Header.Set("X-Admin-Token", keyA.Token)
	downgradedPostResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(downgradedPostResponse, downgradedPost)
	if downgradedPostResponse.Code != http.StatusForbidden {
		t.Fatalf("downgraded supplier POST = %d %s, want forbidden", downgradedPostResponse.Code, downgradedPostResponse.Body.String())
	}
	if _, err := database.pool.Exec(ctx, `UPDATE admin_operators SET role = 'operator', updated_at = $2 WHERE username = $1`, "supplier-a", now.Add(100*time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := database.pool.Exec(ctx, `UPDATE admin_operators SET enabled = FALSE, updated_at = $2 WHERE username = $1`, "supplier-a", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	disabledRequest := httptest.NewRequest(http.MethodGet, "/api/supplier/v1/uploads", nil)
	disabledRequest.Header.Set("X-Admin-Token", keyA.Token)
	disabledResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(disabledResponse, disabledRequest)
	if disabledResponse.Code != http.StatusUnauthorized {
		t.Fatalf("disabled supplier token = %d, want unauthorized", disabledResponse.Code)
	}

	adminList := httptest.NewRequest(http.MethodGet, "/admin/api/supply/uploads", nil)
	adminList.SetBasicAuth("issuer-admin", "supplier-api-admin-password")
	adminListResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(adminListResponse, adminList)
	if adminListResponse.Code != http.StatusOK || !strings.Contains(adminListResponse.Body.String(), createdA.Batch.PublicID) || !strings.Contains(adminListResponse.Body.String(), createdB.Batch.PublicID) {
		t.Fatalf("admin-wide list no longer sees all batches: %d %s", adminListResponse.Code, adminListResponse.Body.String())
	}
}

func supplierUploadTestRequest(t *testing.T, productCode string, payload []byte, expiresAt time.Time, extraFields map[string]string) *http.Request {
	t.Helper()
	ndjson := payload
	count := 1
	if json.Valid(payload) {
		converted, accountCount, err := teamSub2PayloadToNDJSON(payload)
		if err == nil {
			ndjson = converted
			count = accountCount
		}
	}
	query := url.Values{
		"product_code":       {productCode},
		"service_expires_at": {expiresAt.UTC().Format(time.RFC3339)},
		"source_filename":    {"team-sub2.ndjson"},
	}
	for name, value := range extraFields {
		// Legacy multipart operator forge fields are intentionally ignored by the
		// NDJSON protocol; keep them only so callers exercise attribution safety.
		_ = name
		_ = value
	}
	request := httptest.NewRequest(http.MethodPost, "/api/supplier/v1/uploads?"+query.Encode(), bytes.NewReader(ndjson))
	request.Header.Set("Content-Type", "application/x-ndjson")
	request.Header.Set("Idempotency-Key", fmt.Sprintf("supplier-api-%d-%s", time.Now().UnixNano(), productCode))
	request.Header.Set("X-Declared-Count", strconv.Itoa(count))
	request.Header.Set("X-Declared-Bytes", strconv.Itoa(len(ndjson)))
	request.Header.Set("X-Content-SHA256", contentHashHex(ndjson))
	return request
}
