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
	sub2GroupsPath            = "/api/v1/admin/groups"
	sub2HealthPath            = "/api/v1/admin/accounts"
	sub2ConcurrencyPath       = "/api/v1/admin/ops/concurrency"
	sub2UsageOverviewPath     = "/api/v1/admin/ops/dashboard/overview"
	cpaAuthFilesPath          = "/v0/management/auth-files"
	cpaAuthFilesStatusPath    = "/v0/management/auth-files/status"
	cpaAuthFileProbeName      = "__codexflow_probe__.json"
	cpaAuthNamesCacheTTL      = 15 * time.Second
	customerHubBodyLimit      = int64(8 << 20)
	// A named GET must stay tiny. A 1MiB unfiltered list is the hang we are
	// avoiding; treat oversized bodies as "filter ignored" instead of buffering.
	cpaAuthFileByNameBodyLimit = int64(64 << 10)
)

var errCPAAuthNameFilterIgnored = errors.New("cpa auth-files name filter ignored")

const customerHubUsageWindow = time.Hour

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
	InternalID                      string
	HubID                           string
	HubType                         string
	BaseURL                         string
	APIKey                          string
	GroupIDs                        []int
	MonitorGroupID                  int
	MonitorGroupName                string
	AccountConcurrency              int
	AccountPriority                 int
	AccountLoadFactor               int
	ImportModels                    []string
	OpenAIPassthrough               bool
	OpenAILongContextBillingEnabled bool
	MonitorIntervalSeconds          int
	UpdateExisting                  bool
	Sub2ProxyID                     *int64
	// Internal generation evidence for an automatic-replenishment direct
	// fallback. It is not serialized into the Hub import payload.
	Sub2ProxyFallbackFromID *int64
	LivePushEnabled         bool
	PersistMonitorGroup     func(ctx context.Context, groupID int, name string) error
}

type CustomerHubCapacitySnapshot struct {
	// Available mirrors the Hub's native scheduling condition and is used by
	// replenishment decisions. NormalAvailable is the customer-facing, more
	// conservative view: it excludes every account whose explicit expiry has
	// passed, even if the Hub was manually configured to keep it schedulable.
	Available int `json:"available"`
	// CurrentAvailable is the current normal, schedulable count. Available is
	// retained for the native Hub projection used by older callers.
	CurrentAvailable       *int       `json:"current_available,omitempty"`
	NormalAvailable        int        `json:"normal_available"`
	ExpiredAccounts        int        `json:"expired_accounts"`
	ExpiryOverrideAccounts int        `json:"expiry_override_accounts"`
	NonNormalAccounts      int        `json:"non_normal_accounts"`
	TemporarilyUnavailable int        `json:"temporarily_unavailable_accounts"`
	UnknownExpiryAccounts  int        `json:"unknown_expiry_accounts"`
	ExpiringWithin24Hours  int        `json:"expiring_within_24_hours"`
	NextExpiryAt           *time.Time `json:"next_expiry_at,omitempty"`
	SupplyUntilAt          *time.Time `json:"supply_until_at,omitempty"`
	SupplyHorizonOpenEnded bool       `json:"supply_horizon_open_ended"`
	SupplyHorizonUnknown   bool       `json:"supply_horizon_unknown"`
	// These fields only exist while a sanitized aggregate is being assembled.
	// They are never serialized, persisted, or exposed to a customer.
	NormalExpiryTimes         []time.Time                `json:"-"`
	NormalSupplyEvents        []customerHubSupplyEvent   `json:"-"`
	NonExpiringNormalAccounts int                        `json:"-"`
	ObservedAt                time.Time                  `json:"observed_at"`
	Status                    string                     `json:"status"`
	Note                      string                     `json:"note"`
	Approximate               bool                       `json:"approximate"`
	UsageTrend                *CustomerHubTokenTrend     `json:"usage_trend,omitempty"`
	SupplyForecast            *CustomerHubSupplyForecast `json:"supply_forecast,omitempty"`
}

// CustomerHubUsageSnapshot is a sanitized aggregate for one saved Sub2
// monitor group. It intentionally carries no account identifier, endpoint,
// or OAuth quota information.
type CustomerHubUsageSnapshot struct {
	ObservedAt    time.Time
	WindowStart   time.Time
	WindowEnd     time.Time
	RequestCount  int64
	TokenConsumed int64
}

type sub2CapacityBreakdown struct {
	Available                 int
	NormalAvailable           int
	ExpiredAccounts           int
	ExpiryOverrideAccounts    int
	NonNormalAccounts         int
	TemporarilyUnavailable    int
	UnknownExpiryAccounts     int
	ExpiringWithin24Hours     int
	Total                     int
	Pages                     int
	Exact                     bool
	NextExpiryAt              *time.Time
	SupplyUntilAt             *time.Time
	SupplyHorizonOpenEnded    bool
	SupplyHorizonUnknown      bool
	NormalExpiryTimes         []time.Time
	NonExpiringNormalAccounts int
}

