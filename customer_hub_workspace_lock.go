package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	hubWorkspaceLockKind  = "hub_ws"
	pickupPushLockKind    = "pickup_push"
	hubWorkspaceLockTry   = 2 * time.Second
	hubWorkspaceLockTries = 3
)

var (
	ErrHubWorkspaceLockOrder = errors.New("lock_order")
	ErrHubWorkspaceLockBusy  = ErrRuntimeLeaseBusy
)

type hubLockStack struct {
	held []string
}

type hubLockStackKey struct{}

func hubWorkspaceLockName(hubPublicID, workspaceID string) string {
	// Diagnostic/test helper only. Runtime mutual exclusion uses full hub UUID
	// + full workspace_id in hub_workspace_push_leases.
	return hubWorkspaceLockKind + ":" + strings.TrimSpace(hubPublicID) + ":" + normalizeHubWorkspaceID(workspaceID)
}

func pickupPushLockName(orderPublicID string) string {
	return pickupPushLockKind + ":" + strings.TrimSpace(orderPublicID)
}

func lockKind(name string) string {
	if strings.HasPrefix(name, hubWorkspaceLockKind+":") {
		return hubWorkspaceLockKind
	}
	if strings.HasPrefix(name, pickupPushLockKind+":") {
		return pickupPushLockKind
	}
	return name
}

func lockOrderRank(kind string) int {
	switch kind {
	case hubWorkspaceLockKind:
		return 1
	case pickupPushLockKind:
		return 2
	default:
		return 99
	}
}

func recordHubLockAcquire(ctx context.Context, name string) error {
	stack, _ := ctx.Value(hubLockStackKey{}).(*hubLockStack)
	if stack == nil {
		return nil
	}
	next := lockKind(name)
	for _, held := range stack.held {
		if lockOrderRank(lockKind(held)) > lockOrderRank(next) {
			return fmt.Errorf("%w: %s after %s", ErrHubWorkspaceLockOrder, next, lockKind(held))
		}
	}
	stack.held = append(stack.held, name)
	return nil
}

func recordHubLockRelease(ctx context.Context, name string) {
	stack, _ := ctx.Value(hubLockStackKey{}).(*hubLockStack)
	if stack == nil || len(stack.held) == 0 {
		return
	}
	if stack.held[len(stack.held)-1] == name {
		stack.held = stack.held[:len(stack.held)-1]
		return
	}
	kept := stack.held[:0]
	for _, item := range stack.held {
		if item != name {
			kept = append(kept, item)
		}
	}
	stack.held = kept
}

func hubLockHeld(ctx context.Context, name string) bool {
	if ctx == nil || strings.TrimSpace(name) == "" {
		return false
	}
	stack, _ := ctx.Value(hubLockStackKey{}).(*hubLockStack)
	if stack == nil {
		return false
	}
	for index := len(stack.held) - 1; index >= 0; index-- {
		if stack.held[index] == name {
			return true
		}
	}
	return false
}

func withHubLockStack(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(hubLockStackKey{}).(*hubLockStack); ok {
		return ctx
	}
	return context.WithValue(ctx, hubLockStackKey{}, &hubLockStack{})
}

