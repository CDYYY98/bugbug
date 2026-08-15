package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	sub2ImportPath            = "/api/v1/admin/accounts/import/codex-session"
	sub2ImportContractVersion = "sub2-codex-session-v4"
	sub2AdminLoginPath        = "/api/v1/auth/login"
	sub2GroupsPath            = "/api/v1/admin/groups"
	sub2HealthPath            = "/api/v1/admin/accounts"
	cpaAuthFilesPath          = "/v0/management/auth-files"
	cpaAuthFilesStatusPath    = "/v0/management/auth-files/status"
	cpaAuthNamesCacheTTL      = 15 * time.Second
	customerHubBodyLimit      = int64(8 << 20)
)

func hubImportHTTPTimeout() time.Duration {
	return clampDuration(supplyEnvDurationDefault("CODEXFLOW_HUB_IMPORT_HTTP_TIMEOUT", 60*time.Second), 10*time.Second, 3*time.Minute)
}

func hubGroupsHTTPTimeout() time.Duration {
	return clampDuration(supplyEnvDurationDefault("CODEXFLOW_HUB_GROUPS_HTTP_TIMEOUT", 5*time.Second), time.Second, 30*time.Second)
}

func hubImportHTTPClient() *http.Client {
	return &http.Client{Timeout: hubImportHTTPTimeout()}
}

func hubGroupsHTTPClient() *http.Client {
	return &http.Client{Timeout: hubGroupsHTTPTimeout()}
}

type CustomerHubResponseTooLargeError struct {
	Limit         int64
	ContentLength int64
}

func (err *CustomerHubResponseTooLargeError) Error() string {
	if err == nil {
		return "customer Hub response exceeded the safety limit"
	}
	if err.ContentLength > 0 {
		return fmt.Sprintf("customer Hub response is too large: content_length=%d limit=%d", err.ContentLength, err.Limit)
	}
	return fmt.Sprintf("customer Hub response is too large: limit=%d", err.Limit)
}

type CustomerHubAdapterConfig struct {
	InternalID          string
	HubID               string
	HubType             string
	BaseURL             string
	APIKey              string
	AdminEmail          string
	AdminPassword       string
	GroupIDs            []int
	MonitorGroupID      int
	MonitorGroupName    string
	AccountConcurrency  int
	AccountPriority     int
	UpdateExisting      bool
	LivePushEnabled     bool
	PersistMonitorGroup func(ctx context.Context, groupID int, name string) error
}

type CustomerHubCapacitySnapshot struct {
	Available   int       `json:"available"`
	ObservedAt  time.Time `json:"observed_at"`
	Status      string    `json:"status"`
	Note        string    `json:"note"`
	Approximate bool      `json:"approximate"`
}

type CustomerHubGroup struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type CustomerHubProbeResult struct {
	StatusCode int                `json:"status_code"`
	OK         bool               `json:"ok"`
	Status     string             `json:"status"`
	Note       string             `json:"note"`
	Groups     []CustomerHubGroup `json:"groups,omitempty"`
}

type CustomerHubHTTPAdapter struct {
	config CustomerHubAdapterConfig
	client *http.Client

	// Sub2's management endpoints use an admin-login JWT rather than the
	// legacy x-api-key. The token deliberately exists only on this adapter;
	// it is neither persisted nor included in request/result logging.
	sub2AuthMu       sync.Mutex
	sub2AccessToken  string
	sub2PreferAPIKey bool

	monitorGroupMu        sync.Mutex
	monitorGroupAttempted bool
	monitorGroup          CustomerHubGroup
	monitorGroupErr       error

	// Short-lived CPA auth-files list cache. AuthFilePresent used to GET the
	// full management list per name; during multi-hundred reconcile/import that
	// storms CPA and cancels the AR worker ctx (uncertain latch amplifier).
	authNamesMu        sync.Mutex
	authNames          map[string]struct{}
	authDisabled       map[string]bool
	authDeadShort      map[string]struct{}
	authNamesFetchedAt time.Time
	authNamesInflight  *cpaAuthNamesFlight
}

type cpaAuthNamesFlight struct {
	done      chan struct{}
	names     map[string]struct{}
	disabled  map[string]bool
	deadShort map[string]struct{}
	err       error
}

type cpaWorkspaceDisabledStat struct {
	Total    int
	Disabled int
}

func NewCustomerHubHTTPAdapter(config CustomerHubAdapterConfig, client *http.Client) (*CustomerHubHTTPAdapter, error) {
	config.HubType = strings.ToLower(strings.TrimSpace(config.HubType))
	config.BaseURL = strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	config.APIKey = strings.TrimSpace(config.APIKey)
	config.AdminEmail = strings.TrimSpace(strings.ToLower(config.AdminEmail))
	config.AdminPassword = strings.TrimSpace(config.AdminPassword)
	if config.HubType != "sub2api" && config.HubType != "cpa" {
		return nil, ErrCustomerHub
	}
	if _, err := normalizeHubBaseURL(config.BaseURL); err != nil {
		return nil, err
	}
	if config.APIKey == "" && !(config.HubType == "sub2api" && config.AdminEmail != "" && config.AdminPassword != "") {
		return nil, errors.New("hub api key or sub2 admin credentials are required for outbound adapter")
	}
	if config.AccountConcurrency <= 0 {
		config.AccountConcurrency = 20
	}
	config.AccountPriority = normalizeHubAccountPriority(config.AccountPriority)
	if client == nil {
		client = hubImportHTTPClient()
	}
	// Auth-file requests contain reusable credentials and management keys. Never
	// allow the standard client to replay them to a redirect target.
	safeClient := *client
	safeClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &CustomerHubHTTPAdapter{config: config, client: &safeClient}, nil
}

func (adapter *CustomerHubHTTPAdapter) Import(ctx context.Context, operation SupplyImportOperation) (SupplyImportReceipt, error) {
	if adapter == nil {
		return SupplyImportReceipt{}, errors.New("hub adapter is nil")
	}
	switch adapter.config.HubType {
	case "sub2api":
		return adapter.importSub2(ctx, operation)
	case "cpa":
		return adapter.importCPA(ctx, operation)
	default:
		return SupplyImportReceipt{}, ErrCustomerHub
	}
}