// CustomerHubConcurrencySnapshot contains a measurement returned by the Hub,
// not the customer-configured per-account concurrency ceiling. Keeping those
// concepts separate prevents a static configuration value from being presented
// as live utilization.
type CustomerHubConcurrencySnapshot struct {
	Active             int       `json:"active"`
	Capacity           int       `json:"capacity"`
	UtilizationPercent int       `json:"utilization_percent"`
	ObservedAt         time.Time `json:"observed_at"`
}

type CustomerHubGroup struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	IsExclusive *bool  `json:"is_exclusive,omitempty"`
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

	monitorGroupMu        sync.Mutex
	monitorGroupAttempted bool
	monitorGroup          CustomerHubGroup
	monitorGroupErr       error

	// Per-name CPA auth-file lookups. Never cache or fetch the full management
	// list: that path hangs once a warehouse has ~1000 files with recent_requests.
	authNamesMu        sync.Mutex
	authNames          map[string]struct{}
	authLookups        map[string]cpaAuthFileLookup
	authLookupInflight map[string]*cpaAuthNameFlight
	authDeadShort      map[string]struct{}
}

type cpaAuthFileLookup struct {
	present   bool
	disabled  bool
	fetchedAt time.Time
}

type cpaAuthNameFlight struct {
	done     chan struct{}
	present  bool
	disabled bool
	err      error
}

func NewCustomerHubHTTPAdapter(config CustomerHubAdapterConfig, client *http.Client) (*CustomerHubHTTPAdapter, error) {
	config.HubType = strings.ToLower(strings.TrimSpace(config.HubType))
	config.BaseURL = strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	config.APIKey = strings.TrimSpace(config.APIKey)
	if config.HubType != "sub2api" && config.HubType != "cpa" {
		return nil, ErrCustomerHub
	}
	if _, err := normalizeHubBaseURL(config.BaseURL); err != nil {
		return nil, err
	}
	if config.APIKey == "" {
		return nil, errors.New("hub admin api key is required for outbound adapter")
	}
	if config.AccountConcurrency <= 0 {
		config.AccountConcurrency = 20
	}
	config.AccountPriority = normalizeHubAccountPriority(config.AccountPriority)
	config.AccountLoadFactor = normalizeCustomerHubAccountLoadFactor(config.AccountLoadFactor)
	config.MonitorIntervalSeconds = normalizeCustomerHubMonitorInterval(config.MonitorIntervalSeconds)
	var err error
	if config.ImportModels, err = normalizeCustomerHubImportModels(config.ImportModels); err != nil {
		return nil, ErrCustomerHub
	}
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
	if adapter.config.HubType == "cpa" {
		response, body, err := adapter.doCPAAuthFileNameGET(ctx, cpaAuthFileProbeName)
		if err != nil {
			if errors.Is(err, errCPAAuthNameFilterIgnored) {
				return CustomerHubProbeResult{OK: false, Status: "uncertain", Note: err.Error()}, nil
			}
			return CustomerHubProbeResult{}, err
		}
		ok := response.StatusCode >= 200 && response.StatusCode < 300
		status := "valid_live"
		note := trimHubBody(body, response.Status)
		if !ok {
			status, note = classifyHubManagementFailure(response.StatusCode, note)
			return CustomerHubProbeResult{StatusCode: response.StatusCode, OK: ok, Status: status, Note: note}, nil
		}
		if _, _, parseErr := parseCPAAuthFileByName(body, cpaAuthFileProbeName); parseErr != nil {
			return CustomerHubProbeResult{
				StatusCode: response.StatusCode, OK: false, Status: "uncertain",
				Note: parseErr.Error(),
			}, nil
		}
		return CustomerHubProbeResult{
			StatusCode: response.StatusCode, OK: true, Status: "valid_live",
			Note: "cpa management name lookup ok",
		}, nil
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2HealthPath+"?limit=1", nil)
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
		return CustomerHubProbeResult{StatusCode: response.StatusCode, OK: ok, Status: status, Note: note}, nil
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
		// A persisted monitor group is already the read scope. Avoid re-running
		// the bootstrap/ownership path on every sampler tick; it can write Hub
		// metadata and requires a stable connection id. Only legacy connections
		// without a saved group use the bootstrap path.
		if adapter.config.MonitorGroupID <= 0 {
			if _, err := adapter.EnsureMonitorGroup(ctx); err != nil {
				return CustomerHubCapacitySnapshot{}, err
			}
		}
		return adapter.snapshotSub2Capacity(ctx, now, forecastLead)
	}
	return cpaUnsampledCapacitySnapshot(now), nil
}

