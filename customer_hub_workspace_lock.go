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
	ErrHubWorkspaceLockBusy  = errors.New("hub workspace lock busy")
)

type hubLockStack struct {
	held []string
}

type hubLockStackKey struct{}

func hubWorkspaceLockName(hubPublicID, workspaceID string) string {
	hubShort := strings.TrimSpace(hubPublicID)
	if len(hubShort) > 8 {
		hubShort = hubShort[:8]
	}
	return hubWorkspaceLockKind + ":" + hubShort + ":" + hubWorkspaceShortID(workspaceID)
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
		if workspaceID == "" || hubWorkspaceShortID(workspaceID) == "" {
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

func (repository *CustomerRepository) withHubWorkspaceLocks(ctx context.Context, hubPublicID string, workspaceIDs []string, fn func(context.Context) error) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	if fn == nil {
		return errors.New("hub workspace lock callback is required")
	}
	ctx = withHubLockStack(ctx)
	names := sortHubWorkspaceLockKeys(hubPublicID, workspaceIDs)
	if len(names) == 0 {
		return fn(ctx)
	}
	conn, err := repository.database.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire hub workspace lock connection: %w", err)
	}
	unlocked := make([]bool, len(names))
	defer func() {
		dirty := false
		for _, ok := range unlocked {
			if !ok {
				dirty = true
				break
			}
		}
		if dirty {
			_ = conn.Conn().Close(context.Background())
		}
		conn.Release()
	}()
	for index, name := range names {
		if err := recordHubLockAcquire(ctx, name); err != nil {
			return err
		}
		got := false
		deadline := time.Now().Add(hubWorkspaceLockTry)
		for {
			tryCtx, cancel := context.WithTimeout(ctx, hubWorkspaceLockTry)
			err := conn.QueryRow(tryCtx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, name).Scan(&got)
			cancel()
			if err != nil {
				recordHubLockRelease(ctx, name)
				return fmt.Errorf("hub workspace try_lock: %w", err)
			}
			if got {
				break
			}
			if !time.Now().Before(deadline) {
				recordHubLockRelease(ctx, name)
				return fmt.Errorf("%w: %s", ErrHubWorkspaceLockBusy, name)
			}
			select {
			case <-ctx.Done():
				recordHubLockRelease(ctx, name)
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		unlocked[index] = false
	}
	defer func() {
		for i := len(names) - 1; i >= 0; i-- {
			if unlocked[i] {
				continue
			}
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, unlockErr := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, names[i])
			cancel()
			if unlockErr == nil {
				unlocked[i] = true
			}
			recordHubLockRelease(ctx, names[i])
		}
	}()
	return fn(ctx)
}

func (repository *CustomerRepository) withHubWorkspaceThenOrderLock(ctx context.Context, hubPublicID string, workspaceIDs []string, orderPublicID string, fn func(context.Context) error) error {
	return repository.withHubWorkspaceLocks(ctx, hubPublicID, workspaceIDs, func(lockCtx context.Context) error {
		return repository.withPickupPushOrderLock(lockCtx, orderPublicID, fn)
	})
}
