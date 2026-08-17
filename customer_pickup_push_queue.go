package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	pickupPushJobLease            = 10 * time.Minute
	pickupPushJobClaimLimit       = 48
	pickupPushJobClaimLimitMax    = 128
)

func pickupPushJobClaimLimitValue() int {
	n := supplyEnvIntDefault("CODEXFLOW_PICKUP_PUSH_CLAIM_LIMIT", pickupPushJobClaimLimit)
	if n < 1 {
		return 1
	}
	if n > pickupPushJobClaimLimitMax {
		return pickupPushJobClaimLimitMax
	}
	return n
}

var ErrCustomerHubAuth = errors.New("hub credentials are invalid")

// Test hooks isolate the overlapping dispatcher from Hub I/O and Postgres.
var pickupPushClaimJobsTestHook func(ctx context.Context, now time.Time, limit int) ([]pickupPushJob, error)
var pickupPushRunJobTestHook func(ctx context.Context, job pickupPushJob, now time.Time, client *http.Client) error

type pickupPushJob struct {
	ID             string
	OrganizationID string
	PickupOrderID  string
	HubID          string
	OrderPublicID  string
	HubPublicID    string
	Source         string
	State          string
	AttemptCount   int
	LeaseToken     string
	LastAuthStatus int
	Principal      CustomerPrincipal
}

func pickupPushJobNoProgress(result CustomerPickupPushResult) bool {
	// Immediate requeue is only for claim-limit leftovers. Retryable seats
	// (429/409/502) must back off, otherwise the job stays queued and the
	// portal freezes on 正在推送 while Sub2 is rate-limited.
	return result.Succeeded == 0 || result.Retryable > 0
}

func pickupPushJobBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := time.Duration(attempt) * 5 * time.Second
	if delay > 2*time.Minute {
		return 2 * time.Minute
	}
	return delay
}

func hubAuthStatusFromError(err error) int {
	if err == nil {
		return 0
	}
	var management *CustomerHubManagementError
	if errors.As(err, &management) && management.Unauthorized() {
		return http.StatusUnauthorized
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "http_401") ||
		strings.Contains(message, "invalid_admin_key") ||
		strings.Contains(message, "invalid_credentials") {
		return http.StatusUnauthorized
	}
	return 0
}

func redactPickupPushError(err error, fallback string) string {
	message := strings.TrimSpace(fallback)
	if err != nil {
		message = strings.TrimSpace(err.Error())
	}
	if errors.Is(err, ErrCustomerHubAuth) {
		message = "Hub 密钥或账密无效"
	}
	if len(message) > 240 {
		message = message[:240]
	}
	return message
}