func cpaUnsampledCapacitySnapshot(now time.Time) CustomerHubCapacitySnapshot {
	now = now.UTC()
	return CustomerHubCapacitySnapshot{
		// Do not GET the CPA auth-files list. A nil current count is "not sampled",
		// distinct from a measured zero, and must not drive watermark purchases.
		SupplyHorizonUnknown: true,
		ObservedAt:           now,
		Status:               "available",
		Note:                 "cpa capacity is not sampled from the auth-files list",
		UsageTrend:           customerHubUnsupportedUsageTrend(now, "cpa_usage_endpoint_unsupported"),
		SupplyForecast:       customerHubUnsupportedSupplyForecast(now, "cpa_supply_forecast_unsupported"),
	}
}

// SnapshotConcurrency reads the optional Sub2 operations-concurrency endpoint.
// It intentionally accepts only explicit active/capacity field pairs. If a Hub
// does not implement this API or returns an unknown schema, callers must treat
// utilization as unavailable instead of deriving it from local configuration.
func (adapter *CustomerHubHTTPAdapter) SnapshotConcurrency(ctx context.Context, now time.Time) (CustomerHubConcurrencySnapshot, error) {
	if adapter == nil {
		return CustomerHubConcurrencySnapshot{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType != "sub2api" {
		return CustomerHubConcurrencySnapshot{}, errors.New("hub concurrency is unsupported")
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2ConcurrencyPath, nil)
	if err != nil {
		return CustomerHubConcurrencySnapshot{}, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubConcurrencySnapshot{}, err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return CustomerHubConcurrencySnapshot{}, fmt.Errorf("hub concurrency http_%d", response.StatusCode)
	}
	active, capacity, ok := parseSub2ConcurrencySnapshot(body)
	if !ok {
		return CustomerHubConcurrencySnapshot{}, errors.New("hub concurrency response did not include an explicit active/capacity pair")
	}
	// A total of zero or a count beyond capacity is not a trustworthy live
	// metric. Reject it rather than clamping and triggering purchases on it.
	if capacity < 1 || active < 0 || active > capacity {
		return CustomerHubConcurrencySnapshot{}, errors.New("hub concurrency response is outside valid bounds")
	}
	return CustomerHubConcurrencySnapshot{
		Active:             active,
		Capacity:           capacity,
		UtilizationPercent: (active*100 + capacity - 1) / capacity,
		ObservedAt:         now.UTC(),
	}, nil
}

func parseSub2ConcurrencySnapshot(body []byte) (active, capacity int, ok bool) {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return 0, 0, false
	}
	objects := make([]map[string]any, 0, 2)
	if root, valid := decoded.(map[string]any); valid {
		objects = append(objects, root)
		if data, valid := root["data"].(map[string]any); valid {
			objects = append(objects, data)
		}
	}
	for _, object := range objects {
		for _, pair := range [][2]string{
			{"active", "capacity"},
			{"active_connections", "max_connections"},
			{"in_use", "capacity"},
			{"used", "total"},
			{"current", "limit"},
		} {
			candidateActive, activeOK := nonNegativeIntFromAny(object[pair[0]])
			candidateCapacity, capacityOK := nonNegativeIntFromAny(object[pair[1]])
			if activeOK && capacityOK {
				return candidateActive, candidateCapacity, true
			}
		}
	}
	return 0, 0, false
}

// SnapshotUsage reads the Hub's own rolling one-hour aggregate for the saved
// monitor group. TokenConsumed is traffic metering from Sub2, not an OAuth
// balance or a promise about the remaining upstream quota.
func (adapter *CustomerHubHTTPAdapter) SnapshotUsage(ctx context.Context, now time.Time) (CustomerHubUsageSnapshot, error) {
	if adapter == nil {
		return CustomerHubUsageSnapshot{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType != "sub2api" {
		return CustomerHubUsageSnapshot{}, errors.New("hub usage is unsupported")
	}
	if adapter.config.MonitorGroupID <= 0 {
		return CustomerHubUsageSnapshot{}, errors.New(errSub2MonitorGroupNotReady)
	}
	query := url.Values{}
	query.Set("time_range", "1h")
	query.Set("platform", "openai")
	query.Set("group_id", fmt.Sprintf("%d", adapter.config.MonitorGroupID))
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2UsageOverviewPath+"?"+query.Encode(), nil)
	if err != nil {
		return CustomerHubUsageSnapshot{}, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubUsageSnapshot{}, err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return CustomerHubUsageSnapshot{}, fmt.Errorf("hub usage http_%d", response.StatusCode)
	}
	return parseSub2UsageOverview(body, now.UTC())
}

func parseSub2UsageOverview(body []byte, observedAt time.Time) (CustomerHubUsageSnapshot, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var decoded map[string]any
	if err := decoder.Decode(&decoded); err != nil {
		return CustomerHubUsageSnapshot{}, err
	}
	if code, exists := decoded["code"]; exists {
		value, ok := int64FromAny(code)
		if !ok || value != 0 {
			return CustomerHubUsageSnapshot{}, errors.New("hub usage response returned a nonzero code")
		}
	}
	if success, exists := decoded["success"]; exists {
		value, ok := boolFromAny(success)
		if !ok || !value {
			return CustomerHubUsageSnapshot{}, errors.New("hub usage response returned success=false")
		}
	}
	data, ok := decoded["data"].(map[string]any)
	if !ok {
		return CustomerHubUsageSnapshot{}, errors.New("hub usage response did not include data")
	}
	requests, requestsOK := int64FromAny(data["request_count_total"])
	tokens, tokensOK := int64FromAny(data["token_consumed"])
	start := hubExpiryTime(data["start_time"])
	end := hubExpiryTime(data["end_time"])
	if !requestsOK || !tokensOK || start == nil || end == nil || !end.After(*start) {
		return CustomerHubUsageSnapshot{}, errors.New("hub usage response did not include a valid aggregate window")
	}
	// The requested interval is one hour. A wildly different server-side
	// window would make the derived rate misleading, so reject it instead of
	// silently displaying an arbitrary result.
	if duration := end.Sub(*start); duration < time.Minute || duration > 2*customerHubUsageWindow {
		return CustomerHubUsageSnapshot{}, errors.New("hub usage response window is outside the requested range")
	}
	return CustomerHubUsageSnapshot{
		ObservedAt: observedAt.UTC(), WindowStart: start.UTC(), WindowEnd: end.UTC(),
		RequestCount: requests, TokenConsumed: tokens,
	}, nil
}

func (adapter *CustomerHubHTTPAdapter) snapshotSub2CapacityLegacy(ctx context.Context, now time.Time, forecastLead time.Duration) (CustomerHubCapacitySnapshot, error) {
	const pageSize = 100
	monitorGroupID := adapter.config.MonitorGroupID
	if monitorGroupID <= 0 {
		return CustomerHubCapacitySnapshot{}, errors.New(errSub2MonitorGroupNotReady)
	}
	now = now.UTC()
	cutoff := now.Add(max(forecastLead, 0))
	total := 0
	pages := 1
	currentBreakdown := sub2CapacityBreakdown{Exact: true}
	projectedBreakdown := sub2CapacityBreakdown{Exact: true}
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
		pageBreakdown, err := parseSub2CapacityBreakdown(body, now, now)
		if err != nil {
			return CustomerHubCapacitySnapshot{}, err
		}
		projectedPage, err := parseSub2CapacityBreakdown(body, now, cutoff)
		if err != nil {
			return CustomerHubCapacitySnapshot{}, err
		}
		if page == 1 {
			total = pageBreakdown.Total
			pages = pageBreakdown.Pages
			if pages < 1 {
				pages = max(1, (total+pageSize-1)/pageSize)
			}
			if pages > 1000 {
				return CustomerHubCapacitySnapshot{}, errors.New("hub capacity pagination exceeds safety limit")
			}
		}
		mergeSub2CapacityBreakdown(&currentBreakdown, pageBreakdown)
		mergeSub2CapacityBreakdown(&projectedBreakdown, projectedPage)
	}
	currentNormal := currentBreakdown.NormalAvailable
	exactForecast := currentBreakdown.Exact && !currentBreakdown.SupplyHorizonUnknown
	supply := buildCustomerHubSupplyForecast(now, forecastLead, currentNormal, currentBreakdown.NormalExpiryTimes, exactForecast)
	nativeAvailable := currentBreakdown.Available
	if forecastLead > 0 {
		nativeAvailable = projectedBreakdown.Available
	}
	note := fmt.Sprintf("live sub2 monitor_group=%d schedulable=%d normal=%d total=%d", monitorGroupID, nativeAvailable, currentNormal, total)
	if forecastLead > 0 {
		note += fmt.Sprintf(" expires_after=%s", cutoff.Format(time.RFC3339))
	}
	if !currentBreakdown.Exact {
		note += " (approximate: account schema fields were skipped)"
	}
	current := currentNormal
	return CustomerHubCapacitySnapshot{
		Available: nativeAvailable, CurrentAvailable: &current, NormalAvailable: currentNormal,
		ExpiredAccounts: currentBreakdown.ExpiredAccounts, ExpiryOverrideAccounts: currentBreakdown.ExpiryOverrideAccounts,
		NonNormalAccounts: currentBreakdown.NonNormalAccounts, TemporarilyUnavailable: currentBreakdown.TemporarilyUnavailable,
		UnknownExpiryAccounts: currentBreakdown.UnknownExpiryAccounts, ExpiringWithin24Hours: currentBreakdown.ExpiringWithin24Hours,
		NextExpiryAt: currentBreakdown.NextExpiryAt, SupplyUntilAt: currentBreakdown.SupplyUntilAt,
		SupplyHorizonOpenEnded: currentBreakdown.SupplyHorizonOpenEnded, SupplyHorizonUnknown: currentBreakdown.SupplyHorizonUnknown,
		NormalExpiryTimes: currentBreakdown.NormalExpiryTimes, NonExpiringNormalAccounts: currentBreakdown.NonExpiringNormalAccounts,
		ObservedAt: now, Status: "available", Note: note, Approximate: !currentBreakdown.Exact,
		SupplyForecast: &supply,
	}, nil
}

// parseSub2CapacityPage remains as a narrow compatibility wrapper for the
// existing policy tests. New callers need the full breakdown so the customer
// panel can explain why a visible account was excluded.
func parseSub2CapacityPage(body []byte, cutoff time.Time, _ bool) (available, total, pages int, exact bool, err error) {
	breakdown, err := parseSub2CapacityBreakdown(body, cutoff.UTC(), cutoff.UTC())
	if err != nil {
		return 0, 0, 0, false, err
	}
	return breakdown.Available, breakdown.Total, breakdown.Pages, breakdown.Exact, nil
}

func parseSub2CapacityBreakdown(body []byte, now, at time.Time) (sub2CapacityBreakdown, error) {
	var result sub2CapacityBreakdown
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return result, err
	}
	data, ok := decoded["data"].(map[string]any)
	if !ok {
		data = decoded
	}
	result.Total, ok = func() (int, bool) {
		for _, key := range []string{"total", "total_count"} {
			if count, valid := nonNegativeIntFromAny(data[key]); valid {
				return count, true
			}
		}
		return 0, false
	}()
	if !ok {
		return result, errors.New("sub2 capacity response did not include data.total")
	}
	result.Pages, _ = nonNegativeIntFromAny(data["pages"])
	result.Exact = true
	items, ok := data["items"].([]any)
	if !ok {
		if result.Total > 0 {
			result.Exact = false
		}
		return result, nil
	}
	now = now.UTC()
	at = at.UTC()
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			result.Exact = false
			result.NonNormalAccounts++
			continue
		}
		status := strings.ToLower(strings.TrimSpace(stringFromAny(item["status"])))
		if status != "active" {
			result.NonNormalAccounts++
			if status == "" {
				result.Exact = false
			}
			continue
		}
		schedulable, exists := boolFromAny(item["schedulable"])
		if !exists {
			result.Exact = false
			result.NonNormalAccounts++
			continue
		}
		if !schedulable {
			result.NonNormalAccounts++
			continue
		}
		blocked, blockExact := sub2AccountTemporarilyBlockedAt(item, at)
		if !blockExact {
			result.Exact = false
		}
		if blocked {
			result.TemporarilyUnavailable++
			continue
		}
		expiryRaw, expiryPresent := item["expires_at"]
		if !expiryPresent {
			result.Exact = false
			result.UnknownExpiryAccounts++
			result.SupplyHorizonUnknown = true
			continue
		}
		if expiryRaw == nil {
			result.Available++
			result.NormalAvailable++
			result.SupplyHorizonOpenEnded = true
			result.NonExpiringNormalAccounts++
			continue
		}
		expiresAt := hubExpiryTime(expiryRaw)
		if expiresAt == nil {
			result.Exact = false
			result.UnknownExpiryAccounts++
			result.SupplyHorizonUnknown = true
			continue
		}
		autoPause, autoPauseKnown := boolFromAny(item["auto_pause_on_expired"])
		if !autoPauseKnown {
			// Sub2 defaults this control to true. Fail safely while making the
			// compatibility uncertainty visible to the caller.
			autoPause = true
			result.Exact = false
		}
		if !expiresAt.After(at) && autoPause {
			if !expiresAt.After(now) {
				result.ExpiredAccounts++
			}
			continue
		}

		// This account meets the Hub's native scheduling condition. The
		// customer-facing "normal" count deliberately excludes every past
		// expiry, including an explicit manual scheduling override.
		result.Available++
		if !expiresAt.After(now) {
			result.ExpiryOverrideAccounts++
			result.SupplyHorizonUnknown = true
			continue
		}
		result.NormalAvailable++
		result.NormalExpiryTimes = append(result.NormalExpiryTimes, expiresAt.UTC())
		if expiresAt.Before(now.Add(24*time.Hour)) || expiresAt.Equal(now.Add(24*time.Hour)) {
			result.ExpiringWithin24Hours++
		}
		if result.NextExpiryAt == nil || expiresAt.Before(*result.NextExpiryAt) {
			value := expiresAt.UTC()
			result.NextExpiryAt = &value
		}
		if result.SupplyUntilAt == nil || expiresAt.After(*result.SupplyUntilAt) {
			value := expiresAt.UTC()
			result.SupplyUntilAt = &value
		}
	}
	return result, nil
}

