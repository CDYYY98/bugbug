package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	sub2ProxyFailoverFailureThreshold = 3
	// Failed proxy probes are cached by the Hub adapter for two minutes. Keep
	// the observation gap at least that long so three observations cannot be
	// synthesized from one cached response.
	sub2ProxyFailoverObservationGap = sub2ProxyHealthFailureTTL
	sub2ProxyFailoverLease          = 2 * time.Minute
	sub2ProxyFailoverBatchLimit     = 50
	sub2ProxyFailoverWorkerLimit    = 8
)

type sub2ProxyFailoverJob struct {
	ID              string
	OrganizationID  string
	HubInternalID   string
	HubPublicID     string
	PrimaryProxyID  int64
	FallbackMode    string
	FallbackProxyID *int64
	State           string
	FailureCount    int
	AttemptCount    int
	NextAttemptAt   time.Time
	LeaseToken      string
}

type sub2ProxyFailoverCandidate struct {
	Email       string
	WorkspaceID string
	DeliveryID  string
}

type sub2ProxyFailoverBatchResult struct {
	Migrated   int
	Skipped    int
	Failed     int
	HasMore    bool
	Recovered  bool
	Unresolved bool
	Err        error
}

func sub2ProxyFailoverManagementPause(err error) bool {
	if err == nil {
		return false
	}
	var management *CustomerHubManagementError
	if !errors.As(err, &management) {
		return false
	}
	return management.Unauthorized() || management.Forbidden()
}

