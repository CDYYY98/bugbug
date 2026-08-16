package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	retail401PollInterval     = time.Minute
	retail401Lease            = 90 * time.Second
	retail401ClaimLimit       = 80
	retail401WorkerCount      = 6
	retail401UnauthorizedNeed = 2
	retail401MaxRepairs       = deliveryWarrantyMaxRepairs
	retail401HealthyDelay     = 7 * time.Minute
	retail401RateLimitDelay   = 15 * time.Minute
	retail401RateLimitCap     = 30 * time.Minute
	retail401TransientDelay   = 2 * time.Minute
	retail401RefreshWindow    = 30 * time.Second
	retail401ProbeTimeout     = 20 * time.Second
	retail401IdentityBudget   = 40 * time.Second
	retail401RoundTimeout     = 90 * time.Second
)

var (
	ErrRetail401RecoveryDisabled = errors.New("retail 401 recovery is disabled")
	ErrRetail401RepairInProgress = errors.New("retail 401 repair is already in progress")
	ErrRetail401OrderExpired     = errors.New("retail 401 recovery order entitlement expired")
	ErrRetail401ProbeStale       = errors.New("retail 401 probe lease was superseded")
)

type retail401ProbeRecord struct {
	IdentityID  string
	Email       string
	WorkspaceID string
	SecretRef   string
	Fingerprint string
	State       string
	Consecutive int
	RepairCount int
	Version     int64
	LeaseToken  string
	LastError   string
	LastHTTP    int
	NextProbeAt time.Time
}

type retail401DeliveryItem struct {
	DeliveryItemID string
	PickupOrderID  string
	PublicOrderID  string
}

type retail401ProbeClass string

const (
	retail401ClassHealthy       retail401ProbeClass = "healthy"
	retail401ClassUnauthorized  retail401ProbeClass = "unauthorized"
	retail401ClassRateLimited   retail401ProbeClass = "rate_limited"
	retail401ClassTransient     retail401ProbeClass = "transient"
	retail401ClassWorkspaceDead retail401ProbeClass = "workspace_dead"
)

type retail401ProbeDecision struct {
	NextState     string
	Consecutive   int
	NextProbeAt   time.Time
	ShouldRefresh bool
	ManualReview  bool
	ResetLease    bool
}

func retail401RecoveryEnabled() bool {
	return strings.TrimSpace(os.Getenv("CODEXFLOW_RETAIL_401_RECOVERY")) == "1"
}

func retail401ChatGPTBaseURL() string {
	baseURL := strings.TrimSpace(os.Getenv("CODEXFLOW_CHATGPT_BASE_URL"))
	if baseURL == "" {
		return "https://chatgpt.com"
	}
	return baseURL
}

func retail401RefreshFailureIsManual(err error) bool {
	if err == nil {
		return false
	}
	var invalidGrant *CodexInvalidGrantError
	if errors.As(err, &invalidGrant) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "no refresh_token") || strings.Contains(lower, "does not match")
}

func classifyRetail401Probe(result centralAccountProbeResult) retail401ProbeClass {
	if result.Healthy {
		return retail401ClassHealthy
	}
	switch result.StatusCode {
	case http.StatusUnauthorized:
		return retail401ClassUnauthorized
	case http.StatusTooManyRequests:
		return retail401ClassRateLimited
	case http.StatusPaymentRequired:
		return retail401ClassWorkspaceDead
	default:
		return retail401ClassTransient
	}
}