func sub2AccountTemporarilyBlockedAt(item map[string]any, at time.Time) (blocked, exact bool) {
	exact = true
	for _, key := range []string{"rate_limit_reset_at", "overload_until", "temp_unschedulable_until"} {
		raw, exists := item[key]
		if !exists || raw == nil {
			continue
		}
		until := hubExpiryTime(raw)
		if until == nil {
			exact = false
			continue
		}
		if until.After(at) {
			blocked = true
		}
	}
	return blocked, exact
}

func mergeSub2CapacityBreakdown(target *sub2CapacityBreakdown, page sub2CapacityBreakdown) {
	if target == nil {
		return
	}
	target.Available += page.Available
	target.NormalAvailable += page.NormalAvailable
	target.ExpiredAccounts += page.ExpiredAccounts
	target.ExpiryOverrideAccounts += page.ExpiryOverrideAccounts
	target.NonNormalAccounts += page.NonNormalAccounts
	target.TemporarilyUnavailable += page.TemporarilyUnavailable
	target.UnknownExpiryAccounts += page.UnknownExpiryAccounts
	target.ExpiringWithin24Hours += page.ExpiringWithin24Hours
	target.Exact = target.Exact && page.Exact
	target.SupplyHorizonOpenEnded = target.SupplyHorizonOpenEnded || page.SupplyHorizonOpenEnded
	target.SupplyHorizonUnknown = target.SupplyHorizonUnknown || page.SupplyHorizonUnknown
	target.NormalExpiryTimes = append(target.NormalExpiryTimes, page.NormalExpiryTimes...)
	target.NonExpiringNormalAccounts += page.NonExpiringNormalAccounts
	if page.NextExpiryAt != nil && (target.NextExpiryAt == nil || page.NextExpiryAt.Before(*target.NextExpiryAt)) {
		value := page.NextExpiryAt.UTC()
		target.NextExpiryAt = &value
	}
	if page.SupplyUntilAt != nil && (target.SupplyUntilAt == nil || page.SupplyUntilAt.After(*target.SupplyUntilAt)) {
		value := page.SupplyUntilAt.UTC()
		target.SupplyUntilAt = &value
	}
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
		if errors.Is(err, ErrSub2MonitorGroupPrivacyUnconfirmed) {
			return SupplyImportReceipt{}, retryableSub2MonitorGroupError(err)
		}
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
	payload := BuildSub2ImportPayloadWithHubSettings(
		content, name, groupIDs,
		adapter.config.AccountConcurrency, adapter.config.AccountPriority, false,
		adapter.config.AccountLoadFactor, adapter.config.ImportModels, adapter.config.OpenAIPassthrough,
		adapter.config.OpenAILongContextBillingEnabled,
		adapter.config.Sub2ProxyID,
	)
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, sub2ImportPath, payload)
	if err != nil {
		return SupplyImportReceipt{}, err
	}
	request.Header.Set("Idempotency-Key", operation.IdempotencyKey)
	response, body, err := adapter.do(request)
	if err != nil {
		return SupplyImportReceipt{}, ErrSupplyOperationUncertain
	}
	if response.StatusCode == http.StatusConflict {
		// Duplicate / already-imported seats must not stay retryable. A 409
		// means the Hub already has this account; treating it as failure is
		// what froze customer UI on 正在推送 N/N-1.
		return sub2ImportAlreadyPresent(name, body), nil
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
		if outcome.Skipped > 0 && outcome.Created == 0 && outcome.Updated == 0 {
			return SupplyImportReceipt{ExternalReference: name}, nil
		}
		return SupplyImportReceipt{}, fmt.Errorf("%w: sub2 import omitted account_id", ErrSupplyOperationUncertain)
	}
	// Sub2 create often names the row from email and ignores import `name`.
	// Always PUT the delivery name (product--remaining--wsShort) after import.
	if err := adapter.updateSub2AccountName(ctx, outcome.AccountID, name); err != nil {
		log.Printf("customer hub sub2 rename skipped hub_public_id=%s: %v", strings.TrimSpace(adapter.config.HubID), err)
	}
	if err := adapter.healSub2AccountMonitorMembership(ctx, outcome.AccountID, name); err != nil {
		log.Printf("customer hub sub2 monitor membership skipped hub_public_id=%s: %v", strings.TrimSpace(adapter.config.HubID), err)
	}
	if err := adapter.forceEnableSub2Account(ctx, outcome.AccountID); err != nil {
		if isSub2AccountNotFound(err) {
			return SupplyImportReceipt{}, fmt.Errorf("%w: sub2 account deleted before schedulable", err)
		}
		return SupplyImportReceipt{}, err
	}
	receipt := SupplyImportReceipt{ExternalReference: name}
	receipt.AccountID = outcome.AccountID
	return receipt, nil
}

