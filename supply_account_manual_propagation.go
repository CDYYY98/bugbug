package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const manualSupplyAccountPropagationWorkers = 12

type SupplyAccountPropagationResult struct {
	WorkspaceID string `json:"workspace_id"`
	Email       string `json:"email"`
	Targets     int    `json:"targets"`
	Succeeded   int    `json:"succeeded"`
	Pending     int    `json:"pending"`
	Failed      int    `json:"failed"`
	Skipped     int    `json:"skipped"`
	State       string `json:"state"`
	Message     string `json:"message,omitempty"`
}

type supplyAccountPropagationTarget struct {
	WarrantyID      string
	DeliveryItemID  string
	HubID           string
	OrganizationID  string
	HubAccountID    string
	Email           string
	WorkspaceID     string
	WarrantyExpires time.Time
	Config          CustomerHubAdapterConfig
}

func (repository *CustomerRepository) PropagateSupplyAccountCredentials(ctx context.Context, actor AdminActor, workspaceIDs []string, now time.Time, client *http.Client) ([]SupplyAccountPropagationResult, error) {
	accounts, err := repository.loadCentralSupplyAccounts(ctx, actor, workspaceIDs, true)
	if err != nil {
		return nil, err
	}
	if len(accounts) > manualSupplyAccountPropagationLimit {
		return nil, fmt.Errorf("one propagation batch cannot exceed %d accounts", manualSupplyAccountPropagationLimit)
	}
	return repository.PropagateSupplyAccountCredentialsLoaded(ctx, actor, accounts, now, client)
}