func decideRetail401Probe(state string, consecutive, repairCount int, class retail401ProbeClass, now time.Time) retail401ProbeDecision {
	state = strings.TrimSpace(state)
	if state == "manual_review" {
		return retail401ProbeDecision{NextState: "manual_review", Consecutive: consecutive, NextProbeAt: now.Add(retail401HealthyDelay)}
	}
	switch class {
	case retail401ClassHealthy:
		return retail401ProbeDecision{
			NextState: "healthy", Consecutive: 0, NextProbeAt: now.Add(retail401HealthyDelay), ResetLease: true,
		}
	case retail401ClassWorkspaceDead:
		return retail401ProbeDecision{
			NextState: "idle", Consecutive: 0, NextProbeAt: now.Add(retail401HealthyDelay), ResetLease: true,
		}
	case retail401ClassRateLimited:
		return retail401ProbeDecision{
			NextState: retail401BackoffState(state), Consecutive: consecutive, NextProbeAt: now.Add(retail401RateLimitDelay), ResetLease: true,
		}
	case retail401ClassTransient:
		return retail401ProbeDecision{
			NextState: retail401BackoffState(state), Consecutive: consecutive, NextProbeAt: now.Add(retail401TransientDelay), ResetLease: true,
		}
	case retail401ClassUnauthorized:
		nextConsecutive := consecutive + 1
		if nextConsecutive > retail401UnauthorizedNeed {
			nextConsecutive = retail401UnauthorizedNeed
		}
		if nextConsecutive < retail401UnauthorizedNeed {
			return retail401ProbeDecision{
				NextState: "suspected_401", Consecutive: nextConsecutive, NextProbeAt: now, ResetLease: true,
			}
		}
		if repairCount >= retail401MaxRepairs {
			return retail401ProbeDecision{
				NextState: "manual_review", Consecutive: nextConsecutive, NextProbeAt: now.Add(retail401HealthyDelay),
				ManualReview: true, ResetLease: true,
			}
		}
		return retail401ProbeDecision{
			NextState: "repairing", Consecutive: nextConsecutive, NextProbeAt: now,
			ShouldRefresh: true,
		}
	default:
		return retail401ProbeDecision{
			NextState: retail401BackoffState(state), Consecutive: consecutive, NextProbeAt: now.Add(retail401TransientDelay), ResetLease: true,
		}
	}
}

func retail401BackoffState(state string) string {
	if state == "repairing" {
		return "suspected_401"
	}
	return state
}

func retail401RateLimitWait(retryAfter time.Duration) time.Duration {
	if retryAfter <= 0 {
		return retail401RateLimitDelay
	}
	if retryAfter > retail401RateLimitCap {
		return retail401RateLimitCap
	}
	return retryAfter
}

func applyRetail401ProbeBackoff(decision *retail401ProbeDecision, class retail401ProbeClass, retryAfter time.Duration, now time.Time) {
	if decision == nil || class != retail401ClassRateLimited {
		return
	}
	decision.NextProbeAt = now.Add(retail401RateLimitWait(retryAfter))
}

func retail401IdentityImportExistsSQL() string {
	return `
		SELECT 1
		FROM supply_delivery_items other
		JOIN supply_units other_unit ON other_unit.id = other.supply_unit_id
		JOIN supply_adapter_operations operation
		  ON operation.delivery_item_id = other.id
		 AND operation.operation = 'import'
		 AND operation.state = 'succeeded'
		WHERE COALESCE(other.identity_id_snapshot, other_unit.identity_id) = identity.id`
}

func (repository *CustomerRepository) ProcessRetail401Round(ctx context.Context, now time.Time, client *http.Client, refresher *CodexRefreshClient) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if !retail401RecoveryEnabled() {
		return 0, nil
	}
	if repository.store == nil {
		return 0, errors.New("retail 401 recovery worker requires the credential store")
	}
	if client == nil {
		client = &http.Client{Timeout: retail401ProbeTimeout}
	}
	if refresher == nil {
		refresher = NewCodexRefreshClient(client)
	}
	if _, err := repository.syncRetail401Probes(ctx, now); err != nil {
		return 0, err
	}
	claimed, err := repository.claimDueRetail401Probes(ctx, now, retail401ClaimLimit)
	if err != nil {
		return 0, err
	}
	if len(claimed) == 0 {
		return 0, nil
	}
	workers := retail401WorkerCount
	if len(claimed) < workers {
		workers = len(claimed)
	}
	jobs := make(chan retail401ProbeRecord)
	var wait sync.WaitGroup
	var errorMu sync.Mutex
	var processErrors []error
	for range workers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for probe := range jobs {
				if err := repository.processRetail401Identity(ctx, probe, client, refresher, now, false); err != nil {
					errorMu.Lock()
					processErrors = append(processErrors, fmt.Errorf("retail 401 identity %s: %w", probe.IdentityID, err))
					errorMu.Unlock()
				}
			}
		}()
	}
	for _, probe := range claimed {
		jobs <- probe
	}
	close(jobs)
	wait.Wait()
	return len(claimed), errors.Join(processErrors...)
}