func (adapter *CustomerHubHTTPAdapter) ListGroups(ctx context.Context) (CustomerHubProbeResult, error) {
	if adapter == nil {
		return CustomerHubProbeResult{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType == "cpa" {
		return CustomerHubProbeResult{OK: true, Status: "not_applicable", Note: "CPA/CLIProxy auth-files API does not expose Sub2-style groups"}, nil
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2GroupsPath, nil)
	if err != nil {
		return CustomerHubProbeResult{}, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubProbeResult{}, err
	}
	probe := CustomerHubProbeResult{StatusCode: response.StatusCode, OK: response.StatusCode >= 200 && response.StatusCode < 300}
	if !probe.OK {
		probe.Status, probe.Note = classifyHubManagementFailure(response.StatusCode, trimHubBody(body, response.Status))
		return probe, nil
	}
	groups := extractHubGroups(body)
	probe.Status = "valid_live"
	probe.Note = fmt.Sprintf("live group read ok; groups=%d", len(groups))
	probe.Groups = groups
	return probe, nil
}

func (adapter *CustomerHubHTTPAdapter) Probe(ctx context.Context) (CustomerHubProbeResult, error) {
	if adapter == nil {
		return CustomerHubProbeResult{}, errors.New("hub adapter is nil")
	}
	probePath := sub2HealthPath + "?limit=1"
	if adapter.config.HubType == "cpa" {
		probePath = cpaAuthFilesPath
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, probePath, nil)
	if err != nil {
		return CustomerHubProbeResult{}, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubProbeResult{}, err
	}
	ok := response.StatusCode >= 200 && response.StatusCode < 300
	status := "valid_live"
	note := trimHubBody(body, response.Status)
	if !ok {
		status, note = classifyHubManagementFailure(response.StatusCode, note)
	}
	return CustomerHubProbeResult{StatusCode: response.StatusCode, OK: ok, Status: status, Note: note}, nil
}

func classifyHubManagementFailure(statusCode int, fallbackNote string) (string, string) {
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		return "invalid", "Hub 密钥或账密无效"
	}
	return "uncertain", fallbackNote
}

func (adapter *CustomerHubHTTPAdapter) SnapshotCapacity(ctx context.Context, now time.Time, forecastLead time.Duration) (CustomerHubCapacitySnapshot, error) {
	if adapter == nil {
		return CustomerHubCapacitySnapshot{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType == "sub2api" {
		if _, err := adapter.EnsureMonitorGroup(ctx); err != nil {
			return CustomerHubCapacitySnapshot{}, err
		}
		return adapter.snapshotSub2Capacity(ctx, now, forecastLead)
	}
	pathname := cpaAuthFilesPath
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, pathname, nil)
	if err != nil {
		return CustomerHubCapacitySnapshot{}, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubCapacitySnapshot{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return CustomerHubCapacitySnapshot{}, fmt.Errorf("hub capacity http_%d", response.StatusCode)
	}
	available, ok := extractExplicitHubTotal(body)
	if !ok && adapter.config.HubType == "cpa" {
		available, ok = extractCompleteCPAFileCount(body)
	}
	if !ok || available < 0 {
		return CustomerHubCapacitySnapshot{}, errors.New("hub capacity response did not include an explicit total")
	}
	return CustomerHubCapacitySnapshot{
		Available: available, ObservedAt: now.UTC(), Status: "available",
		Note: fmt.Sprintf("live %s capacity total=%d (ETA approximation)", adapter.config.HubType, available), Approximate: forecastLead > 0,
	}, nil
}

func (adapter *CustomerHubHTTPAdapter) snapshotSub2Capacity(ctx context.Context, now time.Time, forecastLead time.Duration) (CustomerHubCapacitySnapshot, error) {
	const pageSize = 100
	monitorGroupID := adapter.config.MonitorGroupID
	if monitorGroupID <= 0 {
		return CustomerHubCapacitySnapshot{}, errors.New(errSub2MonitorGroupNotReady)
	}
	cutoff := now.UTC().Add(max(forecastLead, 0))
	available := 0
	total := 0
	pages := 1
	approximate := false
	// Watermark math must count schedulable accounts only. `data.total` includes
	// 401 / unschedulable seats; substituting it for available prevents refill.
	for page := 1; page <= pages; page++ {
		pathname := fmt.Sprintf("%s?page=%d&page_size=%d&group=%d", sub2HealthPath, page, pageSize, monitorGroupID)
		request, err := adapter.newJSONRequest(ctx, http.MethodGet, pathname, nil)
		if err != nil {
			return CustomerHubCapacitySnapshot{}, err
		}
		response, body, err := adapter.do(request)
		if err != nil {
			return CustomerHubCapacitySnapshot{}, err
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return CustomerHubCapacitySnapshot{}, fmt.Errorf("hub capacity http_%d", response.StatusCode)
		}
		items, pageTotal, pageCount, exact, err := parseSub2CapacityPage(body, cutoff, forecastLead > 0)
		if err != nil {
			return CustomerHubCapacitySnapshot{}, err
		}
		if page == 1 {
			total = pageTotal
			pages = pageCount
			if pages < 1 {
				pages = max(1, (total+pageSize-1)/pageSize)
			}
			if pages > 1000 {
				return CustomerHubCapacitySnapshot{}, errors.New("hub capacity pagination exceeds safety limit")
			}
		}
		if !exact {
			approximate = true
		}
		available += items
	}
	note := fmt.Sprintf("live sub2 monitor_group=%d schedulable=%d total=%d", monitorGroupID, available, total)
	if forecastLead > 0 {
		note += fmt.Sprintf(" expires_after=%s", cutoff.Format(time.RFC3339))
	}
	if approximate {
		note += " (approximate: some schedulable/expiry fields were skipped)"
	}
	return CustomerHubCapacitySnapshot{
		Available: available, ObservedAt: now.UTC(), Status: "available",
		Note: note, Approximate: approximate,
	}, nil
}

func parseSub2CapacityPage(body []byte, cutoff time.Time, requireExpiry bool) (available, total, pages int, exact bool, err error) {
	var decoded map[string]any
	if err = json.Unmarshal(body, &decoded); err != nil {
		return 0, 0, 0, false, err
	}
	data, ok := decoded["data"].(map[string]any)
	if !ok {
		data = decoded
	}
	total, ok = func() (int, bool) {
		for _, key := range []string{"total", "total_count"} {
			if count, valid := nonNegativeIntFromAny(data[key]); valid {
				return count, true
			}
		}
		return 0, false
	}()
	if !ok {
		return 0, 0, 0, false, errors.New("sub2 capacity response did not include data.total")
	}
	pages, _ = nonNegativeIntFromAny(data["pages"])
	items, ok := data["items"].([]any)
	if !ok {
		return 0, total, pages, false, nil
	}
	exact = true
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			exact = false
			continue
		}
		schedulable, exists := boolFromAny(item["schedulable"])
		if !exists {
			exact = false
			continue
		}
		if !schedulable {
			continue
		}
		if requireExpiry {
			expiresAt := hubExpiryTime(item["expires_at"])
			if expiresAt == nil {
				exact = false
				continue
			}
			if !expiresAt.After(cutoff) {
				continue
			}
		}
		available++
	}
	return available, total, pages, exact, nil
}

func boolFromAny(value any) (bool, bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes":
			return true, true
		case "false", "0", "no":
			return false, true
		}
	}
	return false, false
}

func timeFromAny(value any) (time.Time, bool) {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(text))
	if err != nil {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}

func extractExplicitHubTotal(body []byte) (int, bool) {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return 0, false
	}
	var find func(any, int) (int, bool)
	find = func(value any, depth int) (int, bool) {
		if depth > 4 {
			return 0, false
		}
		object, ok := value.(map[string]any)
		if !ok {
			return 0, false
		}
		for _, key := range []string{"available", "available_count", "total", "total_count"} {
			if raw, exists := object[key]; exists {
				if count, valid := nonNegativeIntFromAny(raw); valid {
					return count, true
				}
			}
		}
		for _, key := range []string{"data", "pagination", "page", "meta", "result"} {
			if nested, exists := object[key]; exists {
				if count, valid := find(nested, depth+1); valid {
					return count, true
				}
			}
		}
		return 0, false
	}
	return find(decoded, 0)
}

func extractCompleteCPAFileCount(body []byte) (int, bool) {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return 0, false
	}
	if items, ok := decoded.([]any); ok {
		return len(items), true
	}
	object, ok := decoded.(map[string]any)
	if !ok {
		return 0, false
	}
	for _, key := range []string{"auth_files", "files"} {
		if items, exists := object[key].([]any); exists {
			return len(items), true
		}
	}
	// Some CPA builds return the full list under data without pagination totals.
	// Reject ambiguous page slices the same way bare "items" is rejected.
	if items, exists := object["data"].([]any); exists {
		for _, key := range []string{"page", "page_size", "pageSize", "pages", "pagination", "total", "total_count"} {
			if _, present := object[key]; present {
				return 0, false
			}
		}
		return len(items), true
	}
	return 0, false
}

func nonNegativeIntFromAny(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		if v < 0 || v != float64(int(v)) {
			return 0, false
		}
		return int(v), true
	case json.Number:
		parsed, err := v.Int64()
		return int(parsed), err == nil && parsed >= 0
	case int:
		return v, v >= 0
	case string:
		var parsed int
		if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &parsed); err == nil && parsed >= 0 {
			return parsed, true
		}
	}
	return 0, false
}

