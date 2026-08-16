package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	workspaceLeaseOwnerPush  = "pickup_push"
	workspaceLeaseOwnerKill  = "workspace_kill"
	workspaceLeaseOwnerProbe = "probe"

	defaultWorkspaceLeaseTTL      = 10 * time.Minute
	defaultMutationLeaseTTL       = 60 * time.Second
	defaultMutationLeaseHeartbeat = 10 * time.Second
	mutationLeaseReleaseTimeout   = 5 * time.Second
	defaultStatusLeaseTTL         = 45 * time.Second
)

var (
	ErrRuntimeLeaseBusy = errors.New("runtime lease busy")
	ErrRuntimeLeaseLost = errors.New("runtime lease lost")
)

type workspaceLease struct {
	HubID       string
	WorkspaceID string
	OwnerKind   string
	OwnerID     string
	Token       string
}

type workspaceLeaseStack struct {
	held []workspaceLease
}

type workspaceLeaseStackKey struct{}

type mutationLeaseLossContextKey struct{}

func withMutationLeaseLossCancellation(base, source context.Context) (context.Context, context.CancelFunc) {
	if base == nil {
		base = context.Background()
	}
	if source == nil {
		return context.WithCancel(base)
	}
	lossCtx, _ := source.Value(mutationLeaseLossContextKey{}).(context.Context)
	if lossCtx == nil {
		return context.WithCancel(base)
	}
	guarded, cancel := context.WithCancelCause(base)
	if cause := context.Cause(lossCtx); cause != nil {
		cancel(cause)
		return guarded, func() { cancel(context.Canceled) }
	}
	stop := context.AfterFunc(lossCtx, func() {
		cancel(context.Cause(lossCtx))
	})
	return guarded, func() {
		stop()
		cancel(context.Canceled)
	}
}

func withWorkspaceLeaseStack(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(workspaceLeaseStackKey{}).(*workspaceLeaseStack); ok {
		return ctx
	}
	return context.WithValue(ctx, workspaceLeaseStackKey{}, &workspaceLeaseStack{})
}

func workspaceLeasesFrom(ctx context.Context) []workspaceLease {
	if ctx == nil {
		return nil
	}
	stack, _ := ctx.Value(workspaceLeaseStackKey{}).(*workspaceLeaseStack)
	if stack == nil {
		return nil
	}
	out := make([]workspaceLease, len(stack.held))
	copy(out, stack.held)
	return out
}

func workspaceLeaseHeld(ctx context.Context, hubID, workspaceID string) bool {
	hubID = strings.TrimSpace(hubID)
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if hubID == "" || workspaceID == "" {
		return false
	}
	for _, item := range workspaceLeasesFrom(ctx) {
		if item.HubID == hubID && item.WorkspaceID == workspaceID {
			return true
		}
	}
	return false
}

func recordWorkspaceLease(ctx context.Context, lease workspaceLease) {
	stack, _ := ctx.Value(workspaceLeaseStackKey{}).(*workspaceLeaseStack)
	if stack == nil {
		return
	}
	stack.held = append(stack.held, lease)
}

func clearWorkspaceLeaseStack(ctx context.Context) {
	stack, _ := ctx.Value(workspaceLeaseStackKey{}).(*workspaceLeaseStack)
	if stack == nil {
		return
	}
	stack.held = nil
}

type skippedPushWorkspacesKey struct{}

func withSkippedPushWorkspaces(ctx context.Context, workspaceIDs []string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	skipped := map[string]struct{}{}
	for _, workspaceID := range workspaceIDs {
		workspaceID = normalizeHubWorkspaceID(workspaceID)
		if workspaceID == "" {
			continue
		}
		skipped[workspaceID] = struct{}{}
	}
	return context.WithValue(ctx, skippedPushWorkspacesKey{}, skipped)
}

func skippedPushWorkspacesFrom(ctx context.Context) map[string]struct{} {
	if ctx == nil {
		return nil
	}
	skipped, _ := ctx.Value(skippedPushWorkspacesKey{}).(map[string]struct{})
	return skipped
}

func sortWorkspaceLeaseIDs(workspaceIDs []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(workspaceIDs))
	for _, workspaceID := range workspaceIDs {
		workspaceID = normalizeHubWorkspaceID(workspaceID)
		if workspaceID == "" {
			continue
		}
		if _, ok := seen[workspaceID]; ok {
			continue
		}
		seen[workspaceID] = struct{}{}
		out = append(out, workspaceID)
	}
	sort.Strings(out)
	return out
}

