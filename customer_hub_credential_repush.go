package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	credentialRepushLease          = 90 * time.Second
	defaultCredentialRepushRoundTO = 5 * time.Minute
	defaultCredentialRepushJobTO   = 90 * time.Second
	credentialRepushMaxAttempts    = 8
	credentialRepushDefaultConc    = 32
	credentialRepushDefaultVerify  = 10
	credentialRepushClaimLimit     = 200
	credentialRepushVerifyLimit    = 40
	credentialRepushHTTPClientTO   = 60 * time.Second
)

func credentialRepushRoundTimeout() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_HUB_CREDENTIAL_REPUSH_ROUND_TIMEOUT", defaultCredentialRepushRoundTO),
		30*time.Second,
		15*time.Minute,
	)
}

func credentialRepushJobTimeout() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_HUB_CREDENTIAL_REPUSH_JOB_TIMEOUT", defaultCredentialRepushJobTO),
		15*time.Second,
		5*time.Minute,
	)
}

type credentialRepushJob struct {
	ID               string
	OrganizationID   string
	HubID            string
	IdentityID       string
	DeliveryItemID   string
	WarrantyID       string
	Fingerprint      string
	HubAccountID     string
	AttemptCount     int
	NotFoundCount    int
	LeaseToken       string
	Email            string
	WorkspaceID      string
	ProductName      string
	EffectiveSeconds int
	SecretRef        string
	Config           CustomerHubAdapterConfig
}

type credentialRepushIdentity struct {
	IdentityID  string
	Fingerprint string
}

type credentialRepushResolvedJob struct {
	job       credentialRepushJob
	accountID int64
}

type credentialRepushAccountSnapshot struct {
	accounts []CustomerHubAccountHealth
	err      error
}

type credentialRepushStore interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func credentialRepushConcurrency() int {
	return clampInt(supplyEnvIntDefault("CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY", credentialRepushDefaultConc), 8, 64)
}

func credentialRepushVerifyPercent() int {
	return clampInt(supplyEnvIntDefault("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", credentialRepushDefaultVerify), 0, 100)
}

func shouldSampleCredentialRepushVerify(jobID string) bool {
	pct := credentialRepushVerifyPercent()
	if pct <= 0 {
		return false
	}
	if pct >= 100 {
		return true
	}
	hasher := fnv.New32a()
	_, _ = hasher.Write([]byte(jobID))
	return int(hasher.Sum32()%100) < pct
}

// EnqueueCredentialRepushForUpdatedIdentities queues Apply jobs for warranties whose
// Hub fingerprint lags the new active credential revision. New fingerprints always
// create a new unique job (ready-to-push again after another re-auth).
func (repository *CustomerRepository) EnqueueCredentialRepushForUpdatedIdentities(
	ctx context.Context,
	identities []credentialRepushIdentity,
	sourceBatchID string,
	now time.Time,
) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	return repository.enqueueCredentialRepushForUpdatedIdentities(
		ctx, repository.database.pool, identities, sourceBatchID, now, false,
	)
}

func (repository *CustomerRepository) enqueueCredentialRepushForUpdatedIdentities(
	ctx context.Context,
	store credentialRepushStore,
	identities []credentialRepushIdentity,
	sourceBatchID string,
	now time.Time,
	manualRequested bool,
) (int, error) {
	if len(identities) == 0 {
		return 0, nil
	}
	now = now.UTC()
	inserted := 0
	for _, identity := range identities {
		identityID := strings.TrimSpace(identity.IdentityID)
		fingerprint := strings.ToLower(strings.TrimSpace(identity.Fingerprint))
		if identityID == "" || fingerprint == "" {
			continue
		}
		rows, err := store.Query(ctx, `
			SELECT warranty.id::text, warranty.delivery_item_id::text, warranty.hub_id::text,
			       warranty.organization_id::text,
			       CASE
			         WHEN hub.hub_type='sub2api' THEN COALESCE(binding.hub_sub2_account_id::TEXT, '')
			         ELSE COALESCE(warranty.hub_account_id, '')
			       END,
			       warranty.email_normalized, warranty.workspace_external_id, hub.hub_type
			FROM customer_delivery_warranties warranty
			JOIN customer_hub_connections hub ON hub.id = warranty.hub_id
			LEFT JOIN LATERAL (
			    SELECT operation.hub_sub2_account_id
			    FROM supply_adapter_operations operation
			    WHERE operation.hub_id = warranty.hub_id
			      AND operation.delivery_item_id = warranty.delivery_item_id
			      AND operation.operation = 'import'
			      AND operation.state = 'succeeded'
			    ORDER BY operation.updated_at DESC, operation.id DESC
			    LIMIT 1
			) binding ON TRUE
			JOIN customer_auto_replenish_settings settings
			  ON settings.organization_id = warranty.organization_id
			WHERE warranty.workspace_external_id IS NOT NULL
			  AND warranty.email_normalized IS NOT NULL
			  AND warranty.warranty_expires_at > $1
			  AND warranty.state <> 'expired'
			  AND NOT EXISTS (
			        SELECT 1
			        FROM workspace_supply_suppressions suppression
			        WHERE suppression.workspace_id=lower(btrim(warranty.workspace_external_id))
			          AND suppression.state='active'
			  )
			  AND (
			        COALESCE(warranty.current_credential_fingerprint, '') <> $2
			        OR NOT EXISTS (
			            SELECT 1
			            FROM customer_hub_credential_repush existing
			            WHERE existing.identity_id=$3::uuid
			              AND existing.hub_id=warranty.hub_id
			              AND existing.delivery_item_id=warranty.delivery_item_id
			              AND existing.fingerprint=$2
			              AND existing.state='succeeded'
			              AND (
			                    existing.verify_state='ok'
			                    OR hub.hub_type='cpa'
			              )
			        )
			  )
			  AND hub.hub_type IN ('sub2api', 'cpa')
			  AND (NOT $4::boolean OR hub.hub_type = 'sub2api')
			  AND EXISTS (
			        SELECT 1 FROM supply_delivery_items item
			        JOIN supply_units unit ON unit.id = item.supply_unit_id
			        WHERE item.id = warranty.delivery_item_id
			          AND unit.identity_id = $3::uuid
			  )`, now, fingerprint, identityID, manualRequested)
		if err != nil {
			return inserted, fmt.Errorf("load credential repush targets: %w", err)
		}
		type target struct {
			warrantyID, deliveryItemID, hubID, orgID, hubAccountID, email, workspaceID, hubType string
		}
		targets := make([]target, 0, 4)
		for rows.Next() {
			var item target
			if err := rows.Scan(&item.warrantyID, &item.deliveryItemID, &item.hubID, &item.orgID, &item.hubAccountID, &item.email, &item.workspaceID, &item.hubType); err != nil {
				rows.Close()
				return inserted, err
			}
			if strings.EqualFold(strings.TrimSpace(item.hubType), "cpa") && credentialRepushCPAEnvDisabled() {
				continue
			}
			targets = append(targets, item)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return inserted, err
		}
		for _, item := range targets {
			jobID, err := newSupplyID()
			if err != nil {
				return inserted, err
			}
			var source any
			if strings.TrimSpace(sourceBatchID) != "" {
				source = sourceBatchID
			}
			if _, err := store.Exec(ctx, `
				UPDATE customer_hub_credential_repush
				SET state='skipped',
				    verify_state='none',
				    last_error='superseded by newer fingerprint',
				    lease_until=NULL,
				    lease_token=NULL,
				    completed_at=$5,
				    updated_at=$5
				WHERE identity_id=$1::uuid
				  AND hub_id=$2::uuid
				  AND delivery_item_id=$3::uuid
				  AND fingerprint <> $4
				  AND state IN ('queued', 'retryable', 'deferred', 'applying', 'failed', 'manual_review')`,
				identityID, item.hubID, item.deliveryItemID, fingerprint, now); err != nil {
				return inserted, fmt.Errorf("supersede older credential repush jobs: %w", err)
			}
			tag, err := store.Exec(ctx, `
				INSERT INTO customer_hub_credential_repush AS existing(
					id, organization_id, hub_id, identity_id, delivery_item_id, warranty_id,
					fingerprint, hub_account_id, source_batch_id, state, verify_state,
					manual_requested, attempt_count, next_attempt_at, created_at, updated_at
				) VALUES (
					$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid,
					$7, $8, $9, 'queued', 'none',
					$11, 0, $10, $10, $10
				)
				ON CONFLICT (identity_id, hub_id, delivery_item_id, fingerprint) DO UPDATE
				SET warranty_id=EXCLUDED.warranty_id,
				    hub_account_id=COALESCE(NULLIF(EXCLUDED.hub_account_id,''), existing.hub_account_id),
				    source_batch_id=COALESCE(EXCLUDED.source_batch_id, existing.source_batch_id),
				    manual_requested=existing.manual_requested OR EXCLUDED.manual_requested,
				    state='queued', verify_state='none', attempt_count=0,
				    not_found_confirmations=0,
				    next_attempt_at=EXCLUDED.next_attempt_at,
				    lease_until=NULL, lease_token=NULL,
				    last_error='', completed_at=NULL, updated_at=EXCLUDED.updated_at
				WHERE existing.state <> 'manual_review'
				  AND NOT (
				    existing.state='succeeded'
				    AND (
				        existing.verify_state='ok'
				        OR EXISTS (
				            SELECT 1 FROM customer_hub_connections existing_hub
				            WHERE existing_hub.id=existing.hub_id AND existing_hub.hub_type='cpa'
				        )
				    )
				)`,
				jobID, item.orgID, item.hubID, identityID, item.deliveryItemID, item.warrantyID,
				fingerprint, item.hubAccountID, source, now, manualRequested)
			if err != nil {
				return inserted, fmt.Errorf("insert credential repush: %w", err)
			}
			if tag.RowsAffected() > 0 {
				inserted++
			}
		}
	}
	return inserted, nil
}