func (adapter *CustomerHubHTTPAdapter) importSub2(ctx context.Context, operation SupplyImportOperation) (SupplyImportReceipt, error) {
	raw, err := validateSub2Account(operation.Item)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	content, err := flattenSub2AccountForImport(raw, operation.Item)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	monitorGroup, err := adapter.EnsureMonitorGroup(ctx)
	if err != nil {
		if adapter.config.MonitorGroupID > 0 {
			monitorGroup = CustomerHubGroup{ID: adapter.config.MonitorGroupID, Name: adapter.config.MonitorGroupName}
		} else {
			log.Printf("customer hub sub2 import continuing without monitor group hub_public_id=%s: %v", strings.TrimSpace(adapter.config.HubID), err)
		}
	}
	name := sub2ImportName(raw, operation.Item)
	groupIDs := adapter.effectiveImportGroupIDs()
	if monitorGroup.ID > 0 && !containsHubGroupID(groupIDs, monitorGroup.ID) {
		groupIDs = unionHubGroupIDs(groupIDs, monitorGroup.ID)
	}
	payload := BuildSub2ImportPayload(content, name, groupIDs, adapter.config.AccountConcurrency, adapter.config.AccountPriority, adapter.config.UpdateExisting)
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, sub2ImportPath, payload)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	request.Header.Set("Idempotency-Key", operation.IdempotencyKey)
	response, body, err := adapter.do(request)
	if err != nil {
		return SupplyImportReceipt{}, ErrSupplyOperationUncertain
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return SupplyImportReceipt{}, fmt.Errorf("sub2 import http_%d", response.StatusCode)
	}
	if err := validateSub2ImportResult(body); err != nil {
		return SupplyImportReceipt{}, err
	}
	outcome, err := parseSub2ImportOutcome(body)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	if outcome.Updated > 0 && outcome.AccountID <= 0 {
		return SupplyImportReceipt{}, fmt.Errorf("%w: sub2 updated account response omitted account_id", ErrSupplyOperationUncertain)
	}
	if outcome.AccountID <= 0 {
		matched, matchErr := adapter.ResolveSub2Account(ctx, "", operation.Item.Email, operation.Item.WorkspaceID)
		if matchErr != nil {
			log.Printf("customer hub sub2 import omitted account_id hub_public_id=%s: %v", strings.TrimSpace(adapter.config.HubID), matchErr)
		} else {
			outcome.AccountID = matched.ID
		}
	}
	// Sub2API applies the requested name when creating an account, but its
	// update_existing branch only replaces credentials. Explicitly rename an
	// updated account so its display name stays aligned with the CPA auth-file
	// name (without the .json suffix).
	if outcome.Updated > 0 && outcome.AccountID > 0 {
		if err := adapter.updateSub2AccountName(ctx, outcome.AccountID, name); err != nil {
			log.Printf("customer hub sub2 rename skipped hub_public_id=%s: %v", strings.TrimSpace(adapter.config.HubID), err)
		}
	}
	if outcome.AccountID > 0 {
		if err := adapter.healSub2AccountMonitorMembership(ctx, outcome.AccountID, name); err != nil {
			log.Printf("customer hub sub2 monitor membership skipped hub_public_id=%s: %v", strings.TrimSpace(adapter.config.HubID), err)
		}
	}
	receipt := SupplyImportReceipt{ExternalReference: name}
	receipt.AccountID = outcome.AccountID
	return receipt, nil
}

func retryableSub2MonitorGroupError(cause error) error {
	if cause == nil {
		return ErrSub2MonitorGroupUnavailable
	}
	// Do not wrap the underlying error. In particular, a persistence or
	// transport implementation must not accidentally classify this as an
	// uncertain remote account import: no account POST was attempted.
	return fmt.Errorf("%w: %v", ErrSub2MonitorGroupUnavailable, cause)
}

func containsHubGroupID(groupIDs []int, want int) bool {
	for _, groupID := range groupIDs {
		if groupID == want {
			return true
		}
	}
	return false
}

type sub2ImportOutcome struct {
	Created   int
	Updated   int
	Failed    int
	AccountID int64
}

func parseSub2ImportOutcome(body []byte) (sub2ImportOutcome, error) {
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return sub2ImportOutcome{}, fmt.Errorf("%w: sub2 import returned invalid json", ErrSupplyOperationUncertain)
	}
	stats := decoded
	if nested, ok := decoded["data"].(map[string]any); ok {
		stats = nested
	}
	created, createdOK := nonNegativeIntFromAny(stats["created"])
	updated, updatedOK := nonNegativeIntFromAny(stats["updated"])
	failed, failedOK := nonNegativeIntFromAny(stats["failed"])
	if !createdOK || !updatedOK || !failedOK {
		return sub2ImportOutcome{}, fmt.Errorf("%w: sub2 import response omitted result counters", ErrSupplyOperationUncertain)
	}
	outcome := sub2ImportOutcome{Created: created, Updated: updated, Failed: failed}
	if accountID, ok := nonNegativeIntFromAny(stats["account_id"]); ok && accountID > 0 {
		outcome.AccountID = int64(accountID)
	}
	if items, ok := stats["items"].([]any); ok && len(items) == 1 {
		if item, ok := items[0].(map[string]any); ok {
			if accountID, valid := nonNegativeIntFromAny(item["account_id"]); valid && accountID > 0 {
				outcome.AccountID = int64(accountID)
			} else if accountID, valid := nonNegativeIntFromAny(item["id"]); valid && accountID > 0 {
				outcome.AccountID = int64(accountID)
			}
		}
	}
	return outcome, nil
}

func (adapter *CustomerHubHTTPAdapter) updateSub2AccountName(ctx context.Context, accountID int64, name string) error {
	return adapter.patchSub2Account(ctx, accountID, map[string]any{"name": name, "schedulable": true}, "rename")
}

func (adapter *CustomerHubHTTPAdapter) enableSub2AccountScheduling(ctx context.Context, accountID int64) error {
	if accountID <= 0 {
		return errors.New("sub2 account id must be positive")
	}
	// Sub2's PUT /accounts/:id UpdateAccountRequest has no schedulable field.
	// The dedicated toggle is POST /accounts/:id/schedulable.
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, fmt.Sprintf("%s/%d/schedulable", sub2HealthPath, accountID), map[string]any{"schedulable": true})
	if err != nil {
		return err
	}
	response, _, err := adapter.do(request)
	if err != nil {
		return fmt.Errorf("%w: sub2 account enable_schedulable request failed", ErrSupplyOperationUncertain)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("%w: sub2 account enable_schedulable http_%d", ErrSupplyOperationUncertain, response.StatusCode)
	}
	return nil
}

func (adapter *CustomerHubHTTPAdapter) patchSub2Account(ctx context.Context, accountID int64, payload map[string]any, operation string) error {
	if accountID <= 0 {
		return errors.New("sub2 account id must be positive")
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodPut, fmt.Sprintf("%s/%d", sub2HealthPath, accountID), payload)
	if err != nil {
		return err
	}
	response, _, err := adapter.do(request)
	if err != nil {
		return fmt.Errorf("%w: sub2 account %s request failed", ErrSupplyOperationUncertain, operation)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("%w: sub2 account %s http_%d", ErrSupplyOperationUncertain, operation, response.StatusCode)
	}
	return nil
}

type sub2ImportJWTClaims struct {
	Subject string `json:"sub"`
	Email   string `json:"email"`
	Profile struct {
		Email string `json:"email"`
	} `json:"https://api.openai.com/profile"`
	OpenAIAuth struct {
		ChatGPTAccountID string `json:"chatgpt_account_id"`
		ChatGPTUserID    string `json:"chatgpt_user_id"`
		UserID           string `json:"user_id"`
		ChatGPTPlanType  string `json:"chatgpt_plan_type"`
	} `json:"https://api.openai.com/auth"`
}

type sub2CodexSessionImport struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	IDToken          string `json:"id_token,omitempty"`
	Email            string `json:"email"`
	ChatGPTAccountID string `json:"chatgpt_account_id"`
	ChatGPTUserID    string `json:"chatgpt_user_id,omitempty"`
	OrganizationID   string `json:"organization_id,omitempty"`
	PlanType         string `json:"plan_type,omitempty"`
}

