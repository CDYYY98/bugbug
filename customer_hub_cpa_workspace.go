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
	cpaWorkspaceCooldownMu sync.Mutex
	cpaWorkspaceCooldown   = map[string]time.Time{}
	cpaWorkspaceKilled     = map[string]struct{}{}
)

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

func markCPAWorkspaceKilled(workspaceID string) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return
	}
	cpaWorkspaceCooldownMu.Lock()
	cpaWorkspaceKilled[workspaceID] = struct{}{}
	cpaWorkspaceCooldownMu.Unlock()
}

func clearCPAWorkspaceKilled(workspaceID string) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return
	}
	cpaWorkspaceCooldownMu.Lock()
	delete(cpaWorkspaceKilled, workspaceID)
	cpaWorkspaceCooldownMu.Unlock()
}

func cpaWorkspaceKilledLocked(workspaceID string) bool {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return false
	}
	_, ok := cpaWorkspaceKilled[workspaceID]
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
	if adapter != nil && adapter.cpaWorkspaceDead(workspaceID) {
		if repository != nil && strings.TrimSpace(adapter.config.InternalID) != "" {
			err := repository.persistWorkspaceDead(ctx, KillHubWorkspaceInput{
				HubID: adapter.config.InternalID, HubPublicID: adapter.config.HubID,
				HubType: adapter.config.HubType, WorkspaceID: workspaceID,
				Class: probeClassWorkspaceDead, Reason: hubWorkspaceKilledReason(adapter.config.HubType),
				Now: time.Now().UTC(),
			})
			if err != nil {
				return "cpa workspace deactivated on this hub; persistence failed"
			}
		}
		return "cpa workspace deactivated on this hub"
	}
	if cpaWorkspaceOnCooldown(workspaceID) {
		return "cpa workspace cooling after disabled readback"
	}
	_ = organizationID
	return ""
}

func cpaAccountHealthSkipReason(state string, consecutive, lastHTTP int, lastError string) string {
	state = strings.ToLower(strings.TrimSpace(state))
	errText := strings.ToLower(lastError)
	if strings.Contains(errText, "collapsed") || strings.Contains(errText, "deactivated") || strings.Contains(state, "collapsed") {
		return "supply account health workspace collapsed"
	}
	if strings.EqualFold(state, "unauthorized") && consecutive >= cpaUnauthorizedSkipConsecutive {
		return "supply account health unauthorized"
	}
	_ = lastHTTP
	return ""
}

func cpaWorkspaceSkipShouldComplementDelete(reason string) bool {
	reason = strings.ToLower(reason)
	return strings.Contains(reason, "collapsed") ||
		strings.Contains(reason, "deactivated") ||
		strings.Contains(reason, "cpa workspace payment required")
}
