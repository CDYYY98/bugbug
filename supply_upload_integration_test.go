package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func TestSupplyUploadRepositoryWorkspaceDedupAndOperatorStats(t *testing.T) {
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

	productID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	const productCode = "test-upload-sub2"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, enabled, created_at, updated_at)
		VALUES ($1, $2, 'Upload integration', 'sub2_bundle_v1', 500, true, $3, $3)
		ON CONFLICT (code) DO UPDATE SET fulfillment_kind = EXCLUDED.fulfillment_kind,
			enabled = true, updated_at = EXCLUDED.updated_at`, productID, productCode, now); err != nil {
		t.Fatal(err)
	}

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database)
	alice := AdminActor{Username: "alice", Role: adminRoleOperator}
	bob := AdminActor{Username: "bob", Role: adminRoleOperator}
	orderedDryRunPayload := supplyUploadIntegrationMultiPayload(t, "workspace-dry-run-order", "dry-run-order@example.com", []string{"v1", "v1", "v2", "v2"})
	orderedDryRun, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "ordered-dry-run.json",
		ServiceExpiresAt: now.Add(time.Hour),
		Payload:          orderedDryRunPayload,
		DryRun:           true,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if orderedDryRun.Total != 4 || orderedDryRun.Inserted != 1 || orderedDryRun.Updated != 1 || orderedDryRun.Duplicates != 2 || orderedDryRun.Rejected != 0 {
		t.Fatalf("ordered dry-run batch = %#v, want inserted/update/duplicate = 1/1/2", orderedDryRun)
	}

	payload := supplyUploadIntegrationPayload(t, "workspace-upload-one", "same@example.com", "credential-v1")
	first, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "first.json",
		ServiceExpiresAt: now.Add(time.Hour),
		Payload:          payload,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if first.Inserted != 1 || first.Total != 1 || first.Updated != 0 || first.Duplicates != 0 || first.Rejected != 0 {
		t.Fatalf("first batch = %#v", first)
	}
	if count, err := store.AccountCount(ctx); err != nil || count != 0 {
		t.Fatalf("legacy operations pool count = %d, err = %v; supply uploads must not populate it", count, err)
	}
	secrets, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef("workspace-upload-one", "same@example.com")})
	if err != nil || len(secrets) != 1 {
		t.Fatalf("stored secret count = %d, err = %v", len(secrets), err)
	}

	if err := store.client.Del(ctx, store.key("sub2:workspace:workspace-upload-one"+sub2PersonEmailMarker+"same@example.com")).Err(); err != nil {
		t.Fatal(err)
	}
	duplicate, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "duplicate.json",
		ServiceExpiresAt: now.Add(2 * time.Hour),
		Payload:          payload,
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if duplicate.Duplicates != 1 || duplicate.Inserted != 0 {
		t.Fatalf("duplicate batch = %#v", duplicate)
	}
	if _, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef("workspace-upload-one", "same@example.com")}); err != nil {
		t.Fatalf("duplicate import did not repair missing Redis secret: %v", err)
	}

	rotated := supplyUploadIntegrationPayload(t, "workspace-upload-one", "same@example.com", "credential-v2")
	foreignDryRun, err := repository.ImportSupplyUpload(ctx, store, bob, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "foreign-dry-run.json",
		ServiceExpiresAt: now.Add(3 * time.Hour),
		Payload:          rotated,
		DryRun:           true,
	}, now.Add(1500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if foreignDryRun.Rejected != 1 || foreignDryRun.Inserted != 0 || foreignDryRun.Updated != 0 || foreignDryRun.Duplicates != 0 {
		t.Fatalf("foreign-owner dry-run batch = %#v, want one rejected item", foreignDryRun)
	}
	foreignUpload, err := repository.ImportSupplyUpload(ctx, store, bob, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "foreign-upload.json",
		ServiceExpiresAt: now.Add(3 * time.Hour),
		Payload:          rotated,
	}, now.Add(1750*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if foreignUpload.Rejected != 1 || foreignUpload.Inserted != 0 || foreignUpload.Updated != 0 || foreignUpload.Duplicates != 0 {
		t.Fatalf("foreign-owner upload batch = %#v, want one rejected item", foreignUpload)
	}
	foreignDetail, err := repository.GetSupplyUploadBatch(ctx, bob, foreignUpload.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if len(foreignDetail.Items) != 1 || foreignDetail.Items[0].Status != supplyUploadStatusRejected ||
		foreignDetail.Items[0].RejectReason != safeSupplyUploadRejectReason(ErrSupplyUploadOperatorMismatch) {
		t.Fatalf("foreign-owner detail = %#v", foreignDetail)
	}

	updated, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "rotated.json",
		ServiceExpiresAt: now.Add(3 * time.Hour),
		Payload:          rotated,
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if updated.Updated != 1 || updated.Inserted != 0 {
		t.Fatalf("updated batch = %#v", updated)
	}

	secondWorkspace := supplyUploadIntegrationPayload(t, "workspace-upload-two", "same@example.com", "credential-v1")
	second, err := repository.ImportSupplyUpload(ctx, store, bob, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   "same-email-new-workspace.json",
		ServiceExpiresAt: now.Add(time.Hour),
		Payload:          secondWorkspace,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if second.Inserted != 1 {
		t.Fatalf("same-email different-workspace batch = %#v", second)
	}

	var identities, units, activeCredentials int
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM supply_identities
		WHERE workspace_external_id IN ('workspace-upload-one', 'workspace-upload-two')`).Scan(&identities); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE identity.workspace_external_id IN ('workspace-upload-one', 'workspace-upload-two')
			AND unit.status <> 'retired'`).Scan(&units); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM supply_credential_revisions revision
		JOIN supply_identities identity ON identity.id = revision.identity_id
		WHERE identity.workspace_external_id = 'workspace-upload-one'
			AND revision.kind = 'session' AND revision.revoked_at IS NULL`).Scan(&activeCredentials); err != nil {
		t.Fatal(err)
	}
	if identities != 2 || units != 2 || activeCredentials != 1 {
		t.Fatalf("identities=%d units=%d active_credentials=%d, want 2/2/1", identities, units, activeCredentials)
	}

	concurrentPayload := supplyUploadIntegrationPayload(t, "workspace-upload-race", "race@example.com", "race-v1")
	start := make(chan struct{})
	results := make(chan SupplyUploadBatch, 2)
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for index, actor := range []AdminActor{alice, bob} {
		workers.Add(1)
		go func(index int, actor AdminActor) {
			defer workers.Done()
			<-start
			batch, err := repository.ImportSupplyUpload(ctx, store, actor, SupplyUploadInput{
				ProductCode:      productCode,
				SourceFilename:   fmt.Sprintf("race-%d.json", index),
				ServiceExpiresAt: now.Add(time.Hour),
				Payload:          concurrentPayload,
			}, now.Add(time.Duration(10+index)*time.Second))
			if err != nil {
				errs <- err
				return
			}
			results <- batch
		}(index, actor)
	}
	close(start)
	workers.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	inserted, rejected := 0, 0
	for batch := range results {
		inserted += batch.Inserted
		rejected += batch.Rejected
	}
	if inserted != 1 || rejected != 1 {
		t.Fatalf("concurrent results inserted=%d rejected=%d, want 1/1", inserted, rejected)
	}

	admin := AdminActor{Username: "root", Role: adminRoleAdmin}
	allBatches, err := repository.ListSupplyUploadBatches(ctx, admin, 200)
	if err != nil {
		t.Fatal(err)
	}
	if !supplyUploadBatchesContain(allBatches, first.PublicID) || !supplyUploadBatchesContain(allBatches, duplicate.PublicID) || !supplyUploadBatchesContain(allBatches, second.PublicID) {
		t.Fatalf("admin batch list is incomplete: %#v", allBatches)
	}

	aliceBatches, err := repository.ListSupplyUploadBatches(ctx, alice, 200)
	if err != nil {
		t.Fatal(err)
	}
	if !supplyUploadBatchesContain(aliceBatches, first.PublicID) || !supplyUploadBatchesContain(aliceBatches, updated.PublicID) || !supplyUploadBatchesContain(aliceBatches, duplicate.PublicID) || supplyUploadBatchesContain(aliceBatches, second.PublicID) || supplyUploadBatchesContain(aliceBatches, foreignUpload.PublicID) {
		t.Fatalf("alice batch isolation failed: %#v", aliceBatches)
	}
	for _, batch := range aliceBatches {
		if batch.Operator != "alice" {
			t.Fatalf("alice list leaked operator %q batch %#v", batch.Operator, batch)
		}
	}
	if len(first.WorkspaceIDs) != 1 || first.WorkspaceIDs[0] != "workspace-upload-one" {
		t.Fatalf("import response workspace IDs = %#v", first.WorkspaceIDs)
	}
	ownDetail, err := repository.GetSupplyUploadBatch(ctx, alice, first.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if ownDetail.Batch.Operator != "alice" || len(ownDetail.Batch.WorkspaceIDs) != 1 || ownDetail.Batch.WorkspaceIDs[0] != "workspace-upload-one" || len(ownDetail.Items) != 1 || ownDetail.Items[0].WorkspaceID != "workspace-upload-one" {
		t.Fatalf("alice detail missing supplier/workspace fields: %#v", ownDetail)
	}
	if _, err := repository.GetSupplyUploadBatch(ctx, alice, second.PublicID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-operator detail error = %v, want opaque not found", err)
	}

	adminStats, err := repository.ListSupplyUploadOperatorStats(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, stat := range adminStats {
		seen[stat.Operator] = true
	}
	if !seen["alice"] || !seen["bob"] {
		t.Fatalf("admin stats missing alice or bob: %#v", adminStats)
	}
	aliceStats, err := repository.ListSupplyUploadOperatorStats(ctx, alice)
	if err != nil || len(aliceStats) != 1 || aliceStats[0].Operator != "alice" {
		t.Fatalf("alice stats isolation = %#v, err = %v", aliceStats, err)
	}
	viewerAlice := AdminActor{Username: "alice", Role: adminRoleViewer}
	viewerBatches, err := repository.ListSupplyUploadBatches(ctx, viewerAlice, 200)
	if err != nil || len(viewerBatches) != len(aliceBatches) {
		t.Fatalf("viewer compatibility scope = %#v, err = %v", viewerBatches, err)
	}
	financeBob := AdminActor{Username: "bob", Role: adminRoleFinance}
	financeStats, err := repository.ListSupplyUploadOperatorStats(ctx, financeBob)
	if err != nil || len(financeStats) != 1 || financeStats[0].Operator != "bob" {
		t.Fatalf("finance compatibility scope = %#v, err = %v", financeStats, err)
	}
	if _, err := repository.ListSupplyUploadBatches(ctx, AdminActor{Username: "unknown", Role: "unknown"}, 10); !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("unknown role read error = %v", err)
	}
}