// flattenSub2AccountForImport converts the stored Sub2 export shape into the
// flat Codex-session shape accepted by Sub2API's import endpoint. Keep this a
// strict allowlist: the source account contains reusable secrets and unrelated
// scheduling fields that must not be forwarded implicitly.
func flattenSub2AccountForImport(raw json.RawMessage, item SupplyDeliveryItem) (string, error) {
	var account struct {
		Credentials struct {
			AccessToken    string `json:"access_token"`
			RefreshToken   string `json:"refresh_token"`
			IDToken        string `json:"id_token"`
			Email          string `json:"email"`
			ChatGPTUserID  string `json:"chatgpt_user_id"`
			UserID         string `json:"user_id"`
			OrganizationID string `json:"organization_id"`
			PlanType       string `json:"plan_type"`
		} `json:"credentials"`
	}
	if !json.Valid(raw) || json.Unmarshal(raw, &account) != nil {
		return "", fmt.Errorf("delivery item %q has invalid Sub2 account JSON", item.ID)
	}
	accessToken := strings.TrimSpace(account.Credentials.AccessToken)
	if len(accessToken) >= 7 && strings.EqualFold(accessToken[:7], "bearer ") {
		accessToken = strings.TrimSpace(accessToken[7:])
	}
	if accessToken == "" {
		return "", fmt.Errorf("delivery item %q Sub2 account has no access_token", item.ID)
	}
	claims, err := decodeSub2ImportJWTClaims(accessToken)
	if err != nil {
		return "", fmt.Errorf("delivery item %q Sub2 access_token JWT payload is invalid", item.ID)
	}
	workspaceID := strings.TrimSpace(claims.OpenAIAuth.ChatGPTAccountID)
	if !validSupplyWorkspaceID(workspaceID) {
		return "", fmt.Errorf("delivery item %q Sub2 access_token is missing workspace_id", item.ID)
	}
	expectedWorkspaceID := strings.TrimSpace(item.WorkspaceID)
	if expectedWorkspaceID == "" {
		return "", fmt.Errorf("delivery item %q allocated identity is missing workspace_id", item.ID)
	}
	if workspaceID != expectedWorkspaceID {
		return "", fmt.Errorf("delivery item %q Sub2 workspace does not match allocated identity", item.ID)
	}
	email := normalizedEmail(account.Credentials.Email)
	tokenEmail := normalizedEmail(claims.Email)
	if tokenEmail == "" {
		tokenEmail = normalizedEmail(claims.Profile.Email)
	}
	if email == "" {
		email = tokenEmail
	}
	if email == "" {
		return "", fmt.Errorf("delivery item %q Sub2 account has no email", item.ID)
	}
	if normalized, normalizeErr := normalizeCustomerEmail(email); normalizeErr != nil {
		return "", fmt.Errorf("delivery item %q Sub2 account has invalid email", item.ID)
	} else {
		email = normalized
	}
	if tokenEmail != "" && email != tokenEmail {
		return "", fmt.Errorf("delivery item %q Sub2 email does not match access_token", item.ID)
	}
	if expected := normalizedEmail(item.Email); expected != "" && email != expected {
		return "", fmt.Errorf("delivery item %q Sub2 email does not match canonical email", item.ID)
	}
	userID := strings.TrimSpace(claims.OpenAIAuth.ChatGPTUserID)
	if userID == "" {
		userID = strings.TrimSpace(claims.OpenAIAuth.UserID)
	}
	if userID == "" {
		userID = strings.TrimSpace(claims.Subject)
	}
	if userID == "" {
		userID = strings.TrimSpace(account.Credentials.ChatGPTUserID)
	}
	if userID == "" {
		userID = strings.TrimSpace(account.Credentials.UserID)
	}
	planType := strings.TrimSpace(claims.OpenAIAuth.ChatGPTPlanType)
	if planType == "" {
		planType = strings.TrimSpace(account.Credentials.PlanType)
	}
	encoded, err := json.Marshal(sub2CodexSessionImport{
		AccessToken:      accessToken,
		RefreshToken:     strings.TrimSpace(account.Credentials.RefreshToken),
		IDToken:          strings.TrimSpace(account.Credentials.IDToken),
		Email:            email,
		ChatGPTAccountID: workspaceID,
		ChatGPTUserID:    userID,
		OrganizationID:   strings.TrimSpace(account.Credentials.OrganizationID),
		PlanType:         planType,
	})
	if err != nil {
		return "", fmt.Errorf("encode Sub2 Codex-session import: %w", err)
	}
	return string(encoded), nil
}

func decodeSub2ImportJWTClaims(token string) (sub2ImportJWTClaims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return sub2ImportJWTClaims{}, errors.New("access_token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return sub2ImportJWTClaims{}, err
	}
	var claims sub2ImportJWTClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return sub2ImportJWTClaims{}, err
	}
	return claims, nil
}

func validateSub2ImportResult(body []byte) error {
	outcome, err := parseSub2ImportOutcome(body)
	if err != nil {
		return err
	}
	if outcome.Failed > 0 {
		return fmt.Errorf("sub2 import reported failure: created=%d updated=%d failed=%d", outcome.Created, outcome.Updated, outcome.Failed)
	}
	if outcome.Created+outcome.Updated != 1 {
		return fmt.Errorf("%w: sub2 import reported unexpected affected account count: created=%d updated=%d", ErrSupplyOperationUncertain, outcome.Created, outcome.Updated)
	}
	return nil
}

func (adapter *CustomerHubHTTPAdapter) importCPA(ctx context.Context, operation SupplyImportOperation) (SupplyImportReceipt, error) {
	raw, err := validateCPAAuthFile(operation.Item)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	raw, err = forceCPAAuthFileEnabled(raw)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	filename := cpaFilename(raw, operation.Item)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	if _, err := part.Write(raw); err != nil {
		return SupplyImportReceipt{}, err
	}
	if err := writer.Close(); err != nil {
		return SupplyImportReceipt{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, adapter.endpoint(cpaAuthFilesPath), &body)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+adapter.config.APIKey)
	request.Header.Set("X-Management-Key", adapter.config.APIKey)
	request.Header.Set("Idempotency-Key", operation.IdempotencyKey)
	response, _, err := adapter.do(request)
	if err != nil {
		// Force-refresh: the POST may have landed even though the response was lost.
		present, verifyErr := adapter.authFilePresent(ctx, filename, true)
		if verifyErr != nil {
			return SupplyImportReceipt{}, fmt.Errorf("%w: cpa import transport and verify failed", ErrSupplyOperationUncertain)
		}
		if !present {
			return SupplyImportReceipt{}, fmt.Errorf("cpa import transport failed and auth-file absent")
		}
	} else if response.StatusCode == http.StatusPaymentRequired {
		adapter.rememberCPADeadWorkspaceShort(cpaWorkspaceShortID(operation.Item.WorkspaceID))
		return SupplyImportReceipt{}, fmt.Errorf("%w: cpa import http_402", errCPAWorkspacePaymentRequired)
	} else if response.StatusCode < 200 || response.StatusCode >= 300 {
		return SupplyImportReceipt{}, fmt.Errorf("cpa import http_%d", response.StatusCode)
	}
	if err := adapter.enableCPAAuthFile(ctx, filename); err != nil {
		return SupplyImportReceipt{}, err
	}
	// Do not list-readback after POST+PATCH. The management list truncates and
	// concurrent force-refresh raced on the shared name map (fatal map r/w).
	adapter.rememberCPAAuthFile(filename)
	return SupplyImportReceipt{ExternalReference: filename}, nil
}

// ensureCPAAuthFileEnabled force-refreshes the CPA list and re-PATCHes once if still disabled.
func (adapter *CustomerHubHTTPAdapter) ensureCPAAuthFileEnabled(ctx context.Context, filename string) error {
	filename = normalizeCPAAuthFileName(filename)
	if filename == "" {
		return fmt.Errorf("cpa enable verify missing auth-file name")
	}
	disabled, ok, err := adapter.cpaAuthFileDisabled(ctx, filename, true)
	if err != nil {
		return fmt.Errorf("%w: cpa enable readback failed", ErrSupplyOperationUncertain)
	}
	if !ok {
		return fmt.Errorf("%w: cpa enable readback omitted auth-file", ErrSupplyOperationUncertain)
	}
	if !disabled {
		return nil
	}
	if err := adapter.enableCPAAuthFile(ctx, filename); err != nil {
		return err
	}
	disabled, ok, err = adapter.cpaAuthFileDisabled(ctx, filename, true)
	if err != nil {
		return fmt.Errorf("%w: cpa enable reread failed", ErrSupplyOperationUncertain)
	}
	if !ok {
		return fmt.Errorf("%w: cpa enable reread omitted auth-file", ErrSupplyOperationUncertain)
	}
	if disabled {
		return fmt.Errorf("%w: %s", errCPAAuthFileStillDisabled, filename)
	}
	return nil
}