func sortHubWorkspaceLockKeys(hubPublicID string, workspaceIDs []string) []string {
	seen := map[string]string{}
	for _, workspaceID := range workspaceIDs {
		workspaceID = normalizeHubWorkspaceID(workspaceID)
		if workspaceID == "" {
			continue
		}
		name := hubWorkspaceLockName(hubPublicID, workspaceID)
		seen[name] = workspaceID
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (repository *CustomerRepository) lookupHubInternalID(ctx context.Context, hubPublicID string) (string, error) {
	if repository == nil || repository.workerPool() == nil {
		return "", errors.New("customer repository is not initialized")
	}
	hubPublicID = strings.TrimSpace(hubPublicID)
	if hubPublicID == "" {
		return "", errors.New("hub public id is required")
	}
	var hubID string
	err := repository.workerPool().QueryRow(ctx, `
		SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, hubPublicID).Scan(&hubID)
	if err != nil {
		return "", fmt.Errorf("lookup hub id: %w", err)
	}
	return strings.TrimSpace(hubID), nil
}

func (repository *CustomerRepository) withHubWorkspaceLeases(ctx context.Context, hubID string, workspaceIDs []string, ownerKind, ownerID string, fn func(context.Context) error) error {
	return repository.withHubWorkspaceLeasesMode(ctx, hubID, workspaceIDs, ownerKind, ownerID, false, fn)
}

func (repository *CustomerRepository) withHubWorkspaceLeasesSkippingBusy(ctx context.Context, hubID string, workspaceIDs []string, ownerKind, ownerID string, fn func(context.Context) error) error {
	return repository.withHubWorkspaceLeasesMode(ctx, hubID, workspaceIDs, ownerKind, ownerID, true, fn)
}

func (repository *CustomerRepository) withHubWorkspaceLeasesMode(ctx context.Context, hubID string, workspaceIDs []string, ownerKind, ownerID string, skipBusy bool, fn func(context.Context) error) error {
	if repository == nil || repository.workerPool() == nil {
		return errors.New("customer repository is not initialized")
	}
	if fn == nil {
		return errors.New("hub workspace lease callback is required")
	}
	hubID = strings.TrimSpace(hubID)
	ownerKind = strings.TrimSpace(ownerKind)
	ownerID = strings.TrimSpace(ownerID)
	if ownerKind == "" {
		ownerKind = workspaceLeaseOwnerPush
	}
	if ownerID == "" {
		generated, err := newSupplyID()
		if err != nil {
			return err
		}
		ownerID = generated
	}
	workspaces := sortWorkspaceLeaseIDs(workspaceIDs)
	ctx = withWorkspaceLeaseStack(ctx)
	if hubID == "" || len(workspaces) == 0 {
		return fn(ctx)
	}
	alreadyHeld := true
	for _, workspaceID := range workspaces {
		if !workspaceLeaseHeld(ctx, hubID, workspaceID) {
			alreadyHeld = false
			break
		}
	}
	if alreadyHeld {
		return fn(ctx)
	}

	token, err := newSupplyID()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	ttl := workspaceLeaseTTL()
	tx, err := repository.workerPool().Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin workspace lease transaction: %w", err)
	}
	acquired := make([]workspaceLease, 0, len(workspaces))
	skipped := make([]string, 0)
	rollback := true
	defer func() {
		if rollback {
			_ = tx.Rollback(context.Background())
		}
	}()
	for _, workspaceID := range workspaces {
		if workspaceLeaseHeld(ctx, hubID, workspaceID) {
			continue
		}
		ok, acquireErr := tryAcquireWorkspaceLease(ctx, tx, hubID, workspaceID, ownerKind, ownerID, token, now, ttl)
		if acquireErr != nil {
			return fmt.Errorf("acquire workspace lease: %w", acquireErr)
		}
		if !ok {
			if skipBusy {
				skipped = append(skipped, workspaceID)
				continue
			}
			return fmt.Errorf("%w: %s %s", ErrHubWorkspaceLockBusy, hubID, workspaceID)
		}
		acquired = append(acquired, workspaceLease{
			HubID: hubID, WorkspaceID: workspaceID, OwnerKind: ownerKind, OwnerID: ownerID, Token: token,
		})
	}
	if skipBusy && len(acquired) == 0 && len(skipped) > 0 {
		return fmt.Errorf("%w: %s %s", ErrHubWorkspaceLockBusy, hubID, skipped[0])
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit workspace leases: %w", err)
	}
	rollback = false
	for _, lease := range acquired {
		recordWorkspaceLease(ctx, lease)
	}
	if skipBusy {
		ctx = withSkippedPushWorkspaces(ctx, skipped)
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		releaseWorkspaceLeases(releaseCtx, repository.workerPool(), acquired)
		cancel()
		clearWorkspaceLeaseStack(ctx)
	}()
	return fn(ctx)
}

func (repository *CustomerRepository) withHubWorkspaceLocks(ctx context.Context, hubPublicID string, workspaceIDs []string, fn func(context.Context) error) error {
	hubID, err := repository.lookupHubInternalID(ctx, hubPublicID)
	if err != nil {
		return err
	}
	ownerID, err := newSupplyID()
	if err != nil {
		return err
	}
	return repository.withHubWorkspaceLeases(ctx, hubID, workspaceIDs, workspaceLeaseOwnerPush, ownerID, fn)
}

func (repository *CustomerRepository) withHubWorkspaceThenOrderLock(ctx context.Context, hubPublicID string, workspaceIDs []string, orderPublicID string, fn func(context.Context) error) error {
	hubID, err := repository.lookupHubInternalID(ctx, hubPublicID)
	if err != nil {
		return err
	}
	ownerID, err := newSupplyID()
	if err != nil {
		return err
	}
	_ = orderPublicID
	return repository.withHubWorkspaceLeases(ctx, hubID, workspaceIDs, workspaceLeaseOwnerPush, ownerID, fn)
}