func workspaceLeaseTTL() time.Duration {
	return clampDuration(supplyEnvDurationDefault("CODEXFLOW_WORKSPACE_LEASE_TTL", defaultWorkspaceLeaseTTL), time.Minute, 30*time.Minute)
}

func tryAcquireWorkspaceLease(ctx context.Context, tx pgx.Tx, hubID, workspaceID, ownerKind, ownerID, token string, now time.Time, ttl time.Duration) (bool, error) {
	if tx == nil {
		return false, errors.New("workspace lease transaction is required")
	}
	hubID = strings.TrimSpace(hubID)
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	ownerKind = strings.TrimSpace(ownerKind)
	ownerID = strings.TrimSpace(ownerID)
	token = strings.TrimSpace(token)
	if hubID == "" || workspaceID == "" || ownerKind == "" || ownerID == "" || token == "" {
		return false, errors.New("workspace lease key is incomplete")
	}
	if ttl < time.Second {
		ttl = defaultWorkspaceLeaseTTL
	}
	now = now.UTC()
	until := now.Add(ttl)
	var got string
	err := tx.QueryRow(ctx, `
		INSERT INTO hub_workspace_push_leases (
			hub_id, workspace_id, owner_kind, owner_id, lease_token, lease_until, created_at, updated_at
		) VALUES ($1::uuid, $2, $3, $4, $5::uuid, $6, $7, $7)
		ON CONFLICT (hub_id, workspace_id) DO UPDATE
		SET owner_kind=EXCLUDED.owner_kind,
		    owner_id=EXCLUDED.owner_id,
		    lease_token=EXCLUDED.lease_token,
		    lease_until=EXCLUDED.lease_until,
		    updated_at=EXCLUDED.updated_at
		WHERE hub_workspace_push_leases.lease_until <= $7
		RETURNING lease_token::text`,
		hubID, workspaceID, ownerKind, ownerID, token, until, now,
	).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(got) != "", nil
}

func heartbeatWorkspaceLeases(ctx context.Context, pool *pgxpool.Pool, leases []workspaceLease, now time.Time, ttl time.Duration) error {
	if pool == nil || len(leases) == 0 {
		return nil
	}
	if ttl < time.Second {
		ttl = defaultWorkspaceLeaseTTL
	}
	now = now.UTC()
	until := now.Add(ttl)
	for _, lease := range leases {
		tag, err := pool.Exec(ctx, `
			UPDATE hub_workspace_push_leases
			SET lease_until=$4, updated_at=$5
			WHERE hub_id=$1::uuid AND workspace_id=$2 AND lease_token=$3::uuid AND lease_until > $5`,
			lease.HubID, lease.WorkspaceID, lease.Token, until, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("%w: %s %s", ErrRuntimeLeaseLost, lease.HubID, lease.WorkspaceID)
		}
	}
	return nil
}

func releaseWorkspaceLeases(ctx context.Context, pool *pgxpool.Pool, leases []workspaceLease) {
	if pool == nil {
		return
	}
	for _, lease := range leases {
		_, _ = pool.Exec(ctx, `
			DELETE FROM hub_workspace_push_leases
			WHERE hub_id=$1::uuid AND workspace_id=$2 AND lease_token=$3::uuid`,
			lease.HubID, lease.WorkspaceID, lease.Token)
	}
}

func tryAcquireMutationLease(ctx context.Context, pool *pgxpool.Pool, identityKey, ownerID, token string, ttl time.Duration) (bool, error) {
	if pool == nil {
		return false, errors.New("mutation lease pool is required")
	}
	identityKey = strings.TrimSpace(identityKey)
	ownerID = strings.TrimSpace(ownerID)
	token = strings.TrimSpace(token)
	if identityKey == "" || ownerID == "" || token == "" {
		return false, errors.New("mutation lease key is incomplete")
	}
	if ttl < time.Second {
		ttl = defaultMutationLeaseTTL
	}
	var got string
	err := pool.QueryRow(ctx, `
		INSERT INTO supply_account_mutation_leases (identity_key, owner_id, lease_token, lease_until, updated_at)
		VALUES ($1, $2, $3::uuid, clock_timestamp() + $4::bigint * INTERVAL '1 millisecond', clock_timestamp())
		ON CONFLICT (identity_key) DO UPDATE
		SET owner_id=EXCLUDED.owner_id,
		    lease_token=EXCLUDED.lease_token,
		    lease_until=EXCLUDED.lease_until,
		    updated_at=EXCLUDED.updated_at
		WHERE supply_account_mutation_leases.lease_until <= clock_timestamp()
		RETURNING lease_token::text`,
		identityKey, ownerID, token, ttl.Milliseconds(),
	).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(got) != "", nil
}