// DeleteCPAAuthFiles deletes auth-files via management batch DELETE (names[]).
// Chunks to cpaAuthFilesDeleteBatchSize to avoid long shim timeouts.
// Returns names from batches that already succeeded so callers can invalidate
// local state even when a later batch fails.
func (adapter *CustomerHubHTTPAdapter) DeleteCPAAuthFiles(ctx context.Context, names []string) (deleted []string, err error) {
	if adapter == nil {
		return nil, fmt.Errorf("cpa adapter is nil")
	}
	cleaned := uniqueCPAAuthFileNames(names)
	if len(cleaned) == 0 {
		return nil, nil
	}
	for start := 0; start < len(cleaned); start += cpaAuthFilesDeleteBatchSize {
		end := start + cpaAuthFilesDeleteBatchSize
		if end > len(cleaned) {
			end = len(cleaned)
		}
		batch := cleaned[start:end]
		request, reqErr := adapter.newJSONRequest(ctx, http.MethodDelete, cpaAuthFilesPath, map[string]any{
			"names": batch,
		})
		if reqErr != nil {
			return deleted, reqErr
		}
		response, responseBody, doErr := adapter.do(request)
		if doErr != nil {
			return deleted, fmt.Errorf("cpa delete batch transport: %w", doErr)
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return deleted, fmt.Errorf("cpa delete batch http_%d: %s", response.StatusCode, trimHubBody(responseBody, response.Status))
		}
		adapter.forgetCPAAuthFiles(batch)
		deleted = append(deleted, batch...)
	}
	return deleted, nil
}

func (adapter *CustomerHubHTTPAdapter) forgetCPAAuthFiles(names []string) {
	if adapter == nil || len(names) == 0 {
		return
	}
	adapter.authNamesMu.Lock()
	defer adapter.authNamesMu.Unlock()
	for _, name := range names {
		name = normalizeCPAAuthFileName(name)
		delete(adapter.authNames, name)
		delete(adapter.authDisabled, name)
	}
}

func forceCPAAuthFileEnabled(raw []byte) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("decode CPA auth-file for enable: %w", err)
	}
	obj["disabled"] = false
	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("encode CPA auth-file for enable: %w", err)
	}
	return encoded, nil
}

func (adapter *CustomerHubHTTPAdapter) enableCPAAuthFile(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("cpa enable missing auth-file name")
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodPatch, cpaAuthFilesStatusPath, map[string]any{
		"name":     name,
		"disabled": false,
	})
	if err != nil {
		return err
	}
	response, responseBody, err := adapter.do(request)
	if err != nil {
		present, verifyErr := adapter.authFilePresent(ctx, name, true)
		if verifyErr != nil {
			return fmt.Errorf("%w: cpa enable transport and verify failed", ErrSupplyOperationUncertain)
		}
		if present {
			return nil
		}
		return fmt.Errorf("cpa enable transport failed and auth-file absent")
	}
	if response.StatusCode == http.StatusPaymentRequired {
		adapter.rememberCPADeadWorkspaceShort(cpaWorkspaceShortFromFilename(name))
		return fmt.Errorf("%w: cpa enable http_402", errCPAWorkspacePaymentRequired)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		present, verifyErr := adapter.authFilePresent(ctx, name, true)
		if verifyErr == nil && present {
			return nil
		}
		if verifyErr == nil && !present {
			return fmt.Errorf("cpa enable http_%d and auth-file absent: %s", response.StatusCode, trimHubBody(responseBody, response.Status))
		}
		return fmt.Errorf("%w: cpa enable http_%d:%s", ErrSupplyOperationUncertain, response.StatusCode, trimHubBody(responseBody, response.Status))
	}
	return nil
}

// AuthFilePresent reports whether CPA lists an auth-file with the given name.
// Uses a short-lived in-adapter list cache so reconcile/import storms do not
// issue one management GET per seat.
func (adapter *CustomerHubHTTPAdapter) AuthFilePresent(ctx context.Context, name string) (bool, error) {
	return adapter.authFilePresent(ctx, name, false)
}

// CPAAuthFileNameSet returns the normalized CPA auth-file name set (cached).
func (adapter *CustomerHubHTTPAdapter) CPAAuthFileNameSet(ctx context.Context) (map[string]struct{}, error) {
	return adapter.loadCPAAuthFileNameSet(ctx, false)
}

func (adapter *CustomerHubHTTPAdapter) authFilePresent(ctx context.Context, name string, forceRefresh bool) (bool, error) {
	name = normalizeCPAAuthFileName(name)
	if adapter == nil || name == "" {
		return false, fmt.Errorf("cpa auth-file name is required")
	}
	names, err := adapter.loadCPAAuthFileNameSet(ctx, forceRefresh)
	if err != nil {
		return false, err
	}
	_, ok := names[name]
	return ok, nil
}

func (adapter *CustomerHubHTTPAdapter) rememberCPAAuthFile(name string) {
	name = normalizeCPAAuthFileName(name)
	if adapter == nil || name == "" {
		return
	}
	adapter.authNamesMu.Lock()
	defer adapter.authNamesMu.Unlock()
	if adapter.authNames == nil {
		adapter.authNames = map[string]struct{}{}
	}
	adapter.authNames[name] = struct{}{}
	if adapter.authDisabled == nil {
		adapter.authDisabled = map[string]bool{}
	}
	adapter.authDisabled[name] = false
	if adapter.authNamesFetchedAt.IsZero() {
		adapter.authNamesFetchedAt = time.Now()
	}
}

func cloneCPAAuthFileIndex(names map[string]struct{}, disabled map[string]bool, deadShort map[string]struct{}) (map[string]struct{}, map[string]bool, map[string]struct{}) {
	namesCopy := map[string]struct{}{}
	for name := range names {
		namesCopy[name] = struct{}{}
	}
	disabledCopy := map[string]bool{}
	for name, value := range disabled {
		disabledCopy[name] = value
	}
	deadShortCopy := map[string]struct{}{}
	for short := range deadShort {
		deadShortCopy[short] = struct{}{}
	}
	return namesCopy, disabledCopy, deadShortCopy
}

func (adapter *CustomerHubHTTPAdapter) loadCPAAuthFileNameSet(ctx context.Context, force bool) (map[string]struct{}, error) {
	names, _, err := adapter.loadCPAAuthFileIndex(ctx, force)
	return names, err
}

func (adapter *CustomerHubHTTPAdapter) loadCPAAuthFileIndex(ctx context.Context, force bool) (map[string]struct{}, map[string]bool, error) {
	if adapter == nil {
		return nil, nil, fmt.Errorf("cpa adapter is nil")
	}
	for {
		adapter.authNamesMu.Lock()
		if force {
			adapter.authNames = nil
			adapter.authDisabled = nil
			adapter.authDeadShort = nil
			adapter.authNamesFetchedAt = time.Time{}
		}
		if adapter.authNames != nil && time.Since(adapter.authNamesFetchedAt) < cpaAuthNamesCacheTTL {
			names, disabled, _ := cloneCPAAuthFileIndex(adapter.authNames, adapter.authDisabled, adapter.authDeadShort)
			adapter.authNamesMu.Unlock()
			return names, disabled, nil
		}
		if adapter.authNamesInflight != nil {
			flight := adapter.authNamesInflight
			adapter.authNamesMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-flight.done:
				if force && (flight.err != nil || flight.names == nil) {
					continue
				}
				return flight.names, flight.disabled, flight.err
			}
		}
		flight := &cpaAuthNamesFlight{done: make(chan struct{})}
		adapter.authNamesInflight = flight
		adapter.authNamesMu.Unlock()

		names, disabled, deadShort, err := adapter.fetchCPAAuthFileIndex(ctx)

		adapter.authNamesMu.Lock()
		flight.names, flight.disabled, flight.deadShort = cloneCPAAuthFileIndex(names, disabled, deadShort)
		flight.err = err
		if err == nil {
			adapter.authNames = names
			adapter.authDisabled = disabled
			adapter.authDeadShort = deadShort
			adapter.authNamesFetchedAt = time.Now()
		}
		adapter.authNamesInflight = nil
		close(flight.done)
		outNames, outDisabled, _ := cloneCPAAuthFileIndex(names, disabled, deadShort)
		adapter.authNamesMu.Unlock()
		return outNames, outDisabled, err
	}
}

