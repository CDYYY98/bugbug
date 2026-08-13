package main

import (
	"context"
	"strings"
	"sync"
)

const (
	probeClassOK            ProbeClass = "ok"
	probeClassWorkspaceDead ProbeClass = "workspace_dead"
	probeClassAccountDead   ProbeClass = "account_dead"
	probeClassRateLimit     ProbeClass = "rate_limit"
	probeClassOther         ProbeClass = "other"
	probeClassTimeout       ProbeClass = "timeout"
	probeClassUnpinned      ProbeClass = "unpinned"
	probeClassHubAuth       ProbeClass = "hub_auth"
)

type ProbeClass string

type ProbePin struct {
	Ref         string
	WorkspaceID string
}

type ProbeHit struct {
	HubID       string
	HubType     string
	WorkspaceID string
	Attempt     int
	HTTPStatus  int
	Class       ProbeClass
	Pinned      bool
	PinRef      string
	LatencyMS   int
	Note        string
}

type HubWorkspaceModule interface {
	HubType() string
	PinCandidates(ctx context.Context, repository *CustomerRepository, adapter *CustomerHubHTTPAdapter, workspaceID string) ([]ProbePin, error)
	ProbeAttempt(ctx context.Context, adapter *CustomerHubHTTPAdapter, pin ProbePin, workspaceID string, attempt int) ProbeHit
	Classify(hit ProbeHit) ProbeClass
	ComplementAfterKill(ctx context.Context, repository *CustomerRepository, adapter *CustomerHubHTTPAdapter, organizationID, workspaceID string) error
}

var (
	hubWorkspaceModulesMu sync.RWMutex
	hubWorkspaceModules   = map[string]HubWorkspaceModule{}
)

func registerHubWorkspaceModule(module HubWorkspaceModule) {
	if module == nil {
		return
	}
	hubType := strings.ToLower(strings.TrimSpace(module.HubType()))
	if hubType == "" {
		return
	}
	hubWorkspaceModulesMu.Lock()
	hubWorkspaceModules[hubType] = module
	hubWorkspaceModulesMu.Unlock()
}

func hubWorkspaceModuleFor(hubType string) HubWorkspaceModule {
	hubType = strings.ToLower(strings.TrimSpace(hubType))
	hubWorkspaceModulesMu.RLock()
	module := hubWorkspaceModules[hubType]
	hubWorkspaceModulesMu.RUnlock()
	return module
}

func hubWorkspaceShortID(workspaceID string) string {
	return cpaWorkspaceShortID(workspaceID)
}

func normalizeHubWorkspaceID(workspaceID string) string {
	return strings.ToLower(strings.TrimSpace(workspaceID))
}

func workspaceDeadText(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "payment_required") ||
		strings.Contains(text, "payment required") ||
		strings.Contains(text, "deactivated_workspace") ||
		strings.Contains(text, "workspace_collapsed") ||
		strings.Contains(text, "workspace collapsed")
}

func isUpstreamWorkspaceDead(class ProbeClass) bool {
	return class == probeClassWorkspaceDead
}