// observeSub2ProxyFailure records a failed proxy probe. Three observations,
// spaced at least as far apart as the failed-probe cache TTL, are required
// before a migration job is queued. This prevents one transient timeout from
// rewriting a whole Hub.
func (repository *CustomerRepository) observeSub2ProxyFailure(
	ctx context.Context,
	organizationID, hubInternalID, hubPublicID string,
	primaryProxyID int64,
	fallbackProxyID *int64,
	now time.Time,
) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	organizationID = strings.TrimSpace(organizationID)
	hubInternalID = strings.TrimSpace(hubInternalID)
	hubPublicID = strings.TrimSpace(hubPublicID)
	if organizationID == "" || hubInternalID == "" || hubPublicID == "" || primaryProxyID <= 0 {
		return ErrCustomerSub2Proxy
	}
	now = now.UTC()
	connection, err := repository.database.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer connection.Release()
	tx, err := connection.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	lockName := fmt.Sprintf("sub2-proxy-failover:%s:%s:%d", organizationID, hubInternalID, primaryProxyID)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockName); err != nil {
		return err
	}
	var jobID, state string
	var failureCount int
	var lastFailureAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT id::text, state, failure_count, last_failure_at
		FROM customer_sub2_proxy_failovers
		WHERE organization_id=$1::uuid AND hub_id=$2::uuid AND primary_proxy_id=$3
		ORDER BY created_at DESC, id DESC
		LIMIT 1
		FOR UPDATE`, organizationID, hubInternalID, primaryProxyID).Scan(
		&jobID, &state, &failureCount, &lastFailureAt)
	if errors.Is(err, pgx.ErrNoRows) || state == "completed" || state == "paused" {
		id, idErr := newSupplyID()
		if idErr != nil {
			return idErr
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO customer_sub2_proxy_failovers(
				id, organization_id, hub_id, primary_proxy_id,
				fallback_mode, fallback_proxy_id, state, failure_count,
				last_failure_at, next_attempt_at, created_at, updated_at)
			VALUES ($1::uuid,$2::uuid,$3::uuid,$4,'direct',NULL,'observing',1,$5,$5,$5,$5)`,
			id, organizationID, hubInternalID, primaryProxyID, now)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	// A cached failed probe can be observed every few seconds. Count it only
	// after the spacing interval so the threshold represents distinct probes.
	if lastFailureAt != nil && now.Sub(lastFailureAt.UTC()) < sub2ProxyFailoverObservationGap {
		return tx.Commit(ctx)
	}
	failureCount++
	if failureCount < 0 {
		failureCount = 0
	}
	nextState := state
	if failureCount >= sub2ProxyFailoverFailureThreshold && state == "observing" {
		nextState = "queued"
	}
	_, err = tx.Exec(ctx, `
		UPDATE customer_sub2_proxy_failovers
		SET failure_count=$2, state=$3, last_failure_at=$4,
		    next_attempt_at=CASE WHEN $3='queued' THEN $4 ELSE next_attempt_at END,
		    last_error='', updated_at=$4, version=version+1
		WHERE id=$1::uuid`, jobID, failureCount, nextState, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// observeSub2ProxySuccess closes a not-yet-running failure observation. The
// threshold is therefore consecutive: isolated timeouts separated by a good
// probe can never accumulate until they migrate an otherwise healthy route.
func (repository *CustomerRepository) observeSub2ProxySuccess(
	ctx context.Context,
	organizationID, hubInternalID string,
	primaryProxyID int64,
	now time.Time,
) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	organizationID = strings.TrimSpace(organizationID)
	hubInternalID = strings.TrimSpace(hubInternalID)
	if organizationID == "" || hubInternalID == "" || primaryProxyID <= 0 {
		return ErrCustomerSub2Proxy
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_sub2_proxy_failovers
		SET state='completed', last_error='proxy_recovered_before_failover',
		    lease_until=NULL, lease_token=NULL, updated_at=$4, version=version+1
		WHERE organization_id=$1::uuid
		  AND hub_id=$2::uuid
		  AND primary_proxy_id=$3
		  AND state IN ('observing','queued','retryable')`,
		organizationID, hubInternalID, primaryProxyID, now.UTC())
	return err
}

func (repository *CustomerRepository) claimSub2ProxyFailoverJob(ctx context.Context, now time.Time) (*sub2ProxyFailoverJob, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	token, err := newSupplyID()
	if err != nil {
		return nil, err
	}
	leaseUntil := now.UTC().Add(sub2ProxyFailoverLease)
	job := &sub2ProxyFailoverJob{LeaseToken: token}
	err = repository.database.pool.QueryRow(ctx, `
		WITH candidate AS (
			SELECT failover.id, hub.public_id
			FROM customer_sub2_proxy_failovers failover
			JOIN customer_hub_connections hub ON hub.id=failover.hub_id
			WHERE (
					failover.state IN ('queued','retryable')
					AND failover.next_attempt_at <= $1
					AND (failover.lease_until IS NULL OR failover.lease_until <= $1)
				)
				OR (
					failover.state='running'
					AND failover.lease_until IS NOT NULL
					AND failover.lease_until <= $1
				)
			ORDER BY failover.next_attempt_at, failover.updated_at, failover.id
			FOR UPDATE OF failover SKIP LOCKED
			LIMIT 1
		)
		UPDATE customer_sub2_proxy_failovers job
		SET state='running', lease_until=$2, lease_token=$3::uuid,
		    attempt_count=job.attempt_count+1, updated_at=$1, version=job.version+1
		FROM candidate
		WHERE job.id=candidate.id
		RETURNING job.id::text, job.organization_id::text, job.hub_id::text,
		          candidate.public_id, job.primary_proxy_id, job.fallback_mode,
		          job.fallback_proxy_id, job.state, job.failure_count,
		          job.attempt_count, job.next_attempt_at`, now.UTC(), leaseUntil, token).Scan(
		&job.ID, &job.OrganizationID, &job.HubInternalID, &job.HubPublicID,
		&job.PrimaryProxyID, &job.FallbackMode, &job.FallbackProxyID, &job.State,
		&job.FailureCount, &job.AttemptCount, &job.NextAttemptAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return job, nil
}

func (repository *CustomerRepository) loadSub2ProxyFailoverCandidates(ctx context.Context, job *sub2ProxyFailoverJob) ([]sub2ProxyFailoverCandidate, error) {
	if job == nil {
		return nil, errors.New("sub2 proxy failover job is nil")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT DISTINCT ON (
		       COALESCE(NULLIF(item.email_snapshot, ''), identity.canonical_email_normalized),
		       COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id))
		       COALESCE(NULLIF(item.email_snapshot, ''), identity.canonical_email_normalized),
		       COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id), item.id::text
		FROM customer_auto_replenish_runs run
		JOIN customer_pickup_orders pickup ON pickup.public_id=run.pickup_order_public_id
		JOIN supply_delivery_batches batch ON batch.commerce_order_id=pickup.id
		JOIN supply_delivery_items item ON item.batch_id=batch.id AND item.state='delivered'
		JOIN supply_adapter_operations operation
		  ON operation.delivery_item_id=item.id
		 AND operation.hub_id=run.hub_connection_id
		 AND operation.operation='import'
		 AND operation.state='succeeded'
		JOIN supply_units unit ON unit.id=item.supply_unit_id
		JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE run.organization_id=$1::uuid
		  AND run.hub_connection_id=$2::uuid
		  AND run.sub2_proxy_id=$3
		  AND COALESCE(NULLIF(item.email_snapshot, ''), identity.canonical_email_normalized) IS NOT NULL
		  AND COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id) IS NOT NULL
		ORDER BY COALESCE(NULLIF(item.email_snapshot, ''), identity.canonical_email_normalized),
		         COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id),
		         operation.updated_at DESC, item.id DESC`, job.OrganizationID, job.HubInternalID, job.PrimaryProxyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]sub2ProxyFailoverCandidate, 0)
	for rows.Next() {
		var item sub2ProxyFailoverCandidate
		if err := rows.Scan(&item.Email, &item.WorkspaceID, &item.DeliveryID); err != nil {
			return nil, err
		}
		item.Email = normalizedEmail(item.Email)
		item.WorkspaceID = strings.TrimSpace(item.WorkspaceID)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func sub2ProxyFailoverIdentityKey(email, workspaceID string) string {
	return normalizedEmail(email) + "\x00" + strings.TrimSpace(workspaceID)
}

func (repository *CustomerRepository) migrateSub2ProxyFailoverBatch(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	job *sub2ProxyFailoverJob,
	candidates []sub2ProxyFailoverCandidate,
) sub2ProxyFailoverBatchResult {
	result := sub2ProxyFailoverBatchResult{}
	if adapter == nil || job == nil {
		result.Err = errors.New("sub2 proxy failover adapter/job is nil")
		return result
	}
	accounts, err := adapter.ListSub2Accounts(ctx)
	if err != nil {
		result.Err = err
		return result
	}
	wantedEmails := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if email := normalizedEmail(candidate.Email); email != "" {
			wantedEmails[email] = struct{}{}
		}
	}
	detailErrors := make([]error, 0)
	byIdentity := make(map[string][]CustomerHubAccountHealth, len(accounts))
	for _, account := range accounts {
		// Some Sub2API builds omit workspace_id from list rows. Resolve only
		// email candidates that can belong to this batch; this preserves the
		// email+workspace fence without issuing a detail request for every Hub
		// account.
		if strings.TrimSpace(account.WorkspaceID) == "" && account.Email != "" {
			if _, wanted := wantedEmails[normalizedEmail(account.Email)]; wanted {
				detail, detailErr := adapter.GetSub2Account(ctx, account.ID)
				if detailErr != nil {
					detailErrors = append(detailErrors, detailErr)
					continue
				}
				account = detail
			}
		}
		key := sub2ProxyFailoverIdentityKey(account.Email, account.WorkspaceID)
		if strings.Trim(key, "\x00") == "" {
			continue
		}
		byIdentity[key] = append(byIdentity[key], account)
	}
	// Resolve the complete candidate set before starting workers. Successful
	// updates no longer match the primary proxy on the next round, so retaining
	// all candidates here lets a bounded write batch make progress without a
	// fragile SQL OFFSET/cursor that could skip accounts when imports arrive.
	type work struct {
		account CustomerHubAccountHealth
	}
	workItems := make([]work, 0, min(sub2ProxyFailoverBatchLimit, len(candidates)))
	for _, candidate := range candidates {
		matches := byIdentity[sub2ProxyFailoverIdentityKey(candidate.Email, candidate.WorkspaceID)]
		if len(matches) == 0 {
			// The account was already migrated, deleted, or no longer visible.
			result.Skipped++
			continue
		}
		if len(matches) != 1 {
			result.Skipped++
			result.Unresolved = true
			continue
		}
		account := matches[0]
		if !account.ProxyIDPresent {
			// Older Sub2 builds may omit proxy_id. Never overwrite an account
			// whose current route cannot be proven.
			result.Skipped++
			result.Unresolved = true
			continue
		}
		if account.ProxyID == nil || *account.ProxyID != job.PrimaryProxyID {
			// It was manually changed or already fell back; leave it alone.
			result.Skipped++
			continue
		}
		if len(workItems) >= sub2ProxyFailoverBatchLimit {
			result.HasMore = true
			continue
		}
		workItems = append(workItems, work{account: account})
	}
	if len(detailErrors) > 0 {
		result.Failed += len(detailErrors)
		result.Err = errors.Join(detailErrors...)
		for _, detailErr := range detailErrors {
			if sub2ProxyFailoverManagementPause(detailErr) {
				result.Unresolved = true
				break
			}
		}
	}
	if len(workItems) == 0 {
		return result
	}
	jobs := make(chan work, len(workItems))
	results := make(chan sub2ProxyFailoverBatchResult, len(workItems))
	for _, item := range workItems {
		jobs <- item
	}
	close(jobs)
	workerCount := min(sub2ProxyFailoverWorkerLimit, len(workItems))
	var wg sync.WaitGroup
	for range workerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				account := item.account
				// Re-read immediately before the mutation. The initial list is only
				// a candidate snapshot; a customer or another worker may have
				// changed the route since then. Never overwrite a newer route or an
				// account whose identity can no longer be proven.
				fresh, refreshErr := adapter.GetSub2Account(ctx, account.ID)
				if refreshErr != nil {
					results <- sub2ProxyFailoverBatchResult{
						Failed:     1,
						Unresolved: sub2ProxyFailoverManagementPause(refreshErr),
						Err:        refreshErr,
					}
					continue
				}
				if normalizedEmail(fresh.Email) == "" || strings.TrimSpace(fresh.WorkspaceID) == "" {
					results <- sub2ProxyFailoverBatchResult{
						Failed:     1,
						Unresolved: true,
						Err:        errors.New("sub2 account identity was incomplete during proxy failover"),
					}
					continue
				}
				if normalizedEmail(fresh.Email) != normalizedEmail(account.Email) ||
					strings.TrimSpace(fresh.WorkspaceID) != strings.TrimSpace(account.WorkspaceID) {
					results <- sub2ProxyFailoverBatchResult{Skipped: 1}
					continue
				}
				if !sub2ProxyFailoverProxyMatches(fresh, &job.PrimaryProxyID) {
					results <- sub2ProxyFailoverBatchResult{Skipped: 1}
					continue
				}
				account = fresh
				idempotency := fmt.Sprintf("sub2-proxy-failover:%s:%d:%s", job.ID, account.ID, job.FallbackMode)
				var target *int64
				if job.FallbackMode == "proxy" {
					target = job.FallbackProxyID
				}
				err := adapter.UpdateSub2AccountProxy(ctx, account.ID, target, idempotency)
				if err == nil {
					var verify CustomerHubAccountHealth
					verify, err = adapter.GetSub2Account(ctx, account.ID)
					if err == nil && !sub2ProxyFailoverProxyMatches(verify, target) {
						err = errors.New("sub2 account proxy update verification failed")
					}
				}
				if err != nil {
					results <- sub2ProxyFailoverBatchResult{
						Failed:     1,
						Unresolved: sub2ProxyFailoverManagementPause(err),
						Err:        err,
					}
				} else {
					results <- sub2ProxyFailoverBatchResult{Migrated: 1}
				}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	for item := range results {
		result.Migrated += item.Migrated
		result.Skipped += item.Skipped
		result.Failed += item.Failed
		result.Unresolved = result.Unresolved || item.Unresolved
		if item.Err != nil {
			if result.Err == nil {
				result.Err = item.Err
			} else {
				result.Err = errors.Join(result.Err, item.Err)
			}
		}
	}
	return result
}