func (adapter *CustomerHubHTTPAdapter) fetchCPAAuthFileNameSet(ctx context.Context) (map[string]struct{}, error) {
	names, _, _, err := adapter.fetchCPAAuthFileIndex(ctx)
	return names, err
}

func (adapter *CustomerHubHTTPAdapter) fetchCPAAuthFileIndex(ctx context.Context) (map[string]struct{}, map[string]bool, map[string]struct{}, error) {
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, cpaAuthFilesPath+"?limit=5000", nil)
	if err != nil {
		return nil, nil, nil, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return nil, nil, nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, nil, nil, fmt.Errorf("cpa auth-files list http_%d", response.StatusCode)
	}
	names, disabled := cpaAuthFileIndexFromList(body)
	return names, disabled, cpaDeadWorkspaceShortsFromList(body), nil
}

func (adapter *CustomerHubHTTPAdapter) cpaAuthFileDisabled(ctx context.Context, name string, force bool) (disabled bool, present bool, err error) {
	name = normalizeCPAAuthFileName(name)
	if name == "" {
		return false, false, fmt.Errorf("cpa auth-file name is required")
	}
	_, disabledMap, err := adapter.loadCPAAuthFileIndex(ctx, force)
	if err != nil {
		return false, false, err
	}
	if disabledMap == nil {
		return false, false, nil
	}
	value, ok := disabledMap[name]
	return value, ok, nil
}

// CPAWorkspaceDisabledStats aggregates list entries by filename workspace short id.
func (adapter *CustomerHubHTTPAdapter) CPAWorkspaceDisabledStats(ctx context.Context, force bool) (map[string]cpaWorkspaceDisabledStat, error) {
	_, disabledMap, err := adapter.loadCPAAuthFileIndex(ctx, force)
	if err != nil {
		return nil, err
	}
	out := map[string]cpaWorkspaceDisabledStat{}
	for name, disabled := range disabledMap {
		short := cpaWorkspaceShortFromFilename(name)
		if short == "" {
			continue
		}
		st := out[short]
		st.Total++
		if disabled {
			st.Disabled++
		}
		out[short] = st
	}
	return out, nil
}

func normalizeCPAAuthFileName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func cpaAuthFileNamesFromList(body []byte) map[string]struct{} {
	names, _ := cpaAuthFileIndexFromList(body)
	return names
}

func cpaAuthFileIndexFromList(body []byte) (map[string]struct{}, map[string]bool) {
	names := map[string]struct{}{}
	disabled := map[string]bool{}
	if len(body) == 0 {
		return names, disabled
	}
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return names, disabled
	}
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case []any:
			for _, item := range value {
				walk(item)
			}
		case map[string]any:
			var name string
			for _, key := range []string{"name", "filename", "file_name", "path", "id"} {
				if candidate := normalizeCPAAuthFileName(stringFromAny(value[key])); candidate != "" {
					name = candidate
					break
				}
			}
			if name != "" {
				names[name] = struct{}{}
				if raw, ok := value["disabled"]; ok {
					flag, parsed := boolFromAny(raw)
					disabled[name] = parsed && flag
				} else if status := strings.ToLower(stringFromAny(value["status"])); status == "disabled" {
					disabled[name] = true
				} else if _, seen := disabled[name]; !seen {
					disabled[name] = false
				}
			}
			for _, key := range []string{"auth_files", "files", "data", "items"} {
				if nested, ok := value[key]; ok {
					walk(nested)
				}
			}
		case string:
			if name := normalizeCPAAuthFileName(value); name != "" {
				names[name] = struct{}{}
				if _, seen := disabled[name]; !seen {
					disabled[name] = false
				}
			}
		}
	}
	walk(decoded)
	return names, disabled
}

func cpaDeadWorkspaceShortsFromList(body []byte) map[string]struct{} {
	dead := map[string]struct{}{}
	if len(body) == 0 {
		return dead
	}
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return dead
	}
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case []any:
			for _, item := range value {
				walk(item)
			}
		case map[string]any:
			var name string
			for _, key := range []string{"name", "filename", "file_name"} {
				candidate := normalizeCPAAuthFileName(stringFromAny(value[key]))
				if strings.HasSuffix(candidate, ".json") {
					name = candidate
					break
				}
			}
			msg := stringFromAny(value["status_message"])
			if msg == "" {
				msg = stringFromAny(value["statusMessage"])
			}
			if name != "" && workspaceDeadText(msg) {
				if short := cpaWorkspaceShortFromFilename(name); short != "" {
					dead[short] = struct{}{}
				}
			}
			for _, key := range []string{"auth_files", "files", "data", "items"} {
				if nested, ok := value[key]; ok {
					walk(nested)
				}
			}
		}
	}
	walk(decoded)
	return dead
}

func (adapter *CustomerHubHTTPAdapter) rememberCPADeadWorkspaceShort(short string) {
	if adapter == nil {
		return
	}
	short = cpaWorkspaceShortID(short)
	if short == "" {
		return
	}
	adapter.authNamesMu.Lock()
	if adapter.authDeadShort == nil {
		adapter.authDeadShort = map[string]struct{}{}
	}
	adapter.authDeadShort[short] = struct{}{}
	adapter.authNamesMu.Unlock()
}

func (adapter *CustomerHubHTTPAdapter) cpaWorkspaceDead(workspaceID string) bool {
	if adapter == nil {
		return false
	}
	short := cpaWorkspaceShortID(workspaceID)
	if short == "" {
		return false
	}
	adapter.authNamesMu.Lock()
	_, ok := adapter.authDeadShort[short]
	adapter.authNamesMu.Unlock()
	return ok
}

func (adapter *CustomerHubHTTPAdapter) refreshCPADeadWorkspaces(ctx context.Context) error {
	if adapter == nil {
		return nil
	}
	_, _, err := adapter.loadCPAAuthFileIndex(ctx, true)
	return err
}

func cpaWorkspaceShortFromFilename(name string) string {
	name = normalizeCPAAuthFileName(name)
	name = strings.TrimSuffix(name, ".json")
	if name == "" {
		return ""
	}
	// CPA names add a stable seat discriminator after the shared display-name:
	// "product--remaining--workspaceShort--seat-<hash>". Recover the
	// penultimate part so disabled-ratio and 402/deactivated-workspace handling
	// still aggregate by workspace.
	if last := strings.LastIndex(name, "--"); last >= 0 && last+2 < len(name) {
		suffix := strings.TrimSpace(name[last+2:])
		if cpaSeatDiscriminator(suffix) {
			if previous := strings.LastIndex(name[:last], "--"); previous >= 0 && previous+2 < last {
				if workspaceShort := strings.TrimSpace(name[previous+2 : last]); workspaceShort != "" {
					return workspaceShort
				}
			}
		}
		// The first version of the delivery naming scheme did not have a
		// discriminator. Continue to parse its final workspace segment.
		return suffix
	}
	// Keep historical email.workspaceShort.json files observable for expiry,
	// disabled-ratio, and 402/deactivated-workspace handling.
	if idx := strings.LastIndexByte(name, '.'); idx >= 0 && idx+1 < len(name) {
		return name[idx+1:]
	}
	return ""
}

func cpaAuthFileNameInList(body []byte, want string) bool {
	want = normalizeCPAAuthFileName(want)
	if want == "" || len(body) == 0 {
		return false
	}
	_, ok := cpaAuthFileNamesFromList(body)[want]
	return ok
}

func (adapter *CustomerHubHTTPAdapter) newJSONRequest(ctx context.Context, method, pathname string, payload any) (*http.Request, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, adapter.endpoint(pathname), body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if adapter.config.HubType == "sub2api" {
		if adapter.usesSub2AdminJWT() && !adapter.prefersSub2APIKey() {
			token, err := adapter.sub2AdminAccessToken(ctx, "")
			if err != nil && strings.TrimSpace(adapter.config.APIKey) != "" && isSub2AdminLoginUnauthorized(err) {
				adapter.abandonSub2AdminJWT()
			} else if err != nil {
				return nil, err
			} else {
				request.Header.Set("Authorization", "Bearer "+token)
				return request, nil
			}
		}
		// Older Sub2 deployments accepted an x-api-key for management
		// endpoints. Also used when admin-login JWT is rejected.
		request.Header.Set("x-api-key", adapter.config.APIKey)
	} else {
		request.Header.Set("Authorization", "Bearer "+adapter.config.APIKey)
		request.Header.Set("X-Management-Key", adapter.config.APIKey)
	}
	return request, nil
}