func (repository *CustomerRepository) ProcessCredentialRepushRound(ctx context.Context, now time.Time, client *http.Client) (int, error) {
	if !credentialRepushBreaker.allow() {
		return 0, nil
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if repository.store == nil {
		return 0, nil
	}
	now = now.UTC()
	if !customerHubLiveAllowed() {
		return 0, repository.deferCredentialRepushGlobalGate(ctx, now)
	}
	if client == nil {
		client = &http.Client{Timeout: credentialRepushHTTPClientTO}
	}
	if err := repository.deferIneligibleCredentialRepushJobs(ctx, now); err != nil {
		credentialRepushBreaker.failure()
		return 0, err
	}
	if _, reconErr := repository.reconcileMissingCPAAuthFiles(ctx, now, client); reconErr != nil {
		log.Printf("credential repush: missing cpa reconcile: %v", reconErr)
	}
	if err := repository.skipStaleCredentialRepushJobs(ctx, now); err != nil {
		credentialRepushBreaker.failure()
		return 0, err
	}
	applied, err := repository.processCredentialRepushApplies(ctx, now, client)
	if err != nil {
		credentialRepushBreaker.failure()
		return applied, err
	}
	verified, err := repository.processCredentialRepushVerifies(ctx, now, client)
	if err != nil {
		credentialRepushBreaker.failure()
		return applied + verified, err
	}
	credentialRepushBreaker.success()
	return applied + verified, nil
}

func (repository *CustomerRepository) processCredentialRepushApplies(ctx context.Context, now time.Time, client *http.Client) (int, error) {
	jobs, err := repository.claimCredentialRepushJobs(ctx, now, credentialRepushClaimLimit)
	if err != nil || len(jobs) == 0 {
		return 0, err
	}
	return repository.runClaimedCredentialRepushJobs(ctx, jobs, now, client)
}

func (repository *CustomerRepository) processManualCredentialRepushIdentities(
	ctx context.Context,
	now time.Time,
	client *http.Client,
	identityIDs []string,
) (int, error) {
	if len(identityIDs) == 0 {
		return 0, nil
	}
	now = now.UTC()
	if !customerHubLiveAllowed() {
		return 0, repository.deferCredentialRepushGlobalGate(ctx, now)
	}
	if client == nil {
		client = &http.Client{Timeout: credentialRepushHTTPClientTO}
	}
	if err := repository.deferIneligibleCredentialRepushJobs(ctx, now); err != nil {
		return 0, err
	}
	if err := repository.skipStaleCredentialRepushJobs(ctx, now); err != nil {
		return 0, err
	}
	jobs, err := repository.claimCredentialRepushJobsForIdentities(
		ctx, now, credentialRepushClaimLimit, identityIDs, true,
	)
	if err != nil || len(jobs) == 0 {
		return 0, err
	}
	return repository.runClaimedCredentialRepushJobs(ctx, jobs, now, client)
}

func (repository *CustomerRepository) runClaimedCredentialRepushJobs(
	ctx context.Context,
	jobs []credentialRepushJob,
	now time.Time,
	client *http.Client,
) (int, error) {
	byHub := map[string][]credentialRepushJob{}
	for _, job := range jobs {
		byHub[job.HubID] = append(byHub[job.HubID], job)
	}
	concurrency := credentialRepushConcurrency()
	processed := 0
	var mu sync.Mutex
	var firstErr error
	var wait sync.WaitGroup
	for hubID, hubJobs := range byHub {
		hubID, hubJobs := hubID, hubJobs
		wait.Add(1)
		go func() {
			defer wait.Done()
			if err := repository.runCredentialRepushHubBatch(ctx, hubID, hubJobs, concurrency, now, client); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
			mu.Lock()
			processed += len(hubJobs)
			mu.Unlock()
		}()
	}
	wait.Wait()
	return processed, firstErr
}

func (repository *CustomerRepository) deferCredentialRepushGlobalGate(ctx context.Context, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_credential_repush
		SET state='deferred', lease_until=NULL, lease_token=NULL, updated_at=$1,
		    last_error='live hub push gate disabled',
		    next_attempt_at=$1
		WHERE state IN ('queued', 'retryable', 'applying')
		  AND (lease_until IS NULL OR lease_until <= $1)`, now.UTC())
	return err
}

// deferIneligibleCredentialRepushJobs parks open jobs when live execution is
// disabled. A manual request bypasses only the auto-repush preference; global,
// hub, auto-push, execution-mode, and workspace gates still apply.
func (repository *CustomerRepository) deferIneligibleCredentialRepushJobs(ctx context.Context, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_credential_repush job
		SET state='deferred',
		    verify_state='none',
		    lease_until=NULL,
		    lease_token=NULL,
		    last_error='customer live push or auto-repush gates closed',
		    next_attempt_at=$1 + INTERVAL '5 minutes',
		    updated_at=$1
		FROM customer_hub_connections hub
		WHERE hub.id = job.hub_id
		  AND job.state IN ('queued', 'retryable', 'deferred', 'applying')
		  AND (job.state <> 'applying' OR job.lease_until IS NULL OR job.lease_until <= $1)
		  AND (
		        hub.live_push_enabled = FALSE
		        OR NOT EXISTS (
		            SELECT 1
		            FROM customer_auto_replenish_settings settings
			            WHERE settings.organization_id = job.organization_id
			              AND settings.auto_push_enabled = TRUE
			              AND (job.manual_requested OR settings.auto_repush_on_credential_update = TRUE)
		              AND settings.execution_mode = 'live'
			        )
		  )`, now.UTC())
	if err != nil {
		return fmt.Errorf("defer ineligible credential repush jobs: %w", err)
	}
	return nil
}