func renewMutationLease(ctx context.Context, pool *pgxpool.Pool, identityKey, token string, ttl time.Duration) error {
	if pool == nil {
		return errors.New("mutation lease pool is required")
	}
	if ttl < time.Second {
		ttl = defaultMutationLeaseTTL
	}
	tag, err := pool.Exec(ctx, `
		UPDATE supply_account_mutation_leases
		SET lease_until=clock_timestamp() + $3::bigint * INTERVAL '1 millisecond',
		    updated_at=clock_timestamp()
		WHERE identity_key=$1
		  AND lease_token=$2::uuid
		  AND lease_until > clock_timestamp()`,
		identityKey, token, ttl.Milliseconds())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrRuntimeLeaseLost
	}
	return nil
}

func releaseMutationLease(ctx context.Context, pool *pgxpool.Pool, identityKey, token string) {
	if pool == nil {
		return
	}
	_, _ = pool.Exec(ctx, `
		DELETE FROM supply_account_mutation_leases
		WHERE identity_key=$1 AND lease_token=$2::uuid`, identityKey, token)
}

func mutationLeaseHeld(ctx context.Context, pool *pgxpool.Pool, identityKey, token string) (bool, error) {
	if pool == nil {
		return false, errors.New("mutation lease pool is required")
	}
	var held bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM supply_account_mutation_leases
			WHERE identity_key=$1 AND lease_token=$2::uuid AND lease_until > clock_timestamp()
		)`, identityKey, token).Scan(&held)
	return held, err
}

func tryAcquireStatusSamplerLease(ctx context.Context, pool *pgxpool.Pool, token string, now time.Time, ttl time.Duration) (bool, error) {
	if pool == nil {
		return false, errors.New("status lease pool is required")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false, errors.New("status lease token is required")
	}
	if ttl < time.Second {
		ttl = defaultStatusLeaseTTL
	}
	now = now.UTC()
	pid := strings.TrimSpace(os.Getenv("HOSTNAME"))
	if pid == "" {
		pid = fmt.Sprintf("%d", os.Getpid())
	}
	tag, err := pool.Exec(ctx, `
		UPDATE hub_status_sampler_lease
		SET lease_token=$1::uuid, lease_until=$2, holder_pid=$3, updated_at=$4
		WHERE id=1 AND lease_until <= $4`,
		token, now.Add(ttl), pid, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func releaseStatusSamplerLease(ctx context.Context, pool *pgxpool.Pool, token string) {
	if pool == nil {
		return
	}
	_, _ = pool.Exec(ctx, `
		UPDATE hub_status_sampler_lease
		SET lease_until=TIMESTAMPTZ 'epoch', holder_pid='', updated_at=NOW()
		WHERE id=1 AND lease_token=$1::uuid`, token)
}

func countHeldWorkspaceLeases(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	if pool == nil {
		return 0, errors.New("lease pool is required")
	}
	var n int
	err := pool.QueryRow(ctx, `
		SELECT count(*)::int FROM hub_workspace_push_leases WHERE lease_until > NOW()`).Scan(&n)
	return n, err
}

func (repository *CustomerRepository) workerPool() *pgxpool.Pool {
	if repository == nil || repository.database == nil {
		return nil
	}
	return repository.database.Worker()
}

func (repository *CustomerRepository) oltpPool() *pgxpool.Pool {
	if repository == nil || repository.database == nil {
		return nil
	}
	return repository.database.OLTP()
}

func (repository *CustomerRepository) withMutationLease(ctx context.Context, identityKey, ownerID string, fn func(context.Context) error) (resultErr error) {
	if repository == nil || repository.workerPool() == nil {
		return errors.New("customer repository is not initialized")
	}
	if fn == nil {
		return errors.New("mutation lease callback is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	identityKey = strings.TrimSpace(identityKey)
	ownerID = strings.TrimSpace(ownerID)
	if identityKey == "" {
		return errors.New("mutation lease key is required")
	}
	if ownerID == "" {
		generated, err := newSupplyID()
		if err != nil {
			return err
		}
		ownerID = generated
	}
	token, err := newSupplyID()
	if err != nil {
		return err
	}
	pollDelay := 50 * time.Millisecond
	for {
		acquired, acquireErr := tryAcquireMutationLease(ctx, repository.workerPool(), identityKey, ownerID, token, defaultMutationLeaseTTL)
		if acquireErr != nil {
			return acquireErr
		}
		if acquired {
			break
		}
		timer := time.NewTimer(pollDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if pollDelay < time.Second {
			pollDelay *= 2
			if pollDelay > time.Second {
				pollDelay = time.Second
			}
		}
	}

	lossCtx, markLost := context.WithCancelCause(context.Background())
	leaseCtx, cancelLease := context.WithCancelCause(ctx)
	leaseCtx = context.WithValue(leaseCtx, mutationLeaseLossContextKey{}, lossCtx)
	heartbeatCtx, stopHeartbeat := context.WithCancel(context.Background())
	heartbeatDone := startMutationLeaseHeartbeat(
		heartbeatCtx,
		repository.workerPool(),
		identityKey,
		token,
		defaultMutationLeaseTTL,
		func(cause error) {
			markLost(cause)
			cancelLease(cause)
		},
	)
	defer func() {
		stopHeartbeat()
		<-heartbeatDone
		if cause := context.Cause(lossCtx); errors.Is(cause, ErrRuntimeLeaseLost) {
			resultErr = cause
		}
		releaseCtx, cancelRelease := context.WithTimeout(context.Background(), mutationLeaseReleaseTimeout)
		releaseMutationLease(releaseCtx, repository.workerPool(), identityKey, token)
		cancelRelease()
		cancelLease(context.Canceled)
		markLost(context.Canceled)
	}()
	resultErr = fn(leaseCtx)
	if resultErr != nil {
		return resultErr
	}
	verifyCtx, cancelVerify := context.WithTimeout(context.Background(), mutationLeaseReleaseTimeout)
	held, holdErr := mutationLeaseHeld(verifyCtx, repository.workerPool(), identityKey, token)
	cancelVerify()
	if holdErr != nil {
		return fmt.Errorf("verify mutation lease: %w", holdErr)
	}
	if !held {
		return fmt.Errorf("%w: %s", ErrRuntimeLeaseLost, identityKey)
	}
	return nil
}

type mutationLeaseRenewFunc func(context.Context) error

func startMutationLeaseHeartbeat(
	ctx context.Context,
	pool *pgxpool.Pool,
	identityKey, token string,
	ttl time.Duration,
	markLost func(error),
) <-chan struct{} {
	if pool == nil || strings.TrimSpace(identityKey) == "" || strings.TrimSpace(token) == "" {
		done := make(chan struct{})
		close(done)
		if markLost != nil {
			markLost(ErrRuntimeLeaseLost)
		}
		return done
	}
	return runMutationLeaseHeartbeat(ctx, ttl, defaultMutationLeaseHeartbeat, func(renewCtx context.Context) error {
		return renewMutationLease(renewCtx, pool, identityKey, token, ttl)
	}, markLost)
}

func runMutationLeaseHeartbeat(
	ctx context.Context,
	ttl, interval time.Duration,
	renew mutationLeaseRenewFunc,
	markLost func(error),
) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ttl <= 0 {
			ttl = defaultMutationLeaseTTL
		}
		if interval <= 0 || interval >= ttl {
			interval = ttl / 6
		}
		if interval <= 0 {
			interval = time.Millisecond
		}
		safetyWindow := ttl / 4
		if minimum := 2 * interval; safetyWindow < minimum {
			safetyWindow = minimum
		}
		if safetyWindow >= ttl {
			safetyWindow = ttl / 2
		}
		failAfter := ttl - safetyWindow
		if failAfter < interval {
			failAfter = interval
		}
		renewTimeout := interval / 2
		if renewTimeout > 5*time.Second {
			renewTimeout = 5 * time.Second
		}
		if renewTimeout < time.Millisecond {
			renewTimeout = time.Millisecond
		}
		lastConfirmed := time.Now()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				renewCtx, cancel := context.WithTimeout(ctx, renewTimeout)
				err := renew(renewCtx)
				cancel()
				if ctx.Err() != nil {
					return
				}
				if err == nil {
					lastConfirmed = time.Now()
					continue
				}
				if errors.Is(err, ErrRuntimeLeaseLost) {
					if markLost != nil {
						markLost(fmt.Errorf("%w: renewal rejected", ErrRuntimeLeaseLost))
					}
					return
				}
				if time.Since(lastConfirmed) >= failAfter {
					if markLost != nil {
						markLost(fmt.Errorf("%w: renewal could not be confirmed", ErrRuntimeLeaseLost))
					}
					return
				}
			}
		}
	}()
	return done
}