func (repository *CustomerRepository) syncRetail401Probes(ctx context.Context, now time.Time) (int, error) {
	tag, err := repository.database.pool.Exec(ctx, `
		INSERT INTO customer_retail_401_probes(
			identity_id, state, consecutive_unauthorized, repair_count,
			next_probe_at, last_error, created_at, updated_at, version)
		SELECT DISTINCT identity.id, 'idle', 0, 0, $1::timestamptz, '', $1::timestamptz, $1::timestamptz, 1
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id = item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = COALESCE(item.identity_id_snapshot, unit.identity_id)
		WHERE item.state = 'delivered'
		  AND COALESCE(item.expires_at_snapshot, unit.expires_at) > $1::timestamptz
		  AND identity.canonical_email_normalized IS NOT NULL
		  AND BTRIM(identity.canonical_email_normalized) <> ''
		  AND identity.workspace_external_id IS NOT NULL
		  AND BTRIM(identity.workspace_external_id) <> ''
		  AND NOT EXISTS (`+retail401IdentityImportExistsSQL()+`)
		  AND NOT EXISTS (
		      SELECT 1 FROM chatgpt_workspace_kill killed
		      WHERE killed.workspace_id = lower(identity.workspace_external_id)
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM hub_workspace_kill killed
		      WHERE killed.workspace_id = lower(identity.workspace_external_id)
		        AND killed.state = 'killed'
		  )
		ON CONFLICT (identity_id) DO NOTHING`, now.UTC())
	if err != nil {
		return 0, fmt.Errorf("sync retail 401 probes: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func (repository *CustomerRepository) claimDueRetail401Probes(ctx context.Context, now time.Time, limit int) ([]retail401ProbeRecord, error) {
	if limit < 1 || limit > 100 {
		limit = retail401ClaimLimit
	}
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT probe.identity_id::text
		FROM customer_retail_401_probes probe
		JOIN supply_identities identity ON identity.id = probe.identity_id
		WHERE probe.next_probe_at <= $1::timestamptz
		  AND probe.state <> 'manual_review'
		  AND (probe.lease_until IS NULL OR probe.lease_until <= $1::timestamptz)
		  AND EXISTS (
		      SELECT 1
		      FROM supply_delivery_items item
		      JOIN supply_units unit ON unit.id = item.supply_unit_id
		      WHERE COALESCE(item.identity_id_snapshot, unit.identity_id) = probe.identity_id
		        AND item.state = 'delivered'
		        AND COALESCE(item.expires_at_snapshot, unit.expires_at) > $1::timestamptz
		  )
		  AND NOT EXISTS (`+retail401IdentityImportExistsSQL()+`)
		  AND NOT EXISTS (
		      SELECT 1 FROM chatgpt_workspace_kill killed
		      WHERE killed.workspace_id = lower(identity.workspace_external_id)
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM hub_workspace_kill killed
		      WHERE killed.workspace_id = lower(identity.workspace_external_id)
		        AND killed.state = 'killed'
		  )
		ORDER BY probe.next_probe_at, probe.identity_id
		LIMIT $2
		FOR UPDATE OF probe SKIP LOCKED`, now.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("list due retail 401 probes: %w", err)
	}
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	claimed := make([]retail401ProbeRecord, 0, len(ids))
	for _, id := range ids {
		probe, ok, err := repository.claimRetail401ProbeTx(ctx, tx, id, now, false)
		if err != nil {
			return nil, err
		}
		if ok {
			claimed = append(claimed, probe)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return claimed, nil
}

func (repository *CustomerRepository) claimRetail401ProbeTx(ctx context.Context, tx pgx.Tx, identityID string, now time.Time, ignoreDue bool) (retail401ProbeRecord, bool, error) {
	leaseToken, err := newSupplyID()
	if err != nil {
		return retail401ProbeRecord{}, false, err
	}
	dueSQL := "AND (probe.next_probe_at <= $2 OR $4::boolean)"
	var probe retail401ProbeRecord
	err = tx.QueryRow(ctx, `
		UPDATE customer_retail_401_probes probe
		SET lease_token=$3::uuid,
		    lease_until=$2::timestamptz + $5::interval,
		    updated_at=$2::timestamptz,
		    version=probe.version+1
		FROM supply_identities identity
		JOIN LATERAL (
			SELECT credential.secret_ref, credential.fingerprint
			FROM supply_credential_revisions credential
			WHERE credential.identity_id = identity.id
			  AND credential.kind = 'session'
			  AND credential.revoked_at IS NULL
			ORDER BY credential.observed_at DESC, credential.created_at DESC
			LIMIT 1
		) revision ON TRUE
		WHERE probe.identity_id=$1::uuid
		  AND identity.id = probe.identity_id
		  AND probe.state <> 'manual_review'
		  AND (probe.lease_until IS NULL OR probe.lease_until <= $2::timestamptz)
		  AND NOT EXISTS (`+retail401IdentityImportExistsSQL()+`)
		  `+dueSQL+`
		RETURNING probe.identity_id::text, identity.canonical_email_normalized,
		          identity.workspace_external_id, revision.secret_ref, revision.fingerprint,
		          probe.state, probe.consecutive_unauthorized, probe.repair_count,
		          probe.version, probe.lease_token::text, probe.last_error,
		          COALESCE(probe.last_http_status, 0), probe.next_probe_at`,
		identityID, now.UTC(), leaseToken, ignoreDue, retail401Lease,
	).Scan(
		&probe.IdentityID, &probe.Email, &probe.WorkspaceID, &probe.SecretRef, &probe.Fingerprint,
		&probe.State, &probe.Consecutive, &probe.RepairCount, &probe.Version, &probe.LeaseToken,
		&probe.LastError, &probe.LastHTTP, &probe.NextProbeAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return retail401ProbeRecord{}, false, nil
	}
	if err != nil {
		return retail401ProbeRecord{}, false, fmt.Errorf("claim retail 401 probe: %w", err)
	}
	return probe, true, nil
}

func (repository *CustomerRepository) processRetail401Identity(ctx context.Context, probe retail401ProbeRecord, client *http.Client, refresher *CodexRefreshClient, now time.Time, doubleProbe bool) error {
	if probe.State == "manual_review" {
		return nil
	}
	if err := repository.healRetail401Recoveries(ctx, probe, now); err != nil {
		return err
	}
	if !retail401HasTimeBudget(ctx, retail401ProbeTimeout+2*time.Second) {
		return repository.markRetail401Probe(ctx, probe, probe.State, probe.Consecutive, probe.RepairCount, now, probe.LastHTTP, "round budget exhausted", now, true)
	}
	identityCtx, cancel := context.WithTimeout(ctx, retail401IdentityBudget)
	defer cancel()
	class, status, message, retryAfter, err := repository.probeRetail401Identity(identityCtx, probe, client)
	if err != nil {
		return repository.finishRetail401Probe(ctx, probe, decideRetail401Probe(probe.State, probe.Consecutive, probe.RepairCount, retail401ClassTransient, now), 0, safeManualAccountError(err.Error()), now)
	}
	decision := decideRetail401Probe(probe.State, probe.Consecutive, probe.RepairCount, class, now)
	applyRetail401ProbeBackoff(&decision, class, retryAfter, now)
	if doubleProbe && class == retail401ClassUnauthorized && !decision.ShouldRefresh && decision.NextState == "suspected_401" {
		class, status, message, retryAfter, err = repository.probeRetail401Identity(identityCtx, probe, client)
		if err != nil {
			return repository.finishRetail401Probe(ctx, probe, decideRetail401Probe("suspected_401", 1, probe.RepairCount, retail401ClassTransient, now), 0, safeManualAccountError(err.Error()), now)
		}
		decision = decideRetail401Probe("suspected_401", 1, probe.RepairCount, class, now)
		applyRetail401ProbeBackoff(&decision, class, retryAfter, now)
	}
	if !decision.ShouldRefresh {
		if decision.ManualReview {
			if err := repository.recordRetail401Detected(ctx, probe.IdentityID, probe.Fingerprint, now); err != nil {
				return err
			}
			if err := repository.markRetail401RecoveriesManualReview(ctx, probe.IdentityID, message, now); err != nil {
				return err
			}
		}
		return repository.finishRetail401Probe(ctx, probe, decision, status, message, now)
	}
	if err := repository.finishRetail401Probe(ctx, probe, decision, status, message, now); err != nil {
		return err
	}
	probe.State = decision.NextState
	probe.Consecutive = decision.Consecutive
	probe.Version++
	return repository.repairRetail401Identity(ctx, probe, refresher, now)
}

func (repository *CustomerRepository) probeRetail401Identity(ctx context.Context, probe retail401ProbeRecord, client *http.Client) (retail401ProbeClass, int, string, time.Duration, error) {
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{probe.SecretRef})
	if err != nil || len(secrets) != 1 {
		if err == nil {
			err = errors.New("stored account credential could not be loaded")
		}
		return retail401ClassTransient, 0, safeWarrantyError(err.Error()), 0, err
	}
	accessToken, err := sub2AccountCredentialString(secrets[0].Account, "access_token")
	if err != nil || strings.TrimSpace(accessToken) == "" {
		return retail401ClassTransient, 0, "stored account has no valid access_token", 0, err
	}
	result := probeCentralSupplyUsage(ctx, client, retail401ChatGPTBaseURL(), probe.WorkspaceID, accessToken)
	applyCentralUsageProbeWorkspaceLatch(result, probe.WorkspaceID)
	return classifyRetail401Probe(result), result.StatusCode, safeManualAccountError(result.Message), result.RetryAfter, nil
}

func (repository *CustomerRepository) finishRetail401Probe(ctx context.Context, probe retail401ProbeRecord, decision retail401ProbeDecision, status int, message string, now time.Time) error {
	clearLease := ""
	if decision.ResetLease || !decision.ShouldRefresh {
		clearLease = `
		    lease_until=NULL,
		    lease_token=NULL,`
	}
	tag, err := repository.database.pool.Exec(ctx, fmt.Sprintf(`
		UPDATE customer_retail_401_probes
		SET state=$2,
		    consecutive_unauthorized=$3,
		    next_probe_at=$4,
		    last_http_status=NULLIF($5,0),
		    last_error=$6,
		    %s
		    updated_at=$7,
		    version=version+1
		WHERE identity_id=$1::uuid
		  AND lease_token=$8::uuid
		  AND version=$9`, clearLease),
		probe.IdentityID, decision.NextState, decision.Consecutive, decision.NextProbeAt.UTC(),
		status, safeManualAccountError(message), now.UTC(), probe.LeaseToken, probe.Version,
	)
	if err != nil {
		return fmt.Errorf("finish retail 401 probe: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrRetail401ProbeStale
	}
	if decision.ShouldRefresh {
		return nil
	}
	return nil
}

func (repository *CustomerRepository) recordRetail401Detected(ctx context.Context, identityID, fingerprint string, now time.Time) error {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	items, err := listRetail401DeliveryItemsTx(ctx, tx, identityID, "", now)
	if err != nil {
		return err
	}
	for _, item := range items {
		if err := upsertCredentialRecoveryForDeliveryItemTx(ctx, tx, item.DeliveryItemID, fingerprint, now); err != nil && !errors.Is(err, ErrCustomerRecoverySuperseded) {
			return err
		}
		if err := recordOrderAftercareEvent(ctx, tx, item.DeliveryItemID, "", "401_detected", "retail401:"+item.DeliveryItemID, now); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func retail401HasTimeBudget(ctx context.Context, need time.Duration) bool {
	if ctx == nil || need <= 0 {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(deadline) >= need
}

func (repository *CustomerRepository) retail401IdentityImported(ctx context.Context, identityID string) (bool, error) {
	var imported bool
	err := repository.database.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM supply_identities identity
			WHERE identity.id=$1::uuid
			  AND EXISTS (`+retail401IdentityImportExistsSQL()+`)
		)`, strings.TrimSpace(identityID)).Scan(&imported)
	return imported, err
}

func (repository *CustomerRepository) repairRetail401Identity(ctx context.Context, probe retail401ProbeRecord, refresher *CodexRefreshClient, now time.Time) error {
	imported, err := repository.retail401IdentityImported(ctx, probe.IdentityID)
	if err != nil {
		return err
	}
	if imported {
		return repository.markRetail401Probe(ctx, probe, "healthy", 0, probe.RepairCount, now.Add(retail401HealthyDelay), 0, "identity has succeeded hub import", now, true)
	}
	if !retail401HasTimeBudget(ctx, DefaultCodexRefreshTimeout) {
		return repository.markRetail401Probe(ctx, probe, "suspected_401", probe.Consecutive, probe.RepairCount, now, 401, "refresh budget exhausted", now, true)
	}
	if err := repository.recordRetail401Detected(ctx, probe.IdentityID, probe.Fingerprint, now); err != nil {
		return err
	}
	result, err := repository.refreshIdentitySessionCredential(ctx, probe.IdentityID, probe.Email, probe.WorkspaceID, refresher, now, "", "")
	if err != nil {
		if retail401RefreshFailureIsManual(err) {
			_ = repository.markRetail401RecoveriesManualReview(ctx, probe.IdentityID, err.Error(), now)
			return repository.markRetail401Probe(ctx, probe, "manual_review", probe.Consecutive, probe.RepairCount, now.Add(retail401HealthyDelay), 401, err.Error(), now, true)
		}
		return repository.markRetail401Probe(ctx, probe, "suspected_401", probe.Consecutive, probe.RepairCount, now.Add(retail401TransientDelay), 401, err.Error(), now, true)
	}
	// Credential rotation is already durable. Mark healthy even if recoveries
	// still need a later heal so a crash cannot refresh again.
	finalizeErr := repository.finalizeRetail401Repair(ctx, probe.IdentityID, result, now)
	message := ""
	if finalizeErr != nil {
		message = safeManualAccountError(finalizeErr.Error())
	}
	if err := repository.markRetail401Probe(ctx, probe, "healthy", 0, probe.RepairCount+1, now.Add(retail401HealthyDelay), http.StatusOK, message, now, true); err != nil {
		return errors.Join(finalizeErr, err)
	}
	return nil
}

func (repository *CustomerRepository) healRetail401Recoveries(ctx context.Context, probe retail401ProbeRecord, now time.Time) error {
	var sourceFingerprint, targetRevisionID, targetFingerprint string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT recovery.source_credential_fingerprint,
		       COALESCE(active.id::text,''), COALESCE(active.fingerprint,'')
		FROM customer_delivery_recoveries recovery
		JOIN LATERAL (
			SELECT revision.id, revision.fingerprint
			FROM supply_credential_revisions revision
			WHERE revision.identity_id = recovery.identity_id
			  AND revision.kind = 'session'
			  AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC, revision.created_at DESC
			LIMIT 1
		) active ON TRUE
		WHERE recovery.identity_id=$1::uuid
		  AND recovery.state='repairing'
		  AND recovery.recovery_expires_at>$2::timestamptz
		  AND lower(active.fingerprint) <> lower(recovery.source_credential_fingerprint)
		ORDER BY recovery.detected_at DESC
		LIMIT 1`, probe.IdentityID, now.UTC()).Scan(&sourceFingerprint, &targetRevisionID, &targetFingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if targetRevisionID == "" || targetFingerprint == "" {
		return nil
	}
	return repository.finalizeRetail401Repair(ctx, probe.IdentityID, credentialRepairResult{
		SourceFingerprint: sourceFingerprint,
		TargetRevisionID:  targetRevisionID,
		TargetFingerprint: targetFingerprint,
	}, now)
}

func (repository *CustomerRepository) finalizeRetail401Repair(ctx context.Context, identityID string, result credentialRepairResult, now time.Time) error {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := attachCredentialRecoveryTargetsForIdentityTx(
		ctx, tx, identityID, result.SourceFingerprint, result.TargetRevisionID, result.TargetFingerprint, now,
	); err != nil {
		return err
	}
	if err := verifyCredentialRecoveriesForIdentityTx(ctx, tx, identityID, result.TargetFingerprint, now); err != nil {
		return err
	}
	items, err := listRetail401DeliveryItemsTx(ctx, tx, identityID, "", now)
	if err != nil {
		return err
	}
	for _, item := range items {
		if err := recordOrderAftercareEvent(
			ctx, tx, item.DeliveryItemID, "", "reauth_succeeded",
			"credential:"+item.DeliveryItemID+":"+result.TargetFingerprint, now,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) markRetail401Probe(ctx context.Context, probe retail401ProbeRecord, state string, consecutive, repairCount int, next time.Time, status int, message string, now time.Time, clearLease bool) error {
	leaseSQL := ""
	if clearLease {
		leaseSQL = `lease_until=NULL, lease_token=NULL,`
	}
	tag, err := repository.database.pool.Exec(ctx, fmt.Sprintf(`
		UPDATE customer_retail_401_probes
		SET state=$2,
		    consecutive_unauthorized=$3,
		    repair_count=$4,
		    next_probe_at=$5,
		    last_http_status=NULLIF($6,0),
		    last_error=$7,
		    %s
		    updated_at=$8,
		    version=version+1
		WHERE identity_id=$1::uuid
		  AND version=$10
		  AND (NULLIF($9,'') IS NULL OR lease_token=$9::uuid)`, leaseSQL),
		probe.IdentityID, state, consecutive, repairCount, next.UTC(), status, safeManualAccountError(message), now.UTC(), strings.TrimSpace(probe.LeaseToken), probe.Version,
	)
	if err != nil {
		return err
	}
	if strings.TrimSpace(probe.LeaseToken) != "" && tag.RowsAffected() != 1 {
		return ErrRetail401ProbeStale
	}
	return nil
}

func (repository *CustomerRepository) markRetail401RecoveriesManualReview(ctx context.Context, identityID, message string, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_delivery_recoveries
		SET state='manual_review',
		    last_error=$3,
		    updated_at=$2,
		    version=version+1
		WHERE identity_id=$1::uuid
		  AND state IN ('repairing','claimable')`, identityID, now.UTC(), safeManualAccountError(message))
	return err
}