// skipStaleCredentialRepushJobs marks jobs skipped only when their durable
// target disappeared or a newer fingerprint took responsibility. A job that
// was accepted while warranty was valid remains owed after warranty expiry.
func (repository *CustomerRepository) skipStaleCredentialRepushJobs(ctx context.Context, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_credential_repush job
		SET state='skipped',
		    verify_state='none',
		    last_error='stale warranty or superseded fingerprint',
		    lease_until=NULL,
		    lease_token=NULL,
		    completed_at=$1,
		    updated_at=$1
		WHERE job.state IN ('queued', 'retryable', 'deferred', 'applying')
		  AND (job.state <> 'applying' OR job.lease_until IS NULL OR job.lease_until <= $1)
		  AND (
		        NOT EXISTS (
		            SELECT 1
		            FROM customer_delivery_warranties warranty
		            WHERE warranty.id = job.warranty_id
		        )
		        OR NOT EXISTS (
		            SELECT 1
		            FROM supply_identities identity
		            WHERE identity.id = job.identity_id
		              AND identity.current_fingerprint IS NOT DISTINCT FROM job.fingerprint
		        )
		  )`, now.UTC())
	if err != nil {
		return fmt.Errorf("skip stale credential repush jobs: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) claimCredentialRepushJobs(ctx context.Context, now time.Time, limit int) ([]credentialRepushJob, error) {
	return repository.claimCredentialRepushJobsForIdentities(ctx, now, limit, []string{}, false)
}

func (repository *CustomerRepository) claimCredentialRepushJobsForIdentities(
	ctx context.Context,
	now time.Time,
	limit int,
	identityIDs []string,
	manualOnly bool,
) ([]credentialRepushJob, error) {
	if limit < 1 {
		limit = credentialRepushClaimLimit
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		UPDATE customer_hub_credential_repush job
		SET state='skipped',
		    verify_state='none',
		    last_error='superseded or active credential revoked',
		    lease_until=NULL,
		    lease_token=NULL,
		    completed_at=$1,
		    updated_at=$1
		WHERE job.state='applying'
		  AND job.lease_until IS NOT NULL
		  AND job.lease_until <= $1
		  AND NOT EXISTS (
		        SELECT 1
		        FROM supply_credential_revisions credential
		        JOIN supply_identities identity ON identity.id = credential.identity_id
		        WHERE credential.identity_id = job.identity_id
		          AND credential.kind = 'session'
		          AND credential.revoked_at IS NULL
		          AND credential.fingerprint = job.fingerprint
		          AND identity.current_fingerprint = job.fingerprint
		  )`, now); err != nil {
		return nil, fmt.Errorf("reap stale applying credential repush jobs: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT job.id::text, job.organization_id::text, job.hub_id::text, job.identity_id::text,
		       job.delivery_item_id::text, COALESCE(job.warranty_id::text, ''), job.fingerprint,
		       COALESCE(job.hub_account_id, ''), job.attempt_count, job.not_found_confirmations,
		       warranty.email_normalized, warranty.workspace_external_id,
		       revision.secret_ref,
		       COALESCE(NULLIF(take.product_name_snapshot, ''), NULLIF(product.name, ''), product.code, ''),
		       COALESCE(delivery_item.effective_seconds, 0),
		       hub.public_id, hub.hub_type, hub.base_url, hub.api_key_cipher,
		       hub.group_ids_json, COALESCE(hub.monitor_group_id, 0), COALESCE(hub.monitor_group_name, ''),
		       hub.account_concurrency, hub.account_priority
		FROM customer_hub_credential_repush job
		JOIN customer_delivery_warranties warranty ON warranty.id = job.warranty_id
		JOIN customer_hub_connections hub ON hub.id = job.hub_id
		JOIN customer_auto_replenish_settings settings
		  ON settings.organization_id = job.organization_id
		JOIN supply_identities identity ON identity.id = job.identity_id
		LEFT JOIN supply_delivery_items delivery_item ON delivery_item.id = job.delivery_item_id
		LEFT JOIN supply_delivery_batches delivery_batch ON delivery_batch.id = delivery_item.batch_id
		LEFT JOIN customer_pickup_orders pickup ON pickup.id = delivery_batch.commerce_order_id
		LEFT JOIN customer_products product ON product.id = pickup.product_id
		LEFT JOIN customer_pickup_takes take
		  ON take.pickup_order_id = pickup.id AND take.wave_ordinal = delivery_batch.wave_ordinal
		JOIN LATERAL (
			SELECT credential.secret_ref
			FROM supply_credential_revisions credential
			WHERE credential.identity_id = job.identity_id
			  AND credential.kind = 'session'
			  AND credential.revoked_at IS NULL
			  AND credential.fingerprint = job.fingerprint
			ORDER BY credential.observed_at DESC, credential.created_at DESC
			LIMIT 1
		) revision ON TRUE
		WHERE (
		        job.state IN ('queued', 'retryable', 'deferred')
		        OR (job.state = 'applying' AND job.lease_until IS NOT NULL AND job.lease_until <= $1)
		      )
		  AND job.next_attempt_at <= $1
		  AND (job.lease_until IS NULL OR job.lease_until <= $1)
		  AND hub.live_push_enabled = TRUE
		  AND settings.auto_push_enabled = TRUE
		  AND (job.manual_requested OR settings.auto_repush_on_credential_update = TRUE)
		  AND settings.execution_mode = 'live'
		  AND (cardinality($3::uuid[]) = 0 OR job.identity_id = ANY($3::uuid[]))
		  AND (NOT $4::boolean OR job.manual_requested = TRUE)
		  AND identity.current_fingerprint = job.fingerprint
		  AND NOT EXISTS (
			SELECT 1
			FROM workspace_supply_suppressions suppression
			WHERE suppression.workspace_id=lower(btrim(warranty.workspace_external_id))
			  AND suppression.state='active'
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM chatgpt_workspace_kill killed
			WHERE killed.workspace_id = lower(warranty.workspace_external_id)
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM hub_workspace_kill killed
			WHERE killed.hub_connection_id = job.hub_id
			  AND killed.workspace_id = lower(warranty.workspace_external_id)
			  AND killed.state = 'killed'
		  )
		ORDER BY job.next_attempt_at, job.created_at
		LIMIT $2
		FOR UPDATE OF job SKIP LOCKED`, now, limit, identityIDs, manualOnly)
	if err != nil {
		return nil, fmt.Errorf("claim credential repush jobs: %w", err)
	}
	jobs := make([]credentialRepushJob, 0, limit)
	for rows.Next() {
		var job credentialRepushJob
		var groupRaw, apiKeyCipher []byte
		var hubPublicID, hubType, baseURL string
		var concurrency, priority int
		var monitorGroupID int
		var monitorGroupName string
		if err := rows.Scan(
			&job.ID, &job.OrganizationID, &job.HubID, &job.IdentityID, &job.DeliveryItemID,
			&job.WarrantyID, &job.Fingerprint, &job.HubAccountID, &job.AttemptCount, &job.NotFoundCount,
			&job.Email, &job.WorkspaceID, &job.SecretRef,
			&job.ProductName, &job.EffectiveSeconds,
			&hubPublicID, &hubType, &baseURL, &apiKeyCipher, &groupRaw, &monitorGroupID, &monitorGroupName, &concurrency, &priority,
		); err != nil {
			rows.Close()
			return nil, err
		}
		apiKey, err := decryptCustomerSecret(apiKeyCipher)
		if err != nil {
			rows.Close()
			return nil, err
		}
		groups := []int{}
		_ = json.Unmarshal(groupRaw, &groups)
		job.Config = CustomerHubAdapterConfig{
			InternalID: job.HubID, HubID: hubPublicID, HubType: hubType,
			BaseURL: baseURL, APIKey: apiKey, GroupIDs: stripHubGroupID(groups, monitorGroupID),
			MonitorGroupID: monitorGroupID, MonitorGroupName: monitorGroupName,
			AccountConcurrency: concurrency, AccountPriority: priority,
			UpdateExisting: true, LivePushEnabled: true,
		}
		repository.bindHubMonitorGroupPersist(&job.Config)
		jobs = append(jobs, job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for index := range jobs {
		leaseToken, err := newSupplyID()
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE customer_hub_credential_repush
			SET state='applying', attempt_count=attempt_count+1,
			    lease_until=$2, lease_token=$4::uuid, updated_at=$1, last_error=''
			WHERE id=$3::uuid`,
			now, now.Add(credentialRepushLease), jobs[index].ID, leaseToken); err != nil {
			return nil, err
		}
		jobs[index].LeaseToken = leaseToken
		jobs[index].AttemptCount++
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (repository *CustomerRepository) runCredentialRepushHubBatch(
	ctx context.Context,
	hubID string,
	jobs []credentialRepushJob,
	concurrency int,
	now time.Time,
	client *http.Client,
) error {
	if len(jobs) == 0 {
		return nil
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > len(jobs) {
		concurrency = len(jobs)
	}
	concurrency = hubPushInFlightSlots(concurrency)
	releaseAdmission, admitErr := acquireHubDelivery(ctx, hubID, concurrency)
	if admitErr != nil {
		for _, job := range jobs {
			_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", job.HubAccountID, "hub admission busy", now.Add(2*time.Second), now)
		}
		return admitErr
	}
	defer releaseAdmission()
	adapter, err := NewCustomerHubHTTPAdapter(jobs[0].Config, client)
	if err != nil {
		for _, job := range jobs {
			_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", job.HubAccountID, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		}
		return err
	}
	if strings.EqualFold(strings.TrimSpace(jobs[0].Config.HubType), "cpa") {
		return repository.runCredentialRepushCPAHubBatch(ctx, adapter, jobs, concurrency, now)
	}
	known := make([]credentialRepushJob, 0, len(jobs))
	fallback := make([]credentialRepushJob, 0, len(jobs))
	for _, job := range jobs {
		if job.AttemptCount >= credentialRepushMaxAttempts {
			_ = repository.finishCredentialRepush(ctx, job, "manual_review", "failed", job.HubAccountID, "automatic repush attempt limit reached", now, now)
			continue
		}
		if accountID, parseErr := strconv.ParseInt(strings.TrimSpace(job.HubAccountID), 10, 64); parseErr == nil && accountID > 0 {
			known = append(known, job)
		} else {
			fallback = append(fallback, job)
		}
	}

	var snapshotChannel chan credentialRepushAccountSnapshot
	if len(fallback) > 0 {
		snapshotChannel = make(chan credentialRepushAccountSnapshot, 1)
		go func() {
			accounts, listErr := adapter.ListSub2Accounts(ctx)
			snapshotChannel <- credentialRepushAccountSnapshot{accounts: accounts, err: listErr}
		}()
	}

	knownReady := make([]credentialRepushResolvedJob, 0, len(known))
	for _, job := range known {
		accountID, _ := strconv.ParseInt(strings.TrimSpace(job.HubAccountID), 10, 64)
		account, getErr := adapter.GetSub2Account(ctx, accountID)
		if getErr != nil {
			if isSub2AccountNotFound(getErr) || errors.Is(getErr, ErrCustomerHubAccountIdentityMismatch) {
				fallback = append(fallback, job)
				continue
			}
			_ = repository.finishCredentialRepushResolutionError(ctx, job, getErr, now)
			continue
		}
		if !sub2AccountMatchesIdentity(account, job.Email, job.WorkspaceID) {
			fallback = append(fallback, job)
			continue
		}
		if err := repository.persistSub2AccountBinding(ctx, job.HubID, job.DeliveryItemID, accountID); err != nil {
			_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", strconv.FormatInt(accountID, 10), err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
			continue
		}
		knownReady = append(knownReady, credentialRepushResolvedJob{job: job, accountID: accountID})
	}
	repository.applyCredentialRepushResolvedJobs(ctx, adapter, knownReady, concurrency, now)

	if len(fallback) == 0 {
		return nil
	}
	var snapshot credentialRepushAccountSnapshot
	if snapshotChannel != nil {
		snapshot = <-snapshotChannel
	} else {
		snapshot.accounts, snapshot.err = adapter.ListSub2Accounts(ctx)
	}
	if snapshot.err != nil {
		for _, job := range fallback {
			_ = repository.finishCredentialRepushResolutionError(ctx, job, snapshot.err, now)
		}
		return snapshot.err
	}

	fallbackReady := make([]credentialRepushResolvedJob, 0, len(fallback))
	details := make(map[int64]CustomerHubAccountHealth)
	for _, job := range fallback {
		matches, matchErr := matchSub2AccountCandidates(
			ctx, adapter, snapshot.accounts, job.Email, job.WorkspaceID, details,
		)
		if matchErr != nil {
			_ = repository.finishCredentialRepushResolutionError(ctx, job, matchErr, now)
			continue
		}
		switch len(matches) {
		case 0:
			confirmed, confirmErr := repository.confirmCredentialRepushAccountAbsent(ctx, job, now)
			if confirmErr != nil {
				continue
			}
			if confirmed {
				repository.reimportCredentialRepushSub2Job(ctx, adapter, job, now)
			}
			continue
		case 1:
			accountID := matches[0].ID
			if err := repository.persistSub2AccountBinding(ctx, job.HubID, job.DeliveryItemID, accountID); err != nil {
				_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", strconv.FormatInt(accountID, 10), err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
				continue
			}
			fallbackReady = append(fallbackReady, credentialRepushResolvedJob{job: job, accountID: accountID})
		default:
			_ = repository.finishCredentialRepush(ctx, job, "manual_review", "failed", job.HubAccountID, ErrCustomerHubAccountAmbiguous.Error(), now, now)
		}
	}
	repository.applyCredentialRepushResolvedJobs(ctx, adapter, fallbackReady, concurrency, now)
	return nil
}

func (repository *CustomerRepository) applyCredentialRepushResolvedJobs(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	jobs []credentialRepushResolvedJob,
	concurrency int,
	now time.Time,
) {
	if concurrency > len(jobs) {
		concurrency = len(jobs)
	}
	if concurrency < 1 {
		return
	}
	jobsChannel := make(chan credentialRepushResolvedJob)
	var wait sync.WaitGroup
	for range concurrency {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for item := range jobsChannel {
				repository.applyCredentialRepushJob(ctx, adapter, item.job, item.accountID, now)
			}
		}()
	}
	for _, item := range jobs {
		jobsChannel <- item
	}
	close(jobsChannel)
	wait.Wait()
}

func customerHubConfigurationBlocked(err error) bool {
	var management *CustomerHubManagementError
	return errors.As(err, &management) && management.ConfigurationBlocked()
}

func customerHubStatusConfigurationBlocked(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

func (repository *CustomerRepository) finishCredentialRepushResolutionError(
	ctx context.Context,
	job credentialRepushJob,
	resolveErr error,
	now time.Time,
) error {
	if customerHubConfigurationBlocked(resolveErr) {
		return repository.deferCredentialRepushConfigurationBlocked(ctx, job, resolveErr.Error(), now)
	}
	state := "retryable"
	verifyState := "none"
	next := now.Add(credentialRepushBackoff(job.AttemptCount))
	if errors.Is(resolveErr, ErrCustomerHubAccountAmbiguous) || errors.Is(resolveErr, ErrCustomerHubAccountIdentityMismatch) {
		state = "manual_review"
		verifyState = "failed"
		next = now
	}
	return repository.finishCredentialRepush(ctx, job, state, verifyState, job.HubAccountID, resolveErr.Error(), next, now)
}

func (repository *CustomerRepository) deferCredentialRepushConfigurationBlocked(
	ctx context.Context,
	job credentialRepushJob,
	message string,
	now time.Time,
) error {
	message = safeManualAccountError(message)
	tag, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_credential_repush
		SET state='deferred', verify_state='none',
		    attempt_count=GREATEST(attempt_count-1, 0),
		    last_error=$2, next_attempt_at=$3,
		    lease_until=NULL, lease_token=NULL,
		    completed_at=NULL, updated_at=$4
		WHERE id=$1::uuid
		  AND state='applying'
		  AND lease_token=$5::uuid`,
		job.ID, message, now.Add(5*time.Minute).UTC(), now.UTC(), job.LeaseToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("credential repush %s lease was superseded", job.ID)
	}
	return repository.markHubManagementUnauthorized(ctx, job.HubID, message, now)
}

func (repository *CustomerRepository) confirmCredentialRepushAccountAbsent(
	ctx context.Context,
	job credentialRepushJob,
	now time.Time,
) (bool, error) {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var confirmations int
	err = tx.QueryRow(ctx, `
		UPDATE customer_hub_credential_repush
		SET not_found_confirmations=LEAST(2, not_found_confirmations+1)::smallint,
		    hub_account_id='', verify_state='none', updated_at=$2
		WHERE id=$1::uuid
		  AND state='applying'
		  AND lease_token=$3::uuid
		RETURNING not_found_confirmations`, job.ID, now.UTC(), job.LeaseToken).Scan(&confirmations)
	if err != nil {
		return false, err
	}
	if err := clearCredentialRepushSub2Binding(ctx, tx, job); err != nil {
		return false, err
	}
	if confirmations < 2 {
		message := fmt.Sprintf("complete Sub2 scan confirmed account absent (%d/2)", confirmations)
		tag, err := tx.Exec(ctx, `
			UPDATE customer_hub_credential_repush
			SET state='retryable', last_error=$2, next_attempt_at=$3,
			    lease_until=NULL, lease_token=NULL, completed_at=NULL, updated_at=$4
			WHERE id=$1::uuid
			  AND state='applying'
			  AND lease_token=$5::uuid`,
			job.ID, message, now.Add(credentialRepushBackoff(job.AttemptCount)).UTC(), now.UTC(), job.LeaseToken)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() != 1 {
			return false, fmt.Errorf("credential repush %s lease was superseded", job.ID)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return confirmations >= 2, nil
}

func clearCredentialRepushSub2Binding(ctx context.Context, tx pgx.Tx, job credentialRepushJob) error {
	expectedID, err := strconv.ParseInt(strings.TrimSpace(job.HubAccountID), 10, 64)
	if err != nil || expectedID <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_adapter_operations
		SET hub_sub2_account_id=NULL, updated_at=NOW()
		WHERE hub_id=$1::uuid AND delivery_item_id=$2::uuid
		  AND operation='import' AND state='succeeded'
		  AND hub_sub2_account_id=$3`, job.HubID, job.DeliveryItemID, expectedID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_delivery_warranties
		SET hub_account_id=NULL, updated_at=NOW(), version=version+1
		WHERE hub_id=$1::uuid AND delivery_item_id=$2::uuid
		  AND hub_account_id=$3`, job.HubID, job.DeliveryItemID, strconv.FormatInt(expectedID, 10)); err != nil {
		return err
	}
	return nil
}

func (repository *CustomerRepository) retryCredentialRepushMissingBinding(
	ctx context.Context,
	job credentialRepushJob,
	message string,
	now time.Time,
) error {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := clearCredentialRepushSub2Binding(ctx, tx, job); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE customer_hub_credential_repush
		SET state='retryable', verify_state='none', hub_account_id='',
		    not_found_confirmations=0, last_error=$2, next_attempt_at=$3,
		    lease_until=NULL, lease_token=NULL, completed_at=NULL, updated_at=$4
		WHERE id=$1::uuid
		  AND state='applying'
		  AND lease_token=$5::uuid`,
		job.ID, safeManualAccountError(message), now.Add(credentialRepushBackoff(job.AttemptCount)).UTC(), now.UTC(), job.LeaseToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("credential repush %s lease was superseded", job.ID)
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) runCredentialRepushCPAHubBatch(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	jobs []credentialRepushJob,
	concurrency int,
	now time.Time,
) error {
	if credentialRepushCPAEnvDisabled() {
		for _, job := range jobs {
			_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", job.HubAccountID, "CPA credential repush disabled", now, now)
		}
		return nil
	}
	if concurrency > len(jobs) {
		concurrency = len(jobs)
	}
	if concurrency < 1 {
		return nil
	}
	jobsCh := make(chan credentialRepushJob)
	var wait sync.WaitGroup
	for range concurrency {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for job := range jobsCh {
				repository.applyCredentialRepushCPAJob(ctx, adapter, job, now)
			}
		}()
	}
	for _, job := range jobs {
		jobsCh <- job
	}
	close(jobsCh)
	wait.Wait()
	return nil
}

func resolveCredentialRepushAccountID(ctx context.Context, adapter *CustomerHubHTTPAdapter, listed []CustomerHubAccountHealth, job credentialRepushJob) (int64, error) {
	if listed == nil {
		account, err := adapter.ResolveSub2Account(ctx, job.HubAccountID, job.Email, job.WorkspaceID)
		if err != nil {
			return 0, err
		}
		return account.ID, nil
	}
	storedGone := false
	if id, err := strconv.ParseInt(strings.TrimSpace(job.HubAccountID), 10, 64); err == nil && id > 0 {
		detail, err := adapter.GetSub2Account(ctx, id)
		if err == nil {
			if normalizedEmail(detail.Email) == normalizedEmail(job.Email) {
				if workspace := strings.TrimSpace(detail.WorkspaceID); workspace == "" || workspace == job.WorkspaceID {
					return id, nil
				}
			}
			storedGone = true
		} else if isSub2AccountNotFound(err) {
			storedGone = true
		} else {
			return 0, err
		}
	}
	if storedGone && listed == nil {
		var err error
		listed, err = adapter.ListSub2Accounts(ctx)
		if err != nil {
			return 0, err
		}
	}
	matches := make([]CustomerHubAccountHealth, 0, 1)
	for _, account := range listed {
		if normalizedEmail(account.Email) != normalizedEmail(job.Email) {
			continue
		}
		candidate := account
		if strings.TrimSpace(candidate.WorkspaceID) == "" {
			detail, err := adapter.GetSub2Account(ctx, account.ID)
			if err != nil {
				if isSub2AccountNotFound(err) {
					continue
				}
				return 0, err
			}
			candidate = detail
		}
		if strings.TrimSpace(candidate.WorkspaceID) == job.WorkspaceID {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return 0, ErrCustomerHubAccountNotFound
	}
	if len(matches) > 1 {
		return 0, ErrCustomerHubAccountAmbiguous
	}
	return matches[0].ID, nil
}

func (repository *CustomerRepository) identityFingerprintCurrent(ctx context.Context, identityID, fingerprint string) (bool, error) {
	var current string
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT COALESCE(current_fingerprint, '')
		FROM supply_identities
		WHERE id=$1::uuid`, identityID).Scan(&current); err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(current), strings.TrimSpace(fingerprint)), nil
}

func (repository *CustomerRepository) runCredentialRepushWithWorkspaceLease(
	ctx context.Context,
	job credentialRepushJob,
	now time.Time,
	fn func(context.Context),
) {
	workspaceID := normalizeHubWorkspaceID(job.WorkspaceID)
	hubID := strings.TrimSpace(job.Config.InternalID)
	if hubID == "" {
		hubID = strings.TrimSpace(job.HubID)
	}
	if hubID == "" || workspaceID == "" {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", job.HubAccountID,
			"workspace repush lease key is incomplete", now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	ownerID := "repush:" + strings.TrimSpace(job.ID)
	err := repository.withHubWorkspaceLeases(ctx, hubID, []string{workspaceID}, workspaceLeaseOwnerPush, ownerID, func(lockCtx context.Context) error {
		// Re-read suppression only after the lease is acquired. This closes the
		// race where a disabled scan quarantines the workspace between claim and
		// the outbound credential write.
		if reason := repository.hubWorkspacePushSkipReason(lockCtx, hubID, job.Config.HubType, workspaceID); reason != "" {
			_ = repository.finishCredentialRepush(lockCtx, job, "skipped", "none", job.HubAccountID, reason, now, now)
			return nil
		}
		fn(lockCtx)
		return nil
	})
	if err == nil {
		return
	}
	next := now.Add(credentialRepushBackoff(job.AttemptCount))
	message := err.Error()
	if errors.Is(err, ErrHubWorkspaceLockBusy) {
		next = now.Add(2 * time.Second)
		message = "workspace repush lease busy"
	}
	_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", job.HubAccountID, message, next, now)
}

func (repository *CustomerRepository) applyCredentialRepushJob(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	job credentialRepushJob,
	accountID int64,
	now time.Time,
) {
	repository.runCredentialRepushWithWorkspaceLease(ctx, job, now, func(lockCtx context.Context) {
		repository.applyCredentialRepushJobLocked(lockCtx, adapter, job, accountID, now)
	})
}

func (repository *CustomerRepository) applyCredentialRepushJobLocked(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	job credentialRepushJob,
	accountID int64,
	now time.Time,
) {
	hubAccountID := strconv.FormatInt(accountID, 10)
	if reason := repository.hubWorkspacePushSkipReason(ctx, job.Config.InternalID, job.Config.HubType, job.WorkspaceID); reason != "" {
		_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", hubAccountID, reason, now, now)
		return
	}
	if job.AttemptCount >= credentialRepushMaxAttempts {
		_ = repository.finishCredentialRepush(ctx, job, "manual_review", "failed", hubAccountID, "max attempts exceeded", now, now)
		return
	}
	current, err := repository.identityFingerprintCurrent(ctx, job.IdentityID, job.Fingerprint)
	if err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	if !current {
		_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", hubAccountID, "superseded by newer fingerprint", now, now)
		return
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{job.SecretRef})
	if err != nil || len(secrets) != 1 {
		message := "credential secret missing"
		if err != nil {
			message = err.Error()
		}
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, message, now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	credentialJSON, parsedFingerprint, _, err := parseManualSub2Credential(secrets[0].Account, job.Email, job.WorkspaceID)
	if err != nil || parsedFingerprint != job.Fingerprint {
		message := "credential fingerprint mismatch"
		if err != nil {
			message = err.Error()
		}
		_ = repository.finishCredentialRepush(ctx, job, "manual_review", "failed", hubAccountID, message, now, now)
		return
	}
	idempotencyKey := "credential-repush:" + job.DeliveryItemID + ":" + job.Fingerprint
	jobCtx, jobCancel := context.WithTimeout(ctx, credentialRepushJobTimeout())
	defer jobCancel()
	if err := adapter.ApplySub2OAuthCredentials(jobCtx, accountID, credentialJSON, idempotencyKey); err != nil {
		if isSub2AccountNotFound(err) {
			_ = repository.retryCredentialRepushMissingBinding(ctx, job, err.Error(), now)
			return
		}
		if customerHubConfigurationBlocked(err) {
			_ = repository.deferCredentialRepushConfigurationBlocked(ctx, job, err.Error(), now)
			return
		}
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	verify, verifyErr := adapter.TestSub2Account(jobCtx, accountID)
	if verifyErr != nil || customerHubStatusConfigurationBlocked(verify.HubStatusCode) || verify.AccountUnauthorized || !verify.OK {
		message := "credential applied; Sub2 account verification failed"
		if verifyErr != nil {
			message = verifyErr.Error()
		} else if strings.TrimSpace(verify.ErrorMessage) != "" {
			message = verify.ErrorMessage
		}
		if customerHubConfigurationBlocked(verifyErr) || customerHubStatusConfigurationBlocked(verify.HubStatusCode) {
			_ = repository.deferCredentialRepushConfigurationBlocked(ctx, job, message, now)
		} else if verify.AccountUnauthorized {
			_ = repository.finishCredentialRepush(ctx, job, "manual_review", "failed", hubAccountID, message, now, now)
		} else {
			_ = repository.finishCredentialRepush(ctx, job, "retryable", "failed", hubAccountID, message, now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		}
		return
	}
	if err := repository.commitCredentialRepushSuccess(ctx, job, hubAccountID, "ok", now); err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
	}
}

func (repository *CustomerRepository) reimportCredentialRepushSub2Job(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	job credentialRepushJob,
	now time.Time,
) {
	repository.runCredentialRepushWithWorkspaceLease(ctx, job, now, func(lockCtx context.Context) {
		repository.reimportCredentialRepushSub2JobLocked(lockCtx, adapter, job, now)
	})
}

func (repository *CustomerRepository) reimportCredentialRepushSub2JobLocked(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	job credentialRepushJob,
	now time.Time,
) {
	if reason := repository.hubWorkspacePushSkipReason(ctx, job.Config.InternalID, job.Config.HubType, job.WorkspaceID); reason != "" {
		_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", job.HubAccountID, reason, now, now)
		return
	}
	if job.AttemptCount >= credentialRepushMaxAttempts {
		_ = repository.finishCredentialRepush(ctx, job, "manual_review", "failed", "", "max attempts exceeded", now, now)
		return
	}
	current, err := repository.identityFingerprintCurrent(ctx, job.IdentityID, job.Fingerprint)
	if err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", "", err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	if !current {
		_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", "", "superseded by newer fingerprint", now, now)
		return
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{job.SecretRef})
	if err != nil || len(secrets) != 1 {
		message := "credential secret missing"
		if err != nil {
			message = err.Error()
		}
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", "", message, now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	credentialJSON, parsedFingerprint, _, err := parseManualSub2Credential(secrets[0].Account, job.Email, job.WorkspaceID)
	if err != nil || parsedFingerprint != job.Fingerprint {
		message := "credential fingerprint mismatch"
		if err != nil {
			message = err.Error()
		}
		_ = repository.finishCredentialRepush(ctx, job, "manual_review", "failed", "", message, now, now)
		return
	}
	repository.importCredentialRepushSub2(ctx, adapter, job, credentialJSON, now)
}

func (repository *CustomerRepository) importCredentialRepushSub2(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	job credentialRepushJob,
	credentialJSON json.RawMessage,
	now time.Time,
) {
	cfg := adapter.config
	cfg.UpdateExisting = false
	reimport, err := NewCustomerHubHTTPAdapter(cfg, adapter.client)
	if err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", "", err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	receipt, err := reimport.Import(ctx, SupplyImportOperation{
		OrderID:        "credential-repush",
		DeliveryItemID: job.DeliveryItemID,
		IdempotencyKey: "credential-repush-reimport:" + job.DeliveryItemID + ":" + job.Fingerprint,
		Item: SupplyDeliveryItem{
			ID:               job.DeliveryItemID,
			IdentityID:       job.IdentityID,
			Email:            job.Email,
			WorkspaceID:      job.WorkspaceID,
			ProductName:      job.ProductName,
			EffectiveSeconds: job.EffectiveSeconds,
			Sub2Account:      credentialJSON,
			State:            supplyItemAllocated,
		},
	})
	if err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", "", err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	hubAccountID := ""
	if receipt.AccountID > 0 {
		hubAccountID = strconv.FormatInt(receipt.AccountID, 10)
	} else {
		matched, matchErr := reimport.MatchSub2Account(ctx, job.Email, job.WorkspaceID)
		if matchErr != nil {
			_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", "", matchErr.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
			return
		}
		hubAccountID = strconv.FormatInt(matched.ID, 10)
	}
	accountID, parseErr := strconv.ParseInt(hubAccountID, 10, 64)
	if parseErr != nil || accountID <= 0 {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, "reimport returned an invalid Sub2 account id", now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	if err := repository.persistSub2AccountBinding(ctx, job.HubID, job.DeliveryItemID, accountID); err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	verifyCtx, verifyCancel := context.WithTimeout(ctx, credentialRepushJobTimeout())
	defer verifyCancel()
	verify, verifyErr := reimport.TestSub2Account(verifyCtx, accountID)
	if verifyErr != nil || verify.HubUnauthorized || verify.AccountUnauthorized || !verify.OK {
		message := "credential reimported; Sub2 account verification failed"
		if verifyErr != nil {
			message = verifyErr.Error()
		} else if strings.TrimSpace(verify.ErrorMessage) != "" {
			message = verify.ErrorMessage
		}
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "failed", hubAccountID, message, now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	if err := repository.commitCredentialRepushSuccess(ctx, job, hubAccountID, "ok", now); err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
	}
}

// applyCredentialRepushCPAJob refreshes one CPA auth-file by posting a complete
// JSON under the stable cpaFilename. CLIProxyAPI writeAuthFile overwrites same path.
func (repository *CustomerRepository) applyCredentialRepushCPAJob(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	job credentialRepushJob,
	now time.Time,
) {
	repository.runCredentialRepushWithWorkspaceLease(ctx, job, now, func(lockCtx context.Context) {
		repository.applyCredentialRepushCPAJobLocked(lockCtx, adapter, job, now)
	})
}

func (repository *CustomerRepository) applyCredentialRepushCPAJobLocked(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	job credentialRepushJob,
	now time.Time,
) {
	hubAccountID := strings.TrimSpace(job.HubAccountID)
	if job.AttemptCount >= credentialRepushMaxAttempts {
		_ = repository.finishCredentialRepush(ctx, job, "failed", "none", hubAccountID, "max attempts exceeded", now, now)
		return
	}
	current, err := repository.identityFingerprintCurrent(ctx, job.IdentityID, job.Fingerprint)
	if err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	if !current {
		_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", hubAccountID, "superseded by newer fingerprint", now, now)
		return
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{job.SecretRef})
	if err != nil || len(secrets) != 1 {
		message := "credential secret missing"
		if err != nil {
			message = err.Error()
		}
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", hubAccountID, message, now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	credentialJSON, parsedFingerprint, _, err := parseManualSub2Credential(secrets[0].Account, job.Email, job.WorkspaceID)
	if err != nil || parsedFingerprint != job.Fingerprint {
		message := "credential fingerprint mismatch"
		if err != nil {
			message = err.Error()
		}
		_ = repository.finishCredentialRepush(ctx, job, "failed", "none", hubAccountID, message, now, now)
		return
	}
	cpaFile, err := ConvertSub2AccountToCPAAuthFile(credentialJSON, job.Email, now)
	if err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "failed", "none", hubAccountID, err.Error(), now, now)
		return
	}
	item := SupplyDeliveryItem{
		ID:                  job.DeliveryItemID,
		IdentityID:          job.IdentityID,
		Email:               job.Email,
		WorkspaceID:         job.WorkspaceID,
		ProductName:         job.ProductName,
		EffectiveSeconds:    job.EffectiveSeconds,
		CPAAuthFile:         cpaFile,
		CPAFileNameOverride: trustedCPAFileNameOverride(job.HubAccountID),
	}
	filename := cpaFilename(cpaFile, item)
	if filename == "" {
		_ = repository.finishCredentialRepush(ctx, job, "failed", "none", hubAccountID, "CPA auth-file name missing", now, now)
		return
	}
	if reason := repository.hubWorkspacePushSkipReason(ctx, job.Config.InternalID, job.Config.HubType, job.WorkspaceID); reason != "" {
		_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", filename, reason, now, now)
		return
	}
	if reason := repository.cpaWorkspacePushSkipReason(ctx, adapter, job.OrganizationID, job.WorkspaceID); reason != "" {
		if cpaWorkspaceSkipShouldComplementDelete(reason) {
			if n, delErr := repository.deleteCollapsedCPAWorkspaceFiles(ctx, adapter, job.OrganizationID, job.WorkspaceID, nil); delErr != nil {
				reason = reason + "; complement delete: " + delErr.Error()
			} else if n > 0 {
				reason = fmt.Sprintf("%s; complement deleted %d", reason, n)
			}
		}
		_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", filename, reason, now, now)
		return
	}
	idempotencyKey := "credential-repush-cpa:" + job.DeliveryItemID + ":" + job.Fingerprint
	jobCtx, jobCancel := context.WithTimeout(ctx, credentialRepushJobTimeout())
	defer jobCancel()
	if _, err := adapter.Import(jobCtx, SupplyImportOperation{
		OrderID:        "credential-repush",
		DeliveryItemID: job.DeliveryItemID,
		IdempotencyKey: idempotencyKey,
		Item:           item,
	}); err != nil {
		state := "retryable"
		if errors.Is(err, ErrSupplyOperationUncertain) {
			state = "retryable"
		}
		if errors.Is(err, errCPAAuthFileStillDisabled) {
			markCPAWorkspaceCooldown(job.WorkspaceID)
		}
		if errors.Is(err, errCPAWorkspacePaymentRequired) {
			markCPAWorkspaceKilled(job.WorkspaceID)
			_ = repository.persistWorkspaceDead(ctx, KillHubWorkspaceInput{
				HubID: job.Config.InternalID, HubPublicID: job.Config.HubID, HubType: job.Config.HubType,
				WorkspaceID: job.WorkspaceID, Class: probeClassWorkspaceDead,
				Reason: hubWorkspaceKilledReason(job.Config.HubType), Now: now,
			})
			reason := err.Error()
			if n, delErr := repository.deleteCollapsedCPAWorkspaceFiles(ctx, adapter, job.OrganizationID, job.WorkspaceID, nil); delErr != nil {
				reason = reason + "; complement delete: " + delErr.Error()
			} else if n > 0 {
				reason = fmt.Sprintf("%s; complement deleted %d", reason, n)
			}
			_ = repository.finishCredentialRepush(ctx, job, "skipped", "none", filename, reason, now, now)
			return
		}
		_ = repository.finishCredentialRepush(ctx, job, state, "none", filename, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
		return
	}
	// CPA has no Sub2-style SSE Test; mark succeeded without async verify.
	if err := repository.commitCredentialRepushSuccess(ctx, job, filename, "none", now); err != nil {
		_ = repository.finishCredentialRepush(ctx, job, "retryable", "none", filename, err.Error(), now.Add(credentialRepushBackoff(job.AttemptCount)), now)
	}
}

// commitCredentialRepushSuccess atomically advances warranty fingerprint under identity CAS,
// then marks the job succeeded. Prevents older in-flight Applies from regressing Hub state
// bookkeeping after a newer fingerprint has already won.
func (repository *CustomerRepository) commitCredentialRepushSuccess(
	ctx context.Context,
	job credentialRepushJob,
	hubAccountID, verifyState string,
	now time.Time,
) error {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var currentFP string
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(current_fingerprint, '')
		FROM supply_identities
		WHERE id=$1::uuid
		FOR UPDATE`, job.IdentityID).Scan(&currentFP); err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(currentFP), strings.TrimSpace(job.Fingerprint)) {
		tag, err := tx.Exec(ctx, `
			UPDATE customer_hub_credential_repush
			SET state='skipped',
			    verify_state='none',
			    hub_account_id=COALESCE(NULLIF($2,''), hub_account_id),
			    last_error='superseded by newer fingerprint',
			    lease_until=NULL,
			    lease_token=NULL,
			    completed_at=$3,
			    updated_at=$3
			WHERE id=$1::uuid
			  AND state='applying'
			  AND lease_token=$4::uuid`,
			job.ID, hubAccountID, now.UTC(), job.LeaseToken)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("credential repush %s lease was superseded", job.ID)
		}
		return tx.Commit(ctx)
	}

	if strings.TrimSpace(job.WarrantyID) != "" {
		tag, err := tx.Exec(ctx, `
			UPDATE customer_delivery_warranties warranty
			SET state=CASE
			        WHEN warranty.state='expired' OR warranty.warranty_expires_at <= $4 THEN 'expired'
			        ELSE 'healthy'
			    END,
			    hub_account_id=COALESCE(NULLIF($3,''), hub_account_id),
			    current_credential_fingerprint=$2,
			    last_error='',
			    last_http_status=200,
			    last_checked_at=$4,
			    next_check_at=CASE
			        WHEN warranty.state='expired' OR warranty.warranty_expires_at <= $4 THEN warranty.next_check_at
			        ELSE $5
			    END,
			    lease_until=NULL,
			    lease_token=NULL,
			    consecutive_unauthorized=0,
			    updated_at=$4,
			    version=version+1
			WHERE warranty.id=$1::uuid
			  AND (warranty.lease_token IS NULL OR warranty.lease_until <= $4)
			  AND EXISTS (
			        SELECT 1
			        FROM supply_identities identity
			        WHERE identity.id=$6::uuid
			          AND identity.current_fingerprint=$2
			  )`,
			job.WarrantyID, job.Fingerprint, hubAccountID, now.UTC(), now.Add(deliveryWarrantyPollInterval).UTC(), job.IdentityID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("warranty %s missing during credential repush commit", job.WarrantyID)
		}
	}

	tag, err := tx.Exec(ctx, `
		UPDATE customer_hub_credential_repush
		SET state='succeeded',
		    verify_state=$2,
		    hub_account_id=COALESCE(NULLIF($3,''), hub_account_id),
		    last_error='',
		    next_attempt_at=$4,
		    lease_until=NULL,
		    lease_token=NULL,
		    completed_at=$4,
		    updated_at=$4
		WHERE id=$1::uuid
		  AND state='applying'
		  AND lease_token=$5::uuid`,
		job.ID, verifyState, hubAccountID, now.UTC(), job.LeaseToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("credential repush %s lost its applying lease", job.ID)
	}
	reauthKey := "credential:" + job.DeliveryItemID + ":" + job.Fingerprint
	repushKey := "repush:" + job.DeliveryItemID + ":" + job.HubID + ":" + job.Fingerprint
	if err := recordOrderAftercareEvent(ctx, tx, job.DeliveryItemID, job.HubID, "reauth_succeeded", reauthKey, now); err != nil {
		return err
	}
	if err := recordOrderAftercareEvent(ctx, tx, job.DeliveryItemID, job.HubID, "repush_succeeded", repushKey, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) finishCredentialRepush(
	ctx context.Context,
	job credentialRepushJob,
	state, verifyState, hubAccountID, message string,
	nextAttempt, now time.Time,
) error {
	message = strings.TrimSpace(safeManualAccountError(message))
	if len(message) > 500 {
		message = message[:500]
	}
	if state == "succeeded" || state == "failed" || state == "skipped" || state == "manual_review" {
		tag, err := repository.database.pool.Exec(ctx, `
			UPDATE customer_hub_credential_repush
			SET state=$2,
			    verify_state=$3,
			    hub_account_id=COALESCE(NULLIF($4,''), hub_account_id),
			    last_error=$5,
			    next_attempt_at=$6,
			    lease_until=NULL,
			    lease_token=NULL,
			    updated_at=$7,
			    completed_at=$7
			WHERE id=$1::uuid
			  AND state='applying'
			  AND lease_token=$8::uuid`,
			job.ID, state, verifyState, hubAccountID, message, nextAttempt.UTC(), now.UTC(), job.LeaseToken)
		if err == nil && tag.RowsAffected() != 1 {
			return fmt.Errorf("credential repush %s lease was superseded", job.ID)
		}
		return err
	}
	tag, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_credential_repush
		SET state=$2,
		    verify_state=$3,
		    hub_account_id=COALESCE(NULLIF($4,''), hub_account_id),
		    last_error=$5,
		    next_attempt_at=$6,
		    lease_until=NULL,
		    lease_token=NULL,
		    updated_at=$7,
		    completed_at=NULL
		WHERE id=$1::uuid
		  AND state='applying'
		  AND lease_token=$8::uuid`,
		job.ID, state, verifyState, hubAccountID, message, nextAttempt.UTC(), now.UTC(), job.LeaseToken)
	if err == nil && tag.RowsAffected() != 1 {
		return fmt.Errorf("credential repush %s lease was superseded", job.ID)
	}
	return err
}

func credentialRepushBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := time.Duration(attempt*attempt) * time.Second
	if delay > 2*time.Minute {
		delay = 2 * time.Minute
	}
	return delay
}

func (repository *CustomerRepository) processCredentialRepushVerifies(ctx context.Context, now time.Time, client *http.Client) (int, error) {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT job.id::text, job.organization_id::text, job.hub_id::text, job.identity_id::text,
		       job.delivery_item_id::text, COALESCE(job.warranty_id::text, ''), job.fingerprint,
		       COALESCE(job.hub_account_id, ''), job.attempt_count,
		       warranty.email_normalized, warranty.workspace_external_id,
		       COALESCE(warranty.current_credential_fingerprint, ''),
		       hub.public_id, hub.hub_type, hub.base_url, hub.api_key_cipher,
		       hub.group_ids_json, COALESCE(hub.monitor_group_id, 0), COALESCE(hub.monitor_group_name, ''),
		       hub.account_concurrency, hub.account_priority
		FROM customer_hub_credential_repush job
		JOIN customer_delivery_warranties warranty ON warranty.id = job.warranty_id
		JOIN customer_hub_connections hub ON hub.id = job.hub_id
		WHERE job.state = 'succeeded'
		  AND job.verify_state = 'pending'
		  AND (job.lease_until IS NULL OR job.lease_until <= $1)
		ORDER BY job.updated_at
		LIMIT $2
		FOR UPDATE OF job SKIP LOCKED`, now, credentialRepushVerifyLimit)
	if err != nil {
		return 0, err
	}
	type verifyJob struct {
		job           credentialRepushJob
		currentFinger string
		config        CustomerHubAdapterConfig
	}
	pending := make([]verifyJob, 0, credentialRepushVerifyLimit)
	for rows.Next() {
		var item verifyJob
		var groupRaw, apiKeyCipher []byte
		var hubPublicID, hubType, baseURL string
		var concurrency, priority int
		var monitorGroupID int
		var monitorGroupName string
		if err := rows.Scan(
			&item.job.ID, &item.job.OrganizationID, &item.job.HubID, &item.job.IdentityID,
			&item.job.DeliveryItemID, &item.job.WarrantyID, &item.job.Fingerprint, &item.job.HubAccountID,
			&item.job.AttemptCount, &item.job.Email, &item.job.WorkspaceID, &item.currentFinger,
			&hubPublicID, &hubType, &baseURL, &apiKeyCipher, &groupRaw, &monitorGroupID, &monitorGroupName, &concurrency, &priority,
		); err != nil {
			rows.Close()
			return 0, err
		}
		apiKey, err := decryptCustomerSecret(apiKeyCipher)
		if err != nil {
			rows.Close()
			return 0, err
		}
		groups := []int{}
		_ = json.Unmarshal(groupRaw, &groups)
		item.config = CustomerHubAdapterConfig{
			InternalID: item.job.HubID, HubID: hubPublicID, HubType: hubType,
			BaseURL: baseURL, APIKey: apiKey, GroupIDs: stripHubGroupID(groups, monitorGroupID),
			MonitorGroupID: monitorGroupID, MonitorGroupName: monitorGroupName,
			AccountConcurrency: concurrency, AccountPriority: priority,
			UpdateExisting: true, LivePushEnabled: true,
		}
		repository.bindHubMonitorGroupPersist(&item.config)
		pending = append(pending, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, item := range pending {
		if _, err := tx.Exec(ctx, `
			UPDATE customer_hub_credential_repush
			SET lease_until=$2, updated_at=$1
			WHERE id=$3::uuid`, now, now.Add(credentialRepushLease), item.job.ID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}

	for _, item := range pending {
		// Newer re-auth already advanced warranty fingerprint: drop stale verify.
		if item.currentFinger != "" && item.currentFinger != item.job.Fingerprint {
			_, _ = repository.database.pool.Exec(ctx, `
				UPDATE customer_hub_credential_repush
				SET verify_state='none', last_error='superseded by newer fingerprint',
				    lease_until=NULL, updated_at=$2
				WHERE id=$1::uuid`, item.job.ID, now)
			continue
		}
		accountID, err := strconv.ParseInt(strings.TrimSpace(item.job.HubAccountID), 10, 64)
		if err != nil || accountID <= 0 {
			_, _ = repository.database.pool.Exec(ctx, `
				UPDATE customer_hub_credential_repush
				SET state='retryable', verify_state='failed', next_attempt_at=$2, updated_at=$3,
				    lease_until=NULL, last_error='missing hub account id for verify'
				WHERE id=$1::uuid`, item.job.ID, now.Add(credentialRepushBackoff(item.job.AttemptCount)), now)
			continue
		}
		adapter, err := NewCustomerHubHTTPAdapter(item.config, client)
		if err != nil {
			_, _ = repository.database.pool.Exec(ctx, `
				UPDATE customer_hub_credential_repush
				SET lease_until=NULL, updated_at=$2
				WHERE id=$1::uuid`, item.job.ID, now)
			continue
		}
		verify, verifyErr := adapter.TestSub2Account(ctx, accountID)
		if verifyErr != nil || verify.HubUnauthorized || verify.AccountUnauthorized || !verify.OK {
			message := "hub verify failed"
			if verifyErr != nil {
				message = verifyErr.Error()
			} else if verify.ErrorMessage != "" {
				message = verify.ErrorMessage
			}
			_, _ = repository.database.pool.Exec(ctx, `
				UPDATE customer_hub_credential_repush
				SET state='retryable', verify_state='failed', next_attempt_at=$2, updated_at=$3,
				    completed_at=NULL, lease_until=NULL, last_error=$4
				WHERE id=$1::uuid`, item.job.ID, now.Add(credentialRepushBackoff(item.job.AttemptCount)), now, safeManualAccountError(message))
			continue
		}
		_, _ = repository.database.pool.Exec(ctx, `
			UPDATE customer_hub_credential_repush
			SET verify_state='ok', last_error='', lease_until=NULL, updated_at=$2
			WHERE id=$1::uuid`, item.job.ID, now)
	}
	return len(pending), nil
}

// collectUpdatedCredentialRepushIdentities reads updated rows from the shard temp table.
func collectUpdatedCredentialRepushIdentities(ctx context.Context, tx pgx.Tx) ([]credentialRepushIdentity, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT identity_id::text, credential_fingerprint
		FROM tmp_supply_shard_rows
		WHERE decision = 'updated'
		  AND identity_id IS NOT NULL
		  AND credential_fingerprint IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]credentialRepushIdentity, 0, 64)
	for rows.Next() {
		var item credentialRepushIdentity
		if err := rows.Scan(&item.IdentityID, &item.Fingerprint); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func credentialRepushEnvDisabled() bool {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH"))
	return value == "0" || strings.EqualFold(value, "false")
}

func credentialRepushCPAEnvDisabled() bool {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH"))
	return value == "0" || strings.EqualFold(value, "false")
}