func (repository *CustomerRepository) EnqueuePickupPushJob(
	ctx context.Context,
	principal CustomerPrincipal,
	orderPublicID, hubPublicID, source string,
	now time.Time,
) (CustomerPickupPushResult, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerPickupPushResult{}, errors.New("customer repository is not initialized")
	}
	if !customerHubLiveAllowed() {
		return CustomerPickupPushResult{}, ErrPickupPushDisabled
	}
	orderPublicID = strings.TrimSpace(orderPublicID)
	hubPublicID = strings.TrimSpace(hubPublicID)
	source = strings.TrimSpace(source)
	if source == "" {
		source = "manual"
	}
	if source != "manual" && source != "auto_replenish" && source != "ops" {
		return CustomerPickupPushResult{}, errors.New("pickup push job source is invalid")
	}
	now = now.UTC()
	order, err := repository.PickupOrder(ctx, principal, orderPublicID)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	if order.DeliveredQuantity < 1 {
		return CustomerPickupPushResult{}, ErrPickupNotReady
	}
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hubPublicID)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	if !config.LivePushEnabled {
		return CustomerPickupPushResult{}, ErrPickupPushDisabled
	}
	if config.HubType != "sub2api" && config.HubType != "cpa" {
		return CustomerPickupPushResult{}, ErrPickupPushUnsupported
	}
	pending, err := repository.countUnpushedDeliveredForHub(ctx, principal, orderPublicID, hubPublicID)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	jobID, err := newSupplyID()
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	var (
		state          string
		attempt        int
		lastAuthStatus int
	)
	err = repository.database.pool.QueryRow(ctx, `
		INSERT INTO customer_pickup_push_jobs(
			id, organization_id, pickup_order_id, hub_id, source, state,
			attempt_count, next_attempt_at, last_error, last_auth_status,
			requested_by, created_at, updated_at
		) VALUES (
			$1,$2,$3::uuid,$4::uuid,$5,'queued',
			0,$6,'',NULL,$7,$6,$6
		)
		ON CONFLICT (pickup_order_id, hub_id) DO UPDATE SET
			source=EXCLUDED.source,
			state=CASE
				WHEN customer_pickup_push_jobs.state IN ('queued', 'running') THEN customer_pickup_push_jobs.state
				WHEN customer_pickup_push_jobs.last_auth_status=401 AND EXCLUDED.source='auto_replenish' THEN 'failed'
				WHEN $8=0 AND customer_pickup_push_jobs.state='succeeded' THEN 'succeeded'
				ELSE 'queued'
			END,
			next_attempt_at=CASE
				WHEN customer_pickup_push_jobs.state IN ('queued', 'running') THEN customer_pickup_push_jobs.next_attempt_at
				WHEN customer_pickup_push_jobs.last_auth_status=401 AND EXCLUDED.source='auto_replenish' THEN customer_pickup_push_jobs.next_attempt_at
				WHEN $8=0 AND customer_pickup_push_jobs.state='succeeded' THEN customer_pickup_push_jobs.next_attempt_at
				ELSE EXCLUDED.next_attempt_at
			END,
			last_error=CASE
				WHEN customer_pickup_push_jobs.last_auth_status=401 AND EXCLUDED.source='auto_replenish' THEN customer_pickup_push_jobs.last_error
				WHEN customer_pickup_push_jobs.state IN ('queued', 'running') THEN customer_pickup_push_jobs.last_error
				ELSE ''
			END,
			last_auth_status=CASE
				WHEN customer_pickup_push_jobs.state IN ('queued', 'running') THEN customer_pickup_push_jobs.last_auth_status
				WHEN customer_pickup_push_jobs.last_auth_status=401 AND EXCLUDED.source='auto_replenish' THEN customer_pickup_push_jobs.last_auth_status
				WHEN EXCLUDED.source IN ('manual', 'ops') THEN NULL
				ELSE customer_pickup_push_jobs.last_auth_status
			END,
			lease_until=CASE
				WHEN customer_pickup_push_jobs.state='running' THEN customer_pickup_push_jobs.lease_until
				ELSE NULL
			END,
			lease_token=CASE
				WHEN customer_pickup_push_jobs.state='running' THEN customer_pickup_push_jobs.lease_token
				ELSE NULL
			END,
			attempt_count=CASE
				WHEN customer_pickup_push_jobs.state IN ('queued', 'running') THEN customer_pickup_push_jobs.attempt_count
				WHEN customer_pickup_push_jobs.last_auth_status=401 AND EXCLUDED.source='auto_replenish' THEN customer_pickup_push_jobs.attempt_count
				WHEN $8=0 AND customer_pickup_push_jobs.state='succeeded' THEN customer_pickup_push_jobs.attempt_count
				ELSE 0
			END,
			completed_at=CASE
				WHEN $8=0 AND customer_pickup_push_jobs.state='succeeded' THEN customer_pickup_push_jobs.completed_at
				WHEN customer_pickup_push_jobs.last_auth_status=401 AND EXCLUDED.source='auto_replenish' THEN customer_pickup_push_jobs.completed_at
				WHEN customer_pickup_push_jobs.state IN ('queued', 'running') THEN customer_pickup_push_jobs.completed_at
				ELSE NULL
			END,
			requested_by=EXCLUDED.requested_by,
			updated_at=EXCLUDED.updated_at
		RETURNING state, attempt_count, COALESCE(last_auth_status, 0)`,
		jobID, principal.OrganizationID, order.InternalID, config.InternalID, source,
		now, strings.TrimSpace(principal.UserID), pending,
	).Scan(&state, &attempt, &lastAuthStatus)
	if err != nil {
		return CustomerPickupPushResult{}, fmt.Errorf("enqueue pickup push job: %w", err)
	}
	if lastAuthStatus == http.StatusUnauthorized && source == "auto_replenish" && state == "failed" {
		return CustomerPickupPushResult{}, ErrCustomerHubAuth
	}
	result := CustomerPickupPushResult{
		OrderID:  order.PublicID,
		HubID:    hubPublicID,
		State:    "accepted",
		Accepted: true,
		JobState: state,
		Total:    order.DeliveredQuantity,
		Message:  "已接受推送，后台导入中",
	}
	if state == "succeeded" && pending == 0 {
		result.State = "succeeded"
		result.Succeeded = order.DeliveredQuantity
		result.Message = "已全部推送"
	}
	_ = attempt
	return result, nil
}

