package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func (repository *CustomerRepository) RunSupplyIngestWorkers(ctx context.Context) {
	runtime := repository.ensureSupplyIngestRuntime()
	if runtime == nil {
		return
	}
	if !runtime.started.CompareAndSwap(false, true) {
		return
	}
	for worker := 0; worker < runtime.cfg.FinaliserWorkers; worker++ {
		go repository.supplyFinaliserLoop(ctx, runtime)
	}
	go repository.supplyOrphanReaperLoop(ctx, runtime)
}

func (repository *CustomerRepository) supplyFinaliserLoop(ctx context.Context, runtime *supplyIngestRuntime) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		processed, err := repository.processNextSupplyUploadShard(ctx, runtime, time.Now().UTC())
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		if processed {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-runtime.wake:
		case <-ticker.C:
		}
	}
}

func (repository *CustomerRepository) supplyOrphanReaperLoop(ctx context.Context, runtime *supplyIngestRuntime) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if repository.store == nil {
				continue
			}
			_, _ = repository.store.ReapOrphanSub2Secrets(ctx, time.Now().UTC(), 512)
			_ = repository.reconcileReadySecretsFailClosed(ctx, time.Now().UTC())
		}
	}
}

func (repository *CustomerRepository) processNextSupplyUploadShard(ctx context.Context, runtime *supplyIngestRuntime, now time.Time) (bool, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return false, errors.New("customer repository is not initialized")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var shardID, batchID string
	var shardKey, version int
	err = tx.QueryRow(ctx, `
		SELECT id::text, batch_id::text, shard_key, version
		FROM supply_upload_shards
		WHERE state IN ('queued', 'processing')
		  AND (next_attempt_at IS NULL OR next_attempt_at <= $1)
		  AND (lease_until IS NULL OR lease_until <= $1)
		ORDER BY COALESCE(next_attempt_at, created_at), created_at
		FOR UPDATE SKIP LOCKED
		LIMIT 1`, now).Scan(&shardID, &batchID, &shardKey, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	leaseUntil := now.Add(runtime.cfg.ShardLease)
	tag, err := tx.Exec(ctx, `
		UPDATE supply_upload_shards
		SET state = 'processing',
			lease_until = $3,
			attempt_count = attempt_count + 1,
			updated_at = $2,
			version = version + 1
		WHERE id = $1::uuid AND version = $4`, shardID, now, leaseUntil, version)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return true, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}

	claimedVersion := version + 1
	finaliseCtx, cancelFinalise := context.WithCancel(ctx)
	var renewWG sync.WaitGroup
	renewWG.Add(1)
	go func() {
		defer renewWG.Done()
		ticker := time.NewTicker(runtime.cfg.ShardRenew)
		defer ticker.Stop()
		for {
			select {
			case <-finaliseCtx.Done():
				return
			case renewedAt := <-ticker.C:
				_, _ = repository.database.pool.Exec(finaliseCtx, `
					UPDATE supply_upload_shards
					SET lease_until = $2, updated_at = $3
					WHERE id = $1::uuid AND state = 'processing' AND version = $4`,
					shardID, renewedAt.UTC().Add(runtime.cfg.ShardLease), renewedAt.UTC(), claimedVersion)
			}
		}
	}()
	finaliseErr := repository.finaliseSupplyUploadShard(ctx, runtime, batchID, shardID, shardKey, claimedVersion, now)
	cancelFinalise()
	renewWG.Wait()
	if finaliseErr != nil {
		_ = repository.requeueSupplyUploadShard(ctx, shardID, claimedVersion, finaliseErr, now)
		return true, nil
	}
	if productCode := repository.supplyUploadBatchProductCode(ctx, batchID); productCode != "" {
		_ = repository.openAllocationWindowForCode(ctx, productCode, now)
	}
	return true, nil
}

