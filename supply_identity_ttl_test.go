package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestSupply_Identity_S_ID_01_ManyEmailsOneWS(t *testing.T) {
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

	productCode := "test-identity-multi-email"
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedUploadProduct(t, database, productCode, now)

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database)
	actor := AdminActor{Username: "alice", Role: adminRoleOperator}
	ws := "workspace-multi-email"
	accounts := make([]byte, 0, 512)
	accounts = append(accounts, []byte(`{"accounts":[`)...)
	for i := 0; i < 3; i++ {
		if i > 0 {
			accounts = append(accounts, ',')
		}
		email := fmt.Sprintf("user%d@example.com", i+1)
		accounts = append(accounts, supplyUploadIntegrationPayloadAccount(t, ws, email, "cred-"+email)...)
	}
	accounts = append(accounts, ']', '}')

	batch, err := repository.ImportSupplyUpload(ctx, store, actor, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "multi.json",
		ServiceExpiresAt: now.Add(2 * time.Hour),
		Payload:          accounts,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if batch.Inserted != 3 || batch.Rejected != 0 {
		t.Fatalf("batch = %#v", batch)
	}
	var units int
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE identity.workspace_external_id = $1 AND unit.status <> 'retired'`, ws).Scan(&units); err != nil {
		t.Fatal(err)
	}
	if units != 3 {
		t.Fatalf("units=%d want 3", units)
	}
	var distinctExpires int
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(DISTINCT unit.expires_at) FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE identity.workspace_external_id = $1 AND unit.status <> 'retired'`, ws).Scan(&distinctExpires); err != nil {
		t.Fatal(err)
	}
	if distinctExpires != 1 {
		t.Fatalf("distinct expires_at=%d want 1 (shared anchor)", distinctExpires)
	}
}

func TestSupply_TTL_S_TTL_01_TopUpInheritsAnchor(t *testing.T) {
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

	productCode := "test-ttl-anchor"
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedUploadProduct(t, database, productCode, now)
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database)
	actor := AdminActor{Username: "alice", Role: adminRoleOperator}
	ws := "workspace-ttl-anchor"
	anchor := now.Add(90 * time.Minute)

	first, err := repository.ImportSupplyUpload(ctx, store, actor, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "a.json", ServiceExpiresAt: anchor,
		Payload: supplyUploadIntegrationPayload(t, ws, "a@example.com", "v1"),
	}, now)
	if err != nil || first.Inserted != 1 {
		t.Fatalf("first=%#v err=%v", first, err)
	}
	topup, err := repository.ImportSupplyUpload(ctx, store, actor, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "b.json", ServiceExpiresAt: now.Add(5 * time.Hour),
		Payload: supplyUploadIntegrationPayload(t, ws, "b@example.com", "v1"),
	}, now.Add(time.Second))
	if err != nil || topup.Inserted != 1 {
		t.Fatalf("topup=%#v err=%v", topup, err)
	}
	var expires []time.Time
	rows, err := database.pool.Query(ctx, `
		SELECT unit.expires_at FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE identity.workspace_external_id = $1 AND unit.status <> 'retired'
		ORDER BY identity.canonical_email_normalized`, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var value time.Time
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		expires = append(expires, value.UTC())
	}
	if len(expires) != 2 || !expires[0].Equal(anchor.UTC()) || !expires[1].Equal(anchor.UTC()) {
		t.Fatalf("expires=%v want both %v", expires, anchor.UTC())
	}
}

func TestSupply_API_S_API_02_DryRun(t *testing.T) {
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
	productCode := "test-dry-run"
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedUploadProduct(t, database, productCode, now)
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database)
	actor := AdminActor{Username: "alice", Role: adminRoleOperator}
	ws := "workspace-dry-run"
	payload := supplyUploadIntegrationPayload(t, ws, "dry@example.com", "v1")
	dry, err := repository.ImportSupplyUpload(ctx, store, actor, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "dry.json", ServiceExpiresAt: now.Add(time.Hour),
		Payload: payload, DryRun: true,
	}, now)
	if err != nil || dry.Inserted != 1 {
		t.Fatalf("dry=%#v err=%v", dry, err)
	}
	var identities int
	if err := database.pool.QueryRow(ctx, `SELECT COUNT(*) FROM supply_identities WHERE workspace_external_id=$1`, ws).Scan(&identities); err != nil {
		t.Fatal(err)
	}
	if identities != 0 {
		t.Fatalf("dry_run wrote identities=%d", identities)
	}
	if n, _ := store.client.Exists(ctx, store.key("sub2:workspace:"+ws+sub2PersonEmailMarker+"dry@example.com")).Result(); n != 0 {
		t.Fatal("dry_run wrote redis secret")
	}
}

func seedUploadProduct(t *testing.T, database *SupplyPostgres, productCode string, now time.Time) {
	t.Helper()
	productID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(context.Background(), `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, enabled, created_at, updated_at)
		VALUES ($1, $2, 'Identity TTL product', 'sub2_bundle_v1', 500, true, $3, $3)
		ON CONFLICT (code) DO UPDATE SET fulfillment_kind = EXCLUDED.fulfillment_kind,
			enabled = true, updated_at = EXCLUDED.updated_at`, productID, productCode, now); err != nil {
		t.Fatal(err)
	}
}

func supplyUploadIntegrationPayloadAccount(t *testing.T, workspaceID, email, fingerprintSeed string) []byte {
	t.Helper()
	full := supplyUploadIntegrationPayload(t, workspaceID, email, fingerprintSeed)
	// strip outer {"accounts":[ ... ]}
	const prefix = `{"accounts":[`
	const suffix = `]}`
	s := string(full)
	if len(s) < len(prefix)+len(suffix) {
		t.Fatal("payload too short")
	}
	return []byte(s[len(prefix) : len(s)-len(suffix)])
}