func sub2ImportAlreadyPresent(name string, body []byte) SupplyImportReceipt {
	receipt := SupplyImportReceipt{ExternalReference: name}
	if id := sub2AccountIDFromImportBody(body); id > 0 {
		receipt.AccountID = id
	}
	return receipt
}

func sub2AccountIDFromImportBody(body []byte) int64 {
	if outcome, err := parseSub2ImportOutcome(body); err == nil && outcome.AccountID > 0 {
		return outcome.AccountID
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return 0
	}
	if id, ok := nonNegativeIntFromAny(decoded["account_id"]); ok && id > 0 {
		return int64(id)
	}
	if nested, ok := decoded["data"].(map[string]any); ok {
		if id, ok := nonNegativeIntFromAny(nested["account_id"]); ok && id > 0 {
			return int64(id)
		}
	}
	return 0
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
	Skipped   int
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
	skipped, _ := nonNegativeIntFromAny(stats["skipped"])
	outcome := sub2ImportOutcome{Created: created, Updated: updated, Skipped: skipped, Failed: failed}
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
	return adapter.patchSub2Account(ctx, accountID, map[string]any{"name": name}, "rename")
}

func (adapter *CustomerHubHTTPAdapter) recoverSub2AccountState(ctx context.Context, accountID int64) error {
	if accountID <= 0 {
		return errors.New("sub2 account id must be positive")
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, fmt.Sprintf("%s/%d/recover-state", sub2HealthPath, accountID), map[string]any{})
	if err != nil {
		return err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return fmt.Errorf("%w: sub2 account recover_state request failed", ErrSupplyOperationUncertain)
	}
	// Older Sub2 builds lack recover-state. Missing endpoint is not a 429 leftover.
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed {
		return nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("%w: sub2 account recover_state http_%d", ErrSupplyOperationUncertain, response.StatusCode)
	}
	if message := sub2ManagementEnvelopeError(body); message != "" {
		return &CustomerHubManagementError{Operation: "recover_state", StatusCode: response.StatusCode, Message: message}
	}
	return nil
}