func (repository *CustomerRepository) requeueSupplyUploadShard(ctx context.Context, shardID string, claimedVersion int, cause error, now time.Time) error {
	message := strings.TrimSpace(cause.Error())
	if len(message) > 500 {
		message = message[:500]
	}
	code := "finalise_retry"
	delay := 2 * time.Second
	var pgErr *pgconn.PgError
	if errors.As(cause, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01") {
		code = "serialization_conflict"
		delay = time.Second
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var batchID, state string
	err = tx.QueryRow(ctx, `
		UPDATE supply_upload_shards
		SET state = CASE WHEN attempt_count >= 20 THEN 'dead' ELSE 'queued' END,
			lease_until = NULL,
			next_attempt_at = $3,
			error_code = $4,
			error_message = $5,
			updated_at = $2,
			version = version + 1
		WHERE id = $1::uuid AND state = 'processing' AND version = $6
		RETURNING batch_id::text, state`, shardID, now, now.Add(delay), code, message, claimedVersion).Scan(&batchID, &state)
	if err != nil {
		return err
	}
	terminal := false
	if state == "dead" {
		terminal, err = repository.maybeCompleteSupplyUploadBatch(ctx, tx, batchID, now)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if terminal {
		if runtime := repository.ensureSupplyIngestRuntime(); runtime != nil {
			runtime.admissionReleaseBatch(batchID)
		}
	}
	return nil
}

func (repository *CustomerRepository) supplyUploadBatchProductCode(ctx context.Context, batchID string) string {
	if repository == nil || repository.database == nil || repository.database.pool == nil || batchID == "" {
		return ""
	}
	var productCode string
	if err := repository.database.pool.QueryRow(ctx, `SELECT product_code FROM supply_upload_batches WHERE id=$1::uuid`, batchID).Scan(&productCode); err != nil {
		return ""
	}
	return productCode
}

func (repository *CustomerRepository) finaliseSupplyUploadShard(ctx context.Context, runtime *supplyIngestRuntime, batchID, shardID string, shardKey, claimedVersion int, now time.Time) error {
	store := repository.store
	if store == nil {
		return errors.New("credential store is not initialized")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		operator         string
		productCode      string
		publicID         string
		serviceExpiresAt time.Time
		batchVersion     int64
	)
	if err := tx.QueryRow(ctx, `
		SELECT operator_username, product_code, public_id, service_expires_at, version
		FROM supply_upload_batches
		WHERE id = $1::uuid`, batchID).Scan(&operator, &productCode, &publicID, &serviceExpiresAt, &batchVersion); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `DROP TABLE IF EXISTS tmp_supply_shard_rows`); err != nil {
		return fmt.Errorf("drop temp shard rows: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		CREATE TEMP TABLE tmp_supply_shard_rows (
			staging_id UUID PRIMARY KEY,
			item_index INTEGER NOT NULL,
			workspace_id TEXT,
			email_normalized TEXT,
			plan_type TEXT,
			credential_fingerprint TEXT,
			credential_expires_at TIMESTAMPTZ,
			secret_ref TEXT,
			validation_code TEXT,
			reject_reason TEXT,
			status TEXT NOT NULL,
			decision TEXT NOT NULL,
			identity_id UUID,
			supply_unit_id UUID,
			ttl_inherited BOOLEAN NOT NULL DEFAULT FALSE
		) ON COMMIT DROP`); err != nil {
		return fmt.Errorf("create temp shard rows: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO tmp_supply_shard_rows(
			staging_id, item_index, workspace_id, email_normalized, plan_type,
			credential_fingerprint, credential_expires_at, secret_ref, validation_code,
			reject_reason, status, decision)
		SELECT
			staging.id,
			staging.item_index,
			staging.workspace_id,
			staging.email_normalized,
			staging.plan_type,
			staging.credential_fingerprint,
			staging.credential_expires_at,
			staging.secret_ref,
			staging.validation_code,
			staging.reject_reason,
			staging.status,
			'pending'
		FROM supply_upload_staging staging
		WHERE staging.batch_id = $1::uuid
		  AND staging.shard_key = $2
		  AND staging.status IN ('staged', 'rejected')
		ORDER BY staging.item_index`, batchID, shardKey); err != nil {
		return fmt.Errorf("load shard rows: %w", err)
	}
	workspaceRows, err := tx.Query(ctx, `
		SELECT workspace_id
		FROM tmp_supply_shard_rows
		WHERE status <> 'rejected'
		  AND NULLIF(BTRIM(workspace_id), '') IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("load shard workspaces: %w", err)
	}
	workspaceIDs := make([]string, 0, 64)
	for workspaceRows.Next() {
		var workspaceID string
		if err := workspaceRows.Scan(&workspaceID); err != nil {
			workspaceRows.Close()
			return fmt.Errorf("scan shard workspace: %w", err)
		}
		workspaceIDs = append(workspaceIDs, workspaceID)
	}
	workspaceRows.Close()
	if err := workspaceRows.Err(); err != nil {
		return fmt.Errorf("load shard workspaces: %w", err)
	}
	// Legacy pickup enumerates product workspaces before selecting units. Lock
	// the product before any new identity/unit can become sellable so that the
	// enumeration cannot miss a workspace inserted by this shard.
	if err := lockSupplyProductsSharedTx(ctx, tx, []string{productCode}); err != nil {
		return err
	}
	// Suppression uses this advisory lock before touching identity rows. Take the
	// same locks first so a concurrent 401/429 cannot miss newly uploaded supply.
	if err := lockWorkspaceSuppressionsTx(ctx, tx, workspaceIDs); err != nil {
		return err
	}

	// Stable lock order for existing identities touched by this shard.
	// Avoid DISTINCT/subquery shapes that PostgreSQL rejects with FOR UPDATE.
	if _, err := tx.Exec(ctx, `
		SELECT identity.id
		FROM supply_identities identity
		WHERE identity.status <> 'retired'
		  AND EXISTS (
			SELECT 1
			FROM supply_upload_staging staging
			WHERE staging.batch_id = $1::uuid
			  AND staging.shard_key = $2
			  AND staging.status IN ('staged', 'rejected')
			  AND staging.workspace_id = identity.workspace_external_id
			  AND staging.email_normalized = identity.canonical_email_normalized
		  )
		ORDER BY identity.workspace_external_id, identity.canonical_email_normalized
		FOR UPDATE`, batchID, shardKey); err != nil {
		return fmt.Errorf("lock identities: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		WITH classified AS (
			SELECT
				rows.staging_id,
				CASE
					WHEN rows.status = 'rejected' THEN 'rejected'
					WHEN identity.id IS NOT NULL
						AND (COALESCE(identity.owner_operator, '') = '' OR identity.owner_operator <> $1)
						THEN 'rejected_owner'
					WHEN LAG(rows.credential_fingerprint) OVER (
						PARTITION BY rows.workspace_id, rows.email_normalized
						ORDER BY rows.item_index
					) IS NOT NULL
						THEN CASE
							WHEN LAG(rows.credential_fingerprint) OVER (
								PARTITION BY rows.workspace_id, rows.email_normalized
								ORDER BY rows.item_index
							) = rows.credential_fingerprint THEN 'duplicate'
							ELSE 'updated'
						END
					WHEN identity.id IS NULL THEN 'inserted'
					WHEN identity.current_fingerprint = rows.credential_fingerprint THEN 'duplicate'
					ELSE 'updated'
				END AS decision
			FROM tmp_supply_shard_rows rows
			LEFT JOIN supply_identities identity
			  ON identity.workspace_external_id = rows.workspace_id
			 AND identity.canonical_email_normalized = rows.email_normalized
			 AND identity.status <> 'retired'
		)
		UPDATE tmp_supply_shard_rows rows
		SET decision = classified.decision,
			reject_reason = CASE
				WHEN classified.decision = 'rejected_owner'
					THEN '账号已绑定其他首次供货员；请使用原 operator 处理'
				ELSE rows.reject_reason
			END
		FROM classified
		WHERE rows.staging_id = classified.staging_id`, operator); err != nil {
		return fmt.Errorf("classify shard rows: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE tmp_supply_shard_rows
		SET decision = 'rejected'
		WHERE decision = 'rejected_owner'`); err != nil {
		return err
	}

	// TTL anchors for workspaces that will insert at least one identity.
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_workspace_ttl_anchors(
			workspace_external_id, expires_at, source_batch_id, source_product_code, created_at, updated_at)
		SELECT DISTINCT rows.workspace_id, $2::timestamptz, $1::uuid, $3, $4::timestamptz, $4::timestamptz
		FROM tmp_supply_shard_rows rows
		WHERE rows.decision = 'inserted'
		  AND rows.workspace_id IS NOT NULL
		ON CONFLICT (workspace_external_id) DO NOTHING`,
		batchID, pinWorkspaceServiceExpiry(productCode, serviceExpiresAt, now), productCode, now); err != nil {
		return fmt.Errorf("ensure ttl anchors: %w", err)
	}

	if err := repository.finaliseInsertIdentitiesFallback(ctx, tx, operator, now); err != nil {
		return fmt.Errorf("insert identities: %w", err)
	}
	if err := repository.rejectStaleCredentialRows(ctx, tx); err != nil {
		return fmt.Errorf("reject stale credential rows: %w", err)
	}
	if err := repository.applyCredentialRevisions(ctx, tx, now); err != nil {
		return fmt.Errorf("apply credential revisions: %w", err)
	}
	if err := repository.insertSupplyUnitsForShard(ctx, tx, batchID, publicID, productCode, now); err != nil {
		return fmt.Errorf("insert supply units: %w", err)
	}
	if err := repository.insertUploadItemsForShard(ctx, tx, batchID, now); err != nil {
		return fmt.Errorf("insert upload items: %w", err)
	}

	secretRefs := make([]string, 0, 256)
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT secret_ref
		FROM tmp_supply_shard_rows
		WHERE decision IN ('inserted', 'updated', 'duplicate')
		  AND secret_ref IS NOT NULL`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var secretRef string
		if err := rows.Scan(&secretRef); err != nil {
			rows.Close()
			return err
		}
		secretRefs = append(secretRefs, secretRef)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	var inserted, updated, duplicates, rejected int
	if err := tx.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE decision = 'inserted'),
			COUNT(*) FILTER (WHERE decision = 'updated'),
			COUNT(*) FILTER (WHERE decision = 'duplicate'),
			COUNT(*) FILTER (WHERE decision = 'rejected')
		FROM tmp_supply_shard_rows`).Scan(&inserted, &updated, &duplicates, &rejected); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_upload_staging staging
		SET status = 'finalized'
		FROM tmp_supply_shard_rows rows
		WHERE staging.id = rows.staging_id`); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE supply_upload_shards
		SET state = 'done',
			lease_until = NULL,
			inserted_count = $2,
			updated_count = $3,
			duplicate_count = $4,
			rejected_count = $5,
			error_code = NULL,
			error_message = NULL,
			updated_at = $6,
			version = version + 1
		WHERE id = $1::uuid
		  AND state = 'processing'
		  AND version = $7`, shardID, inserted, updated, duplicates, rejected, now, claimedVersion)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("supply upload shard claim was lost before completion")
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_upload_batches batch
		SET inserted_count = batch.inserted_count + $2,
			updated_count = batch.updated_count + $3,
			duplicate_count = batch.duplicate_count + $4,
			rejected_count = batch.rejected_count + $5,
			processed_count = batch.processed_count + $2 + $3 + $4 + $5,
			ready_count = batch.ready_count + $2 + $3 + $4,
			total_count = batch.total_count + $2 + $3 + $4 + $5,
			updated_at = $6,
			version = batch.version + 1
		WHERE batch.id = $1::uuid`, batchID, inserted, updated, duplicates, rejected, now); err != nil {
		return err
	}
	terminal, err := repository.maybeCompleteSupplyUploadBatch(ctx, tx, batchID, now)
	if err != nil {
		return err
	}
	updatedIdentities, err := collectUpdatedCredentialRepushIdentities(ctx, tx)
	if err != nil {
		return fmt.Errorf("collect updated identities for hub repush: %w", err)
	}
	enqueued := 0
	if !credentialRepushEnvDisabled() && len(updatedIdentities) > 0 {
		enqueued, err = repository.enqueueCredentialRepushForUpdatedIdentities(ctx, tx, updatedIdentities, batchID, now, false)
		if err != nil {
			return fmt.Errorf("enqueue credential repush in shard finalise: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if terminal {
		runtime.admissionReleaseBatch(batchID)
	}
	if err := store.PersistSub2SecretRefs(ctx, secretRefs); err != nil {
		_ = repository.reconcileReadySecretRefsFailClosed(ctx, secretRefs, time.Now().UTC())
		// Do not enqueue Apply until secrets are durable; next re-auth/update can retry.
		return nil
	}
	if enqueued > 0 {
		log.Printf("credential repush enqueue after shard finalise jobs=%d", enqueued)
	}
	return nil
}

func (repository *CustomerRepository) finaliseInsertIdentitiesFallback(ctx context.Context, tx pgx.Tx, operator string, now time.Time) error {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT ON (workspace_id, email_normalized)
			workspace_id, email_normalized, plan_type, credential_fingerprint, secret_ref
		FROM tmp_supply_shard_rows
		WHERE decision = 'inserted'
		ORDER BY workspace_id, email_normalized, item_index`)
	if err != nil {
		return err
	}
	type identityCandidate struct {
		workspaceID, email, planType, fingerprint, secretRef string
	}
	candidates := make([]identityCandidate, 0, 64)
	for rows.Next() {
		var candidate identityCandidate
		if err := rows.Scan(&candidate.workspaceID, &candidate.email, &candidate.planType, &candidate.fingerprint, &candidate.secretRef); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, candidate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, candidate := range candidates {
		workspaceID, email := candidate.workspaceID, candidate.email
		identityID, idErr := newSupplyID()
		if idErr != nil {
			return idErr
		}
		subject := supplyIdentityProviderSubject(workspaceID, email)
		var existing, existingOwner, existingFingerprint string
		scanErr := tx.QueryRow(ctx, `
			SELECT id::text, COALESCE(owner_operator, ''), COALESCE(current_fingerprint, '')
			FROM supply_identities
			WHERE workspace_external_id = $1 AND canonical_email_normalized = $2 AND status <> 'retired'`,
			workspaceID, email).Scan(&existing, &existingOwner, &existingFingerprint)
		if scanErr == nil {
			if _, err := tx.Exec(ctx, `
				WITH ordered AS (
					SELECT staging_id, credential_fingerprint,
						LAG(credential_fingerprint) OVER (ORDER BY item_index) AS previous_fingerprint
					FROM tmp_supply_shard_rows
					WHERE workspace_id = $1 AND email_normalized = $2
				)
				UPDATE tmp_supply_shard_rows rows
				SET identity_id = $3::uuid,
					decision = CASE
						WHEN $4 = '' OR $4 <> $5 THEN 'rejected'
						WHEN ordered.previous_fingerprint IS NOT NULL THEN
							CASE WHEN ordered.previous_fingerprint = ordered.credential_fingerprint
								THEN 'duplicate' ELSE 'updated' END
						WHEN $6 = ordered.credential_fingerprint THEN 'duplicate'
						ELSE 'updated'
					END,
					reject_reason = CASE
						WHEN $4 = '' OR $4 <> $5
							THEN '账号已绑定其他首次供货员；请使用原 operator 处理'
						ELSE NULL
					END
				FROM ordered
				WHERE rows.staging_id = ordered.staging_id`,
				workspaceID, email, existing, existingOwner, operator, existingFingerprint); err != nil {
				return fmt.Errorf("reclassify concurrently inserted identity: %w", err)
			}
			continue
		}
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			return scanErr
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_identities(
				id, provider_code, provider_subject_id, provider_account_id, status,
				canonical_email_normalized, plan_type, workspace_external_id, first_seen_at,
				created_at, updated_at, owner_operator, current_fingerprint, current_secret_ref)
			VALUES ($1, 'openai', $2, $2, 'ready', $3, NULLIF($4, ''), $5, $6, $6, $6, $7, $8, $9)`,
			identityID, subject, email, candidate.planType, workspaceID, now, operator, candidate.fingerprint, candidate.secretRef); err != nil {
			return fmt.Errorf("insert identity: %w", err)
		}
	}
	return repository.attachExistingIdentities(ctx, tx)
}

func (repository *CustomerRepository) rejectStaleCredentialRows(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `
		WITH active_revisions AS (
			SELECT DISTINCT ON (revision.identity_id)
				revision.identity_id, revision.expires_at
			FROM supply_credential_revisions revision
			WHERE revision.kind = 'session'
			  AND revision.revoked_at IS NULL
			ORDER BY revision.identity_id, revision.observed_at DESC, revision.created_at DESC
		)
		UPDATE tmp_supply_shard_rows rows
		SET decision = 'rejected',
			reject_reason = '凭据到期时间早于当前版本，拒绝旧版本回放'
		FROM active_revisions active
		WHERE rows.decision = 'updated'
		  AND rows.identity_id = active.identity_id
		  AND rows.credential_expires_at IS NOT NULL
		  AND active.expires_at IS NOT NULL
		  AND rows.credential_expires_at < active.expires_at`)
	return err
}

func (repository *CustomerRepository) attachExistingIdentities(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `
		UPDATE tmp_supply_shard_rows rows
		SET identity_id = identity.id
		FROM supply_identities identity
		WHERE rows.identity_id IS NULL
		  AND identity.workspace_external_id = rows.workspace_id
		  AND identity.canonical_email_normalized = rows.email_normalized
		  AND identity.status <> 'retired'
		  AND rows.decision IN ('inserted', 'updated', 'duplicate')`)
	return err
}

func (repository *CustomerRepository) applyCredentialRevisions(ctx context.Context, tx pgx.Tx, now time.Time) error {
	if _, err := tx.Exec(ctx, `
		UPDATE supply_identities identity
		SET plan_type = COALESCE(NULLIF(rows.plan_type, ''), identity.plan_type),
			current_fingerprint = rows.credential_fingerprint,
			current_secret_ref = rows.secret_ref,
			updated_at = $1,
			version = identity.version + 1
		FROM (
			SELECT DISTINCT ON (identity_id)
				identity_id, plan_type, credential_fingerprint, secret_ref
			FROM tmp_supply_shard_rows
			WHERE decision IN ('inserted', 'updated')
			  AND identity_id IS NOT NULL
			ORDER BY identity_id, item_index DESC
		) rows
		WHERE identity.id = rows.identity_id`, now); err != nil {
		return fmt.Errorf("update identity snapshots: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_credential_revisions revision
		SET revoked_at = $1
		FROM tmp_supply_shard_rows rows
		WHERE rows.decision = 'updated'
		  AND revision.identity_id = rows.identity_id
		  AND revision.kind = 'session'
		  AND revision.revoked_at IS NULL
		  AND revision.fingerprint <> rows.credential_fingerprint`, now); err != nil {
		return fmt.Errorf("revoke old revisions: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT identity_id::text, credential_fingerprint, secret_ref, credential_expires_at
		FROM tmp_supply_shard_rows
		WHERE decision IN ('inserted', 'updated')
		  AND identity_id IS NOT NULL`)
	if err != nil {
		return err
	}
	type revisionCandidate struct {
		identityID, fingerprint, secretRef string
		expiresAt                          *time.Time
	}
	candidates := make([]revisionCandidate, 0, 256)
	for rows.Next() {
		var candidate revisionCandidate
		if err := rows.Scan(&candidate.identityID, &candidate.fingerprint, &candidate.secretRef, &candidate.expiresAt); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, candidate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, candidate := range candidates {
		revisionID, idErr := newSupplyID()
		if idErr != nil {
			return idErr
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_credential_revisions(
				id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, revoked_at, created_at)
			VALUES ($1, $2::uuid, 'session', $3, $4, $5, $6, NULL, $6)
			ON CONFLICT (identity_id, kind, fingerprint) DO UPDATE
			SET secret_ref = EXCLUDED.secret_ref,
				expires_at = EXCLUDED.expires_at,
				observed_at = EXCLUDED.observed_at,
				revoked_at = NULL`,
			revisionID, candidate.identityID, candidate.secretRef, candidate.fingerprint, candidate.expiresAt, now); err != nil {
			return fmt.Errorf("upsert credential revision: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_credential_revisions revision
		SET revoked_at = $1
		FROM supply_identities identity
		WHERE identity.id = revision.identity_id
		  AND revision.kind = 'session'
		  AND revision.revoked_at IS NULL
		  AND identity.current_fingerprint IS NOT NULL
		  AND revision.fingerprint <> identity.current_fingerprint
		  AND identity.id IN (
			SELECT DISTINCT identity_id
			FROM tmp_supply_shard_rows
			WHERE decision IN ('inserted', 'updated')
			  AND identity_id IS NOT NULL
		  )`, now); err != nil {
		return fmt.Errorf("revoke superseded in-file revisions: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) insertSupplyUnitsForShard(ctx context.Context, tx pgx.Tx, batchID, publicID, productCode string, now time.Time) error {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT ON (rows.identity_id)
			rows.identity_id::text, rows.workspace_id, rows.email_normalized, anchors.expires_at,
			anchors.source_batch_id IS DISTINCT FROM $1::uuid AS inherited
		FROM tmp_supply_shard_rows rows
		JOIN supply_workspace_ttl_anchors anchors
		  ON anchors.workspace_external_id = rows.workspace_id
		WHERE rows.decision = 'inserted'
		  AND rows.identity_id IS NOT NULL
		ORDER BY rows.identity_id, rows.item_index`, batchID)
	if err != nil {
		return err
	}
	type unitCandidate struct {
		identityID, workspaceID, email string
		expiresAt                      time.Time
		inherited                      bool
	}
	candidates := make([]unitCandidate, 0, 256)
	for rows.Next() {
		var candidate unitCandidate
		if err := rows.Scan(&candidate.identityID, &candidate.workspaceID, &candidate.email, &candidate.expiresAt, &candidate.inherited); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, candidate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, candidate := range candidates {
		var existingUnit string
		scanErr := tx.QueryRow(ctx, `
			SELECT id::text FROM supply_units
			WHERE identity_id = $1::uuid AND status <> 'retired'
			LIMIT 1`, candidate.identityID).Scan(&existingUnit)
		if scanErr == nil {
			if _, err := tx.Exec(ctx, `
				UPDATE tmp_supply_shard_rows
				SET supply_unit_id = $2::uuid, ttl_inherited = $3
				WHERE identity_id = $1::uuid`, candidate.identityID, existingUnit, candidate.inherited); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			return scanErr
		}
		unitID, idErr := newSupplyID()
		if idErr != nil {
			return idErr
		}
		qualitySnapshot, _ := json.Marshal(map[string]any{
			"source":        "operator_upload",
			"upload_batch":  publicID,
			"workspace_id":  candidate.workspaceID,
			"email":         candidate.email,
			"clock_rule":    "workspace_ttl_anchor",
			"ttl_inherited": candidate.inherited,
		})
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_units(
				id, identity_id, capability_code, status, effective_from, expires_at,
				quality_snapshot, created_at, updated_at)
			VALUES ($1, $2::uuid, $3, 'ready', $4, $5, $6::jsonb, $4, $4)`,
			unitID, candidate.identityID, productCode, now, candidate.expiresAt.UTC(), string(qualitySnapshot)); err != nil {
			return fmt.Errorf("insert supply unit: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tmp_supply_shard_rows
			SET supply_unit_id = $2::uuid, ttl_inherited = $3
			WHERE identity_id = $1::uuid`, candidate.identityID, unitID, candidate.inherited); err != nil {
			return err
		}
	}
	// Attach units for updated/duplicate rows.
	// Use a scalar subquery: UPDATE ... FROM LATERAL cannot reference the
	// target table alias (PostgreSQL SQLSTATE 42P10).
	_, err = tx.Exec(ctx, `
		UPDATE tmp_supply_shard_rows rows
		SET supply_unit_id = (
			SELECT unit.id
			FROM supply_units unit
			WHERE unit.identity_id = rows.identity_id
			ORDER BY CASE unit.status
				WHEN 'ready' THEN 1 WHEN 'reserved' THEN 2 WHEN 'delivered' THEN 3 ELSE 4 END,
				unit.created_at DESC
			LIMIT 1
		)
		WHERE rows.identity_id IS NOT NULL
		  AND rows.supply_unit_id IS NULL
		  AND rows.decision IN ('updated', 'duplicate', 'inserted')`)
	return err
}

func (repository *CustomerRepository) insertUploadItemsForShard(ctx context.Context, tx pgx.Tx, batchID string, now time.Time) error {
	rows, err := tx.Query(ctx, `
		SELECT item_index,
			COALESCE(workspace_id, ''),
			COALESCE(email_normalized, ''),
			COALESCE(identity_id::text, ''),
			COALESCE(supply_unit_id::text, ''),
			CASE decision WHEN 'rejected' THEN 'rejected' ELSE decision END,
			COALESCE(reject_reason, ''), COALESCE(credential_fingerprint, ''), ttl_inherited
		FROM tmp_supply_shard_rows
		ORDER BY item_index`)
	if err != nil {
		return err
	}
	type uploadItemCandidate struct {
		itemIndex                           int
		workspaceID, email, identityID      string
		unitID, status, reason, fingerprint string
		ttlInherited                        bool
	}
	candidates := make([]uploadItemCandidate, 0, 512)
	for rows.Next() {
		var candidate uploadItemCandidate
		if err := rows.Scan(&candidate.itemIndex, &candidate.workspaceID, &candidate.email, &candidate.identityID,
			&candidate.unitID, &candidate.status, &candidate.reason, &candidate.fingerprint, &candidate.ttlInherited); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, candidate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, candidate := range candidates {
		itemID, idErr := newSupplyID()
		if idErr != nil {
			return idErr
		}
		if candidate.status == "rejected" {
			if _, err := tx.Exec(ctx, `
				INSERT INTO supply_upload_items(
					id, batch_id, item_index, workspace_id, email_normalized, status,
					reject_reason, credential_fingerprint, created_at)
				VALUES ($1, $2::uuid, $3, NULLIF($4, ''), NULLIF($5, ''), 'rejected', $6, NULLIF($7, ''), $8)
				ON CONFLICT (batch_id, item_index) DO NOTHING`,
				itemID, batchID, candidate.itemIndex, candidate.workspaceID, candidate.email, candidate.reason, candidate.fingerprint, now); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_upload_items(
				id, batch_id, item_index, workspace_id, email_normalized, identity_id,
				supply_unit_id, status, reject_reason, credential_fingerprint, ttl_inherited, created_at)
			VALUES ($1, $2::uuid, $3, $4, $5, NULLIF($6, '')::uuid, NULLIF($7, '')::uuid, $8, NULL, NULLIF($9, ''), $10, $11)
			ON CONFLICT (batch_id, item_index) DO NOTHING`,
			itemID, batchID, candidate.itemIndex, candidate.workspaceID, candidate.email, candidate.identityID,
			candidate.unitID, candidate.status, candidate.fingerprint, candidate.ttlInherited, now); err != nil {
			return err
		}
	}
	return nil
}

func (repository *CustomerRepository) maybeCompleteSupplyUploadBatch(ctx context.Context, tx pgx.Tx, batchID string, now time.Time) (bool, error) {
	var active, dead int
	if err := tx.QueryRow(ctx, `
		SELECT
			(COUNT(*) FILTER (WHERE state IN ('queued', 'processing')))::integer,
			(COUNT(*) FILTER (WHERE state = 'dead'))::integer
		FROM supply_upload_shards
		WHERE batch_id = $1::uuid`, batchID).Scan(&active, &dead); err != nil {
		return false, err
	}
	if active > 0 {
		return false, nil
	}
	if dead > 0 {
		_, err := tx.Exec(ctx, `
			UPDATE supply_upload_batches
			SET state = $2,
				error_code = 'shard_dead',
				error_message = 'one or more upload shards exhausted retries',
				completed_at = $3,
				updated_at = $3,
				version = version + 1
			WHERE id = $1::uuid`, batchID, supplyUploadBatchStateFailed, now)
		return err == nil, err
	}
	var rejected int
	if err := tx.QueryRow(ctx, `
		SELECT rejected_count FROM supply_upload_batches WHERE id = $1::uuid`, batchID).Scan(&rejected); err != nil {
		return false, err
	}
	state := supplyUploadBatchStateCompleted
	if rejected > 0 {
		state = supplyUploadBatchStateCompletedWithRejections
	}
	_, err := tx.Exec(ctx, `
		UPDATE supply_upload_batches
		SET state = $2, completed_at = $3, updated_at = $3, version = version + 1
		WHERE id = $1::uuid`, batchID, state, now)
	return err == nil, err
}

func (repository *CustomerRepository) WaitSupplyUploadBatch(ctx context.Context, publicID string, timeout time.Duration) (SupplyUploadBatch, error) {
	deadline := time.Now().Add(timeout)
	for {
		batch, err := repository.loadSupplyUploadBatchByPublicID(ctx, publicID)
		if err != nil {
			return SupplyUploadBatch{}, err
		}
		switch batch.State {
		case supplyUploadBatchStateCompleted, supplyUploadBatchStateCompletedWithRejections, supplyUploadBatchStateFailed:
			return batch, nil
		}
		if time.Now().After(deadline) {
			return batch, fmt.Errorf("wait for supply upload batch timed out in state %s", batch.State)
		}
		if runtime := repository.ensureSupplyIngestRuntime(); runtime != nil {
			runtime.signal()
			_, _ = repository.processNextSupplyUploadShard(ctx, runtime, time.Now().UTC())
		}
		select {
		case <-ctx.Done():
			return SupplyUploadBatch{}, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (repository *CustomerRepository) loadSupplyUploadBatchByID(ctx context.Context, id string) (SupplyUploadBatch, error) {
	row := repository.database.pool.QueryRow(ctx, `
		SELECT batch.id, batch.public_id, batch.state, batch.operator_username, batch.product_code,
			batch.source_filename, batch.source_sha256, batch.service_expires_at,
			batch.total_count, batch.inserted_count, batch.updated_count, batch.duplicate_count,
			batch.rejected_count, batch.declared_count, batch.received_count, batch.staged_count,
			batch.processed_count, batch.ready_count, batch.source_bytes,
			COALESCE(batch.error_code, ''), COALESCE(batch.error_message, ''),
			batch.created_at, batch.updated_at,
			ARRAY(
				SELECT DISTINCT item.workspace_id
				FROM supply_upload_items AS item
				WHERE item.batch_id = batch.id AND NULLIF(BTRIM(item.workspace_id), '') IS NOT NULL
				ORDER BY item.workspace_id
			)
		FROM supply_upload_batches AS batch
		WHERE batch.id = $1::uuid`, id)
	return scanSupplyUploadBatchExtended(row)
}

func (repository *CustomerRepository) loadSupplyUploadBatchByPublicID(ctx context.Context, publicID string) (SupplyUploadBatch, error) {
	row := repository.database.pool.QueryRow(ctx, `
		SELECT batch.id, batch.public_id, batch.state, batch.operator_username, batch.product_code,
			batch.source_filename, batch.source_sha256, batch.service_expires_at,
			batch.total_count, batch.inserted_count, batch.updated_count, batch.duplicate_count,
			batch.rejected_count, batch.declared_count, batch.received_count, batch.staged_count,
			batch.processed_count, batch.ready_count, batch.source_bytes,
			COALESCE(batch.error_code, ''), COALESCE(batch.error_message, ''),
			batch.created_at, batch.updated_at,
			ARRAY(
				SELECT DISTINCT item.workspace_id
				FROM supply_upload_items AS item
				WHERE item.batch_id = batch.id AND NULLIF(BTRIM(item.workspace_id), '') IS NOT NULL
				ORDER BY item.workspace_id
			)
		FROM supply_upload_batches AS batch
		WHERE batch.public_id = $1`, publicID)
	return scanSupplyUploadBatchExtended(row)
}

func (repository *CustomerRepository) loadSupplyUploadBatchByPublicOrID(ctx context.Context, publicID, operator, idempotencyKey string) (SupplyUploadBatch, error) {
	row := repository.database.pool.QueryRow(ctx, `
		SELECT batch.id, batch.public_id, batch.state, batch.operator_username, batch.product_code,
			batch.source_filename, batch.source_sha256, batch.service_expires_at,
			batch.total_count, batch.inserted_count, batch.updated_count, batch.duplicate_count,
			batch.rejected_count, batch.declared_count, batch.received_count, batch.staged_count,
			batch.processed_count, batch.ready_count, batch.source_bytes,
			COALESCE(batch.error_code, ''), COALESCE(batch.error_message, ''),
			batch.created_at, batch.updated_at,
			ARRAY(
				SELECT DISTINCT item.workspace_id
				FROM supply_upload_items AS item
				WHERE item.batch_id = batch.id AND NULLIF(BTRIM(item.workspace_id), '') IS NOT NULL
				ORDER BY item.workspace_id
			)
		FROM supply_upload_batches AS batch
		WHERE batch.operator_username = $1 AND batch.idempotency_key = $2`, operator, idempotencyKey)
	return scanSupplyUploadBatchExtended(row)
}

func scanSupplyUploadBatchExtended(row supplyUploadBatchScanner) (SupplyUploadBatch, error) {
	var batch SupplyUploadBatch
	if err := row.Scan(
		&batch.ID, &batch.PublicID, &batch.State, &batch.Operator, &batch.ProductCode,
		&batch.SourceFilename, &batch.SourceSHA256, &batch.ServiceExpiresAt,
		&batch.Total, &batch.Inserted, &batch.Updated, &batch.Duplicates,
		&batch.Rejected, &batch.DeclaredCount, &batch.ReceivedCount, &batch.StagedCount,
		&batch.ProcessedCount, &batch.ReadyCount, &batch.SourceBytes,
		&batch.ErrorCode, &batch.ErrorMessage, &batch.CreatedAt, &batch.UpdatedAt, &batch.WorkspaceIDs,
	); err != nil {
		return SupplyUploadBatch{}, err
	}
	return batch, nil
}

func (repository *CustomerRepository) ListSupplyUploadItemsPage(ctx context.Context, actor AdminActor, publicID, cursor string, limit int) ([]SupplyUploadItem, string, error) {
	operator, all, err := supplyUploadReadScope(actor)
	if err != nil {
		return nil, "", err
	}
	if limit < 1 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, "", errors.New("customer repository is not initialized")
	}
	var batchID string
	err = repository.database.pool.QueryRow(ctx, `
		SELECT id::text
		FROM supply_upload_batches
		WHERE public_id = $1
		  AND ($2::boolean OR operator_username = $3)`,
		strings.TrimSpace(publicID), all, operator).Scan(&batchID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	start := 0
	if strings.TrimSpace(cursor) != "" {
		if _, scanErr := fmt.Sscanf(cursor, "%d", &start); scanErr != nil {
			return nil, "", invalidSupplyUploadInput(errors.New("cursor is invalid"))
		}
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT item_index, COALESCE(workspace_id, ''), COALESCE(email_normalized, ''),
			COALESCE(identity_id::text, ''), COALESCE(supply_unit_id::text, ''), status,
			COALESCE(reject_reason, ''), COALESCE(credential_fingerprint, ''), ttl_inherited, created_at
		FROM supply_upload_items
		WHERE batch_id = $1::uuid AND item_index > $2
		ORDER BY item_index
		LIMIT $3`, batchID, start, limit)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	items := make([]SupplyUploadItem, 0, limit)
	for rows.Next() {
		var item SupplyUploadItem
		if err := rows.Scan(&item.Index, &item.WorkspaceID, &item.Email, &item.IdentityID,
			&item.SupplyUnitID, &item.Status, &item.RejectReason,
			&item.CredentialFingerprint, &item.TTLInherited, &item.CreatedAt); err != nil {
			return nil, "", err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) == limit {
		next = fmt.Sprintf("%d", items[len(items)-1].Index)
	}
	return items, next, nil
}

func (repository *CustomerRepository) reconcileReadySecretsFailClosed(ctx context.Context, now time.Time) error {
	return repository.reconcileReadySecretRefsFailClosed(ctx, nil, now)
}

func (repository *CustomerRepository) reconcileReadySecretRefsFailClosed(ctx context.Context, secretRefs []string, now time.Time) error {
	if repository.store == nil || repository.database == nil || repository.database.pool == nil {
		return nil
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT unit.id::text, COALESCE(identity.current_secret_ref, '')
		FROM supply_units unit
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE unit.status = 'ready'
		  AND COALESCE(identity.current_secret_ref, '') <> ''
		  AND (COALESCE(cardinality($1::text[]), 0) = 0 OR identity.current_secret_ref = ANY($1::text[]))
		LIMIT 500`, secretRefs)
	if err != nil {
		return err
	}
	defer rows.Close()
	type pair struct {
		unitID    string
		secretRef string
	}
	pairs := make([]pair, 0, 64)
	for rows.Next() {
		var item pair
		if err := rows.Scan(&item.unitID, &item.secretRef); err != nil {
			return err
		}
		pairs = append(pairs, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range pairs {
		results, loadErr := repository.store.AuthorizedSub2AccountResultsBySecretRefs(ctx, []string{item.secretRef})
		if loadErr != nil || len(results) == 0 || results[0].Err != nil {
			_, _ = repository.database.pool.Exec(ctx, `
				UPDATE supply_units
				SET status = 'quarantined', updated_at = $2, version = version + 1
				WHERE id = $1::uuid AND status = 'ready'`, item.unitID, now)
		}
	}
	return nil
}