func (repository *CustomerRepository) ProcessPickupPushRound(ctx context.Context, now time.Time, client *http.Client) (int, error) {
	return repository.processPickupPushRound(ctx, now, client, true)
}

// StartPickupPushRound claims only free in-flight slots and returns as soon as
// those jobs are running. A 250-seat CPA wave can occupy one slot for up to
// the running timeout without freezing the rest of the Sub2 queue.
func (repository *CustomerRepository) StartPickupPushRound(ctx context.Context, now time.Time, client *http.Client) (int, error) {
	return repository.processPickupPushRound(ctx, now, client, false)
}

func (repository *CustomerRepository) processPickupPushRound(ctx context.Context, now time.Time, client *http.Client, waitForJobs bool) (int, error) {
	if repository == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	now = now.UTC()
	if !customerHubLiveAllowed() {
		return 0, nil
	}
	hasDB := repository.database != nil && repository.database.pool != nil
	if !hasDB && pickupPushClaimJobsTestHook == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if client == nil && pickupPushRunJobTestHook == nil {
		client = hubImportHTTPClient()
	}
	if hasDB {
		if err := repository.reclaimExpiredPickupPushJobs(ctx, now); err != nil {
			return 0, err
		}
		if err := repository.reclaimAbandonedPickupPushJobs(ctx, now); err != nil {
			return 0, err
		}
	}
	limit := pickupPushJobClaimLimitValue()
	reserved := 0
	if !waitForJobs {
		reserved = repository.reservePickupPushSlots(limit)
		if reserved < 1 {
			return 0, nil
		}
		limit = reserved
	}
	jobs, err := repository.claimDuePickupPushJobs(ctx, now, limit)
	if err != nil {
		if reserved > 0 {
			repository.releasePickupPushSlots(reserved)
		}
		return 0, err
	}
	if reserved > len(jobs) {
		repository.releasePickupPushSlots(reserved - len(jobs))
		reserved = len(jobs)
	}
	if len(jobs) == 0 {
		return 0, nil
	}
	var wait sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for index := range jobs {
		job := jobs[index]
		wait.Add(1)
		jobCtx := ctx
		if !waitForJobs {
			jobCtx = context.Background()
		}
		go func() {
			defer wait.Done()
			if !waitForJobs {
				defer repository.releasePickupPushSlots(1)
			}
			if err := repository.executePickupPushJob(jobCtx, job, now, client); err != nil {
				if waitForJobs {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				log.Printf("pickup push job: %v", err)
			}
		}()
	}
	if waitForJobs {
		wait.Wait()
	}
	return len(jobs), firstErr
}

func (repository *CustomerRepository) reservePickupPushSlots(limit int) int {
	cap := pickupPushJobClaimLimitValue()
	if limit < 1 {
		limit = 1
	}
	if limit > cap {
		limit = cap
	}
	repository.pickupPushMu.Lock()
	defer repository.pickupPushMu.Unlock()
	free := cap - repository.pickupPushInFlight
	if free < 1 {
		return 0
	}
	if limit > free {
		limit = free
	}
	repository.pickupPushInFlight += limit
	return limit
}

func (repository *CustomerRepository) releasePickupPushSlots(n int) {
	if n < 1 {
		return
	}
	repository.pickupPushMu.Lock()
	repository.pickupPushInFlight -= n
	if repository.pickupPushInFlight < 0 {
		repository.pickupPushInFlight = 0
	}
	repository.pickupPushMu.Unlock()
}

func (repository *CustomerRepository) pickupPushInFlightCount() int {
	repository.pickupPushMu.Lock()
	defer repository.pickupPushMu.Unlock()
	return repository.pickupPushInFlight
}

func (repository *CustomerRepository) claimDuePickupPushJobs(ctx context.Context, now time.Time, limit int) ([]pickupPushJob, error) {
	if hook := pickupPushClaimJobsTestHook; hook != nil {
		return hook(ctx, now, limit)
	}
	return repository.claimPickupPushJobs(ctx, now, limit)
}

func (repository *CustomerRepository) executePickupPushJob(ctx context.Context, job pickupPushJob, now time.Time, client *http.Client) error {
	if hook := pickupPushRunJobTestHook; hook != nil {
		return hook(ctx, job, now, client)
	}
	return repository.runPickupPushJob(ctx, job, now, client)
}

func (repository *CustomerRepository) reclaimAbandonedPickupPushJobs(ctx context.Context, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_pickup_push_jobs
		SET state='retryable',
		    next_attempt_at=$1,
		    last_error='reclaimed from attempt-cap failed',
		    updated_at=$1
		WHERE state='failed'
		  AND (last_auth_status IS NULL OR last_auth_status <> 401)`, now.UTC())
	if err != nil {
		return fmt.Errorf("reclaim abandoned pickup push jobs: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) reclaimExpiredPickupPushJobs(ctx context.Context, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_pickup_push_jobs
		SET state='queued',
		    lease_until=NULL,
		    lease_token=NULL,
		    next_attempt_at=$1,
		    last_error='push job lease expired',
		    updated_at=$1
		WHERE state='running'
		  AND lease_until IS NOT NULL
		  AND lease_until <= $1`, now.UTC())
	if err != nil {
		return fmt.Errorf("reclaim expired pickup push jobs: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) claimPickupPushJobs(ctx context.Context, now time.Time, limit int) ([]pickupPushJob, error) {
	if limit < 1 {
		limit = pickupPushJobClaimLimit
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT job.id::text, job.organization_id::text, job.pickup_order_id::text, job.hub_id::text,
		       pickup.public_id, hub.public_id, job.source, job.state, job.attempt_count,
		       COALESCE(job.last_auth_status, 0),
		       organization.public_id, organization.display_name,
		       COALESCE(account.id::text, ''), COALESCE(account.login_normalized, ''),
		       COALESCE(account.email_normalized, ''), COALESCE(account.display_name, ''),
		       COALESCE(account.role_code, '')
		FROM customer_pickup_push_jobs job
		JOIN customer_pickup_orders pickup ON pickup.id = job.pickup_order_id
		JOIN customer_hub_connections hub ON hub.id = job.hub_id
		JOIN customer_organizations organization ON organization.id = job.organization_id
		LEFT JOIN LATERAL (
			SELECT * FROM customer_users
			WHERE organization_id = job.organization_id AND status = 'active'
			ORDER BY created_at, id
			LIMIT 1
		) account ON TRUE
		WHERE job.state IN ('queued', 'retryable')
		  AND job.next_attempt_at <= GREATEST($1::timestamptz, clock_timestamp())
		  AND hub.live_push_enabled = TRUE
		  AND (job.last_auth_status IS NULL OR job.last_auth_status <> 401)
		  AND NOT EXISTS (
			SELECT 1
			FROM customer_pickup_push_jobs running
			WHERE running.pickup_order_id = job.pickup_order_id
			  AND running.hub_id = job.hub_id
			  AND running.state = 'running'
		  )
		ORDER BY job.next_attempt_at, job.created_at
		LIMIT $2
		FOR UPDATE OF job SKIP LOCKED`, now.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("claim pickup push jobs: %w", err)
	}
	jobs := make([]pickupPushJob, 0, limit)
	seenOrderHub := map[string]struct{}{}
	for rows.Next() {
		var job pickupPushJob
		if err := rows.Scan(
			&job.ID, &job.OrganizationID, &job.PickupOrderID, &job.HubID,
			&job.OrderPublicID, &job.HubPublicID, &job.Source, &job.State, &job.AttemptCount,
			&job.LastAuthStatus,
			&job.Principal.OrganizationPublic, &job.Principal.OrganizationName,
			&job.Principal.UserID, &job.Principal.Account, &job.Principal.Email,
			&job.Principal.DisplayName, &job.Principal.Role,
		); err != nil {
			rows.Close()
			return nil, err
		}
		pair := job.PickupOrderID + "\x00" + job.HubID
		if _, exists := seenOrderHub[pair]; exists {
			continue
		}
		seenOrderHub[pair] = struct{}{}
		job.Principal.OrganizationID = job.OrganizationID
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
			UPDATE customer_pickup_push_jobs
			SET state='running',
			    attempt_count=attempt_count+1,
			    lease_until=$2,
			    lease_token=$4::uuid,
			    last_error='',
			    updated_at=$1
			WHERE id=$3::uuid`,
			now.UTC(), now.UTC().Add(pickupPushJobLease), jobs[index].ID, leaseToken); err != nil {
			return nil, err
		}
		jobs[index].LeaseToken = leaseToken
		jobs[index].AttemptCount++
		jobs[index].State = "running"
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (repository *CustomerRepository) runPickupPushJob(ctx context.Context, job pickupPushJob, now time.Time, client *http.Client) error {
	waveCtx, cancel := context.WithTimeout(context.Background(), pickupPushRunningTimeout())
	defer cancel()
	result, err := repository.PushPickupOrderToHub(waveCtx, job.Principal, job.OrderPublicID, job.HubPublicID, now, client)
	if auth := hubAuthStatusFromError(err); auth == http.StatusUnauthorized {
		return repository.finishPickupPushJob(ctx, job, "failed", auth, redactPickupPushError(err, "Hub 密钥或账密无效"), now, true)
	}
	if err != nil {
		return repository.finishPickupPushJob(ctx, job, "retryable", 0, redactPickupPushError(err, "Hub 推送失败"), now, false)
	}
	pending, pendingErr := repository.countUnpushedDeliveredForHub(ctx, job.Principal, job.OrderPublicID, job.HubPublicID)
	if pendingErr != nil {
		return repository.finishPickupPushJob(ctx, job, "retryable", 0, redactPickupPushError(pendingErr, "统计未推送交付失败"), now, false)
	}
	if pending == 0 {
		return repository.finishPickupPushJob(ctx, job, "succeeded", 0, "", now, true)
	}
	// Uncertain leftovers and empty waves used to requeue immediately without
	// the attempt cap, so a 2-seat order could spin past 16 claims.
	if pickupPushJobNoProgress(result) {
		message := strings.TrimSpace(result.Message)
		if message == "" {
			message = "部分账号待重试"
		}
		return repository.finishPickupPushJob(ctx, job, "retryable", 0, message, now, false)
	}
	_, err = repository.database.pool.Exec(ctx, `
		UPDATE customer_pickup_push_jobs
		SET state='queued',
		    lease_until=NULL,
		    lease_token=NULL,
		    next_attempt_at=$2,
		    last_error='',
		    completed_at=NULL,
		    updated_at=$3
		WHERE id=$1::uuid AND lease_token=$4::uuid`,
		job.ID, now.UTC(), now.UTC(), job.LeaseToken)
	return err
}

func (repository *CustomerRepository) finishPickupPushJob(
	ctx context.Context,
	job pickupPushJob,
	state string,
	authStatus int,
	message string,
	now time.Time,
	terminal bool,
) error {
	next := now.UTC()
	var completed any
	if terminal {
		completed = now.UTC()
	} else {
		next = now.UTC().Add(pickupPushJobBackoff(job.AttemptCount))
	}
	var auth any
	if authStatus > 0 {
		auth = authStatus
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_pickup_push_jobs
		SET state=$2,
		    last_error=$3,
		    last_auth_status=$4,
		    lease_until=NULL,
		    lease_token=NULL,
		    next_attempt_at=$5,
		    completed_at=$6,
		    updated_at=$7
		WHERE id=$1::uuid AND lease_token=$8::uuid`,
		job.ID, state, message, auth, next, completed, now.UTC(), job.LeaseToken)
	if err != nil {
		return err
	}
	if authStatus == http.StatusUnauthorized {
		log.Printf("pickup push job auth_failed order=%s hub=%s", job.OrderPublicID, job.HubPublicID)
	}
	return nil
}