func supplyUploadBatchesContain(items []SupplyUploadBatch, publicID string) bool {
	for _, item := range items {
		if item.PublicID == publicID {
			return true
		}
	}
	return false
}

func supplyUploadIntegrationPayload(t *testing.T, workspaceID, email, credentialVersion string) []byte {
	t.Helper()
	return supplyUploadIntegrationMultiPayload(t, workspaceID, email, []string{credentialVersion})
}

func supplyUploadIntegrationMultiPayload(t *testing.T, workspaceID, email string, credentialVersions []string) []byte {
	t.Helper()
	token := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	accounts := make([]map[string]any, 0, len(credentialVersions))
	for _, credentialVersion := range credentialVersions {
		accounts = append(accounts, map[string]any{
			"credentials": map[string]any{
				"access_token":  token + credentialVersion,
				"refresh_token": "refresh-" + credentialVersion,
				"id_token":      "id-" + credentialVersion,
				"email":         email,
				"expires_at":    time.Now().Add(24 * time.Hour).Unix(),
				"plan_type":     "self_serve_business_usage_based",
			},
		})
	}
	return supplyUploadTestPayload(t, accounts)
}

func resetSupplyUploadIntegrationData(t *testing.T, database *SupplyPostgres) {
	t.Helper()
	ctx := context.Background()
	if _, err := database.pool.Exec(ctx, `TRUNCATE supply_upload_batches CASCADE`); err != nil {
		t.Fatal(err)
	}
	resetSupplyTestData(t, database)
	if _, err := database.pool.Exec(ctx, `DELETE FROM customer_products WHERE code LIKE 'test-upload-sub2' OR code LIKE 'test-identity-%' OR code LIKE 'test-ttl-%' OR code LIKE 'test-dry-run' OR code LIKE 'test-race-%' OR code LIKE 'test-exists-%'`); err != nil {
		t.Fatal(err)
	}
}
