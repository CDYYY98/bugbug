package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestUpdateProductPriceRejectsNonAdminBeforeDatabaseAccess(t *testing.T) {
	repository := &CustomerRepository{}
	_, err := repository.UpdateProductPrice(context.Background(), AdminActor{Username: "operator", Role: adminRoleOperator}, "sku", AdminProductPriceInput{
		PriceFen:        200,
		ExpectedVersion: 1,
		Reason:          "not permitted",
	}, time.Now())
	if !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("non-admin price update error = %v, want ErrAdminForbidden", err)
	}
	_, err = repository.AdminUpsertProduct(context.Background(), AdminActor{Username: "operator", Role: adminRoleOperator}, AdminProductInput{
		Code: "sku", Name: "SKU", PriceFen: 100, BillingBaseSeconds: 3600, Enabled: true,
	}, time.Now())
	if !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("non-admin product upsert error = %v, want ErrAdminForbidden", err)
	}
}

func TestUpdateProductPriceReusesCatalogMaximum(t *testing.T) {
	repository := &CustomerRepository{}
	admin := AdminActor{Username: "admin", Role: adminRoleAdmin}
	_, err := repository.UpdateProductPrice(context.Background(), admin, "sku", AdminProductPriceInput{
		PriceFen:        maximumProductPriceFen + 1,
		ExpectedVersion: 1,
		Reason:          "over maximum",
	}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "fields are invalid") {
		t.Fatalf("over-maximum price error = %v, want validation error", err)
	}
	_, err = repository.UpdateProductPrice(context.Background(), admin, "sku", AdminProductPriceInput{
		PriceFen:        maximumProductPriceFen,
		ExpectedVersion: 1,
		Reason:          "at maximum",
	}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "repository is not initialized") {
		t.Fatalf("maximum price should pass validation before repository access, got %v", err)
	}
}