func (repository *CustomerRepository) PropagateSupplyAccountCredentialsLoaded(ctx context.Context, actor AdminActor, accounts []centralSupplyAccount, now time.Time, client *http.Client) ([]SupplyAccountPropagationResult, error) {
	if len(accounts) == 0 {
		return nil, errors.New("workspace_ids or targets is required")
	}
	if repository.store == nil {
		return nil, errors.New("credential store is not initialized")
	}
	clock := newManualSupplyAccountClock(now)
	if _, err := repository.syncDeliveryWarranties(ctx, clock()); err != nil {
		return nil, fmt.Errorf("sync delivery warranties before propagation: %w", err)
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	return runManualSupplyAccountPropagations(accounts, manualSupplyAccountPropagationWorkers, clock, func(account centralSupplyAccount, jobNow time.Time) (SupplyAccountPropagationResult, error) {
		return repository.propagateSupplyAccount(ctx, actor, account, jobNow, clock, client)
	})
}

func runManualSupplyAccountPropagations(accounts []centralSupplyAccount, workerLimit int, clock manualSupplyAccountClock, propagate func(centralSupplyAccount, time.Time) (SupplyAccountPropagationResult, error)) ([]SupplyAccountPropagationResult, error) {
	results := make([]SupplyAccountPropagationResult, len(accounts))
	propagationErrors := make([]error, len(accounts))
	jobs := make(chan int, len(accounts))
	for index := range accounts {
		jobs <- index
	}
	close(jobs)

	workerCount := workerLimit
	if workerCount < 1 {
		workerCount = 1
	}
	if len(accounts) < workerCount {
		workerCount = len(accounts)
	}
	var wait sync.WaitGroup
	wait.Add(workerCount)
	for worker := 0; worker < workerCount; worker++ {
		go func() {
			defer wait.Done()
			for index := range jobs {
				account := accounts[index]
				jobNow := time.Now().UTC()
				if clock != nil {
					jobNow = clock()
				}
				result, propagateErr := propagate(account, jobNow)
				if propagateErr != nil {
					if strings.TrimSpace(result.Message) == "" {
						switch {
						case errors.Is(propagateErr, ErrSupplyAccountNotRepairable):
							result.Message = "仅可推送已更新凭据、更新后复检为 healthy 且尚未推送的账号"
						case errors.Is(propagateErr, ErrSupplyAccountNotFound):
							result.Message = "账号不存在或当前操作员不可见"
						default:
							result.Message = safeManualAccountError(propagateErr.Error())
						}
					}
					propagationErrors[index] = fmt.Errorf("workspace %s email %s: %w", account.WorkspaceID, account.Email, propagateErr)
				}
				results[index] = result
			}
		}()
	}
	wait.Wait()
	return results, errors.Join(propagationErrors...)
}

type manualCredentialRepushSummary struct {
	Targets   int
	Succeeded int
	Pending   int
	Manual    int
	Skipped   int
}

func (repository *CustomerRepository) propagateSupplyAccount(ctx context.Context, actor AdminActor, account centralSupplyAccount, jobNow time.Time, clock manualSupplyAccountClock, client *http.Client) (SupplyAccountPropagationResult, error) {
	if clock == nil {
		clock = newManualSupplyAccountClock(jobNow)
	}
	result := SupplyAccountPropagationResult{WorkspaceID: account.WorkspaceID, Email: account.Email, State: "unauthorized"}
	lockKey := supplyAccountMutationLockKey(account.WorkspaceID, account.Email)
	err := repository.withMutationLease(ctx, lockKey, account.IdentityID, func(lockCtx context.Context) error {
		var propagateErr error
		result, propagateErr = repository.propagateSupplyAccountAfterLease(lockCtx, actor, account, clock, client, result)
		return propagateErr
	})
	return result, err
}

func (repository *CustomerRepository) propagateSupplyAccountAfterLease(ctx context.Context, actor AdminActor, account centralSupplyAccount, clock manualSupplyAccountClock, client *http.Client, result SupplyAccountPropagationResult) (SupplyAccountPropagationResult, error) {
	var healthState, secretRef, fingerprint, email string
	var credentialsUpdatedAt, lastCheckedAt, lastPropagatedAt *time.Time
	if err := repository.workerPool().QueryRow(ctx, `
		SELECT health.state, revision.secret_ref, revision.fingerprint,
		       identity.canonical_email_normalized,
		       health.credentials_updated_at, health.last_checked_at, health.last_propagated_at
		FROM supply_account_health health
		JOIN supply_identities identity ON identity.id=health.identity_id
		JOIN LATERAL (
		    SELECT credential.secret_ref, credential.fingerprint
		    FROM supply_credential_revisions credential
		    WHERE credential.identity_id=identity.id AND credential.kind='session' AND credential.revoked_at IS NULL
		    ORDER BY credential.observed_at DESC, credential.created_at DESC LIMIT 1
		) revision ON TRUE
		WHERE health.identity_id=$1
		FOR UPDATE OF health`, account.IdentityID).Scan(
		&healthState, &secretRef, &fingerprint, &email,
		&credentialsUpdatedAt, &lastCheckedAt, &lastPropagatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, ErrSupplyAccountNotFound
		}
		return result, err
	}
	result.State = healthState
	if !supplyAccountReadyToPropagate(healthState, credentialsUpdatedAt, lastCheckedAt, lastPropagatedAt) {
		return result, ErrSupplyAccountNotRepairable
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{secretRef})
	if err != nil || len(secrets) != 1 {
		if err == nil {
			err = errors.New("updated credential was not found")
		}
		return result, err
	}
	_, parsedFingerprint, _, err := parseManualSub2Credential(secrets[0].Account, email, account.WorkspaceID)
	if err != nil {
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "manual_review", "stored credential identity is invalid", clock(), false)
		result.State = "manual_review"
		result.Message = "stored credential identity is invalid"
		return result, err
	}
	if parsedFingerprint != fingerprint {
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "manual_review", "credential fingerprint does not match PostgreSQL revision", clock(), false)
		result.State = "manual_review"
		result.Message = "credential fingerprint mismatch"
		return result, errors.New("credential fingerprint mismatch")
	}

	requestedAt := clock()
	if _, err := repository.enqueueCredentialRepushForUpdatedIdentities(
		ctx,
		repository.database.pool,
		[]credentialRepushIdentity{{IdentityID: account.IdentityID, Fingerprint: fingerprint}},
		"",
		requestedAt,
		true,
	); err != nil {
		return result, err
	}
	_, processErr := repository.processManualCredentialRepushIdentities(
		ctx, clock(), client, []string{account.IdentityID},
	)
	summary, summaryErr := repository.loadManualCredentialRepushSummary(
		ctx, account.IdentityID, fingerprint, requestedAt,
	)
	if summaryErr != nil {
		return result, errors.Join(processErr, summaryErr)
	}
	result.Targets = summary.Targets
	result.Succeeded = summary.Succeeded
	result.Pending = summary.Pending
	result.Failed = summary.Manual
	result.Skipped = summary.Skipped

	completedAt := clock()
	switch {
	case summary.Manual > 0:
		result.State = "manual_review"
		result.Message = "one or more customer Hub targets require manual review"
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "manual_review", result.Message, completedAt, false)
	case summary.Targets > 0 && summary.Succeeded == summary.Targets:
		result.State = "healthy"
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "healthy", "", completedAt, true)
	case summary.Pending > 0:
		result.State = "transient"
		result.Message = "customer Hub propagation remains queued for durable retry"
	case summary.Skipped > 0:
		result.State = "healthy"
		result.Message = "all customer Hub targets were skipped by active policy"
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "healthy", "", completedAt, true)
	default:
		result.State = healthState
		result.Message = "no active delivered Sub2 Hub targets; run account scan again to verify the updated credential"
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "supply.account.credentials.propagate", "supply_identity", account.IdentityID, map[string]any{
		"workspace_id": account.WorkspaceID, "targets": result.Targets,
		"succeeded": result.Succeeded, "pending": result.Pending,
		"failed": result.Failed, "skipped": result.Skipped,
	}, completedAt)
	return result, errors.Join(processErr, supplyAccountPropagationResultError(result, nil))
}