func (adapter *CustomerHubHTTPAdapter) usesSub2AdminJWT() bool {
	return adapter != nil && adapter.config.HubType == "sub2api" &&
		strings.TrimSpace(adapter.config.AdminEmail) != "" &&
		strings.TrimSpace(adapter.config.AdminPassword) != ""
}

func (adapter *CustomerHubHTTPAdapter) prefersSub2APIKey() bool {
	if adapter == nil {
		return false
	}
	adapter.sub2AuthMu.Lock()
	defer adapter.sub2AuthMu.Unlock()
	return adapter.sub2PreferAPIKey
}

func (adapter *CustomerHubHTTPAdapter) abandonSub2AdminJWT() {
	if adapter == nil {
		return
	}
	adapter.sub2AuthMu.Lock()
	adapter.sub2PreferAPIKey = true
	adapter.sub2AccessToken = ""
	adapter.sub2AuthMu.Unlock()
}

func isSub2AdminLoginUnauthorized(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "http_401") || strings.Contains(message, "invalid_credentials")
}

// sub2AdminAccessToken returns an adapter-local JWT. rejectedToken is only
// supplied after a management request returned 401; it prevents concurrent
// requests from all re-logging-in after one of them has already refreshed the
// cache. No token is persisted or exposed through adapter configuration.
func (adapter *CustomerHubHTTPAdapter) sub2AdminAccessToken(ctx context.Context, rejectedToken string) (string, error) {
	if !adapter.usesSub2AdminJWT() {
		return "", errors.New("sub2 admin credentials are not configured")
	}
	adapter.sub2AuthMu.Lock()
	defer adapter.sub2AuthMu.Unlock()

	cached := strings.TrimSpace(adapter.sub2AccessToken)
	if cached != "" && (rejectedToken == "" || cached != rejectedToken) {
		return cached, nil
	}
	// A 401 proves the cached token is no longer accepted. Clear it before
	// logging in again so a later call cannot reuse it after a failed refresh.
	adapter.sub2AccessToken = ""
	token, err := adapter.loginSub2Admin(ctx)
	if err != nil {
		return "", err
	}
	adapter.sub2AccessToken = token
	return token, nil
}

// loginSub2Admin calls the public Sub2 login endpoint directly. It must not
// use newJSONRequest: that would attach a management token and recurse.
func (adapter *CustomerHubHTTPAdapter) loginSub2Admin(ctx context.Context) (string, error) {
	payload, err := json.Marshal(map[string]string{
		"email":    adapter.config.AdminEmail,
		"password": adapter.config.AdminPassword,
	})
	if err != nil {
		return "", errors.New("encode sub2 admin login request")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, adapter.endpoint(sub2AdminLoginPath), bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")

	response, err := adapter.client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// Do not include an arbitrary login response body here: some upstream
		// deployments echo submitted fields in diagnostics.
		return "", fmt.Errorf("sub2 admin login http_%d", response.StatusCode)
	}
	token, err := extractSub2AdminAccessToken(body)
	if err != nil {
		return "", err
	}
	return token, nil
}

func extractSub2AdminAccessToken(body []byte) (string, error) {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return "", errors.New("sub2 admin login returned invalid json")
	}
	if token := findSub2AdminAccessToken(decoded, 0); token != "" {
		return token, nil
	}
	return "", errors.New("sub2 admin login response omitted access token")
}

func findSub2AdminAccessToken(value any, depth int) string {
	if depth > 2 {
		return ""
	}
	object, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{"access_token", "accessToken", "token", "jwt"} {
		if token, ok := object[key].(string); ok && strings.TrimSpace(token) != "" {
			return strings.TrimSpace(token)
		}
	}
	for _, key := range []string{"data", "result"} {
		if token := findSub2AdminAccessToken(object[key], depth+1); token != "" {
			return token
		}
	}
	return ""
}

func (adapter *CustomerHubHTTPAdapter) endpoint(pathname string) string {
	parsed, _ := url.Parse(adapter.config.BaseURL)
	relative, _ := url.Parse(pathname)
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/" + strings.TrimLeft(path.Clean("/"+relative.Path), "/")
	parsed.RawQuery = relative.RawQuery
	parsed.Fragment = ""
	return parsed.String()
}

func (adapter *CustomerHubHTTPAdapter) doRaw(request *http.Request) (*http.Response, error) {
	return adapter.client.Do(request)
}