func (adapter *CustomerHubHTTPAdapter) forceEnableSub2Account(ctx context.Context, accountID int64) error {
	// recover-state clears rate_limit_reset_at / error / temp-unsched on the
	// imported row. POST /schedulable cannot. Official import has no fat
	// contents[] or bulk clear-rate-limit field; do not scan sibling
	// workspace rows (that would be N extra admin calls and would unstick
	// unrelated members).
	if err := adapter.recoverSub2AccountState(ctx, accountID); err != nil {
		return err
	}
	return adapter.enableSub2AccountScheduling(ctx, accountID)
}

func (adapter *CustomerHubHTTPAdapter) enableSub2AccountScheduling(ctx context.Context, accountID int64) error {
	if accountID <= 0 {
		return errors.New("sub2 account id must be positive")
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, fmt.Sprintf("%s/%d/schedulable", sub2HealthPath, accountID), map[string]any{"schedulable": true})
	if err != nil {
		return err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return fmt.Errorf("%w: sub2 account enable_schedulable request failed", ErrSupplyOperationUncertain)
	}
	if response.StatusCode == http.StatusNotFound {
		return newCustomerHubManagementError("enable_schedulable", response.StatusCode, body, response.Status)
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
		return fmt.Errorf("sub2 import reported failure: created=%d updated=%d skipped=%d failed=%d", outcome.Created, outcome.Updated, outcome.Skipped, outcome.Failed)
	}
	if outcome.Created+outcome.Updated+outcome.Skipped < 1 {
		return fmt.Errorf("%w: sub2 import reported unexpected affected account count: created=%d updated=%d skipped=%d", ErrSupplyOperationUncertain, outcome.Created, outcome.Updated, outcome.Skipped)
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
		return SupplyImportReceipt{}, fmt.Errorf("cpa import http_402")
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
		delete(adapter.authLookups, name)
	}
	forgetCPAAuthFilePresent(adapter.config.InternalID, names)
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
		present, verifyErr := adapter.authFilePresent(ctx, name, true)
		if verifyErr == nil && present {
			return nil
		}
		return fmt.Errorf("cpa enable http_402")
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
// Lookups are always GET ?name=; the full management list is never fetched.
func (adapter *CustomerHubHTTPAdapter) AuthFilePresent(ctx context.Context, name string) (bool, error) {
	return adapter.authFilePresent(ctx, name, false)
}

func (adapter *CustomerHubHTTPAdapter) authFilePresent(ctx context.Context, name string, forceRefresh bool) (bool, error) {
	present, _, err := adapter.lookupCPAAuthFile(ctx, name, forceRefresh)
	return present, err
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
	if adapter.authLookups == nil {
		adapter.authLookups = map[string]cpaAuthFileLookup{}
	}
	adapter.authLookups[name] = cpaAuthFileLookup{present: true, disabled: false, fetchedAt: time.Now()}
	noteCPAAuthFilePresent(adapter.config.InternalID, name)
}

func (adapter *CustomerHubHTTPAdapter) lookupCPAAuthFile(ctx context.Context, name string, force bool) (present bool, disabled bool, err error) {
	name = normalizeCPAAuthFileName(name)
	if adapter == nil {
		return false, false, fmt.Errorf("cpa adapter is nil")
	}
	if name == "" {
		return false, false, fmt.Errorf("cpa auth-file name is required")
	}
	for {
		adapter.authNamesMu.Lock()
		if force {
			delete(adapter.authLookups, name)
		} else if lookup, ok := adapter.authLookups[name]; ok && time.Since(lookup.fetchedAt) < cpaAuthNamesCacheTTL {
			adapter.authNamesMu.Unlock()
			return lookup.present, lookup.disabled, nil
		}
		if adapter.authLookupInflight != nil {
			if flight := adapter.authLookupInflight[name]; flight != nil {
				adapter.authNamesMu.Unlock()
				select {
				case <-ctx.Done():
					return false, false, ctx.Err()
				case <-flight.done:
					if force {
						// Post-upload verify must not reuse a GET that started
						// before the file could have landed.
						continue
					}
					return flight.present, flight.disabled, flight.err
				}
			}
		} else {
			adapter.authLookupInflight = map[string]*cpaAuthNameFlight{}
		}
		flight := &cpaAuthNameFlight{done: make(chan struct{})}
		adapter.authLookupInflight[name] = flight
		adapter.authNamesMu.Unlock()

		present, disabled, err := adapter.fetchCPAAuthFileByName(ctx, name)

		adapter.authNamesMu.Lock()
		flight.present, flight.disabled, flight.err = present, disabled, err
		if err == nil {
			if adapter.authLookups == nil {
				adapter.authLookups = map[string]cpaAuthFileLookup{}
			}
			adapter.authLookups[name] = cpaAuthFileLookup{present: present, disabled: disabled, fetchedAt: time.Now()}
			if present {
				if adapter.authNames == nil {
					adapter.authNames = map[string]struct{}{}
				}
				adapter.authNames[name] = struct{}{}
			} else {
				delete(adapter.authNames, name)
			}
		}
		delete(adapter.authLookupInflight, name)
		close(flight.done)
		adapter.authNamesMu.Unlock()
		return present, disabled, err
	}
}

func cpaAuthFileByNamePath(name string) string {
	return cpaAuthFilesPath + "?name=" + url.QueryEscape(name)
}

func (adapter *CustomerHubHTTPAdapter) doCPAAuthFileNameGET(ctx context.Context, name string) (*http.Response, []byte, error) {
	name = normalizeCPAAuthFileName(name)
	if adapter == nil {
		return nil, nil, fmt.Errorf("cpa adapter is nil")
	}
	if name == "" {
		return nil, nil, fmt.Errorf("cpa auth-file name is required")
	}
	lookupCtx, cancel := context.WithTimeout(ctx, hubGroupsHTTPTimeout())
	defer cancel()
	request, err := adapter.newJSONRequest(lookupCtx, http.MethodGet, cpaAuthFileByNamePath(name), nil)
	if err != nil {
		return nil, nil, err
	}
	response, err := adapter.doRaw(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	body, err := readCustomerHubResponseBody(response, cpaAuthFileByNameBodyLimit)
	if err != nil {
		var tooLarge *CustomerHubResponseTooLargeError
		if errors.As(err, &tooLarge) {
			return response, nil, errCPAAuthNameFilterIgnored
		}
		return response, nil, err
	}
	return response, body, nil
}

func (adapter *CustomerHubHTTPAdapter) fetchCPAAuthFileByName(ctx context.Context, name string) (present bool, disabled bool, err error) {
	response, body, err := adapter.doCPAAuthFileNameGET(ctx, name)
	if err != nil {
		return false, false, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return false, false, fmt.Errorf("cpa auth-files name http_%d", response.StatusCode)
	}
	return parseCPAAuthFileByName(body, name)
}

func parseCPAAuthFileByName(body []byte, want string) (present bool, disabled bool, err error) {
	want = normalizeCPAAuthFileName(want)
	if want == "" {
		return false, false, fmt.Errorf("cpa auth-file name is required")
	}
	names, disabledMap := cpaAuthFileIndexFromList(body)
	if len(names) > 1 {
		return false, false, errCPAAuthNameFilterIgnored
	}
	for name := range names {
		if name != want {
			return false, false, errCPAAuthNameFilterIgnored
		}
	}
	_, present = names[want]
	if present {
		disabled = disabledMap[want]
	}
	return present, disabled, nil
}

func (adapter *CustomerHubHTTPAdapter) cpaAuthFileDisabled(ctx context.Context, name string, force bool) (disabled bool, present bool, err error) {
	present, disabled, err = adapter.lookupCPAAuthFile(ctx, name, force)
	return disabled, present, err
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
		// Sub2 management calls use the configured administrator API key.
		// Never fall back to customer email/password or a login-derived token.
		request.Header.Set("x-api-key", adapter.config.APIKey)
	} else {
		request.Header.Set("Authorization", "Bearer "+adapter.config.APIKey)
		request.Header.Set("X-Management-Key", adapter.config.APIKey)
	}
	return request, nil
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
				groups = append(groups, CustomerHubGroup{
					ID: id, Name: name, Description: description,
					IsExclusive: optionalBoolFromAny(object["is_exclusive"]),
				})
			}
		}
		return groups
	}
	return nil
}

func optionalBoolFromAny(value any) *bool {
	typed, ok := value.(bool)
	if !ok {
		return nil
	}
	return &typed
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
