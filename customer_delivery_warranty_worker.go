package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func deliveryWarrantyEnabled() bool {
	return strings.TrimSpace(os.Getenv("CODEXFLOW_DELIVERY_WARRANTY_ENABLED")) == "1"
}

func (repository *CustomerRepository) ProcessDeliveryWarrantyRound(ctx context.Context, now time.Time, client *http.Client, refresher *CodexRefreshClient) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if !deliveryWarrantyEnabled() {
		return 0, nil
	}
	if repository.store == nil {
		return 0, errors.New("delivery warranty worker requires the credential store")
	}
	if client == nil {
		client = &http.Client{Timeout: credentialRepushHTTPClientTO}
	}
	if refresher == nil {
		refresher = NewCodexRefreshClient(client)
	}
	if _, err := repository.syncDeliveryWarranties(ctx, now); err != nil {
		return 0, err
	}
	if expired, deleted, err := repository.expireAndDeleteCPAAuthFiles(ctx, now, client); err != nil {
		return 0, err
	} else if deleted > 0 {
		log.Printf("delivery warranty CPA ttl delete: expired=%d deleted=%d", expired, deleted)
	}
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_delivery_warranty_repairs repair
		SET state='retryable', last_error='repair lease expired', updated_at=$1
		FROM customer_delivery_warranties warranty
		WHERE repair.warranty_id=warranty.id
		  AND repair.state IN ('refreshing','updating_hub','verifying')
		  AND warranty.lease_until IS NOT NULL
		  AND warranty.lease_until <= $1`, now.UTC()); err != nil {
		return 0, err
	}
	batches, err := repository.loadDueDeliveryWarrantyBatches(ctx, now, deliveryWarrantyBatchLimit)
	if err != nil {
		return 0, err
	}
	processed := 0
	var processErrors []error
	for _, batch := range batches {
		adapter, err := NewCustomerHubHTTPAdapter(batch.Config, client)
		if err != nil {
			processErrors = append(processErrors, fmt.Errorf("delivery warranty hub %s: %w", batch.Config.HubID, err))
			continue
		}
		accounts, err := adapter.ListSub2Accounts(ctx)
		if err != nil {
			repository.recordWarrantyHubFailure(ctx, batch, err, now)
			processErrors = append(processErrors, fmt.Errorf("list warranty hub %s accounts: %w", batch.Config.HubID, err))
			continue
		}
		for _, warranty := range batch.Items {
			if err := repository.processDeliveryWarranty(ctx, adapter, accounts, warranty, refresher, now); err != nil {
				processErrors = append(processErrors, fmt.Errorf("delivery warranty %s: %w", warranty.ID, err))
			}
			processed++
		}
	}
	return processed, errors.Join(processErrors...)
}

func (repository *CustomerRepository) processDeliveryWarranty(ctx context.Context, adapter *CustomerHubHTTPAdapter, accounts []CustomerHubAccountHealth, warranty deliveryWarrantyRecord, refresher *CodexRefreshClient, now time.Time) error {
	account, err := matchDeliveryWarrantyAccount(ctx, adapter, accounts, warranty)
	if err != nil {
		state := "retry_wait"
		if errors.Is(err, ErrCustomerHubAccountAmbiguous) {
			state = "manual_review"
		}
		return repository.markDeliveryWarranty(ctx, warranty.ID, state, warranty.HubAccountID, err.Error(), 0, now.Add(deliveryWarrantyPollInterval), now, false)
	}
	accountID := strconv.FormatInt(account.ID, 10)
	if accountSignalsHealthy(account) {
		if err := repository.completeActiveWarrantyRepair(ctx, warranty.ID, accountID, now); err != nil {
			return err
		}
		return repository.markDeliveryWarranty(ctx, warranty.ID, "healthy", accountID, "", http.StatusOK, now.Add(deliveryWarrantyPollInterval), now, true)
	}

	testResult, err := adapter.TestSub2Account(ctx, account.ID)
	if err != nil {
		return repository.markDeliveryWarranty(ctx, warranty.ID, "retry_wait", accountID, err.Error(), 0, now.Add(deliveryWarrantyPollInterval), now, false)
	}
	if testResult.HubUnauthorized {
		_ = repository.markHubManagementUnauthorized(ctx, warranty.HubID, testResult.ErrorMessage, now)
		return repository.markDeliveryWarranty(ctx, warranty.ID, "retry_wait", accountID, "Hub management API returned 401", testResult.HubStatusCode, now.Add(deliveryWarrantyPollInterval), now, false)
	}
	if !testResult.AccountUnauthorized {
		if testResult.OK {
			if err := repository.completeActiveWarrantyRepair(ctx, warranty.ID, accountID, now); err != nil {
				return err
			}
			return repository.markDeliveryWarranty(ctx, warranty.ID, "healthy", accountID, "", testResult.AccountStatusCode, now.Add(deliveryWarrantyPollInterval), now, true)
		}
		return repository.markDeliveryWarranty(ctx, warranty.ID, "retry_wait", accountID, testResult.ErrorMessage, testResult.AccountStatusCode, now.Add(deliveryWarrantyPollInterval), now, false)
	}
	if warranty.RepairCount >= deliveryWarrantyMaxRepairs {
		return repository.markDeliveryWarranty(ctx, warranty.ID, "manual_review", accountID, "automatic repair limit reached", http.StatusUnauthorized, warranty.WarrantyExpiresAt, now, false)
	}
	if err := repository.incrementDeliveryWarrantyUnauthorized(ctx, warranty.ID, accountID, testResult.ErrorMessage, http.StatusUnauthorized, now); err != nil {
		return err
	}
	detail, err := adapter.GetSub2Account(ctx, account.ID)
	if err != nil {
		return repository.markDeliveryWarranty(ctx, warranty.ID, "retry_wait", accountID, err.Error(), 0, now.Add(deliveryWarrantyPollInterval), now, false)
	}
	if normalizedEmail(detail.Email) != normalizedEmail(warranty.Email) || strings.TrimSpace(detail.WorkspaceID) != warranty.WorkspaceID {
		return repository.markDeliveryWarranty(ctx, warranty.ID, "manual_review", accountID, "Hub account email/workspace does not match delivered identity", http.StatusUnauthorized, warranty.WarrantyExpiresAt, now, false)
	}
	leaseToken, err := repository.claimDeliveryWarrantyRepair(ctx, warranty.ID, now)
	if err != nil || leaseToken == "" {
		return err
	}
	markClaimed := func(state, message string, status int, next time.Time, reset bool) error {
		return repository.markDeliveryWarrantyWithLease(
			ctx, warranty.ID, state, accountID, message, status, next, now, reset, leaseToken,
		)
	}
	repair, err := repository.refreshDeliveryWarrantyCredential(ctx, warranty, refresher, now)
	if err != nil {
		state := "retry_wait"
		var invalidGrant *CodexInvalidGrantError
		if errors.As(err, &invalidGrant) || strings.Contains(strings.ToLower(err.Error()), "no refresh_token") || strings.Contains(strings.ToLower(err.Error()), "does not match") {
			state = "manual_review"
		}
		_ = repository.recordFailedWarrantyRefresh(ctx, warranty, repair.SourceFingerprint, err, state, now)
		return markClaimed(state, err.Error(), http.StatusUnauthorized, now.Add(deliveryWarrantyPollInterval), false)
	}
	idempotencyKey, err := repository.beginWarrantyHubUpdate(ctx, warranty, repair, now)
	if err != nil {
		return markClaimed("retry_wait", err.Error(), 0, now.Add(deliveryWarrantyPollInterval), false)
	}
	applyErr := adapter.ApplySub2OAuthCredentials(ctx, account.ID, repair.Account, idempotencyKey)
	if applyErr != nil {
		repairState := "retryable"
		if errors.Is(applyErr, ErrSupplyOperationUncertain) {
			repairState = "uncertain"
		}
		_ = repository.finishWarrantyRepair(ctx, warranty.ID, repair.TargetFingerprint, repairState, accountID, applyErr.Error(), false, leaseToken, now)
		return markClaimed("retry_wait", applyErr.Error(), 0, now.Add(deliveryWarrantyPollInterval), false)
	}
	_ = repository.markWarrantyRepairVerifying(ctx, warranty.ID, repair.TargetFingerprint, accountID, now)
	verify, verifyErr := adapter.TestSub2Account(ctx, account.ID)
	if verifyErr != nil || verify.HubUnauthorized || verify.AccountUnauthorized || !verify.OK {
		message := "credential updated; waiting for Hub verification"
		status := 0
		if verifyErr != nil {
			message = verifyErr.Error()
		} else {
			message = verify.ErrorMessage
			status = verify.AccountStatusCode
			if verify.HubUnauthorized {
				status = verify.HubStatusCode
			}
		}
		_ = repository.finishWarrantyRepair(ctx, warranty.ID, repair.TargetFingerprint, "retryable", accountID, message, false, leaseToken, now)
		return markClaimed("retry_wait", message, status, now.Add(deliveryWarrantyPollInterval), false)
	}
	if err := repository.finishWarrantyRepair(ctx, warranty.ID, repair.TargetFingerprint, "succeeded", accountID, "", true, leaseToken, now); err != nil {
		return err
	}
	return markClaimed("healthy", "", http.StatusOK, now.Add(deliveryWarrantyPollInterval), true)
}

func matchDeliveryWarrantyAccount(ctx context.Context, adapter *CustomerHubHTTPAdapter, accounts []CustomerHubAccountHealth, warranty deliveryWarrantyRecord) (CustomerHubAccountHealth, error) {
	if numericID, err := strconv.ParseInt(strings.TrimSpace(warranty.HubAccountID), 10, 64); err == nil && numericID > 0 {
		for _, account := range accounts {
			if account.ID != numericID {
				continue
			}
			if normalizedEmail(account.Email) != normalizedEmail(warranty.Email) {
				return CustomerHubAccountHealth{}, ErrCustomerHubAccountAmbiguous
			}
			if account.WorkspaceID == "" {
				return adapter.GetSub2Account(ctx, account.ID)
			}
			if account.WorkspaceID != warranty.WorkspaceID {
				return CustomerHubAccountHealth{}, ErrCustomerHubAccountAmbiguous
			}
			return account, nil
		}
	}
	matches := make([]CustomerHubAccountHealth, 0, 1)
	for _, account := range accounts {
		if normalizedEmail(account.Email) != normalizedEmail(warranty.Email) {
			continue
		}
		candidate := account
		if strings.TrimSpace(candidate.WorkspaceID) == "" {
			detail, err := adapter.GetSub2Account(ctx, candidate.ID)
			if err != nil {
				return CustomerHubAccountHealth{}, err
			}
			candidate = detail
		}
		if candidate.WorkspaceID == warranty.WorkspaceID {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return CustomerHubAccountHealth{}, ErrCustomerHubAccountNotFound
	}
	if len(matches) > 1 {
		return CustomerHubAccountHealth{}, ErrCustomerHubAccountAmbiguous
	}
	return matches[0], nil
}

func accountSignalsHealthy(account CustomerHubAccountHealth) bool {
	status := strings.ToLower(strings.TrimSpace(account.Status))
	message := strings.ToLower(strings.TrimSpace(account.ErrorMessage))
	if accountSignalsUnauthorized(account) || status == "error" || message != "" {
		return false
	}
	return account.Schedulable || status == "active" || status == "ready"
}

func accountSignalsUnauthorized(account CustomerHubAccountHealth) bool {
	value := strings.ToLower(strings.TrimSpace(account.Status + " " + account.ErrorMessage))
	return strings.Contains(value, "401") || strings.Contains(value, "unauthorized") || strings.Contains(value, "invalid token") || strings.Contains(value, "authentication failed")
}

func (repository *CustomerRepository) beginWarrantyHubUpdate(ctx context.Context, warranty deliveryWarrantyRecord, repair credentialRepairResult, now time.Time) (string, error) {
	idempotencyKey := "delivery-repair:" + warranty.DeliveryItemID + ":" + repair.TargetFingerprint
	repairID, err := newSupplyID()
	if err != nil {
		return "", err
	}
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO customer_delivery_warranty_repairs(
			id, warranty_id, source_credential_fingerprint, target_credential_fingerprint,
			idempotency_key, state, attempt, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,'updating_hub',1,$6,$6)
		ON CONFLICT (idempotency_key) DO UPDATE
		SET state='updating_hub', attempt=customer_delivery_warranty_repairs.attempt+1,
		    last_error='', updated_at=EXCLUDED.updated_at, completed_at=NULL`,
		repairID, warranty.ID, repair.SourceFingerprint, repair.TargetFingerprint, idempotencyKey, now.UTC()); err != nil {
		return "", fmt.Errorf("record warranty Hub update: %w", err)
	}
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_delivery_warranties
		SET state='updating_hub', current_credential_fingerprint=$2,
		    repair_count=repair_count+1, lease_until=$3,
		    updated_at=$4, version=version+1
		WHERE id=$1`, warranty.ID, repair.TargetFingerprint, now.UTC().Add(deliveryWarrantyLease), now.UTC()); err != nil {
		return "", err
	}
	return idempotencyKey, nil
}

func (repository *CustomerRepository) recordFailedWarrantyRefresh(ctx context.Context, warranty deliveryWarrantyRecord, sourceFingerprint string, refreshErr error, warrantyState string, now time.Time) error {
	if strings.TrimSpace(sourceFingerprint) == "" {
		return nil
	}
	repairID, err := newSupplyID()
	if err != nil {
		return err
	}
	key := "delivery-refresh:" + warranty.DeliveryItemID + ":" + sourceFingerprint
	_, err = repository.database.pool.Exec(ctx, `
		INSERT INTO customer_delivery_warranty_repairs(
			id, warranty_id, source_credential_fingerprint, idempotency_key,
			state, attempt, last_error, created_at, updated_at, completed_at)
		VALUES ($1,$2,$3,$4,'failed',1,$5,$6,$6,$6)
		ON CONFLICT (idempotency_key) DO UPDATE
		SET state='failed', attempt=customer_delivery_warranty_repairs.attempt+1,
		    last_error=EXCLUDED.last_error, updated_at=EXCLUDED.updated_at,
		    completed_at=EXCLUDED.completed_at`,
		repairID, warranty.ID, sourceFingerprint, key, safeWarrantyError(refreshErr.Error()), now.UTC())
	_ = warrantyState
	return err
}

func (repository *CustomerRepository) markWarrantyRepairVerifying(ctx context.Context, warrantyID, fingerprint, externalReference string, now time.Time) error {
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_delivery_warranty_repairs
		SET state='verifying', hub_external_reference=$3, updated_at=$4
		WHERE warranty_id=$1 AND target_credential_fingerprint=$2
		  AND state='updating_hub'`, warrantyID, fingerprint, strings.TrimSpace(externalReference), now.UTC()); err != nil {
		return err
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_delivery_warranties
		SET state='verifying', lease_until=$2, updated_at=$3, version=version+1
		WHERE id=$1`, warrantyID, now.UTC().Add(deliveryWarrantyLease), now.UTC())
	return err
}

func (repository *CustomerRepository) finishWarrantyRepair(ctx context.Context, warrantyID, fingerprint, state, externalReference, message string, succeeded bool, leaseToken string, now time.Time) error {
	var completedAt *time.Time
	if state == "succeeded" || state == "failed" || state == "uncertain" {
		completed := now.UTC()
		completedAt = &completed
	}
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		UPDATE customer_delivery_warranty_repairs repair
		SET state=$3, hub_external_reference=COALESCE(NULLIF($4,''), hub_external_reference),
		    last_error=$5, updated_at=$6, completed_at=$7
		FROM customer_delivery_warranties warranty
		WHERE repair.warranty_id=$1 AND repair.target_credential_fingerprint=$2
		  AND repair.state IN ('refreshing','updating_hub','verifying','retryable','uncertain')
		  AND warranty.id=repair.warranty_id
		  AND warranty.lease_token=$8::uuid`,
		warrantyID, fingerprint, state, strings.TrimSpace(externalReference), safeWarrantyError(message), now.UTC(), completedAt, leaseToken)
	if err != nil {
		return err
	}
	if succeeded && tag.RowsAffected() > 0 {
		var deliveryItemID, hubID string
		err = tx.QueryRow(ctx, `
			UPDATE customer_delivery_warranties
			SET last_repaired_at=$2,
			    current_credential_fingerprint=$3, lease_until=NULL,
			    updated_at=$2, version=version+1
			WHERE id=$1
			  AND lease_token=$4::uuid
			RETURNING delivery_item_id::text, hub_id::text`,
			warrantyID, now.UTC(), fingerprint, leaseToken).Scan(&deliveryItemID, &hubID)
		if err != nil {
			return err
		}
		reauthKey := "credential:" + deliveryItemID + ":" + fingerprint
		repushKey := "repush:" + deliveryItemID + ":" + hubID + ":" + fingerprint
		if err := recordOrderAftercareEvent(ctx, tx, deliveryItemID, hubID, "reauth_succeeded", reauthKey, now); err != nil {
			return err
		}
		if err := recordOrderAftercareEvent(ctx, tx, deliveryItemID, hubID, "repush_succeeded", repushKey, now); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) completeActiveWarrantyRepair(ctx context.Context, warrantyID, externalReference string, now time.Time) error {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var repairID, fingerprint string
	err = tx.QueryRow(ctx, `
		WITH candidate AS (
			SELECT repair.id
			FROM customer_delivery_warranty_repairs repair
			JOIN customer_delivery_warranties warranty ON warranty.id=repair.warranty_id
			WHERE repair.warranty_id=$1
			  AND repair.state IN ('updating_hub','verifying','retryable','uncertain')
			  AND (warranty.lease_token IS NULL OR warranty.lease_until <= $3)
			ORDER BY repair.updated_at DESC, repair.id DESC
			LIMIT 1
			FOR UPDATE OF repair
		)
		UPDATE customer_delivery_warranty_repairs repair
		SET state='succeeded', hub_external_reference=COALESCE(NULLIF($2,''), hub_external_reference),
		    last_error='', updated_at=$3, completed_at=$3
		WHERE repair.id=(SELECT id FROM candidate)
		RETURNING repair.id::text, COALESCE(repair.target_credential_fingerprint, '')`,
		warrantyID, externalReference, now.UTC()).Scan(&repairID, &fingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	var deliveryItemID, hubID string
	err = tx.QueryRow(ctx, `
		UPDATE customer_delivery_warranties
		SET last_repaired_at=$2,
		    lease_until=NULL, updated_at=$2, version=version+1
		WHERE id=$1
		  AND (lease_token IS NULL OR lease_until <= $2)
		RETURNING delivery_item_id::text, hub_id::text`,
		warrantyID, now.UTC()).Scan(&deliveryItemID, &hubID)
	if err != nil {
		return err
	}
	reauthKey := "warranty-repair:" + repairID
	repushKey := reauthKey
	if fingerprint != "" {
		reauthKey = "credential:" + deliveryItemID + ":" + fingerprint
		repushKey = "repush:" + deliveryItemID + ":" + hubID + ":" + fingerprint
	}
	if err := recordOrderAftercareEvent(ctx, tx, deliveryItemID, hubID, "reauth_succeeded", reauthKey, now); err != nil {
		return err
	}
	if err := recordOrderAftercareEvent(ctx, tx, deliveryItemID, hubID, "repush_succeeded", repushKey, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) recordWarrantyHubFailure(ctx context.Context, batch deliveryWarrantyHubBatch, failure error, now time.Time) {
	var management *CustomerHubManagementError
	unauthorized := errors.As(failure, &management) && management.Unauthorized()
	for _, warranty := range batch.Items {
		_ = repository.markDeliveryWarranty(ctx, warranty.ID, "retry_wait", warranty.HubAccountID, failure.Error(), 0, now.Add(deliveryWarrantyPollInterval), now, false)
	}
	if unauthorized {
		_ = repository.markHubManagementUnauthorized(ctx, batch.Config.InternalID, failure.Error(), now)
	}
}

func (repository *CustomerRepository) markHubManagementUnauthorized(ctx context.Context, hubID, message string, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET last_validated_at=$2, last_validation_status='invalid',
		    last_validation_note=$3, updated_at=$2
		WHERE id=$1`, hubID, now.UTC(), safeWarrantyError(message))
	return err
}

func (s *Server) runDeliveryWarrantyWorker() {
	if s == nil || s.customers == nil || !deliveryWarrantyEnabled() {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(s.workerContext, defaultCredentialRepushRoundTO)
		defer cancel()
		processed, err := s.customers.ProcessDeliveryWarrantyRound(ctx, time.Now().UTC(), nil, nil)
		if err != nil {
			log.Printf("delivery warranty worker: %v", err)
			return
		}
		if processed > 0 {
			log.Printf("delivery warranty worker checked=%d", processed)
		}
	}

	run()
	ticker := time.NewTicker(deliveryWarrantyPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.workerContext.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
