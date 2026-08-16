package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestWorkspaceSuppressionLockUploadRaceQuarantinesNewSupply(t *testing.T) {
	database, store, repository, productCode, now := setupIdentityRaceHarness(t, "test-race-workspace-suppression")
	defer database.Close()
	defer store.Close()
	defer resetSupplyUploadIntegrationData(t, database)

	ctx := context.Background()
	workspaceID := "workspace-suppression-upload-race"
	uploadWorkspaceID := "Workspace-Suppression-Upload-Race"
	defer func() {
		_, _ = database.pool.Exec(context.Background(), `
			DELETE FROM workspace_supply_suppressions WHERE workspace_id=$1`, workspaceID)
	}()

	suppressionTx, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = suppressionTx.Rollback(context.Background())
		}
	}()
	if err := lockWorkspaceSuppressionsTx(ctx, suppressionTx, []string{" " + uploadWorkspaceID + " "}); err != nil {
		t.Fatal(err)
	}
	if _, err := suppressionTx.Exec(ctx, `
		INSERT INTO workspace_supply_suppressions(
			workspace_id,state,reason_code,reason,source_hub_id,source_hub_type,
			source_reference,generation,detected_at,last_signal_at,updated_at
		) VALUES($1,'active','429','upload race',NULL,'sub2api','race',1,$2,$2,$2)`,
		workspaceID, now); err != nil {
		t.Fatal(err)
	}

	type uploadResult struct {
		batch SupplyUploadBatch
		err   error
	}
	payload := supplyUploadIntegrationPayload(t, uploadWorkspaceID, "race@example.test", "v1")
	uploadDone := make(chan uploadResult, 1)
	go func() {
		batch, err := repository.ImportSupplyUpload(context.Background(), store,
			AdminActor{Username: "alice", Role: adminRoleOperator}, SupplyUploadInput{
				ProductCode:      productCode,
				SourceFilename:   "workspace-suppression-race.json",
				ServiceExpiresAt: now.Add(2 * time.Hour),
				Payload:          payload,
			}, now)
		uploadDone <- uploadResult{batch: batch, err: err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		var batches int
		if err := database.pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM supply_upload_batches WHERE product_code=$1`, productCode).Scan(&batches); err != nil {
			t.Fatal(err)
		}
		if batches > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("upload did not reach the finalise pipeline")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case result := <-uploadDone:
		t.Fatalf("upload escaped held suppression lock: batch=%#v err=%v", result.batch, result.err)
	case <-time.After(100 * time.Millisecond):
	}

	if err := suppressionTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	committed = true

	var result uploadResult
	select {
	case result = <-uploadDone:
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not finish after suppression commit")
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.batch.Inserted != 1 || result.batch.Rejected != 0 {
		t.Fatalf("upload batch = %#v", result.batch)
	}

	var identityState, identityPrevious, unitState, unitPrevious string
	var identityGeneration, unitGeneration int64
	if err := database.pool.QueryRow(ctx, `
		SELECT identity.status,identity.workspace_suppression_generation,
		       identity.workspace_suppression_previous_status,
		       unit.status,unit.workspace_suppression_generation,
		       unit.workspace_suppression_previous_status
		FROM supply_identities identity
		JOIN supply_units unit ON unit.identity_id=identity.id
		WHERE lower(btrim(identity.workspace_external_id))=$1`, workspaceID).Scan(
		&identityState, &identityGeneration, &identityPrevious,
		&unitState, &unitGeneration, &unitPrevious,
	); err != nil {
		t.Fatal(err)
	}
	if identityState != "quarantined" || unitState != "quarantined" ||
		identityGeneration != 1 || unitGeneration != 1 ||
		identityPrevious != "ready" || unitPrevious != "ready" {
		t.Fatalf("suppressed supply identity=%s/%d/%s unit=%s/%d/%s",
			identityState, identityGeneration, identityPrevious,
			unitState, unitGeneration, unitPrevious)
	}
	var ready int
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE lower(btrim(identity.workspace_external_id))=$1 AND unit.status='ready'`, workspaceID).Scan(&ready); err != nil {
		t.Fatal(err)
	}
	if ready != 0 {
		t.Fatalf("ready supply for suppressed workspace = %d, want 0", ready)
	}
}