func TestAdminProductPriceRouteIsRegistered(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	t.Setenv("CODEXFLOW_ADMIN_USERNAME", "")
	t.Setenv("CODEXFLOW_ADMIN_PASSWORD_HASH", "")
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPatch, "/admin/api/products/example/price", strings.NewReader(`{"price_fen":200,"expected_version":1,"reason":"test"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("registered price route status = %d, want repository-unavailable 503: %s", response.Code, response.Body.String())
	}
}

func TestProductPriceGovernanceVersionAuditRBACAndOrderSnapshots(t *testing.T) {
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
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Microsecond)
	repository := NewCustomerRepository(database)
	admin := AdminActor{Username: "catalog-admin", Role: adminRoleAdmin, Scope: adminCredentialScopeAdmin}
	if err := repository.EnsureAdminOperator(ctx, admin.Username, adminRoleAdmin, "", false); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAdminOperator(ctx, "catalog-operator", adminRoleOperator, "", false); err != nil {
		t.Fatal(err)
	}
	operatorKey, err := repository.CreateAdminAPICredential(ctx, admin, "catalog-operator", "catalog-rbac", adminRoleOperator, adminCredentialScopeAdmin, now)
	if err != nil {
		t.Fatal(err)
	}

	product, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "governed-sku", Name: "Governed SKU", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 100, BillingBaseSeconds: 3600, Enabled: true,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if product.Version != 1 {
		t.Fatalf("new product version = %d, want 1", product.Version)
	}

	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store, database)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, test := range []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodPost, path: "/admin/api/products", body: `{"code":"blocked","name":"Blocked","fulfillment_kind":"sub2_bundle_v1","price_fen":100,"billing_base_seconds":3600,"enabled":true}`},
		{method: http.MethodPatch, path: "/admin/api/products/governed-sku/price", body: `{"price_fen":200,"expected_version":1,"reason":"blocked"}`},
	} {
		request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Admin-Token", operatorKey.Token)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusForbidden {
			t.Fatalf("%s %s status = %d, want 403: %s", test.method, test.path, response.Code, response.Body.String())
		}
		var failure map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &failure); err != nil {
			t.Fatal(err)
		}
		if failure["code"] != "admin_role_required" {
			t.Fatalf("%s %s error = %#v, want admin_role_required code", test.method, test.path, failure)
		}
	}

	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Price Snapshot Customer",
		Email:            "price-snapshot@example.test",
		DisplayName:      "Price Snapshot",
		Password:         "StrongPricePassword123",
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen=10000 WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	oldOrder, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode: "governed-sku", Quantity: 2, IdempotencyKey: "price-before-change",
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}

	updated, err := repository.UpdateProductPrice(ctx, admin, "governed-sku", AdminProductPriceInput{
		PriceFen:        250,
		ExpectedVersion: 1,
		Reason:          "supplier cost adjustment",
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if updated.PriceFen != 250 || updated.Version != 2 || updated.Name != product.Name || updated.FulfillmentKind != product.FulfillmentKind {
		t.Fatalf("updated product = %#v", updated)
	}

	if _, err := repository.UpdateProductPrice(ctx, admin, "governed-sku", AdminProductPriceInput{
		PriceFen:        300,
		ExpectedVersion: 1,
		Reason:          "stale retry",
	}, now.Add(4*time.Second)); !errors.Is(err, ErrProductPriceConflict) {
		t.Fatalf("stale price update error = %v, want ErrProductPriceConflict", err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "governed-sku", Name: "Governed SKU", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 999, BillingBaseSeconds: 3600, Enabled: true,
	}, now.Add(5*time.Second)); !errors.Is(err, ErrProductPriceRequiresPatch) {
		t.Fatalf("generic upsert price bypass error = %v, want ErrProductPriceRequiresPatch", err)
	}

	var storedPrice, storedVersion int64
	var storedName, storedKind, reason string
	if err := database.pool.QueryRow(ctx, `
		SELECT price_fen, version, name, fulfillment_kind
		FROM customer_products WHERE code='governed-sku'`).Scan(&storedPrice, &storedVersion, &storedName, &storedKind); err != nil {
		t.Fatal(err)
	}
	if storedPrice != 250 || storedVersion != 2 || storedName != "Governed SKU" || storedKind != "sub2_bundle_v1" {
		t.Fatalf("stored product mutated unexpectedly: price=%d version=%d name=%q kind=%q", storedPrice, storedVersion, storedName, storedKind)
	}
	var auditCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(MAX(detail_redacted->>'reason'),'')
		FROM admin_audit_events
		WHERE action='product.price.update' AND target_kind='product' AND target_id='governed-sku'`).Scan(&auditCount, &reason); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 || reason != "supplier cost adjustment" {
		t.Fatalf("price audit count=%d reason=%q", auditCount, reason)
	}

	var oldUnitPrice, oldCatalogPrice, oldQuotedTotal int64
	if err := database.pool.QueryRow(ctx, `
		SELECT unit_price_fen, catalog_unit_price_fen, quoted_total_fen
		FROM customer_pickup_orders WHERE public_id=$1`, oldOrder.PublicID).Scan(&oldUnitPrice, &oldCatalogPrice, &oldQuotedTotal); err != nil {
		t.Fatal(err)
	}
	if oldUnitPrice != 100 || oldCatalogPrice != 100 || oldQuotedTotal != 200 {
		t.Fatalf("historical order price snapshot changed: unit=%d catalog=%d total=%d", oldUnitPrice, oldCatalogPrice, oldQuotedTotal)
	}
	newOrder, err := repository.CreatePickupOrderEx(ctx, principal, CreatePickupOrderInput{
		ProductCode: "governed-sku", Quantity: 1, IdempotencyKey: "price-after-change",
	}, now.Add(6*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var newUnitPrice, newCatalogPrice int64
	if err := database.pool.QueryRow(ctx, `
		SELECT unit_price_fen, catalog_unit_price_fen
		FROM customer_pickup_orders WHERE public_id=$1`, newOrder.PublicID).Scan(&newUnitPrice, &newCatalogPrice); err != nil {
		t.Fatal(err)
	}
	if newUnitPrice != 250 || newCatalogPrice != 250 {
		t.Fatalf("new order did not use updated price: unit=%d catalog=%d", newUnitPrice, newCatalogPrice)
	}
}
