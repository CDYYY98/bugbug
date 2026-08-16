package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCustomerRepositoryPostgresSessionIsolation(t *testing.T) {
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
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Example Customer",
		Email:            "owner@example.test",
		DisplayName:      "Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if principal.OrganizationPublic == "" || principal.Email != "owner@example.test" || principal.Role != "customer_owner" {
		t.Fatalf("unexpected new customer principal: %#v", principal)
	}
	if _, err := repository.Authenticate(ctx, principal.Email, "wrong"); !errors.Is(err, ErrCustomerCredentials) {
		t.Fatalf("wrong password result = %v, want credentials error", err)
	}
	authenticated, err := repository.Authenticate(ctx, principal.Email, "correct-horse-battery-staple")
	if err != nil {
		t.Fatal(err)
	}
	token, err := repository.CreateSession(ctx, authenticated, now)
	if err != nil {
		t.Fatal(err)
	}
	if token == "" || token == customerTokenDigest(token) {
		t.Fatal("customer session token is empty or was returned as its digest")
	}
	productID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, enabled, created_at, updated_at) VALUES ($1, 'test-sub2', 'Test Sub2', 'sub2_bundle_v1', 100, TRUE, $2, $2)`, productID, now); err != nil {
		t.Fatal(err)
	}
	fromSession, err := repository.PrincipalFromSession(ctx, token, now.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	dashboard, err := repository.Dashboard(ctx, fromSession)
	if err != nil {
		t.Fatal(err)
	}
	if dashboard.Wallet.Currency != "CNY" || dashboard.Wallet.BalanceFen != 0 || dashboard.Wallet.AvailableFen != 0 || len(dashboard.Products) != 1 || dashboard.Products[0].Code != "test-sub2" {
		t.Fatalf("unexpected customer dashboard: %#v", dashboard)
	}
	if err := repository.RevokeSession(ctx, token, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PrincipalFromSession(ctx, token, now.Add(3*time.Minute)); !errors.Is(err, ErrCustomerUnauthenticated) {
		t.Fatalf("revoked customer session result = %v, want unauthenticated", err)
	}
}

func TestAdminAPICredentialsPersistAndRotate(t *testing.T) {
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
	defer resetCustomerTestData(t, database)

	repository := NewCustomerRepository(database)
	now := time.Now().UTC().Truncate(time.Microsecond)
	actor := AdminActor{Username: "admin", Role: adminRoleAdmin}
	if err := repository.EnsureAdminOperator(ctx, "admin", adminRoleAdmin, "", false); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAdminOperator(ctx, "finance-bot", adminRoleFinance, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateAdminAPICredential(ctx, AdminActor{Username: "finance-bot", Role: adminRoleFinance}, "finance-bot", "not-admin", adminRoleViewer, adminCredentialScopeAdmin, now); !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("non-admin key creation error = %v, want forbidden", err)
	}
	if _, err := repository.CreateAdminAPICredential(ctx, actor, "missing-operator", "missing", adminRoleViewer, adminCredentialScopeAdmin, now); !errors.Is(err, ErrAdminAPICredential) {
		t.Fatalf("missing operator key creation error = %v", err)
	}
	created, err := repository.CreateAdminAPICredential(ctx, actor, "finance-bot", "ci-adminapi", adminRoleFinance, adminCredentialScopeAdmin, now)
	if err != nil {
		t.Fatal(err)
	}
	if created.Token == "" || created.Prefix == "" || created.Token == customerTokenDigest(created.Token) {
		t.Fatalf("created key should return plaintext once with digest hidden: %#v", created)
	}
	if created.KeyName != "ci-adminapi" || created.Label != created.KeyName {
		t.Fatalf("created key name aliases are inconsistent: %#v", created)
	}
	var storedKeyName, storedTokenDigest string
	if err := database.pool.QueryRow(ctx, `SELECT label, token_sha256 FROM admin_api_credentials WHERE id = $1`, created.ID).Scan(&storedKeyName, &storedTokenDigest); err != nil {
		t.Fatal(err)
	}
	if storedKeyName != created.KeyName || storedTokenDigest != customerTokenDigest(created.Token) || storedTokenDigest == created.Token {
		t.Fatalf("stored key metadata is invalid: name=%q digest=%q", storedKeyName, storedTokenDigest)
	}
	items, err := repository.ListAdminAPICredentials(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].KeyName != "ci-adminapi" || items[0].Label != items[0].KeyName || items[0].Prefix != created.Prefix || items[0].Role != adminRoleFinance || items[0].Scope != adminCredentialScopeAdmin || items[0].OperatorUsername != "finance-bot" || items[0].CreatedBy != "admin" {
		t.Fatalf("unexpected persisted key rows: %#v", items)
	}
	resolved, err := repository.ResolveAdminAPIToken(ctx, created.Token, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Username != "finance-bot" || resolved.Role != adminRoleFinance || resolved.Scope != adminCredentialScopeAdmin {
		t.Fatalf("unexpected resolved actor: %#v", resolved)
	}
	if _, err := repository.CreateAdminAPICredential(ctx, actor, "finance-bot", "invalid-supplier-finance", adminRoleFinance, adminCredentialScopeSupplier, now.Add(time.Minute)); !errors.Is(err, ErrAdminAPICredential) {
		t.Fatalf("supplier scope finance role error = %v, want invalid credential", err)
	}
	supplierCredential, err := repository.CreateAdminAPICredential(ctx, actor, "finance-bot", "supplier-upload", adminRoleOperator, adminCredentialScopeSupplier, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	supplierActor, err := repository.ResolveAdminAPIToken(ctx, supplierCredential.Token, now.Add(time.Minute+time.Second))
	if err != nil || supplierActor.Username != "finance-bot" || supplierActor.Role != adminRoleOperator || supplierActor.Scope != adminCredentialScopeSupplier {
		t.Fatalf("supplier credential resolved actor = %#v, err=%v", supplierActor, err)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE admin_operators SET role = 'viewer', updated_at = $2 WHERE username = $1`, "finance-bot", now.Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	resolved, err = repository.ResolveAdminAPIToken(ctx, created.Token, now.Add(2*time.Minute))
	if err != nil || resolved.Username != "finance-bot" || resolved.Role != adminRoleViewer {
		t.Fatalf("downgraded operator resolved actor = %#v, err=%v", resolved, err)
	}
	if _, err := repository.ImportSupplyUpload(ctx, nil, resolved, SupplyUploadInput{}, now.Add(2*time.Minute)); !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("viewer-bound key upload error = %v, want forbidden", err)
	}
	if _, err := repository.CreateAdminAPICredential(ctx, actor, "finance-bot", "over-privileged", adminRoleFinance, adminCredentialScopeAdmin, now.Add(2*time.Minute)); !errors.Is(err, ErrAdminAPICredential) {
		t.Fatalf("over-privileged key creation error = %v", err)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE admin_operators SET role = 'finance', enabled = FALSE, updated_at = $2 WHERE username = $1`, "finance-bot", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateAdminAPICredential(ctx, actor, "finance-bot", "disabled", adminRoleViewer, adminCredentialScopeAdmin, now.Add(3*time.Minute)); !errors.Is(err, ErrAdminAPICredential) {
		t.Fatalf("disabled operator key creation error = %v", err)
	}
	if _, err := repository.ResolveAdminAPIToken(ctx, created.Token, now.Add(4*time.Minute)); !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("disabled bound operator resolve error = %v, want forbidden", err)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE admin_operators SET enabled = TRUE, updated_at = $2 WHERE username = $1`, "finance-bot", now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	rotated, err := repository.CreateAdminAPICredential(ctx, actor, "finance-bot", "ci-adminapi", adminRoleFinance, adminCredentialScopeAdmin, now.Add(6*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Token == created.Token || rotated.Prefix == created.Prefix {
		t.Fatal("rotated key must issue a fresh token and prefix")
	}
	resolvedRotated, err := repository.ResolveAdminAPIToken(ctx, rotated.Token, now.Add(6*time.Minute+time.Second))
	if err != nil || resolvedRotated.Username != "finance-bot" || resolvedRotated.Role != adminRoleFinance {
		t.Fatalf("rotated key resolved actor = %#v, err=%v", resolvedRotated, err)
	}
	var lastUsedAt *time.Time
	if err := database.pool.QueryRow(ctx, `SELECT last_used_at FROM admin_api_credentials WHERE id = $1`, rotated.ID).Scan(&lastUsedAt); err != nil || lastUsedAt == nil {
		t.Fatalf("last_used_at was not updated: %v, err=%v", lastUsedAt, err)
	}

	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "key-attribution-sub2", Name: "Key attribution", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t)
	defer store.Close()
	attributionSuffix := now.UnixNano()
	attributionWorkspace := fmt.Sprintf("workspace-key-attribution-%d", attributionSuffix)
	attributionEmail := fmt.Sprintf("key-attribution-%d@example.test", attributionSuffix)
	uploadBatch, err := repository.ImportSupplyUpload(ctx, store, resolvedRotated, SupplyUploadInput{
		ProductCode:      "key-attribution-sub2",
		SourceFilename:   "key-attribution.json",
		ServiceExpiresAt: now.Add(2 * time.Hour),
		Payload:          supplyUploadIntegrationPayload(t, attributionWorkspace, attributionEmail, "v1"),
	}, now.Add(6*time.Minute+2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if uploadBatch.Operator != "finance-bot" || uploadBatch.Inserted != 1 {
		t.Fatalf("key-attributed upload batch = %#v", uploadBatch)
	}
	stats, err := repository.ListSupplyUploadOperatorStats(ctx, AdminActor{Username: "finance-bot", Role: adminRoleViewer})
	if err != nil {
		t.Fatal(err)
	}
	foundAttribution := false
	for _, stat := range stats {
		if stat.Operator == "finance-bot" && stat.Inserted == 1 {
			foundAttribution = true
		}
	}
	if !foundAttribution {
		t.Fatalf("operator stats did not attribute upload to bound operator: %#v", stats)
	}
	if err := repository.RevokeAdminAPICredential(ctx, actor, created.ID, now.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveAdminAPIToken(ctx, created.Token, now.Add(8*time.Minute)); !errors.Is(err, ErrAdminAPICredential) {
		t.Fatalf("revoked key resolve error = %v, want admin api credential", err)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE admin_api_credentials SET expires_at = $2 WHERE id = $1`, rotated.ID, now.Add(8*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveAdminAPIToken(ctx, rotated.Token, now.Add(9*time.Minute)); !errors.Is(err, ErrAdminAPICredential) {
		t.Fatalf("expired key resolve error = %v, want admin api credential", err)
	}
}

const customerTestDataTruncateSQL = `TRUNCATE agent_topup_idempotency, customer_invite_redemptions, agent_platform_invite_codes, customer_redeem_codes, customer_redeem_batches, admin_audit_events, admin_api_credentials, admin_operators, customer_sessions, customer_wallet_holds, customer_wallets, customer_users, chatgpt_workspace_kill, chatgpt_workspace_probe, hub_workspace_probe_hit, hub_workspace_kill, customer_retail_401_probes, workspace_hub_cleanup_jobs, workspace_supply_suppressions, supply_account_mutation_leases, hub_workspace_push_leases, customer_organizations, customer_products CASCADE`

func TestCustomerTestDataResetPreservesPublicAgentRateTiers(t *testing.T) {
	if strings.Contains(customerTestDataTruncateSQL, "agent_rate_tiers") {
		t.Fatal("shared integration cleanup must preserve migration-owned public rate tiers")
	}
}

func resetCustomerTestData(t *testing.T, database *SupplyPostgres) {
	t.Helper()
	if _, err := database.pool.Exec(context.Background(), customerTestDataTruncateSQL); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(context.Background(), `
		INSERT INTO agent_rate_tiers(
			id, name, rate, open_fee_fen, allow_open_child, allow_change_rate,
			status, sort_order, created_at, updated_at)
		SELECT value.id::uuid, value.name,
			value.rate, 0, TRUE, TRUE, 'active', value.sort_order, now(), now()
		FROM (VALUES
			('11111111-1111-4111-8111-111111111201', '代理 1.0', 1.0::numeric, 10),
			('11111111-1111-4111-8111-111111111202', '代理 1.2', 1.2::numeric, 20),
			('11111111-1111-4111-8111-111111111203', '代理 1.4', 1.4::numeric, 30),
			('11111111-1111-4111-8111-111111111204', '代理 1.6', 1.6::numeric, 40),
			('11111111-1111-4111-8111-111111111205', '代理 1.8', 1.8::numeric, 50),
			('11111111-1111-4111-8111-111111111206', '代理 2.0', 2.0::numeric, 60),
			('11111111-1111-4111-8111-111111111207', '代理 2.2', 2.2::numeric, 70),
			('11111111-1111-4111-8111-111111111208', '代理 2.4', 2.4::numeric, 80),
			('11111111-1111-4111-8111-111111111209', '代理 2.6', 2.6::numeric, 90),
			('11111111-1111-4111-8111-111111111210', '代理 2.8', 2.8::numeric, 100),
			('11111111-1111-4111-8111-111111111211', '代理 3.0', 3.0::numeric, 110)
		) AS value(id, name, rate, sort_order)
		ON CONFLICT (rate) DO UPDATE SET
			name=EXCLUDED.name, open_fee_fen=0, allow_open_child=TRUE,
			allow_change_rate=TRUE, status='active',
			sort_order=EXCLUDED.sort_order, updated_at=EXCLUDED.updated_at`); err != nil {
		t.Fatal(err)
	}
}