func (repository *CustomerRepository) loadManualCredentialRepushSummary(
	ctx context.Context,
	identityID, fingerprint string,
	now time.Time,
) (manualCredentialRepushSummary, error) {
	rows, err := repository.database.pool.Query(ctx, `
		SELECT job.state, job.verify_state
		FROM customer_hub_credential_repush job
		JOIN customer_hub_connections hub ON hub.id=job.hub_id
		JOIN customer_delivery_warranties warranty ON warranty.id=job.warranty_id
		WHERE job.identity_id=$1::uuid
		  AND job.fingerprint=$2
		  AND hub.hub_type='sub2api'
		  AND warranty.warranty_expires_at>$3
		ORDER BY job.created_at, job.id`, identityID, strings.ToLower(strings.TrimSpace(fingerprint)), now.UTC())
	if err != nil {
		return manualCredentialRepushSummary{}, err
	}
	defer rows.Close()
	var summary manualCredentialRepushSummary
	for rows.Next() {
		var state, verifyState string
		if err := rows.Scan(&state, &verifyState); err != nil {
			return summary, err
		}
		switch state {
		case "skipped":
			summary.Skipped++
			continue
		case "manual_review", "failed":
			summary.Manual++
		case "succeeded":
			if verifyState == "ok" {
				summary.Succeeded++
			} else {
				summary.Pending++
			}
		default:
			summary.Pending++
		}
		summary.Targets++
	}
	return summary, rows.Err()
}

func (repository *CustomerRepository) propagateSupplyAccountLegacy(ctx context.Context, actor AdminActor, account centralSupplyAccount, jobNow time.Time, clock manualSupplyAccountClock, client *http.Client) (SupplyAccountPropagationResult, error) {
	if clock == nil {
		clock = newManualSupplyAccountClock(jobNow)
	}
	result := SupplyAccountPropagationResult{WorkspaceID: account.WorkspaceID, Email: account.Email, State: "unauthorized"}
	lockKey := supplyAccountMutationLockKey(account.WorkspaceID, account.Email)
	err := repository.withMutationLease(ctx, lockKey, account.IdentityID, func(lockCtx context.Context) error {
		var propagateErr error
		result, propagateErr = repository.propagateSupplyAccountLegacyAfterLease(lockCtx, actor, account, clock, client, result)
		return propagateErr
	})
	return result, err
}