func (adapter *CustomerHubHTTPAdapter) do(request *http.Request) (*http.Response, []byte, error) {
	response, err := adapter.doRaw(request)
	if err != nil {
		return nil, nil, err
	}
	if adapter.shouldRetrySub2AdminUnauthorized(request, response) {
		// This is intentionally a single re-login/retry. Closing without reading
		// the first 401 is safe because its body is discarded and only the final
		// response is returned to the caller.
		_ = response.Body.Close()
		retry, retryErr := adapter.newSub2AdminRetryRequest(request)
		if retryErr != nil && strings.TrimSpace(adapter.config.APIKey) != "" && isSub2AdminLoginUnauthorized(retryErr) {
			adapter.abandonSub2AdminJWT()
			keyRetry, keyErr := adapter.newSub2APIKeyRetryRequest(request)
			if keyErr != nil {
				return nil, nil, retryErr
			}
			response, err = adapter.client.Do(keyRetry)
			if err != nil {
				return nil, nil, err
			}
		} else if retryErr != nil {
			return nil, nil, retryErr
		} else {
			response, err = adapter.client.Do(retry)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	if response != nil && response.StatusCode == http.StatusUnauthorized &&
		adapter.usesSub2AdminJWT() && !adapter.prefersSub2APIKey() && strings.TrimSpace(adapter.config.APIKey) != "" {
		_ = response.Body.Close()
		adapter.abandonSub2AdminJWT()
		keyRetry, keyErr := adapter.newSub2APIKeyRetryRequest(request)
		if keyErr == nil {
			response, err = adapter.client.Do(keyRetry)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	defer response.Body.Close()
	body, err := readCustomerHubResponseBody(response, customerHubBodyLimit)
	return response, body, err
}

func readCustomerHubResponseBody(response *http.Response, limit int64) ([]byte, error) {
	if response == nil || response.Body == nil {
		return nil, errors.New("customer Hub response body is unavailable")
	}
	if response.ContentLength > limit {
		return nil, &CustomerHubResponseTooLargeError{
			Limit:         limit,
			ContentLength: response.ContentLength,
		}
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if readErr != nil {
		return nil, readErr
	}
	if int64(len(body)) > limit {
		return nil, &CustomerHubResponseTooLargeError{
			Limit:         limit,
			ContentLength: response.ContentLength,
		}
	}
	return body, nil
}

func (adapter *CustomerHubHTTPAdapter) shouldRetrySub2AdminUnauthorized(request *http.Request, response *http.Response) bool {
	if !adapter.usesSub2AdminJWT() || request == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		return false
	}
	authorization := strings.TrimSpace(request.Header.Get("Authorization"))
	return strings.HasPrefix(strings.ToLower(authorization), "bearer ")
}

func (adapter *CustomerHubHTTPAdapter) newSub2AdminRetryRequest(request *http.Request) (*http.Request, error) {
	if request == nil {
		return nil, errors.New("sub2 retry request is nil")
	}
	retry := request.Clone(request.Context())
	if request.Body != nil {
		if request.GetBody == nil {
			return nil, errors.New("sub2 retry request body cannot be replayed")
		}
		body, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		retry.Body = body
		retry.GetBody = request.GetBody
	}
	staleToken := strings.TrimSpace(strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "))
	token, err := adapter.sub2AdminAccessToken(request.Context(), staleToken)
	if err != nil {
		return nil, err
	}
	retry.Header.Set("Authorization", "Bearer "+token)
	return retry, nil
}

func (adapter *CustomerHubHTTPAdapter) newSub2APIKeyRetryRequest(request *http.Request) (*http.Request, error) {
	if request == nil {
		return nil, errors.New("sub2 api-key retry request is nil")
	}
	retry := request.Clone(request.Context())
	if request.Body != nil {
		if request.GetBody == nil {
			return nil, errors.New("sub2 api-key retry request body cannot be replayed")
		}
		body, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		retry.Body = body
		retry.GetBody = request.GetBody
	}
	retry.Header.Del("Authorization")
	retry.Header.Set("x-api-key", adapter.config.APIKey)
	return retry, nil
}

func extractHubGroups(body []byte) []CustomerHubGroup {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil
	}
	candidates := []any{decoded}
	if root, ok := decoded.(map[string]any); ok {
		for _, key := range []string{"data", "groups", "items"} {
			if value, exists := root[key]; exists {
				candidates = append(candidates, value)
				if nested, ok := value.(map[string]any); ok {
					for _, nestedKey := range []string{"groups", "items"} {
						if nestedValue, exists := nested[nestedKey]; exists {
							candidates = append(candidates, nestedValue)
						}
					}
				}
			}
		}
	}
	for _, candidate := range candidates {
		array, ok := candidate.([]any)
		if !ok {
			continue
		}
		groups := make([]CustomerHubGroup, 0, len(array))
		for _, item := range array {
			object, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id := intFromAny(object["id"])
			if id == 0 {
				id = intFromAny(object["group_id"])
			}
			name := stringFromAny(object["name"])
			if name == "" {
				name = stringFromAny(object["title"])
			}
			if name == "" {
				name = stringFromAny(object["label"])
			}
			if name == "" {
				name = stringFromAny(object["group_name"])
			}
			if name == "" {
				name = stringFromAny(object["display_name"])
			}
			description := stringFromAny(object["description"])
			if id != 0 || name != "" {
				groups = append(groups, CustomerHubGroup{ID: id, Name: name, Description: description})
			}
		}
		return groups
	}
	return nil
}

func sub2ImportName(raw json.RawMessage, item SupplyDeliveryItem) string {
	_ = raw
	return hubDeliveryAccountName(item)
}

// hubDeliveryAccountName is the customer-visible Hub name shared by Sub2 and
// CPA: "product--remaining--workspaceShort". EffectiveSeconds is frozen at
// delivery time so retries and credential repushes keep the same name.
func hubDeliveryAccountName(item SupplyDeliveryItem) string {
	productName := sanitizeHubDeliveryNameSegment(item.ProductName)
	if productName == "" {
		productName = "商品"
	}
	workspaceShort := cpaWorkspaceShortID(item.WorkspaceID)
	if workspaceShort == "" {
		workspaceShort = "unknown"
	}
	return productName + "--" + formatSub2ImportRemaining(hubDeliveryRemainingSeconds(item)) + "--" + workspaceShort
}

func hubDeliveryRemainingSeconds(item SupplyDeliveryItem) int {
	seconds := item.EffectiveSeconds
	if seconds <= 0 && !item.ReferenceAt.IsZero() && item.ExpiresAt.After(item.ReferenceAt) {
		seconds = int(item.ExpiresAt.Sub(item.ReferenceAt) / time.Second)
	}
	return seconds
}

func sanitizeHubDeliveryNameSegment(value string) string {
	value = strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	value = strings.NewReplacer(
		"/", "-", "\\", "-", "\x00", "",
		":", "-", "*", "-", "?", "-", "\"", "-",
		"<", "-", ">", "-", "|", "-",
	).Replace(value)
	runes := []rune(value)
	if len(runes) > 72 {
		value = string(runes[:72])
	}
	return strings.Trim(value, " .-")
}

func formatSub2ImportRemaining(seconds int) string {
	if seconds <= 0 {
		return "已到期"
	}
	hours := seconds / 3600
	seconds %= 3600
	minutes := seconds / 60
	seconds %= 60
	var builder strings.Builder
	if hours > 0 {
		_, _ = fmt.Fprintf(&builder, "%d小时", hours)
	}
	if minutes > 0 {
		_, _ = fmt.Fprintf(&builder, "%d分钟", minutes)
	}
	if seconds > 0 {
		_, _ = fmt.Fprintf(&builder, "%d秒", seconds)
	}
	return builder.String()
}

func sub2ImportReference(name string, body []byte) string {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err == nil {
		for _, key := range []string{"id", "account_id", "external_reference"} {
			if value := stringFromAny(parsed[key]); value != "" {
				return value
			}
		}
		if data, ok := parsed["data"].(map[string]any); ok {
			for _, key := range []string{"id", "account_id", "external_reference"} {
				if value := stringFromAny(data[key]); value != "" {
					return value
				}
			}
		}
	}
	return name
}

func cpaFilename(raw []byte, item SupplyDeliveryItem) string {
	if override := trustedCPAFileNameOverride(item.CPAFileNameOverride); override != "" {
		return override
	}
	var file struct {
		Email     string `json:"email"`
		AccountID string `json:"account_id"`
	}
	_ = json.Unmarshal(raw, &file)
	if strings.TrimSpace(item.Email) == "" {
		item.Email = strings.TrimSpace(file.Email)
	}
	if strings.TrimSpace(item.WorkspaceID) == "" {
		item.WorkspaceID = strings.TrimSpace(file.AccountID)
	}
	filename := hubDeliveryAccountName(item)
	if discriminator := cpaAccountDiscriminator(item); discriminator != "" {
		filename += "--" + discriminator
	}
	return filename + ".json"
}

// cpaAccountDiscriminator differentiates CPA's file-backed account names
// without leaking the customer's email. IdentityID is stable across reauth and
// delivery retries; email or delivery item ID only act as legacy fallbacks.
func cpaAccountDiscriminator(item SupplyDeliveryItem) string {
	identity := strings.TrimSpace(item.IdentityID)
	if identity == "" {
		identity = normalizedEmail(item.Email)
	}
	if identity == "" {
		identity = strings.TrimSpace(item.ID)
	}
	if identity == "" {
		return ""
	}
	return "seat-" + sha256Hex([]byte(strings.ToLower(identity)))[:10]
}

func cpaSeatDiscriminator(value string) bool {
	if !strings.HasPrefix(value, "seat-") || len(value) != len("seat-")+10 {
		return false
	}
	for _, character := range value[len("seat-"):] {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func trustedCPAFileNameOverride(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || !strings.HasSuffix(strings.ToLower(value), ".json") || strings.ContainsAny(value, "/\\\x00\r\n") {
		return ""
	}
	return value
}

// ValidateSupplyImportBatch rejects the remaining exact CPA filename
// collisions before any upload starts. CPA adds a stable seat discriminator,
// but the guard remains a final protection against malformed or duplicate
// identity records in the file-backed auth store.
func (adapter *CustomerHubHTTPAdapter) ValidateSupplyImportBatch(items []SupplyDeliveryItem) error {
	if adapter == nil || !strings.EqualFold(adapter.config.HubType, "cpa") {
		return nil
	}
	seen := make(map[string]string, len(items))
	for _, item := range items {
		filename := normalizeCPAAuthFileName(cpaFilename(item.CPAAuthFile, item))
		if filename == "" {
			continue
		}
		if previousID, exists := seen[filename]; exists && previousID != item.ID {
			return fmt.Errorf("CPA Hub account name collision: delivery items %q and %q both map to %q", previousID, item.ID, filename)
		}
		seen[filename] = item.ID
	}
	return nil
}

func trimHubBody(body []byte, fallback string) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		text = fallback
	}
	if len(text) > 300 {
		text = text[:300]
	}
	return text
}

func intFromAny(value any) int {
	switch v := value.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		parsed, _ := v.Int64()
		return int(parsed)
	case string:
		var parsed int
		_, _ = fmt.Sscanf(v, "%d", &parsed)
		return parsed
	default:
		return 0
	}
}

func stringFromAny(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case fmt.Stringer:
		return strings.TrimSpace(v.String())
	default:
		return ""
	}
}

func CPAAuthorizationHeaderForTest(key string) string {
	return "Bearer " + key
}

func ExtractCPAArchiveFilesForTest(payload []byte) ([]string, error) {
	reader, err := zip.NewReader(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(reader.File))
	for _, file := range reader.File {
		files = append(files, file.Name)
	}
	return files, nil
}
