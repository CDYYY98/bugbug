package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	sub2ProxiesPath             = "/api/v1/admin/proxies"
	sub2ProxyAllPath            = "/api/v1/admin/proxies/all"
	sub2ProxyTestPathSuffix     = "/test"
	sub2ProxyHealthSuccessTTL   = 30 * time.Second
	sub2ProxyHealthFailureTTL   = 2 * time.Minute
	sub2ProxyHealthMessageLimit = 256
)

var (
	ErrCustomerSub2Proxy = errors.New("customer Sub2 proxy configuration is invalid")
	// ErrCustomerSub2ProxyHealthUnavailable means the management API did not
	// return a trustworthy probe result. It is intentionally different from an
	// explicit probe failure: only the latter is eligible for direct fallback.
	ErrCustomerSub2ProxyHealthUnavailable = errors.New("customer Sub2 proxy health result is unavailable")
)

type CustomerHubProxyOption struct {
	ID                 int64      `json:"id"`
	Name               string     `json:"name"`
	Protocol           string     `json:"protocol"`
	Address            string     `json:"address"`
	Status             string     `json:"status"`
	UsernameConfigured bool       `json:"username_configured"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
}

// CustomerHubProxyTestResult is deliberately small and secret-free. Remote
// errors are represented as Healthy=false so automatic replenishment can fail
// closed without exposing the proxy URL or credentials returned by a Hub.
type CustomerHubProxyTestResult struct {
	ProxyID int64 `json:"proxy_id"`
	Healthy bool  `json:"healthy"`
	Success bool  `json:"success"`
	// ProbeKnown is true only when the Hub returned an explicit reachability
	// result. A transport error, management error, or malformed response must
	// never be treated as proof that direct routing is safe.
	ProbeKnown bool      `json:"probe_known"`
	StatusCode int       `json:"status_code,omitempty"`
	Message    string    `json:"message,omitempty"`
	LatencyMS  *int64    `json:"latency_ms,omitempty"`
	CheckedAt  time.Time `json:"checked_at"`
	Cached     bool      `json:"cached"`
}

type sub2ProxyHealthCacheEntry struct {
	Result    CustomerHubProxyTestResult
	ExpiresAt time.Time
}

var sub2ProxyHealthCache = struct {
	sync.Mutex
	Entries map[string]sub2ProxyHealthCacheEntry
}{Entries: make(map[string]sub2ProxyHealthCacheEntry)}

type sub2ProxyRecord struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	Protocol     string     `json:"protocol"`
	Host         string     `json:"host"`
	Port         int        `json:"port"`
	Username     string     `json:"username"`
	Password     string     `json:"password"`
	Status       string     `json:"status"`
	FallbackMode string     `json:"fallback_mode"`
	ExpiresAt    *time.Time `json:"expires_at"`
}

type sub2ProxySpec struct {
	Protocol string
	Host     string
	Port     int
	Username string
	Password string
}

func canonicalSub2ProxySpec(spec sub2ProxySpec) string {
	return strings.Join([]string{
		spec.Protocol,
		strings.ToLower(spec.Host),
		strconv.Itoa(spec.Port),
		spec.Username,
		spec.Password,
	}, "\x00")
}

func keyedSub2ProxyFingerprint(spec sub2ProxySpec) (string, error) {
	key, err := loadEncryptionKey(filepath.Join("runs", "go", ".master-key"))
	if err != nil {
		return "", fmt.Errorf("load master key for Sub2 proxy fingerprint: %w", err)
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(canonicalSub2ProxySpec(spec)))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func parseSub2ProxyURL(raw string) (sub2ProxySpec, string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return sub2ProxySpec{}, "", ErrCustomerSub2Proxy
	}
	protocol := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	switch protocol {
	case "http", "https", "socks5", "socks5h":
	default:
		return sub2ProxySpec{}, "", ErrCustomerSub2Proxy
	}
	if (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return sub2ProxySpec{}, "", ErrCustomerSub2Proxy
	}
	host := strings.TrimSpace(parsed.Hostname())
	if host == "" {
		return sub2ProxySpec{}, "", ErrCustomerSub2Proxy
	}
	port := 0
	if rawPort := strings.TrimSpace(parsed.Port()); rawPort != "" {
		port, err = strconv.Atoi(rawPort)
		if err != nil || port < 1 || port > 65535 {
			return sub2ProxySpec{}, "", ErrCustomerSub2Proxy
		}
	} else {
		switch protocol {
		case "http":
			port = 80
		case "https":
			port = 443
		default:
			port = 1080
		}
	}
	username, password := "", ""
	if parsed.User != nil {
		username = parsed.User.Username()
		password, _ = parsed.User.Password()
	}
	spec := sub2ProxySpec{
		Protocol: protocol,
		Host:     host,
		Port:     port,
		Username: strings.TrimSpace(username),
		Password: strings.TrimSpace(password),
	}
	sum := sha256.Sum256([]byte(canonicalSub2ProxySpec(spec)))
	return spec, hex.EncodeToString(sum[:]), nil
}

func customerHubProxyOption(record sub2ProxyRecord) CustomerHubProxyOption {
	address := net.JoinHostPort(strings.TrimSpace(record.Host), strconv.Itoa(record.Port))
	return CustomerHubProxyOption{
		ID:                 record.ID,
		Name:               strings.TrimSpace(record.Name),
		Protocol:           strings.ToLower(strings.TrimSpace(record.Protocol)),
		Address:            address,
		Status:             strings.ToLower(strings.TrimSpace(record.Status)),
		UsernameConfigured: strings.TrimSpace(record.Username) != "",
		ExpiresAt:          record.ExpiresAt,
	}
}

func selectableSub2ProxyRecord(record sub2ProxyRecord, now time.Time) bool {
	status := strings.ToLower(strings.TrimSpace(record.Status))
	switch status {
	case "", "active", "ready", "enabled", "healthy":
		// Some Sub2API versions omit status or call a usable proxy ready.
	default:
		return false
	}
	return record.ExpiresAt == nil || record.ExpiresAt.After(now.UTC())
}

func decodeSub2ProxyRecords(body []byte) ([]sub2ProxyRecord, error) {
	if message := sub2ManagementEnvelopeError(body); message != "" {
		return nil, errors.New("Sub2 proxy management API returned an error")
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	raw := envelope.Data
	if len(raw) == 0 || string(raw) == "null" {
		raw = body
	}
	var records []sub2ProxyRecord
	if err := json.Unmarshal(raw, &records); err == nil {
		return records, nil
	}
	var paginated struct {
		Items []sub2ProxyRecord `json:"items"`
	}
	if err := json.Unmarshal(raw, &paginated); err != nil || paginated.Items == nil {
		return nil, errors.New("Sub2 proxy response did not contain an array")
	}
	return paginated.Items, nil
}

func decodeSub2ProxyRecord(body []byte) (sub2ProxyRecord, error) {
	if message := sub2ManagementEnvelopeError(body); message != "" {
		return sub2ProxyRecord{}, errors.New("Sub2 proxy management API returned an error")
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return sub2ProxyRecord{}, err
	}
	raw := envelope.Data
	if len(raw) == 0 || string(raw) == "null" {
		raw = body
	}
	var record sub2ProxyRecord
	if err := json.Unmarshal(raw, &record); err != nil || record.ID <= 0 {
		return sub2ProxyRecord{}, errors.New("Sub2 proxy response omitted proxy id")
	}
	return record, nil
}

func sub2ProxyHealthCacheKey(adapter *CustomerHubHTTPAdapter, proxyID int64) string {
	if adapter == nil {
		return ""
	}
	keyDigest := sha256.Sum256([]byte(strings.TrimSpace(adapter.config.APIKey)))
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(adapter.config.BaseURL)), "/") +
		"\x00" + hex.EncodeToString(keyDigest[:]) + "\x00" + strconv.FormatInt(proxyID, 10)
}

func cachedSub2ProxyHealth(key string, now time.Time) (CustomerHubProxyTestResult, bool) {
	if strings.TrimSpace(key) == "" {
		return CustomerHubProxyTestResult{}, false
	}
	sub2ProxyHealthCache.Lock()
	defer sub2ProxyHealthCache.Unlock()
	entry, ok := sub2ProxyHealthCache.Entries[key]
	if !ok {
		return CustomerHubProxyTestResult{}, false
	}
	if !entry.ExpiresAt.After(now) {
		delete(sub2ProxyHealthCache.Entries, key)
		return CustomerHubProxyTestResult{}, false
	}
	entry.Result.Cached = true
	return entry.Result, true
}

func storeSub2ProxyHealth(key string, result CustomerHubProxyTestResult, now time.Time) {
	if strings.TrimSpace(key) == "" {
		return
	}
	ttl := sub2ProxyHealthFailureTTL
	if result.Healthy {
		ttl = sub2ProxyHealthSuccessTTL
	}
	result.Cached = false
	sub2ProxyHealthCache.Lock()
	sub2ProxyHealthCache.Entries[key] = sub2ProxyHealthCacheEntry{
		Result:    result,
		ExpiresAt: now.Add(ttl),
	}
	// Bound stale entries opportunistically. Keys include an API-key digest, so
	// retaining expired entries indefinitely would otherwise grow with tenants.
	for cacheKey, entry := range sub2ProxyHealthCache.Entries {
		if !entry.ExpiresAt.After(now) {
			delete(sub2ProxyHealthCache.Entries, cacheKey)
		}
	}
	sub2ProxyHealthCache.Unlock()
}

func sub2ProxyHealthMessage(value any, fallback string) string {
	message := strings.TrimSpace(fmt.Sprint(value))
	if message == "" || message == "<nil>" {
		message = strings.TrimSpace(fallback)
	}
	// Never return a raw proxy URL, credential-bearing error, or an arbitrarily
	// large Hub response to callers/logs.
	lower := strings.ToLower(message)
	if strings.Contains(message, "@") || strings.Contains(message, "://") ||
		strings.Contains(lower, "password") || strings.Contains(lower, "secret") ||
		strings.Contains(lower, "authorization") {
		message = strings.TrimSpace(fallback)
	}
	if len(message) > sub2ProxyHealthMessageLimit {
		message = message[:sub2ProxyHealthMessageLimit]
	}
	return message
}

func sub2ProxyHealthBool(value any) (bool, bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "ok", "healthy", "reachable", "success":
			return true, true
		case "false", "0", "no", "error", "unhealthy", "unreachable", "failed", "failure":
			return false, true
		}
	}
	return false, false
}

func sub2ProxyHealthObject(root map[string]any) map[string]any {
	if root == nil {
		return nil
	}
	if data, ok := root["data"].(map[string]any); ok {
		return data
	}
	if result, ok := root["result"].(map[string]any); ok {
		return result
	}
	return root
}

func parseSub2ProxyHealthResponse(body []byte, statusCode int, now time.Time, proxyID int64) CustomerHubProxyTestResult {
	result := CustomerHubProxyTestResult{
		ProxyID:    proxyID,
		StatusCode: statusCode,
		CheckedAt:  now.UTC(),
	}
	if statusCode < 200 || statusCode >= 300 {
		result.Message = fmt.Sprintf("proxy test http_%d", statusCode)
		return result
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		result.Message = "proxy test returned invalid response"
		return result
	}
	data := sub2ProxyHealthObject(root)
	// A non-zero envelope code describes a management/API failure, not proof
	// that the configured proxy is dead. Keep ProbeKnown=false so callers pause
	// instead of silently switching customer traffic to direct egress.
	if code, valid := nonNegativeIntFromAny(root["code"]); valid && code != 0 {
		result.Message = "proxy test management error"
		return result
	}
	// Prefer the nested result when present; some envelopes carry a generic
	// top-level success=true while the actual probe reports success=false.
	var healthy bool
	var known bool
	for _, object := range []map[string]any{data, root} {
		if object == nil {
			continue
		}
		for _, key := range []string{"success", "healthy", "reachable", "ok"} {
			if value, exists := object[key]; exists {
				if parsed, valid := sub2ProxyHealthBool(value); valid {
					healthy, known = parsed, true
					break
				}
			}
		}
		if known {
			break
		}
	}
	if value, valid := nonNegativeIntFromAny(data["latency_ms"]); valid {
		latency := int64(value)
		result.LatencyMS = &latency
	}
	messageValue := data["message"]
	if messageValue == nil {
		messageValue = root["message"]
	}
	result.Message = sub2ProxyHealthMessage(messageValue, "proxy test failed")
	if healthy {
		result.Message = "proxy is accessible"
	} else {
		// Do not retain remote diagnostics: failed proxy responses can echo the
		// endpoint or credentials used by the upstream connector.
		result.Message = "proxy is unavailable"
	}
	result.Healthy = known && healthy
	result.Success = result.Healthy
	if !known {
		result.Message = "proxy test response omitted success status"
	}
	result.ProbeKnown = known
	return result
}

// TestSub2Proxy probes one Sub2API proxy through the Admin API. A remote
// failure is returned as Healthy=false with a nil error so callers can choose a
// fallback without treating an expected dead proxy as an application crash.
// Only invalid local configuration and cancelled contexts are returned as Go
// errors. Successes are cached for 30 seconds; failures for 2 minutes.
func (adapter *CustomerHubHTTPAdapter) TestSub2Proxy(ctx context.Context, proxyID int64) (CustomerHubProxyTestResult, error) {
	now := time.Now().UTC()
	result := CustomerHubProxyTestResult{ProxyID: proxyID, CheckedAt: now}
	if adapter == nil || adapter.config.HubType != "sub2api" {
		result.Message = "Sub2 proxy test is unavailable"
		return result, ErrCustomerSub2Proxy
	}
	if proxyID <= 0 {
		result.Message = "proxy id must be positive"
		return result, ErrCustomerSub2Proxy
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	key := sub2ProxyHealthCacheKey(adapter, proxyID)
	if cached, ok := cachedSub2ProxyHealth(key, now); ok {
		return cached, nil
	}
	pathname := sub2ProxiesPath + "/" + strconv.FormatInt(proxyID, 10) + sub2ProxyTestPathSuffix
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, pathname, map[string]any{})
	if err != nil {
		return result, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		result.Message = "proxy test request failed"
		storeSub2ProxyHealth(key, result, now)
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, nil
	}
	result = parseSub2ProxyHealthResponse(body, response.StatusCode, now, proxyID)
	storeSub2ProxyHealth(key, result, now)
	return result, nil
}

// CheckSub2ProxyHealth is an explicit alias for call sites that describe the
// operation as a health check rather than a one-shot test.
func (adapter *CustomerHubHTTPAdapter) CheckSub2ProxyHealth(ctx context.Context, proxyID int64) (CustomerHubProxyTestResult, error) {
	return adapter.TestSub2Proxy(ctx, proxyID)
}

func (adapter *CustomerHubHTTPAdapter) ListSub2Proxies(ctx context.Context) ([]CustomerHubProxyOption, error) {
	if adapter == nil || adapter.config.HubType != "sub2api" {
		return nil, ErrCustomerSub2Proxy
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2ProxyAllPath, nil)
	if err != nil {
		return nil, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("Sub2 proxy list http_%d", response.StatusCode)
	}
	records, err := decodeSub2ProxyRecords(body)
	if err != nil {
		return nil, err
	}
	options := make([]CustomerHubProxyOption, 0, len(records))
	now := time.Now().UTC()
	for _, record := range records {
		if record.ID <= 0 || strings.TrimSpace(record.Host) == "" || record.Port < 1 || !selectableSub2ProxyRecord(record, now) {
			continue
		}
		options = append(options, customerHubProxyOption(record))
	}
	return options, nil
}

func (adapter *CustomerHubHTTPAdapter) listSub2ProxyRecords(ctx context.Context) ([]sub2ProxyRecord, error) {
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2ProxyAllPath, nil)
	if err != nil {
		return nil, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("Sub2 proxy list http_%d", response.StatusCode)
	}
	return decodeSub2ProxyRecords(body)
}

func (adapter *CustomerHubHTTPAdapter) ensureSub2Proxy(ctx context.Context, spec sub2ProxySpec, name, fingerprint string) (CustomerHubProxyOption, error) {
	if adapter == nil || adapter.config.HubType != "sub2api" {
		return CustomerHubProxyOption{}, ErrCustomerSub2Proxy
	}
	records, err := adapter.listSub2ProxyRecords(ctx)
	if err != nil {
		return CustomerHubProxyOption{}, err
	}
	now := time.Now().UTC()
	for _, record := range records {
		fallbackMode := strings.ToLower(strings.TrimSpace(record.FallbackMode))
		if strings.EqualFold(strings.TrimSpace(record.Protocol), spec.Protocol) &&
			strings.EqualFold(strings.TrimSpace(record.Host), spec.Host) &&
			record.Port == spec.Port &&
			strings.TrimSpace(record.Username) == spec.Username &&
			strings.TrimSpace(record.Password) == spec.Password &&
			fallbackMode == "direct" &&
			selectableSub2ProxyRecord(record, now) {
			return customerHubProxyOption(record), nil
		}
	}
	payload := map[string]any{
		"name":          strings.TrimSpace(name),
		"protocol":      spec.Protocol,
		"host":          spec.Host,
		"port":          spec.Port,
		"username":      spec.Username,
		"password":      spec.Password,
		"fallback_mode": "direct",
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, sub2ProxiesPath, payload)
	if err != nil {
		return CustomerHubProxyOption{}, err
	}
	request.Header.Set("Idempotency-Key", "bugteam-sub2-proxy-direct-v1-"+fingerprint)
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubProxyOption{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return CustomerHubProxyOption{}, fmt.Errorf("Sub2 proxy create http_%d", response.StatusCode)
	}
	record, err := decodeSub2ProxyRecord(body)
	if err != nil {
		return CustomerHubProxyOption{}, err
	}
	if !selectableSub2ProxyRecord(record, time.Now()) {
		return CustomerHubProxyOption{}, errors.New("Sub2 proxy was created but is not active")
	}
	return customerHubProxyOption(record), nil
}

func (repository *CustomerRepository) ListHubProxiesLive(ctx context.Context, principal CustomerPrincipal, publicID string, client *http.Client) ([]CustomerHubProxyOption, error) {
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, publicID)
	if err != nil {
		return nil, err
	}
	if strings.ToLower(strings.TrimSpace(config.HubType)) != "sub2api" {
		return nil, ErrCustomerSub2Proxy
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return nil, err
	}
	return adapter.ListSub2Proxies(ctx)
}

type storedAutoReplenishSub2Proxy struct {
	HubInternalID string
	Mode          string
	ID            *int64
	Name          string
	Fingerprint   string
}

func (repository *CustomerRepository) loadStoredAutoReplenishSub2Proxy(ctx context.Context, organizationID string) (storedAutoReplenishSub2Proxy, error) {
	var stored storedAutoReplenishSub2Proxy
	err := repository.database.pool.QueryRow(ctx, `
		SELECT COALESCE(hub_connection_id::text, ''), COALESCE(sub2_proxy_mode, 'none'),
		       sub2_proxy_id, COALESCE(sub2_proxy_name, ''), COALESCE(sub2_proxy_fingerprint, '')
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1`, organizationID).Scan(
		&stored.HubInternalID, &stored.Mode, &stored.ID, &stored.Name, &stored.Fingerprint,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return stored, nil
	}
	return stored, err
}

func (repository *CustomerRepository) withAutoReplenishSub2ProxyLock(
	ctx context.Context,
	organizationID, hubInternalID string,
	fn func(context.Context) error,
) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil || fn == nil {
		return errors.New("customer repository is not initialized")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialize the full settings read/resolve/write cycle per organization.
	// Use a transaction-scoped advisory lock so a crashed worker cannot strand a
	// session lock in the connection pool.
	lockName := "customer-auto-sub2-proxy:" + strings.TrimSpace(organizationID)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockName); err != nil {
		return err
	}
	if err := fn(ctx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) resolveAutoReplenishSub2Proxy(
	ctx context.Context,
	principal CustomerPrincipal,
	settings *CustomerAutoReplenishSettings,
	hubInternalID, hubType string,
	client *http.Client,
) error {
	if settings == nil {
		return ErrCustomerSub2Proxy
	}
	settings.Sub2ProxyMode = strings.ToLower(strings.TrimSpace(settings.Sub2ProxyMode))
	if settings.Sub2ProxyMode == "" {
		settings.Sub2ProxyMode = autoReplenishSub2ProxyNone
	}
	settings.Sub2ProxyConfigured = false
	settings.Sub2ProxyName = strings.TrimSpace(settings.Sub2ProxyName)
	settings.Sub2ProxyFingerprint = strings.TrimSpace(settings.Sub2ProxyFingerprint)
	if settings.Sub2ProxyMode == autoReplenishSub2ProxyNone {
		settings.Sub2ProxyID = nil
		settings.Sub2ProxyName = ""
		settings.Sub2ProxyFingerprint = ""
		settings.Sub2ProxyURL = ""
		return nil
	}
	if strings.ToLower(strings.TrimSpace(hubType)) != "sub2api" || strings.TrimSpace(hubInternalID) == "" {
		return ErrCustomerSub2Proxy
	}
	if !customerHubLiveAllowed() {
		return ErrCustomerHubLivePushDisabled
	}
	stored, err := repository.loadStoredAutoReplenishSub2Proxy(ctx, principal.OrganizationID)
	if err != nil {
		return err
	}

	preserve := func() bool {
		return stored.HubInternalID == hubInternalID && stored.Mode == settings.Sub2ProxyMode &&
			stored.ID != nil && *stored.ID > 0
	}
	hubChanged := stored.HubInternalID != "" && stored.HubInternalID != hubInternalID
	if settings.Sub2ProxyMode == autoReplenishSub2ProxyHub {
		if settings.Sub2ProxyID == nil || *settings.Sub2ProxyID <= 0 {
			return ErrCustomerSub2Proxy
		}
		if hubChanged {
			// A numeric proxy ID is scoped to one Hub. Require saving the new Hub
			// without a proxy first, then explicitly select from its proxy list.
			return ErrCustomerSub2Proxy
		}
	} else if settings.Sub2ProxyMode != autoReplenishSub2ProxyCustom {
		return ErrCustomerSub2Proxy
	}

	if settings.Sub2ProxyMode == autoReplenishSub2ProxyCustom {
		rawURL := strings.TrimSpace(settings.Sub2ProxyURL)
		if rawURL == "" {
			if !preserve() {
				return ErrCustomerSub2Proxy
			}
			config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, settings.HubID)
			if err != nil {
				return err
			}
			adapter, err := NewCustomerHubHTTPAdapter(config, client)
			if err != nil {
				return err
			}
			options, err := adapter.ListSub2Proxies(ctx)
			if err != nil {
				return err
			}
			for _, option := range options {
				if option.ID == *stored.ID {
					proxyID := option.ID
					settings.Sub2ProxyID = &proxyID
					settings.Sub2ProxyName = option.Name
					settings.Sub2ProxyFingerprint = stored.Fingerprint
					settings.Sub2ProxyConfigured = true
					return nil
				}
			}
			return ErrCustomerSub2Proxy
		}
		spec, _, err := parseSub2ProxyURL(rawURL)
		if err != nil {
			return err
		}
		fingerprint, err := keyedSub2ProxyFingerprint(spec)
		if err != nil {
			return err
		}
		config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, settings.HubID)
		if err != nil {
			return err
		}
		adapter, err := NewCustomerHubHTTPAdapter(config, client)
		if err != nil {
			return err
		}
		name := fmt.Sprintf("BugTeam 自动补池 %s %s", principal.OrganizationPublic, fingerprint[:8])
		option, err := adapter.ensureSub2Proxy(ctx, spec, name, fingerprint)
		if err != nil {
			return err
		}
		proxyID := option.ID
		settings.Sub2ProxyID = &proxyID
		settings.Sub2ProxyName = option.Name
		settings.Sub2ProxyFingerprint = fingerprint
		settings.Sub2ProxyConfigured = true
		settings.Sub2ProxyURL = ""
		return nil
	}

	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, settings.HubID)
	if err != nil {
		return err
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return err
	}
	options, err := adapter.ListSub2Proxies(ctx)
	if err != nil {
		return err
	}
	for _, option := range options {
		if settings.Sub2ProxyID != nil && option.ID == *settings.Sub2ProxyID {
			proxyID := option.ID
			settings.Sub2ProxyID = &proxyID
			settings.Sub2ProxyName = option.Name
			settings.Sub2ProxyFingerprint = ""
			settings.Sub2ProxyConfigured = true
			return nil
		}
	}
	return ErrCustomerSub2Proxy
}
