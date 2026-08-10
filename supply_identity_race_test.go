package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func TestSupply_Identity_S_ID_03_ConcurrentSameEmail(t *testing.T) {
	database, store, repository, productCode, now := setupIdentityRaceHarness(t, "test-race-same-email")
	defer database.Close()
	defer store.Close()
	defer resetSupplyUploadIntegrationData(t, database)

	ws := "workspace-race-same-email"
	email := "same@example.com"
	payload := supplyUploadIntegrationPayload(t, ws, email, "v1")
	actor := AdminActor{Username: "alice", Role: adminRoleOperator}

	var wg sync.WaitGroup
	results := make([]SupplyUploadBatch, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index], errs[index] = repository.ImportSupplyUpload(context.Background(), store, actor, SupplyUploadInput{
				ProductCode: productCode, SourceFilename: fmt.Sprintf("c-%d.json", index),
				ServiceExpiresAt: now.Add(2 * time.Hour), Payload: payload,
			}, now)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	inserted := results[0].Inserted + results[1].Inserted
	dupOrUpdate := results[0].Duplicates + results[1].Duplicates + results[0].Updated + results[1].Updated
	if inserted != 1 || dupOrUpdate < 1 {
		t.Fatalf("batches=%#v %#v want exactly one insert", results[0], results[1])
	}
	assertNonRetiredUnitCount(t, database, ws, 1)
}

func TestSupply_Race_S_RACE_02_ConcurrentFirstInsertDifferentEmails(t *testing.T) {
	database, store, repository, productCode, now := setupIdentityRaceHarness(t, "test-race-ttl-pin")
	defer database.Close()
	defer store.Close()
	defer resetSupplyUploadIntegrationData(t, database)

	ws := "workspace-race-ttl-pin"
	actor := AdminActor{Username: "alice", Role: adminRoleOperator}
	anchorA := now.Add(90 * time.Minute)
	anchorB := now.Add(5 * time.Hour)

	var wg sync.WaitGroup
	results := make([]SupplyUploadBatch, 2)
	errs := make([]error, 2)
	expires := []time.Time{anchorA, anchorB}
	emails := []string{"a@example.com", "b@example.com"}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index], errs[index] = repository.ImportSupplyUpload(context.Background(), store, actor, SupplyUploadInput{
				ProductCode: productCode, SourceFilename: fmt.Sprintf("ttl-%d.json", index),
				ServiceExpiresAt: expires[index],
				Payload:          supplyUploadIntegrationPayload(t, ws, emails[index], "v1"),
			}, now)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v batch=%#v", i, err, results[i])
		}
		if results[i].Inserted != 1 || results[i].Rejected != 0 {
			t.Fatalf("worker %d batch=%#v", i, results[i])
		}
	}
	assertNonRetiredUnitCount(t, database, ws, 2)
	var anchors int
	var distinctExpires int
	ctx := context.Background()
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM supply_workspace_ttl_anchors WHERE workspace_external_id=$1`, ws).Scan(&anchors); err != nil {
		t.Fatal(err)
	}
	if anchors != 1 {
		t.Fatalf("anchors=%d want 1", anchors)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(DISTINCT unit.expires_at)
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE identity.workspace_external_id=$1 AND unit.status <> 'retired'`, ws).Scan(&distinctExpires); err != nil {
		t.Fatal(err)
	}
	if distinctExpires != 1 {
		t.Fatalf("distinct expires_at=%d want 1", distinctExpires)
	}
}

