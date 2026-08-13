package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	cpaWorkspaceCooldownTTL        = 30 * time.Minute
	cpaCollapsedDisabledMinCount   = 30
	cpaCollapsedDisabledMinRatio   = 0.4
	cpaUnauthorizedSkipConsecutive = 3
	cpaAuthFilesDeleteBatchSize    = 40
)

var errCPAAuthFileStillDisabled = errors.New("cpa auth-file still disabled after enable")
var errCPAWorkspacePaymentRequired = errors.New("cpa workspace payment required")

var (
	cpaWorkspaceCooldownMu         sync.Mutex
	cpaWorkspaceCooldown           = map[string]time.Time{}
	cpaWorkspaceKilled             = map[string]struct{}{}
	cpaWorkspaceKilledShort        = map[string]struct{}{}
	persistCPAWorkspaceKilledFn    func(workspaceID string)
)

func setCPAWorkspaceKilledPersister(fn func(workspaceID string)) {
	cpaWorkspaceCooldownMu.Lock()
	persistCPAWorkspaceKilledFn = fn
	cpaWorkspaceCooldownMu.Unlock()
}

func cpaWorkspaceShortID(workspaceID string) string {
	workspaceID = strings.TrimSpace(strings.ToLower(workspaceID))
	if workspaceID == "" {
		return ""
	}
	if idx := strings.IndexByte(workspaceID, '-'); idx > 0 {
		return workspaceID[:idx]
	}
	return workspaceID
}

func rememberCPAWorkspaceKilledMemory(workspaceID string) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return
	}
	cpaWorkspaceKilled[workspaceID] = struct{}{}
	if !strings.Contains(workspaceID, "-") {
		cpaWorkspaceKilledShort[workspaceID] = struct{}{}
	}
}

func markCPAWorkspaceKilled(workspaceID string) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return
	}
	cpaWorkspaceCooldownMu.Lock()
	rememberCPAWorkspaceKilledMemory(workspaceID)
	persist := persistCPAWorkspaceKilledFn
	cpaWorkspaceCooldownMu.Unlock()
	if persist != nil {
		go persist(workspaceID)
	}
}

func cpaWorkspaceKilledLocked(workspaceID string) bool {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return false
	}
	if _, ok := cpaWorkspaceKilled[workspaceID]; ok {
		return true
	}
	short := cpaWorkspaceShortID(workspaceID)
	if short == "" || short == workspaceID {
		return false
	}
	_, ok := cpaWorkspaceKilledShort[short]
	return ok
}

func cpaWorkspaceIsKilled(workspaceID string) bool {
	cpaWorkspaceCooldownMu.Lock()
	defer cpaWorkspaceCooldownMu.Unlock()
	return cpaWorkspaceKilledLocked(workspaceID)
}

func markCPAWorkspaceCooldown(workspaceID string) {
	short := cpaWorkspaceShortID(workspaceID)
	if short == "" {
		return
	}
	cpaWorkspaceCooldownMu.Lock()
	cpaWorkspaceCooldown[short] = time.Now().UTC().Add(cpaWorkspaceCooldownTTL)
	cpaWorkspaceCooldownMu.Unlock()
}

func cpaWorkspaceOnCooldown(workspaceID string) bool {
	short := cpaWorkspaceShortID(workspaceID)
	if short == "" {
		return false
	}
	cpaWorkspaceCooldownMu.Lock()
	defer cpaWorkspaceCooldownMu.Unlock()
	until, ok := cpaWorkspaceCooldown[short]
	if !ok {
		return false
	}
	if time.Now().UTC().After(until) {
		delete(cpaWorkspaceCooldown, short)
		return false
	}
	return true
}

func cpaWorkspaceCollapsedFromStats(disabled, total int) bool {
	if total <= 0 || disabled < cpaCollapsedDisabledMinCount {
		return false
	}
	return float64(disabled)/float64(total) >= cpaCollapsedDisabledMinRatio
}

func (repository *CustomerRepository) cpaWorkspacePushSkipReason(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	organizationID, workspaceID string,
) string {
	if adapter != nil {
		if reason := repository.hubWorkspacePushSkipReason(ctx, adapter.config.InternalID, adapter.config.HubType, workspaceID); reason != "" {
			return reason
		}
	}
	if cpaWorkspaceIsKilled(workspaceID) {
		return "cpa workspace payment required"
	}
	if cpaWorkspaceOnCooldown(workspaceID) {
		return "cpa workspace cooling after disabled readback"
	}
	if repository != nil {
		if reason, err := repository.identityHealthSkipForCPAPush(ctx, workspaceID); err == nil && reason != "" {
			if strings.Contains(reason, "payment required") {
				markCPAWorkspaceKilled(workspaceID)
			}
			return reason
		}
	}
	if adapter == nil {
		return ""
	}
	stats, err := adapter.CPAWorkspaceDisabledStats(ctx, false)
	if err != nil || stats == nil {
		return ""
	}
	st := cpaWorkspaceDisabledStatsFor(stats, workspaceID)
	if cpaWorkspaceCollapsedFromStats(st.Disabled, st.Total) {
		return "cpa workspace collapsed by disabled ratio"
	}
	_ = organizationID
	return ""
}

func cpaWorkspaceDisabledStatsFor(stats map[string]cpaWorkspaceDisabledStat, workspaceID string) cpaWorkspaceDisabledStat {
	if stats == nil {
		return cpaWorkspaceDisabledStat{}
	}
	seen := map[string]struct{}{}
	var fallback cpaWorkspaceDisabledStat
	for _, key := range []string{cpaWorkspaceShortID(workspaceID), strings.ToLower(strings.TrimSpace(workspaceID))} {
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		st := stats[key]
		if cpaWorkspaceCollapsedFromStats(st.Disabled, st.Total) {
			return st
		}
		if fallback.Total == 0 && st.Total > 0 {
			fallback = st
		}
	}
	return fallback
}

func (repository *CustomerRepository) identityHealthSkipForCPAPush(ctx context.Context, workspaceID string) (string, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return "", nil
	}
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" {
		return "", nil
	}
	var consecutive, lastHTTP int
	var state, lastError string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT health.state,
		       health.consecutive_unauthorized,
		       COALESCE(health.last_http_status, 0),
		       COALESCE(health.last_error, '')
		FROM supply_account_health health
		WHERE health.workspace_external_id=$1
		ORDER BY health.updated_at DESC
		LIMIT 1`, workspaceID).Scan(&state, &consecutive, &lastHTTP, &lastError)
	if err != nil {
		return "", nil
	}
	return cpaAccountHealthSkipReason(state, consecutive, lastHTTP, lastError), nil
}

func cpaAccountHealthSkipReason(state string, consecutive, lastHTTP int, lastError string) string {
	state = strings.ToLower(strings.TrimSpace(state))
	errText := strings.ToLower(lastError)
	if lastHTTP == 402 || strings.Contains(errText, "payment required") {
		return "supply account health payment required"
	}
	if strings.Contains(errText, "collapsed") || strings.Contains(errText, "deactivated") || strings.Contains(state, "collapsed") {
		return "supply account health workspace collapsed"
	}
	if strings.EqualFold(state, "unauthorized") && consecutive >= cpaUnauthorizedSkipConsecutive {
		return "supply account health unauthorized"
	}
	return ""
}

func cpaWorkspaceSkipShouldComplementDelete(reason string) bool {
	reason = strings.ToLower(reason)
	return strings.Contains(reason, "collapsed") ||
		strings.Contains(reason, "unauthorized") ||
		strings.Contains(reason, "payment required") ||
		strings.Contains(reason, "deactivated")
}