func (repository *CustomerRepository) propagateSupplyAccountLegacyAfterLease(ctx context.Context, actor AdminActor, account centralSupplyAccount, clock manualSupplyAccountClock, client *http.Client, result SupplyAccountPropagationResult) (SupplyAccountPropagationResult, error) {
	var healthState, secretRef, fingerprint, email string
	var credentialsUpdatedAt, lastCheckedAt, lastPropagatedAt *time.Time
	if err := repository.workerPool().QueryRow(ctx, `
		SELECT health.state, revision.secret_ref, revision.fingerprint,
		       identity.canonical_email_normalized,
		       health.credentials_updated_at, health.last_checked_at, health.last_propagated_at
		FROM supply_account_health health
		JOIN supply_identities identity ON identity.id=health.identity_id
		JOIN LATERAL (
		    SELECT credential.secret_ref, credential.fingerprint
		    FROM supply_credential_revisions credential
		    WHERE credential.identity_id=identity.id AND credential.kind='session' AND credential.revoked_at IS NULL
		    ORDER BY credential.observed_at DESC, credential.created_at DESC LIMIT 1
		) revision ON TRUE
		WHERE health.identity_id=$1
		FOR UPDATE OF health`, account.IdentityID).Scan(
		&healthState, &secretRef, &fingerprint, &email,
		&credentialsUpdatedAt, &lastCheckedAt, &lastPropagatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return result, ErrSupplyAccountNotFound
		}
		return result, err
	}
	result.State = healthState
	if !supplyAccountReadyToPropagate(healthState, credentialsUpdatedAt, lastCheckedAt, lastPropagatedAt) {
		return result, ErrSupplyAccountNotRepairable
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{secretRef})
	if err != nil || len(secrets) != 1 {
		if err == nil {
			err = errors.New("updated credential was not found")
		}
		return result, err
	}
	credentialJSON, parsedFingerprint, _, err := parseManualSub2Credential(secrets[0].Account, email, account.WorkspaceID)
	if err != nil {
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "manual_review", "stored credential identity is invalid", clock(), false)
		result.State = "manual_review"
		result.Message = "stored credential identity is invalid"
		return result, err
	}
	if parsedFingerprint != fingerprint {
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "manual_review", "credential fingerprint does not match PostgreSQL revision", clock(), false)
		result.State = "manual_review"
		result.Message = "credential fingerprint mismatch"
		return result, errors.New("credential fingerprint mismatch")
	}
	targets, err := repository.loadSupplyAccountPropagationTargets(ctx, account.IdentityID, clock())
	if err != nil {
		return result, err
	}
	result.Targets = len(targets)
	if len(targets) == 0 {
		result.Message = "no active delivered Sub2 Hub targets; run account scan again to verify the updated credential"
		return result, nil
	}

	verifiedCredential := false
	credentialUnauthorized := false
	manualReview := false
	targetErrors := make([]error, 0)
	for _, target := range targets {
		idempotencyKey := "credential-propagation:" + target.DeliveryItemID + ":" + fingerprint
		attempt, existingState, err := repository.prepareSupplyAccountPropagation(ctx, actor, account, target, fingerprint, idempotencyKey, clock())
		if err != nil {
			result.Failed++
			targetErrors = append(targetErrors, fmt.Errorf("Hub %s prepare: %w", target.Config.HubID, err))
			continue
		}
		if !attempt {
			result.Skipped++
			if existingState == "succeeded" {
				verifiedCredential = true
			}
			continue
		}
		if reason := repository.hubWorkspacePushSkipReason(ctx, target.Config.InternalID, target.Config.HubType, target.WorkspaceID); reason != "" {
			result.Skipped++
			_ = repository.finishSupplyAccountPropagation(ctx, idempotencyKey, "failed", target.HubAccountID, 0, reason, clock())
			continue
		}
		adapter, err := NewCustomerHubHTTPAdapter(target.Config, client)
		if err != nil {
			result.Failed++
			targetErrors = append(targetErrors, fmt.Errorf("Hub %s adapter: %w", target.Config.HubID, err))
			_ = repository.finishSupplyAccountPropagation(ctx, idempotencyKey, "failed", "", 0, err.Error(), clock())
			continue
		}
		hubAccount, err := adapter.ResolveSub2Account(ctx, target.HubAccountID, target.Email, target.WorkspaceID)
		if err != nil {
			result.Failed++
			targetErrors = append(targetErrors, fmt.Errorf("Hub %s account match: %w", target.Config.HubID, err))
			redactedMessage := safeManualAccountError(err.Error())
			state := "failed"
			if !errors.Is(err, ErrCustomerHubAccountNotFound) && !errors.Is(err, ErrCustomerHubAccountAmbiguous) {
				state = "retryable"
			} else {
				manualReview = true
			}
			failedAt := clock()
			_ = repository.finishSupplyAccountPropagation(ctx, idempotencyKey, state, "", 0, redactedMessage, failedAt)
			_ = repository.markDeliveryWarranty(ctx, target.WarrantyID, mapPropagationWarrantyState(state), target.HubAccountID, redactedMessage, 0, failedAt.Add(deliveryWarrantyPollInterval), failedAt, false)
			continue
		}
		hubAccountID := strconv.FormatInt(hubAccount.ID, 10)
		if err := repository.persistSub2AccountBinding(ctx, target.HubID, target.DeliveryItemID, hubAccount.ID); err != nil {
			result.Failed++
			targetErrors = append(targetErrors, fmt.Errorf("Hub %s account binding: %w", target.Config.HubID, err))
			failedAt := clock()
			_ = repository.finishSupplyAccountPropagation(ctx, idempotencyKey, "retryable", hubAccountID, 0, safeManualAccountError(err.Error()), failedAt)
			_ = repository.markDeliveryWarranty(ctx, target.WarrantyID, "retry_wait", hubAccountID, safeManualAccountError(err.Error()), 0, failedAt.Add(deliveryWarrantyPollInterval), failedAt, false)
			continue
		}
		if err := adapter.ApplySub2OAuthCredentials(ctx, hubAccount.ID, credentialJSON, idempotencyKey); err != nil {
			result.Failed++
			targetErrors = append(targetErrors, fmt.Errorf("Hub %s credential apply: %w", target.Config.HubID, err))
			redactedMessage := safeManualAccountError(err.Error())
			state := "retryable"
			if errors.Is(err, ErrSupplyOperationUncertain) {
				state = "uncertain"
			}
			failedAt := clock()
			_ = repository.finishSupplyAccountPropagation(ctx, idempotencyKey, state, hubAccountID, 0, redactedMessage, failedAt)
			_ = repository.markDeliveryWarranty(ctx, target.WarrantyID, "retry_wait", hubAccountID, redactedMessage, 0, failedAt.Add(deliveryWarrantyPollInterval), failedAt, false)
			var management *CustomerHubManagementError
			if errors.As(err, &management) && management.Unauthorized() {
				_ = repository.markHubManagementUnauthorized(ctx, target.HubID, redactedMessage, failedAt)
			}
			continue
		}
		_ = repository.markSupplyAccountPropagationVerifying(ctx, idempotencyKey, hubAccountID, clock())
		verify, verifyErr := adapter.TestSub2Account(ctx, hubAccount.ID)
		if verifyErr != nil || verify.HubUnauthorized || verify.AccountUnauthorized || !verify.OK {
			result.Failed++
			state := "retryable"
			message := "Hub account verification failed"
			status := 0
			if verifyErr != nil {
				message = verifyErr.Error()
				targetErrors = append(targetErrors, fmt.Errorf("Hub %s verification: %w", target.Config.HubID, verifyErr))
			} else {
				message = verify.ErrorMessage
				status = verify.AccountStatusCode
				if verify.HubUnauthorized {
					status = verify.HubStatusCode
				}
				if verify.AccountUnauthorized {
					state = "failed"
					credentialUnauthorized = true
				}
				targetErrors = append(targetErrors, fmt.Errorf("Hub %s verification failed with status %d", target.Config.HubID, status))
			}
			message = safeManualAccountError(message)
			failedAt := clock()
			if verify.HubUnauthorized {
				_ = repository.markHubManagementUnauthorized(ctx, target.HubID, message, failedAt)
			}
			_ = repository.finishSupplyAccountPropagation(ctx, idempotencyKey, state, hubAccountID, status, message, failedAt)
			warrantyState := "retry_wait"
			if credentialUnauthorized {
				warrantyState = "suspected_401"
			}
			_ = repository.markDeliveryWarranty(ctx, target.WarrantyID, warrantyState, hubAccountID, message, status, failedAt.Add(deliveryWarrantyPollInterval), failedAt, false)
			continue
		}
		verifiedCredential = true
		result.Succeeded++
		succeededAt := clock()
		_ = repository.finishSupplyAccountPropagation(ctx, idempotencyKey, "succeeded", hubAccountID, http.StatusOK, "", succeededAt)
		_ = repository.markDeliveryWarranty(ctx, target.WarrantyID, "healthy", hubAccountID, "", http.StatusOK, succeededAt.Add(deliveryWarrantyPollInterval), succeededAt, true)
	}

	completedAt := clock()
	switch {
	case credentialUnauthorized:
		result.State = "unauthorized"
		result.Message = "updated credential still returned 401"
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "unauthorized", result.Message, completedAt, false)
	case verifiedCredential && result.Failed == 0:
		result.State = "healthy"
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "healthy", "", completedAt, true)
	case verifiedCredential:
		result.State = "transient"
		result.Message = "credential verified, but some customer Hubs still require retry"
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "transient", result.Message, completedAt, false)
	case manualReview:
		result.State = "manual_review"
		result.Message = "one or more customer Hub accounts could not be matched exactly"
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "manual_review", result.Message, completedAt, false)
	default:
		result.State = "transient"
		result.Message = "customer Hub propagation was not verified"
		_ = repository.setSupplyAccountState(ctx, account.IdentityID, "transient", result.Message, completedAt, false)
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "supply.account.credentials.propagate", "supply_identity", account.IdentityID, map[string]any{
		"workspace_id": account.WorkspaceID, "targets": result.Targets,
		"succeeded": result.Succeeded, "failed": result.Failed, "skipped": result.Skipped,
	}, completedAt)
	return result, supplyAccountPropagationResultError(result, targetErrors)
}