func TestSupply_TTL_S_TTL_02_IgnoreFormOnTopUp(t *testing.T) {
	database, store, repository, productCode, now := setupIdentityRaceHarness(t, "test-ttl-ignore-form")
	defer database.Close()
	defer store.Close()
	defer resetSupplyUploadIntegrationData(t, database)

	ws := "workspace-ttl-ignore-form"
	actor := AdminActor{Username: "alice", Role: adminRoleOperator}
	anchor := now.Add(2 * time.Hour)
	first, err := repository.ImportSupplyUpload(context.Background(), store, actor, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "first.json", ServiceExpiresAt: anchor,
		Payload: supplyUploadIntegrationPayload(t, ws, "first@example.com", "v1"),
	}, now)
	if err != nil || first.Inserted != 1 {
		t.Fatalf("first=%#v err=%v", first, err)
	}
	topup, err := repository.ImportSupplyUpload(context.Background(), store, actor, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "top.json", ServiceExpiresAt: now.Add(9 * time.Hour),
		Payload: supplyUploadIntegrationPayload(t, ws, "second@example.com", "v1"),
	}, now.Add(time.Second))
	if err != nil || topup.Inserted != 1 {
		t.Fatalf("topup=%#v err=%v", topup, err)
	}
	var inherited bool
	if err := database.pool.QueryRow(context.Background(), `
		SELECT item.ttl_inherited
		FROM supply_upload_items item
		JOIN supply_upload_batches batch ON batch.id = item.batch_id
		WHERE batch.public_id = $1 AND item.email_normalized = $2`, topup.PublicID, "second@example.com").Scan(&inherited); err != nil {
		t.Fatal(err)
	}
	if !inherited {
		t.Fatal("expected ttl_inherited=true on top-up")
	}
	var expires time.Time
	if err := database.pool.QueryRow(context.Background(), `
		SELECT unit.expires_at
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE identity.workspace_external_id=$1 AND identity.canonical_email_normalized='second@example.com'`, ws).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if !expires.UTC().Equal(anchor.UTC()) {
		t.Fatalf("expires=%v want anchor %v", expires.UTC(), anchor.UTC())
	}
}

func TestSupply_API_S_API_01_Exists(t *testing.T) {
	database, store, repository, productCode, now := setupIdentityRaceHarness(t, "test-exists-api")
	defer database.Close()
	defer store.Close()
	defer resetSupplyUploadIntegrationData(t, database)

	ws := "workspace-exists-api"
	email := "exists@example.com"
	actor := AdminActor{Username: "alice", Role: adminRoleOperator}
	if _, err := repository.ImportSupplyUpload(context.Background(), store, actor, SupplyUploadInput{
		ProductCode: productCode, SourceFilename: "e.json", ServiceExpiresAt: now.Add(time.Hour),
		Payload: supplyUploadIntegrationPayload(t, ws, email, "v1"),
	}, now); err != nil {
		t.Fatal(err)
	}
	admin := AdminActor{Username: "root", Role: adminRoleAdmin}
	found, err := repository.SupplyAccountExists(context.Background(), admin, ws, email)
	if err != nil || !found.Exists || found.UnitID == "" || found.UnitStatus != "ready" {
		t.Fatalf("exists=%#v err=%v", found, err)
	}
	missing, err := repository.SupplyAccountExists(context.Background(), admin, ws, "missing@example.com")
	if err != nil || missing.Exists {
		t.Fatalf("missing=%#v err=%v", missing, err)
	}
	if _, err := repository.SupplyAccountExists(context.Background(), AdminActor{Username: "", Role: adminRoleViewer}, ws, email); err == nil {
		t.Fatal("expected forbidden for empty viewer")
	}
}

func TestSupply_Race_S_RACE_05_DualReadRejectsForeignEmail(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	ws := "workspace-dual-reject"
	raw := []byte(`{"name":"owner@example.test","credentials":{"email":"owner@example.test"}}`)
	cipher, err := store.encrypt(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.client.HSet(ctx, store.key("sub2:workspace:"+ws),
		"workspace_id", ws, "email", "owner@example.test", "account_cipher", cipher, "updated_at", nowISO(),
	).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(ws, "intruder@example.test")}); err == nil {
		t.Fatal("expected dual-read rejection for foreign email")
	}
}

func setupIdentityRaceHarness(t *testing.T, productCode string) (*SupplyPostgres, *Store, *CustomerRepository, string, time.Time) {
	t.Helper()
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetSupplyUploadIntegrationData(t, database)
	now := time.Now().UTC().Truncate(time.Microsecond)
	seedUploadProduct(t, database, productCode, now)
	store := openTestStore(t)
	repository := NewCustomerRepository(database)
	repository.store = store
	return database, store, repository, productCode, now
}

func assertNonRetiredUnitCount(t *testing.T, database *SupplyPostgres, workspaceID string, want int) {
	t.Helper()
	var units int
	if err := database.pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE identity.workspace_external_id = $1 AND unit.status <> 'retired'`, workspaceID).Scan(&units); err != nil {
		t.Fatal(err)
	}
	if units != want {
		t.Fatalf("units=%d want %d", units, want)
	}
}