func sub2ProxyFailoverProxyMatches(account CustomerHubAccountHealth, target *int64) bool {
	if !account.ProxyIDPresent {
		return false
	}
	if target == nil {
		return account.ProxyID == nil
	}
	return account.ProxyID != nil && *account.ProxyID == *target
}

func sub2ProxyFailoverBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := 30 * time.Second
	for i := 1; i < attempt && delay < 15*time.Minute; i++ {
		delay *= 2
	}
	if delay > 15*time.Minute {
		delay = 15 * time.Minute
	}
	return delay
}

func (repository *CustomerRepository) finishSub2ProxyFailoverJob(
	ctx context.Context,
	job *sub2ProxyFailoverJob,
	batch sub2ProxyFailoverBatchResult,
	hasMore bool,
	now time.Time,
) error {
	if job == nil {
		return errors.New("sub2 proxy failover job is nil")
	}
	state := "completed"
	next := now.UTC()
	message := ""
	if batch.Recovered {
		message = "proxy_recovered_before_failover"
	} else if batch.Unresolved {
		state = "paused"
		next = now.UTC().Add(24 * time.Hour)
		if sub2ProxyFailoverManagementPause(batch.Err) {
			message = "Hub management API returned 401/403; proxy failover paused"
		} else {
			message = "proxy_id missing or account identity is ambiguous; manual review required"
		}
	} else if batch.Failed > 0 || batch.Err != nil {
		state = "retryable"
		next = now.UTC().Add(sub2ProxyFailoverBackoff(job.AttemptCount))
		message = "one or more Sub2 account proxy updates failed"
	} else if hasMore {
		state = "queued"
		next = now.UTC()
	}
	if batch.Err != nil && message == "" {
		message = "Sub2 proxy failover batch failed"
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_sub2_proxy_failovers
		SET state=$2, migrated_count=migrated_count+$3,
		    skipped_count=skipped_count+$4, failed_count=failed_count+$5,
		    last_error=$6, next_attempt_at=$7, lease_until=NULL,
		    lease_token=NULL, updated_at=$8, version=version+1
		WHERE id=$1::uuid AND lease_token=$9::uuid`,
		job.ID, state, batch.Migrated, batch.Skipped, batch.Failed,
		message, next, now.UTC(), job.LeaseToken)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return errors.New("sub2 proxy failover job lease was superseded")
	}
	return nil
}

// ProcessSub2ProxyFailoverRound migrates a bounded batch of accounts for one
// queued dead-proxy event. Successful accounts disappear from the next query
// because their remote proxy no longer equals primary_proxy_id, so retries are
// idempotent without persisting credential material or a secret-bearing queue.
func (repository *CustomerRepository) ProcessSub2ProxyFailoverRound(ctx context.Context, now time.Time, limit int, client *http.Client) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > 50 {
		limit = 10
	}
	processed := 0
	for processed < limit {
		job, err := repository.claimSub2ProxyFailoverJob(ctx, now.UTC())
		if err != nil {
			return processed, err
		}
		if job == nil {
			break
		}
		processed++
		config, err := repository.LoadCustomerHubAdapterConfig(ctx, CustomerPrincipal{OrganizationID: job.OrganizationID}, job.HubPublicID)
		if err != nil {
			_ = repository.finishSub2ProxyFailoverJob(ctx, job, sub2ProxyFailoverBatchResult{Failed: 1, Err: err}, false, now)
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(config.HubType), "sub2api") || !config.LivePushEnabled {
			_ = repository.finishSub2ProxyFailoverJob(ctx, job, sub2ProxyFailoverBatchResult{Unresolved: true}, false, now)
			continue
		}
		adapter, err := NewCustomerHubHTTPAdapter(config, client)
		if err != nil {
			_ = repository.finishSub2ProxyFailoverJob(ctx, job, sub2ProxyFailoverBatchResult{Failed: 1, Err: err}, false, now)
			continue
		}
		// Revalidate immediately before rewriting account routes. The queue may
		// have waited through a recovery, and a cached failure is not a fresh
		// authorization to migrate every account in the Hub.
		healthKey := sub2ProxyHealthCacheKey(adapter, job.PrimaryProxyID)
		sub2ProxyHealthCache.Lock()
		delete(sub2ProxyHealthCache.Entries, healthKey)
		sub2ProxyHealthCache.Unlock()
		probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
		proxyHealth, probeErr := adapter.CheckSub2ProxyHealth(probeCtx, job.PrimaryProxyID)
		probeCancel()
		if probeErr != nil {
			if sub2ProxyFailoverManagementPause(probeErr) {
				repository.markSub2ProxyFailoverManagementFailure(ctx, job, probeErr, now)
			} else {
				_ = repository.finishSub2ProxyFailoverJob(ctx, job, sub2ProxyFailoverBatchResult{Failed: 1, Err: probeErr}, false, now)
			}
			continue
		}
		if proxyHealth.StatusCode == http.StatusUnauthorized || proxyHealth.StatusCode == http.StatusForbidden {
			managementErr := &CustomerHubManagementError{
				Operation:  "test_proxy",
				StatusCode: proxyHealth.StatusCode,
				Message:    "Hub management API rejected proxy health check",
			}
			repository.markSub2ProxyFailoverManagementFailure(ctx, job, managementErr, now)
			continue
		}
		if !proxyHealth.ProbeKnown || proxyHealth.StatusCode < http.StatusOK || proxyHealth.StatusCode >= http.StatusMultipleChoices {
			_ = repository.finishSub2ProxyFailoverJob(ctx, job, sub2ProxyFailoverBatchResult{Failed: 1, Err: ErrCustomerSub2ProxyHealthUnavailable}, false, now)
			continue
		}
		if proxyHealth.Healthy {
			_ = repository.finishSub2ProxyFailoverJob(ctx, job, sub2ProxyFailoverBatchResult{Recovered: true}, false, now)
			continue
		}
		candidates, err := repository.loadSub2ProxyFailoverCandidates(ctx, job)
		if err != nil {
			_ = repository.finishSub2ProxyFailoverJob(ctx, job, sub2ProxyFailoverBatchResult{Failed: 1, Err: err}, false, now)
			continue
		}
		batch := repository.migrateSub2ProxyFailoverBatch(ctx, adapter, job, candidates)
		if err := repository.finishSub2ProxyFailoverJob(ctx, job, batch, batch.HasMore, now); err != nil {
			return processed, err
		}
	}
	return processed, nil
}

func (repository *CustomerRepository) observeSub2ProxyFailureForOrder(ctx context.Context, principal CustomerPrincipal, config CustomerHubAdapterConfig, proxyID int64, now time.Time) {
	if proxyID <= 0 || strings.TrimSpace(config.InternalID) == "" {
		return
	}
	_ = repository.observeSub2ProxyFailure(ctx, principal.OrganizationID, config.InternalID, config.HubID, proxyID, nil, now)
}

func (repository *CustomerRepository) markSub2ProxyFailoverManagementFailure(ctx context.Context, job *sub2ProxyFailoverJob, err error, now time.Time) {
	if job == nil {
		return
	}
	message := "Hub management API unavailable during proxy failover"
	var management *CustomerHubManagementError
	if errors.As(err, &management) && (management.Unauthorized() || management.Forbidden()) {
		message = fmt.Sprintf("Hub management API returned %d; proxy failover paused", management.StatusCode)
	}
	finishErr := errors.New(message)
	if sub2ProxyFailoverManagementPause(err) {
		finishErr = err
	}
	_ = repository.finishSub2ProxyFailoverJob(ctx, job, sub2ProxyFailoverBatchResult{Unresolved: true, Err: finishErr}, false, now)
}