func supplyAccountPropagationResultError(result SupplyAccountPropagationResult, targetErrors []error) error {
	if result.Failed == 0 {
		return nil
	}
	if len(targetErrors) == 0 {
		return fmt.Errorf("%d customer Hub propagation target(s) failed", result.Failed)
	}
	return errors.Join(targetErrors...)
}

func supplyAccountReadyToPropagate(state string, credentialsUpdatedAt, lastCheckedAt, lastPropagatedAt *time.Time) bool {
	if state != "healthy" || credentialsUpdatedAt == nil || lastCheckedAt == nil {
		return false
	}
	if lastCheckedAt.Before(*credentialsUpdatedAt) {
		return false
	}
	return lastPropagatedAt == nil || lastPropagatedAt.Before(*credentialsUpdatedAt)
}

func (repository *CustomerRepository) loadSupplyAccountPropagationTargets(ctx context.Context, identityID string, now time.Time) ([]supplyAccountPropagationTarget, error) {
	rows, err := repository.database.pool.Query(ctx, `
		SELECT warranty.id, warranty.delivery_item_id, warranty.hub_id, warranty.organization_id,
		       COALESCE(binding.hub_sub2_account_id::TEXT, warranty.hub_account_id,''), warranty.email_normalized,
		       warranty.workspace_external_id, warranty.warranty_expires_at,
		       hub.public_id, hub.hub_type, hub.base_url, hub.api_key_cipher,
		       hub.group_ids_json, COALESCE(hub.monitor_group_id, 0), COALESCE(hub.monitor_group_name, ''),
		       hub.account_concurrency, hub.account_priority
		FROM customer_delivery_warranties warranty
		JOIN supply_delivery_items item ON item.id=warranty.delivery_item_id
		JOIN supply_units unit ON unit.id=item.supply_unit_id
		JOIN customer_hub_connections hub ON hub.id=warranty.hub_id
		LEFT JOIN LATERAL (
		    SELECT operation.hub_sub2_account_id
		    FROM supply_adapter_operations operation
		    WHERE operation.hub_id=warranty.hub_id
		      AND operation.delivery_item_id=warranty.delivery_item_id
		      AND operation.operation='import'
		      AND operation.state='succeeded'
		    ORDER BY operation.updated_at DESC, operation.id DESC
		    LIMIT 1
		) binding ON TRUE
		WHERE unit.identity_id=$1
		  AND warranty.warranty_expires_at>$2
		  AND hub.hub_type='sub2api'
		  AND hub.live_push_enabled=TRUE
		ORDER BY warranty.hub_id, warranty.id`, identityID, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	targets := make([]supplyAccountPropagationTarget, 0)
	for rows.Next() {
		var target supplyAccountPropagationTarget
		var apiKeyCipher, groupRaw []byte
		var monitorGroupID int
		var monitorGroupName string
		if err := rows.Scan(
			&target.WarrantyID, &target.DeliveryItemID, &target.HubID, &target.OrganizationID,
			&target.HubAccountID, &target.Email, &target.WorkspaceID, &target.WarrantyExpires,
			&target.Config.HubID, &target.Config.HubType, &target.Config.BaseURL, &apiKeyCipher,
			&groupRaw, &monitorGroupID, &monitorGroupName, &target.Config.AccountConcurrency, &target.Config.AccountPriority,
		); err != nil {
			return nil, err
		}
		target.Config.InternalID = target.HubID
		target.Config.UpdateExisting = true
		target.Config.LivePushEnabled = true
		target.Config.MonitorGroupID = monitorGroupID
		target.Config.MonitorGroupName = monitorGroupName
		apiKey, err := decryptCustomerSecret(apiKeyCipher)
		if err != nil {
			return nil, fmt.Errorf("decrypt Hub key %s: %w", target.Config.HubID, err)
		}
		target.Config.APIKey = apiKey
		if json.Unmarshal(groupRaw, &target.Config.GroupIDs) != nil {
			target.Config.GroupIDs = []int{}
		}
		target.Config.GroupIDs = stripHubGroupID(target.Config.GroupIDs, monitorGroupID)
		repository.bindHubMonitorGroupPersist(&target.Config)
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

func (repository *CustomerRepository) prepareSupplyAccountPropagation(ctx context.Context, actor AdminActor, account centralSupplyAccount, target supplyAccountPropagationTarget, fingerprint, idempotencyKey string, now time.Time) (bool, string, error) {
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE supply_account_propagations
		SET state='retryable', last_error='propagation lease expired', lease_until=NULL,
		    updated_at=$2, completed_at=$2
		WHERE warranty_id=$1 AND state IN ('updating_hub','verifying')
		  AND (lease_until IS NULL OR lease_until <= $2)`, target.WarrantyID, now.UTC()); err != nil {
		return false, "", err
	}
	var activeState string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT state FROM supply_account_propagations
		WHERE warranty_id=$1 AND state IN ('updating_hub','verifying')
		  AND lease_until>$2
		LIMIT 1`, target.WarrantyID, now.UTC()).Scan(&activeState)
	if err == nil {
		return false, activeState, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, "", err
	}
	id, err := newSupplyID()
	if err != nil {
		return false, "", err
	}
	var state string
	err = repository.database.pool.QueryRow(ctx, `
		INSERT INTO supply_account_propagations(
			id, identity_id, workspace_external_id, warranty_id, hub_id, organization_id,
			credential_fingerprint, idempotency_key, state, attempt, actor_username,
			lease_until, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'updating_hub',1,$9,$10,$11,$11)
		ON CONFLICT (idempotency_key) DO UPDATE
		SET state='updating_hub', attempt=supply_account_propagations.attempt+1,
		    actor_username=EXCLUDED.actor_username, last_error='', last_http_status=NULL,
		    lease_until=EXCLUDED.lease_until, updated_at=EXCLUDED.updated_at, completed_at=NULL
		WHERE supply_account_propagations.state IN ('retryable','failed','uncertain')
		   OR (supply_account_propagations.state IN ('updating_hub','verifying')
		       AND supply_account_propagations.lease_until <= $11)
		RETURNING state`,
		id, account.IdentityID, account.WorkspaceID, target.WarrantyID, target.HubID, target.OrganizationID,
		fingerprint, idempotencyKey, strings.ToLower(strings.TrimSpace(actor.Username)),
		now.UTC().Add(deliveryWarrantyLease), now.UTC()).Scan(&state)
	if err == nil {
		_, _ = repository.database.pool.Exec(ctx, `
			UPDATE customer_delivery_warranties
			SET state='updating_hub', current_credential_fingerprint=$2,
			    lease_until=$3, updated_at=$4, version=version+1
			WHERE id=$1 AND warranty_expires_at>$4`,
			target.WarrantyID, fingerprint, now.UTC().Add(deliveryWarrantyLease), now.UTC())
		return true, state, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, "", err
	}
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT state FROM supply_account_propagations WHERE idempotency_key=$1`, idempotencyKey).Scan(&state); err != nil {
		return false, "", err
	}
	return false, state, nil
}

func (repository *CustomerRepository) markSupplyAccountPropagationVerifying(ctx context.Context, idempotencyKey, hubAccountID string, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE supply_account_propagations
		SET state='verifying', hub_account_id=$2, lease_until=$3, updated_at=$4
		WHERE idempotency_key=$1 AND state='updating_hub'`,
		idempotencyKey, hubAccountID, now.UTC().Add(deliveryWarrantyLease), now.UTC())
	return err
}

func (repository *CustomerRepository) finishSupplyAccountPropagation(ctx context.Context, idempotencyKey, state, hubAccountID string, status int, message string, now time.Time) error {
	completed := now.UTC()
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE supply_account_propagations
		SET state=$2, hub_account_id=COALESCE(NULLIF($3,''),hub_account_id),
		    last_http_status=NULLIF($4,0), last_error=$5, lease_until=NULL,
		    updated_at=$6, completed_at=$6
		WHERE idempotency_key=$1`,
		idempotencyKey, state, hubAccountID, status, safeManualAccountError(message), completed)
	return err
}

func (repository *CustomerRepository) setSupplyAccountState(ctx context.Context, identityID, state, message string, now time.Time, propagated bool) error {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if state == "healthy" {
		var workspaceID string
		if err := tx.QueryRow(ctx, `
			SELECT lower(btrim(COALESCE(workspace_external_id,'')))
			FROM supply_identities
			WHERE id=$1::uuid`, identityID).Scan(&workspaceID); err != nil {
			return err
		}
		if err := lockWorkspaceSuppressionsTx(ctx, tx, []string{workspaceID}); err != nil {
			return err
		}
	}
	if propagated {
		if _, err := tx.Exec(ctx, `
			UPDATE supply_account_health
			SET state=$2, last_error=$3, last_propagated_at=$4, lease_until=NULL,
			    updated_at=$4, version=version+1
			WHERE identity_id=$1`, identityID, state, safeManualAccountError(message), now.UTC()); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, `
		UPDATE supply_account_health
		SET state=$2, last_error=$3, lease_until=NULL, updated_at=$4, version=version+1
		WHERE identity_id=$1`, identityID, state, safeManualAccountError(message), now.UTC()); err != nil {
		return err
	}
	if state == "healthy" {
		if _, err := tx.Exec(ctx, `
			UPDATE supply_units unit
			SET status='ready', updated_at=$2, version=unit.version+1
			FROM supply_account_health health
			WHERE health.identity_id=$1 AND unit.identity_id=$1
			  AND unit.id=ANY(health.quarantined_unit_ids)
			  AND unit.status='quarantined' AND unit.expires_at>$2`, identityID, now.UTC()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE supply_account_health SET quarantined_unit_ids=ARRAY[]::uuid[], quarantined_at=NULL
			WHERE identity_id=$1`, identityID); err != nil {
			return err
		}
		var fingerprint string
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(current_fingerprint,'')
			FROM supply_identities
			WHERE id=$1::uuid`, identityID).Scan(&fingerprint); err != nil {
			return err
		}
		if _, err := repository.maybeRestoreWorkspaceSuppressionAfterHealthyTx(
			ctx, tx, identityID, fingerprint, now,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func mapPropagationWarrantyState(propagationState string) string {
	if propagationState == "failed" {
		return "manual_review"
	}
	return "retry_wait"
}