func TestWorkspaceSuppressionLockFencesReservedDelivery(t *testing.T) {
	database, store, repository, productCode, now := setupIdentityRaceHarness(t, "test-race-workspace-delivery")
	defer database.Close()
	defer store.Close()
	defer resetSupplyUploadIntegrationData(t, database)

	ctx := context.Background()
	workspaceID := "workspace-suppression-delivery-race"
	payload := supplyUploadIntegrationPayload(t, workspaceID, "delivery-race@example.test", "v1")
	if _, err := repository.ImportSupplyUpload(ctx, store,
		AdminActor{Username: "alice", Role: adminRoleOperator}, SupplyUploadInput{
			ProductCode:      productCode,
			SourceFilename:   "workspace-suppression-delivery-race.json",
			ServiceExpiresAt: now.Add(2 * time.Hour),
			Payload:          payload,
		}, now); err != nil {
		t.Fatal(err)
	}
	var unitID string
	if err := database.pool.QueryRow(ctx, `
		SELECT unit.id::text
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE lower(btrim(identity.workspace_external_id))=$1`, workspaceID).Scan(&unitID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_units SET status='reserved',updated_at=$2,version=version+1
		WHERE id=$1`, unitID, now); err != nil {
		t.Fatal(err)
	}

	// The disabled signal owns the workspace lock but has not committed its
	// quarantine mutation yet. A delivery transaction must wait at the same
	// lock; otherwise it can commit reserved -> delivered before the tombstone
	// becomes visible.
	suppressionTx, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = suppressionTx.Rollback(context.Background())
		}
	}()
	if err := lockWorkspaceSuppressionsTx(ctx, suppressionTx, []string{workspaceID}); err != nil {
		t.Fatal(err)
	}
	if _, err := suppressionTx.Exec(ctx, `
		INSERT INTO workspace_supply_suppressions(
			workspace_id,state,reason_code,reason,source_hub_id,source_hub_type,
			source_reference,generation,detected_at,last_signal_at,updated_at)
		VALUES($1,'active','429','delivery race',NULL,'sub2api','race',1,$2,$2,$2)`,
		workspaceID, now); err != nil {
		t.Fatal(err)
	}

	type deliveryResult struct {
		updated int64
		err     error
	}
	deliveryDone := make(chan deliveryResult, 1)
	go func() {
		deliveryTx, beginErr := database.pool.BeginTx(context.Background(), pgx.TxOptions{})
		if beginErr != nil {
			deliveryDone <- deliveryResult{err: beginErr}
			return
		}
		defer func() { _ = deliveryTx.Rollback(context.Background()) }()
		if lockErr := lockProductSupplyWorkspaces(context.Background(), deliveryTx, productCode, now); lockErr != nil {
			deliveryDone <- deliveryResult{err: lockErr}
			return
		}
		command, updateErr := deliveryTx.Exec(context.Background(), `
			UPDATE supply_units unit
			SET status='delivered',updated_at=$2,version=unit.version+1
			WHERE unit.id=$1 AND unit.status='reserved'`, unitID, now)
		if updateErr != nil {
			deliveryDone <- deliveryResult{err: updateErr}
			return
		}
		if commitErr := deliveryTx.Commit(context.Background()); commitErr != nil {
			deliveryDone <- deliveryResult{err: commitErr}
			return
		}
		deliveryDone <- deliveryResult{updated: command.RowsAffected()}
	}()
	select {
	case result := <-deliveryDone:
		t.Fatalf("delivery crossed held suppression lock: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	if err := suppressionTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	committed = true
	select {
	case result := <-deliveryDone:
		if result.err == nil {
			t.Fatalf("delivery committed after suppression: updated=%d", result.updated)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delivery did not finish after suppression commit")
	}
	var status string
	if err := database.pool.QueryRow(ctx, `SELECT status FROM supply_units WHERE id=$1`, unitID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == "delivered" {
		t.Fatalf("suppressed reserved unit escaped as delivered")
	}
}

func TestProductSupplyLockFencesWorkspaceInsertedAfterLegacyEnumeration(t *testing.T) {
	database, store, _, productCode, now := setupIdentityRaceHarness(t, "test-race-product-enumeration")
	defer database.Close()
	defer store.Close()
	defer resetSupplyUploadIntegrationData(t, database)

	ctx := context.Background()
	workspaceID := "workspace-late-product-enumeration"
	email := "late-product-enumeration@example.test"
	defer func() {
		_, _ = database.pool.Exec(context.Background(), `
			DELETE FROM workspace_supply_suppressions WHERE workspace_id=$1`, workspaceID)
	}()

	// Legacy pickup takes the product lock before enumerating workspaces. There
	// is deliberately no inventory yet, so the first enumeration cannot know the
	// workspace that the concurrent upload is about to create.
	pickupTx, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pickupClosed := false
	defer func() {
		if !pickupClosed {
			_ = pickupTx.Rollback(context.Background())
		}
	}()
	if err := lockProductSupplyWorkspaces(ctx, pickupTx, productCode, now); err != nil {
		t.Fatal(err)
	}

	uploadTx, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = uploadTx.Rollback(context.Background()) }()
	var uploadPID int
	if err := uploadTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&uploadPID); err != nil {
		t.Fatal(err)
	}
	identityID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	revisionID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	unitID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	uploadDone := make(chan error, 1)
	go func() {
		if err := lockSupplyProductsSharedTx(context.Background(), uploadTx, []string{productCode}); err != nil {
			uploadDone <- err
			return
		}
		if err := lockWorkspaceSuppressionsTx(context.Background(), uploadTx, []string{workspaceID}); err != nil {
			uploadDone <- err
			return
		}
		subject := supplyIdentityProviderSubject(workspaceID, email)
		if _, err := uploadTx.Exec(context.Background(), `
			INSERT INTO supply_identities(
				id,provider_code,provider_subject_id,provider_account_id,status,
				canonical_email_normalized,plan_type,workspace_external_id,
				first_seen_at,created_at,updated_at)
			VALUES($1,'openai',$2,$2,'ready',$3,'team',$4,$5,$5,$5)`,
			identityID, subject, email, workspaceID, now); err != nil {
			uploadDone <- err
			return
		}
		if _, err := uploadTx.Exec(context.Background(), `
			INSERT INTO supply_credential_revisions(
				id,identity_id,kind,secret_ref,fingerprint,expires_at,observed_at,created_at)
			VALUES($1,$2,'session',$3,'late-product-race',$4,$5,$5)`,
			revisionID, identityID, sub2PersonSecretRef(workspaceID, email), now.Add(2*time.Hour), now); err != nil {
			uploadDone <- err
			return
		}
		if _, err := uploadTx.Exec(context.Background(), `
			INSERT INTO supply_units(
				id,identity_id,capability_code,status,effective_from,expires_at,
				quality_snapshot,created_at,updated_at)
			VALUES($1,$2,$3,'ready',$4,$5,'{}'::jsonb,$4,$4)`,
			unitID, identityID, productCode, now, now.Add(2*time.Hour)); err != nil {
			uploadDone <- err
			return
		}
		if err := uploadTx.Commit(context.Background()); err != nil {
			uploadDone <- err
			return
		}
		uploadDone <- nil
	}()
	waitForWorkspaceAdvisoryLock(t, database, uploadPID)

	// Suppression wins the unseen workspace while its upload is fenced behind
	// the product lock. Since no committed unit exists yet, the suppression path
	// can take the workspace lock directly and persist the tombstone.
	suppressionTx, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := lockWorkspaceSupplyProductsTx(ctx, suppressionTx, workspaceID); err != nil {
		_ = suppressionTx.Rollback(context.Background())
		t.Fatal(err)
	}
	if err := lockWorkspaceSuppressionsTx(ctx, suppressionTx, []string{workspaceID}); err != nil {
		_ = suppressionTx.Rollback(context.Background())
		t.Fatal(err)
	}
	if _, err := suppressionTx.Exec(ctx, `
		INSERT INTO workspace_supply_suppressions(
			workspace_id,state,reason_code,reason,source_hub_id,source_hub_type,
			source_reference,generation,detected_at,last_signal_at,updated_at)
		VALUES($1,'active','429','late workspace race',NULL,'sub2api','race',1,$2,$2,$2)`,
		workspaceID, now); err != nil {
		_ = suppressionTx.Rollback(context.Background())
		t.Fatal(err)
	}
	if err := suppressionTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	locked, err := lockSellableUnits(ctx, pickupTx, productCode, 1, now, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(locked) != 0 {
		t.Fatalf("late workspace became selectable while product lock held: %#v", locked)
	}
	if err := pickupTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	pickupClosed = true

	select {
	case err := <-uploadDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("late workspace upload did not finish after product lock release")
	}

	var identityState, unitState string
	if err := database.pool.QueryRow(ctx, `
		SELECT identity.status,unit.status
		FROM supply_identities identity
		JOIN supply_units unit ON unit.identity_id=identity.id
		WHERE identity.id=$1 AND unit.id=$2`, identityID, unitID).Scan(&identityState, &unitState); err != nil {
		t.Fatal(err)
	}
	if identityState != "quarantined" || unitState != "quarantined" {
		t.Fatalf("late suppressed workspace escaped identity=%s unit=%s", identityState, unitState)
	}
}

func TestWorkspaceSuppressionLockMultipleWorkspacesAvoidsDeadlock(t *testing.T) {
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

	workspaceA := fmt.Sprintf("workspace-lock-a-%d", time.Now().UnixNano())
	workspaceB := fmt.Sprintf("workspace-lock-b-%d", time.Now().UnixNano())
	blocker, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if err := lockWorkspaceSuppressionsTx(ctx, blocker, []string{workspaceA}); err != nil {
		t.Fatal(err)
	}

	forward, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = forward.Rollback(context.Background()) }()
	var forwardPID int
	if err := forward.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&forwardPID); err != nil {
		t.Fatal(err)
	}
	forwardDone := make(chan error, 1)
	go func() {
		lockCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := lockWorkspaceSuppressionsTx(lockCtx, forward, []string{workspaceA, workspaceB}); err != nil {
			forwardDone <- err
			return
		}
		forwardDone <- forward.Commit(lockCtx)
	}()
	waitForWorkspaceAdvisoryLock(t, database, forwardPID)

	reverse, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reverse.Rollback(context.Background()) }()
	var reversePID int
	if err := reverse.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&reversePID); err != nil {
		t.Fatal(err)
	}
	reverseDone := make(chan error, 1)
	go func() {
		lockCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := lockWorkspaceSuppressionsTx(lockCtx, reverse, []string{workspaceB, workspaceA, workspaceB}); err != nil {
			reverseDone <- err
			return
		}
		reverseDone <- reverse.Commit(lockCtx)
	}()
	waitForWorkspaceAdvisoryLock(t, database, reversePID)

	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for name, done := range map[string]<-chan error{"forward": forwardDone, "reverse": reverseDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s workspace lock transaction: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s workspace lock transaction timed out", name)
		}
	}
}

func waitForWorkspaceAdvisoryLock(t *testing.T, database *SupplyPostgres, backendPID int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		var waiting bool
		err := database.pool.QueryRow(ctx, `
			SELECT COALESCE(wait_event_type='Lock' AND lower(wait_event)='advisory',FALSE)
			FROM pg_stat_activity WHERE pid=$1`, backendPID).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("backend %d did not wait for advisory lock", backendPID)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