func listRetail401DeliveryItemsTx(ctx context.Context, tx pgx.Tx, identityID, pickupOrderID string, now time.Time) ([]retail401DeliveryItem, error) {
	rows, err := tx.Query(ctx, `
		SELECT item.id::text, pickup.id::text, pickup.public_id
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id = item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		WHERE COALESCE(item.identity_id_snapshot, unit.identity_id)=$1::uuid
		  AND item.state='delivered'
		  AND COALESCE(item.expires_at_snapshot, unit.expires_at)>$2::timestamptz
		  AND (NULLIF($3,'') IS NULL OR pickup.id=$3::uuid)
		  AND NOT EXISTS (
		      SELECT 1 FROM supply_adapter_operations operation
		      WHERE operation.delivery_item_id = item.id
		        AND operation.operation = 'import'
		        AND operation.state = 'succeeded'
		  )
		ORDER BY item.id`, identityID, now.UTC(), strings.TrimSpace(pickupOrderID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]retail401DeliveryItem, 0)
	for rows.Next() {
		var item retail401DeliveryItem
		if err := rows.Scan(&item.DeliveryItemID, &item.PickupOrderID, &item.PublicOrderID); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (repository *CustomerRepository) RefreshPickupOrderAftercare(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time, client *http.Client, refresher *CodexRefreshClient) (CustomerPickupOrder, error) {
	if !retail401RecoveryEnabled() {
		return CustomerPickupOrder{}, ErrRetail401RecoveryDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil || repository.store == nil {
		return CustomerPickupOrder{}, errors.New("customer repository is not initialized")
	}
	order, err := repository.PickupOrder(ctx, principal, publicID)
	if err != nil {
		return CustomerPickupOrder{}, err
	}
	if client == nil {
		client = &http.Client{Timeout: retail401ProbeTimeout}
	}
	if refresher == nil {
		refresher = NewCodexRefreshClient(client)
	}
	identities, expiredOnly, err := repository.listRetail401IdentitiesForOrder(ctx, principal.OrganizationID, publicID, now)
	if err != nil {
		return CustomerPickupOrder{}, err
	}
	if len(identities) == 0 {
		if expiredOnly {
			return CustomerPickupOrder{}, ErrRetail401OrderExpired
		}
		return order, nil
	}
	for _, identityID := range identities {
		probe, ok, err := repository.claimRetail401IdentityForRefresh(ctx, identityID, now)
		if err != nil {
			return CustomerPickupOrder{}, err
		}
		if !ok {
			var state string
			var leaseUntil time.Time
			lookupErr := repository.database.pool.QueryRow(ctx, `
				SELECT state, COALESCE(lease_until, to_timestamp(0))
				FROM customer_retail_401_probes WHERE identity_id=$1::uuid`, identityID).Scan(&state, &leaseUntil)
			if lookupErr != nil && !errors.Is(lookupErr, pgx.ErrNoRows) {
				return CustomerPickupOrder{}, lookupErr
			}
			if state == "repairing" && leaseUntil.After(now.UTC()) {
				return CustomerPickupOrder{}, ErrRetail401RepairInProgress
			}
			continue
		}
		if err := repository.processRetail401Identity(ctx, probe, client, refresher, now, true); err != nil && !errors.Is(err, ErrRetail401ProbeStale) {
			return CustomerPickupOrder{}, err
		}
	}
	return repository.PickupOrder(ctx, principal, publicID)
}

func (repository *CustomerRepository) claimRetail401IdentityForRefresh(ctx context.Context, identityID string, now time.Time) (retail401ProbeRecord, bool, error) {
	if _, err := repository.syncRetail401Probes(ctx, now); err != nil {
		return retail401ProbeRecord{}, false, err
	}
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return retail401ProbeRecord{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	probe, ok, err := repository.claimRetail401ProbeTx(ctx, tx, identityID, now, true)
	if err != nil || !ok {
		return probe, ok, err
	}
	if err := tx.Commit(ctx); err != nil {
		return retail401ProbeRecord{}, false, err
	}
	return probe, true, nil
}

func (repository *CustomerRepository) listRetail401IdentitiesForOrder(ctx context.Context, organizationID, publicID string, now time.Time) ([]string, bool, error) {
	rows, err := repository.database.pool.Query(ctx, `
		SELECT identity.id::text,
		       COALESCE(item.expires_at_snapshot, unit.expires_at) > $3::timestamptz AS live,
		       EXISTS (`+retail401IdentityImportExistsSQL()+`) AS imported
		FROM customer_pickup_orders pickup
		JOIN supply_delivery_batches batch ON batch.commerce_order_id = pickup.id
		JOIN supply_delivery_items item ON item.batch_id = batch.id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = COALESCE(item.identity_id_snapshot, unit.identity_id)
		WHERE pickup.public_id = $1
		  AND pickup.organization_id = $2::uuid
		  AND item.state = 'delivered'
		  AND NOT EXISTS (
		      SELECT 1 FROM chatgpt_workspace_kill killed
		      WHERE killed.workspace_id = lower(identity.workspace_external_id)
		  )
		  AND NOT EXISTS (
		      SELECT 1 FROM hub_workspace_kill killed
		      WHERE killed.workspace_id = lower(identity.workspace_external_id)
		        AND killed.state = 'killed'
		  )`, publicID, organizationID, now.UTC())
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	seen := map[string]struct{}{}
	ids := make([]string, 0)
	hasExpiredRetail := false
	hasLiveRetail := false
	for rows.Next() {
		var identityID string
		var live, imported bool
		if err := rows.Scan(&identityID, &live, &imported); err != nil {
			return nil, false, err
		}
		if imported {
			continue
		}
		if !live {
			hasExpiredRetail = true
			continue
		}
		hasLiveRetail = true
		if _, exists := seen[identityID]; exists {
			continue
		}
		seen[identityID] = struct{}{}
		ids = append(ids, identityID)
	}
	return ids, hasExpiredRetail && !hasLiveRetail, rows.Err()
}

func (limiter *customerAPILimiter) allowRetail401Refresh(organizationID string, now time.Time) (bool, time.Duration) {
	return limiter.allowLimit("retail401:"+strings.TrimSpace(organizationID), now, retail401RefreshWindow, 1)
}
