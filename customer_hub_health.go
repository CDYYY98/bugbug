package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	sub2AccountPageSize       = 20
	sub2AccountMinPageSize    = 1
	sub2AccountPageSafetyMax  = 1000
	sub2AccountReadAttempts   = 3
	sub2AccountRetryBaseDelay = 100 * time.Millisecond
	sub2AccountRetryMaxDelay  = 5 * time.Second
	sub2AccountTestPathSuffix = "/test"
)

var (
	ErrCustomerHubAccountNotFound         = errors.New("customer hub account not found")
	ErrCustomerHubAccountAmbiguous        = errors.New("customer hub account match is ambiguous")
	ErrCustomerHubAccountIdentityMismatch = errors.New("customer hub account identity does not match")
	ErrSub2AccountListInconsistent        = errors.New("sub2 account list changed or returned inconsistent pagination")
	sub2TestHTTPStatusPattern             = regexp.MustCompile(`(?i)(?:api returned|authentication failed(?:[^0-9]{0,32})|returned)[^0-9]{0,8}([1-5][0-9]{2})`)
)

// CustomerHubManagementError identifies a failure of the Hub management API
// itself. In particular, an HTTP 401 here means the configured management
// API key was rejected; it must not be confused with a tested account
// returning 401.
type CustomerHubManagementError struct {
	Operation  string
	StatusCode int
	Message    string
}

func (err *CustomerHubManagementError) Error() string {
	if err == nil {
		return "customer hub management api error"
	}
	return fmt.Sprintf("customer hub management %s http_%d: %s", err.Operation, err.StatusCode, err.Message)
}

func (err *CustomerHubManagementError) Unauthorized() bool {
	return err != nil && err.StatusCode == http.StatusUnauthorized
}

func (err *CustomerHubManagementError) Forbidden() bool {
	return err != nil && err.StatusCode == http.StatusForbidden
}

func (err *CustomerHubManagementError) NotFound() bool {
	return err != nil && err.StatusCode == http.StatusNotFound
}

func (err *CustomerHubManagementError) ConfigurationBlocked() bool {
	return err != nil && (err.StatusCode == http.StatusUnauthorized || err.StatusCode == http.StatusForbidden)
}

func isSub2AccountNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrCustomerHubAccountNotFound) {
		return true
	}
	var management *CustomerHubManagementError
	if errors.As(err, &management) && management.NotFound() {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "account not found") || strings.Contains(msg, "account_not_found")
}

// CustomerHubAccountHealth is the non-secret account state needed by the
// after-sales health worker. ExpiresAt is normalized to UTC.
type CustomerHubAccountHealth struct {
	ID                    int64      `json:"id"`
	Name                  string     `json:"name"`
	Status                string     `json:"status"`
	Disabled              bool       `json:"disabled"`
	DisabledReason        string     `json:"disabled_reason,omitempty"`
	LastHTTPStatus        int        `json:"last_http_status,omitempty"`
	Schedulable           bool       `json:"schedulable"`
	ProxyIDPresent        bool       `json:"-"`
	ProxyID               *int64     `json:"proxy_id,omitempty"`
	ProxyFallbackOriginID *int64     `json:"proxy_fallback_origin_id,omitempty"`
	Email                 string     `json:"email"`
	WorkspaceID           string     `json:"workspace_id"`
	ExpiresAt             *time.Time `json:"expires_at,omitempty"`
	ErrorMessage          string     `json:"error_message"`
	HasRefreshToken       bool       `json:"has_refresh_token"`
}

// CustomerHubAccountTestResult separates the management request status from
// the upstream status reported by Sub2API's SSE account test.
type CustomerHubAccountTestResult struct {
	HubStatusCode       int    `json:"hub_status_code"`
	HubUnauthorized     bool   `json:"hub_unauthorized"`
	AccountStatusCode   int    `json:"account_status_code,omitempty"`
	AccountUnauthorized bool   `json:"account_unauthorized"`
	OK                  bool   `json:"ok"`
	ErrorMessage        string `json:"error_message,omitempty"`
}

// ApplySub2OAuthCredentials precisely updates one already matched Sub2API
// account. Warranty repair must use this endpoint instead of the import API:
// import update_existing uses heuristic matching and can create a duplicate.
func (adapter *CustomerHubHTTPAdapter) ApplySub2OAuthCredentials(ctx context.Context, id int64, accountJSON json.RawMessage, idempotencyKey string) error {
	if err := adapter.requireSub2HealthAdapter(); err != nil {
		return err
	}
	if id <= 0 {
		return errors.New("sub2 account id must be positive")
	}
	if !json.Valid(accountJSON) {
		return errors.New("repaired Sub2 account JSON is invalid")
	}
	var account map[string]json.RawMessage
	if err := json.Unmarshal(accountJSON, &account); err != nil {
		return err
	}
	credentials := account["credentials"]
	if len(credentials) == 0 || !json.Valid(credentials) {
		return errors.New("repaired Sub2 credentials are missing")
	}
	payload := map[string]any{
		"type":        "oauth",
		"credentials": json.RawMessage(credentials),
		"extra":       map[string]any{},
	}
	pathname := sub2HealthPath + "/" + strconv.FormatInt(id, 10) + "/apply-oauth-credentials"
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, pathname, payload)
	if err != nil {
		return err
	}
	if strings.TrimSpace(idempotencyKey) != "" {
		request.Header.Set("Idempotency-Key", strings.TrimSpace(idempotencyKey))
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return ErrSupplyOperationUncertain
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return newCustomerHubManagementError("apply_oauth_credentials", response.StatusCode, body, response.Status)
	}
	if message := sub2ManagementEnvelopeError(body); message != "" {
		return &CustomerHubManagementError{Operation: "apply_oauth_credentials", StatusCode: response.StatusCode, Message: message}
	}
	if err := adapter.forceEnableSub2Account(ctx, id); err != nil {
		log.Printf("sub2 account %d credentials applied but enabling schedulable failed: %v", id, err)
		return err
	}
	return nil
}

// UpdateSub2AccountProxy changes only the routing proxy of an existing account.
// Sub2API uses proxy_id=0 to clear the proxy and route directly.
func (adapter *CustomerHubHTTPAdapter) UpdateSub2AccountProxy(ctx context.Context, id int64, proxyID *int64, idempotencyKey string) error {
	if err := adapter.requireSub2HealthAdapter(); err != nil {
		return err
	}
	if id <= 0 {
		return errors.New("sub2 account id must be positive")
	}
	payloadProxyID := int64(0)
	if proxyID != nil {
		if *proxyID <= 0 {
			return errors.New("sub2 proxy id must be positive when configured")
		}
		payloadProxyID = *proxyID
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodPut, sub2HealthPath+"/"+strconv.FormatInt(id, 10), map[string]any{"proxy_id": payloadProxyID})
	if err != nil {
		return err
	}
	if strings.TrimSpace(idempotencyKey) != "" {
		request.Header.Set("Idempotency-Key", strings.TrimSpace(idempotencyKey))
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return ErrSupplyOperationUncertain
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return newCustomerHubManagementError("update_account_proxy", response.StatusCode, body, response.Status)
	}
	if message := sub2ManagementEnvelopeError(body); message != "" {
		return &CustomerHubManagementError{Operation: "update_account_proxy", StatusCode: response.StatusCode, Message: message}
	}
	return nil
}

func sub2ManagementEnvelopeError(body []byte) string {
	if len(strings.TrimSpace(string(body))) == 0 {
		return ""
	}
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return ""
	}
	if code, ok := int64FromAny(root["code"]); ok && code != 0 {
		return firstNonEmptyAny(root["message"], root["detail"], root["error"], fmt.Sprintf("code=%d", code))
	}
	if success, exists := root["success"]; exists && !boolValue(success) {
		return firstNonEmptyAny(root["message"], root["detail"], root["error"], "operation returned success=false")
	}
	return ""
}

func (adapter *CustomerHubHTTPAdapter) ListSub2Accounts(ctx context.Context) ([]CustomerHubAccountHealth, error) {
	if err := adapter.requireSub2HealthAdapter(); err != nil {
		return nil, err
	}
	return adapter.listSub2AccountsQuery(ctx, "")
}

func (adapter *CustomerHubHTTPAdapter) listSub2AccountsInGroup(ctx context.Context, groupID int) ([]CustomerHubAccountHealth, error) {
	if err := adapter.requireSub2HealthAdapter(); err != nil {
		return nil, err
	}
	if groupID <= 0 {
		return nil, errors.New("sub2 group id must be positive")
	}
	scan, err := adapter.listSub2AccountsQueryScanFiltered(ctx, "", groupID)
	if err != nil {
		return nil, err
	}
	return scan.Accounts, nil
}

type sub2AccountScan struct {
	Accounts      []CustomerHubAccountHealth
	SearchTrusted bool
}

func (adapter *CustomerHubHTTPAdapter) listSub2AccountsQuery(ctx context.Context, search string) ([]CustomerHubAccountHealth, error) {
	scan, err := adapter.listSub2AccountsQueryScan(ctx, search)
	if err != nil {
		return nil, err
	}
	return scan.Accounts, nil
}

func (adapter *CustomerHubHTTPAdapter) listSub2AccountsQueryScan(ctx context.Context, search string) (sub2AccountScan, error) {
	return adapter.listSub2AccountsQueryScanFiltered(ctx, search, 0)
}

func (adapter *CustomerHubHTTPAdapter) listSub2AccountsQueryScanFiltered(ctx context.Context, search string, groupID int) (sub2AccountScan, error) {
	pageSize := sub2AccountPageSize
	for {
		var lastErr error
		for scanAttempt := 0; scanAttempt < 2; scanAttempt++ {
			scan, err := adapter.listSub2AccountsWithPageSize(ctx, pageSize, search, groupID)
			if err == nil {
				return scan, nil
			}
			lastErr = err
			if !errors.Is(err, ErrSub2AccountListInconsistent) {
				break
			}
		}
		var tooLarge *CustomerHubResponseTooLargeError
		if errors.As(lastErr, &tooLarge) && pageSize > sub2AccountMinPageSize {
			pageSize = max(sub2AccountMinPageSize, pageSize/2)
			continue
		}
		return sub2AccountScan{}, lastErr
	}
}

func (adapter *CustomerHubHTTPAdapter) listSub2AccountsWithPageSize(ctx context.Context, pageSize int, search string, groupID int) (sub2AccountScan, error) {
	accounts := make([]CustomerHubAccountHealth, 0)
	seen := make(map[int64]struct{})
	expectedTotal := -1
	expectedPages := 0
	search = normalizedEmail(search)
	searchTrusted := search != ""
	type paginationShape struct {
		page, pageSize, pages, total bool
	}
	var expectedShape paginationShape
	for page := 1; page <= sub2AccountPageSafetyMax; page++ {
		result, err := adapter.readSub2AccountPage(ctx, page, pageSize, search, groupID)
		if err != nil {
			return sub2AccountScan{}, err
		}
		shape := paginationShape{result.HasPage, result.HasPageSize, result.HasPages, result.HasTotal}
		if page == 1 {
			expectedShape = shape
		} else if shape != expectedShape {
			return sub2AccountScan{}, fmt.Errorf("%w: pagination fields changed on page %d", ErrSub2AccountListInconsistent, page)
		}
		if search != "" && !(shape.page && shape.pageSize && shape.pages && shape.total) {
			searchTrusted = false
		}
		if result.HasPage && result.Page != page {
			return sub2AccountScan{}, fmt.Errorf("%w: requested page %d, response page %d", ErrSub2AccountListInconsistent, page, result.Page)
		}
		if result.HasPageSize && result.PageSize != pageSize {
			return sub2AccountScan{}, fmt.Errorf("%w: requested page_size %d, response page_size %d", ErrSub2AccountListInconsistent, pageSize, result.PageSize)
		}
		if page == 1 {
			expectedTotal = result.Total
		} else if result.HasTotal && expectedTotal != result.Total {
			return sub2AccountScan{}, fmt.Errorf("%w: total changed from %d to %d", ErrSub2AccountListInconsistent, expectedTotal, result.Total)
		}
		if page == 1 {
			expectedPages = result.Pages
		} else if result.HasPages && expectedPages != result.Pages {
			return sub2AccountScan{}, fmt.Errorf("%w: pages changed from %d to %d", ErrSub2AccountListInconsistent, expectedPages, result.Pages)
		}
		if result.HasTotal && result.HasPages {
			wantPages := max(1, (result.Total+pageSize-1)/pageSize)
			if result.Pages != wantPages {
				return sub2AccountScan{}, fmt.Errorf("%w: total=%d pages=%d page_size=%d", ErrSub2AccountListInconsistent, result.Total, result.Pages, pageSize)
			}
		}
		if len(result.Items) > pageSize {
			return sub2AccountScan{}, fmt.Errorf("%w: page %d returned %d items for page_size %d", ErrSub2AccountListInconsistent, page, len(result.Items), pageSize)
		}
		if result.HasPages && page < result.Pages && len(result.Items) != pageSize {
			return sub2AccountScan{}, fmt.Errorf("%w: non-final page %d returned %d of %d items", ErrSub2AccountListInconsistent, page, len(result.Items), pageSize)
		}
		for _, item := range result.Items {
			if _, duplicate := seen[item.ID]; duplicate {
				return sub2AccountScan{}, fmt.Errorf("%w: duplicate account id %d", ErrSub2AccountListInconsistent, item.ID)
			}
			if search != "" && item.Email != "" && normalizedEmail(item.Email) != search {
				searchTrusted = false
			}
			seen[item.ID] = struct{}{}
			accounts = append(accounts, item)
		}
		if result.HasPages && page >= result.Pages {
			if result.HasTotal && len(accounts) != result.Total {
				return sub2AccountScan{}, fmt.Errorf("%w: read %d accounts, expected %d", ErrSub2AccountListInconsistent, len(accounts), result.Total)
			}
			return sub2AccountScan{Accounts: accounts, SearchTrusted: searchTrusted}, nil
		}
		if result.HasTotal && len(accounts) == result.Total {
			return sub2AccountScan{Accounts: accounts, SearchTrusted: searchTrusted}, nil
		}
		if result.HasTotal && len(accounts) > result.Total {
			return sub2AccountScan{}, fmt.Errorf("%w: read %d accounts, total is %d", ErrSub2AccountListInconsistent, len(accounts), result.Total)
		}
		if !result.HasPages && !result.HasTotal && len(result.Items) < pageSize {
			return sub2AccountScan{Accounts: accounts, SearchTrusted: searchTrusted}, nil
		}
	}
	return sub2AccountScan{}, errors.New("sub2 account pagination exceeds safety limit")
}

func (adapter *CustomerHubHTTPAdapter) readSub2AccountPage(ctx context.Context, page, pageSize int, search string, groupID int) (sub2AccountHealthPage, error) {
	query := url.Values{}
	query.Set("page", strconv.Itoa(page))
	query.Set("page_size", strconv.Itoa(pageSize))
	query.Set("sort_by", "id")
	query.Set("sort_order", "asc")
	if search = strings.TrimSpace(search); search != "" {
		query.Set("search", search)
	}
	if groupID > 0 {
		query.Set("group", strconv.Itoa(groupID))
	}
	pathname := sub2HealthPath + "?" + query.Encode()
	var lastErr error
	for attempt := 0; attempt < sub2AccountReadAttempts; attempt++ {
		started := time.Now()
		result, response, stats, err := adapter.readSub2AccountPageAttempt(ctx, pathname, page)
		adapter.logSub2AccountRead("list_accounts", page, pageSize, response, stats, err, time.Since(started))
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !sub2AccountReadRetryable(response, err) {
			return sub2AccountHealthPage{}, err
		}
		if attempt+1 < sub2AccountReadAttempts {
			if err := waitForSub2AccountRetry(ctx, response, attempt); err != nil {
				return sub2AccountHealthPage{}, err
			}
		}
	}
	return sub2AccountHealthPage{}, lastErr
}

func (adapter *CustomerHubHTTPAdapter) readSub2AccountPageAttempt(ctx context.Context, pathname string, page int) (sub2AccountHealthPage, *http.Response, sub2AccountResponseStats, error) {
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, pathname, nil)
	if err != nil {
		return sub2AccountHealthPage{}, nil, sub2AccountResponseStats{}, err
	}
	response, err := adapter.doRaw(request)
	if err != nil {
		return sub2AccountHealthPage{}, nil, sub2AccountResponseStats{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, readErr := readCustomerHubResponseBody(response, customerHubBodyLimit)
		stats := newSub2AccountResponseStats(body)
		if readErr != nil {
			return sub2AccountHealthPage{}, response, stats, readErr
		}
		return sub2AccountHealthPage{}, response, stats,
			newCustomerHubManagementError("list_accounts", response.StatusCode, body, response.Status)
	}
	result, stats, err := decodeSub2AccountHealthPageResponse(response, customerHubBodyLimit)
	if err != nil {
		return sub2AccountHealthPage{}, response, stats, fmt.Errorf("parse sub2 account page %d: %w", page, err)
	}
	if result.EnvelopeError != "" {
		return sub2AccountHealthPage{}, response, stats, &CustomerHubManagementError{
			Operation: "list_accounts", StatusCode: response.StatusCode, Message: result.EnvelopeError,
		}
	}
	return result, response, stats, nil
}

func (adapter *CustomerHubHTTPAdapter) GetSub2Account(ctx context.Context, id int64) (CustomerHubAccountHealth, error) {
	if err := adapter.requireSub2HealthAdapter(); err != nil {
		return CustomerHubAccountHealth{}, err
	}
	if id <= 0 {
		return CustomerHubAccountHealth{}, errors.New("sub2 account id must be positive")
	}
	pathname := sub2HealthPath + "/" + strconv.FormatInt(id, 10)
	var lastErr error
	for attempt := 0; attempt < sub2AccountReadAttempts; attempt++ {
		started := time.Now()
		request, err := adapter.newJSONRequest(ctx, http.MethodGet, pathname, nil)
		if err != nil {
			return CustomerHubAccountHealth{}, err
		}
		response, body, err := adapter.do(request)
		stats := newSub2AccountResponseStats(body)
		if err == nil && response.StatusCode == http.StatusNotFound {
			err = fmt.Errorf("%w: %s", ErrCustomerHubAccountNotFound, trimHubBody(body, response.Status))
		} else if err == nil && (response.StatusCode < 200 || response.StatusCode >= 300) {
			err = newCustomerHubManagementError("get_account", response.StatusCode, body, response.Status)
		} else if err == nil {
			if message := sub2ManagementEnvelopeError(body); message != "" {
				err = &CustomerHubManagementError{Operation: "get_account", StatusCode: response.StatusCode, Message: message}
			} else {
				account, parseErr := parseSub2AccountHealthDetail(body)
				if parseErr == nil && account.ID != id {
					parseErr = fmt.Errorf("%w: requested id %d, response id %d", ErrCustomerHubAccountIdentityMismatch, id, account.ID)
				}
				if parseErr == nil {
					adapter.logSub2AccountRead("get_account", 0, 0, response, stats, nil, time.Since(started))
					return account, nil
				}
				err = fmt.Errorf("parse sub2 account %d: %w", id, parseErr)
			}
		}
		adapter.logSub2AccountRead("get_account", 0, 0, response, stats, err, time.Since(started))
		lastErr = err
		if errors.Is(err, ErrCustomerHubAccountNotFound) || errors.Is(err, ErrCustomerHubAccountIdentityMismatch) || !sub2AccountReadRetryable(response, err) {
			return CustomerHubAccountHealth{}, err
		}
		if attempt+1 < sub2AccountReadAttempts {
			if err := waitForSub2AccountRetry(ctx, response, attempt); err != nil {
				return CustomerHubAccountHealth{}, err
			}
		}
	}
	return CustomerHubAccountHealth{}, lastErr
}

// MatchSub2Account requires both normalized email and workspace_id. If the
// list response omits workspace identity, matching candidates are resolved
// through the account-detail endpoint before a result is accepted.
func (adapter *CustomerHubHTTPAdapter) MatchSub2Account(ctx context.Context, email, workspaceID string) (CustomerHubAccountHealth, error) {
	return adapter.ResolveSub2Account(ctx, "", email, workspaceID)
}

// ResolveSub2Account prefers a persisted numeric account ID, verifies that the
// remote identity still matches, then retains the original email+workspace
// query as a compatibility fallback for legacy rows and older Sub2 forks.
func (adapter *CustomerHubHTTPAdapter) ResolveSub2Account(ctx context.Context, storedID, email, workspaceID string) (CustomerHubAccountHealth, error) {
	email = normalizedEmail(email)
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if email == "" || workspaceID == "" {
		return CustomerHubAccountHealth{}, errors.New("email and workspace_id are required")
	}
	details := make(map[int64]CustomerHubAccountHealth)
	if numericID, err := strconv.ParseInt(strings.TrimSpace(storedID), 10, 64); err == nil && numericID > 0 {
		account, getErr := adapter.GetSub2Account(ctx, numericID)
		if getErr == nil {
			details[numericID] = account
			if sub2AccountMatchesIdentity(account, email, workspaceID) {
				return account, nil
			}
			getErr = fmt.Errorf("%w: stored id %d returned a different identity", ErrCustomerHubAccountIdentityMismatch, numericID)
		}
		if getErr != nil && !isSub2AccountNotFound(getErr) && !errors.Is(getErr, ErrCustomerHubAccountIdentityMismatch) {
			return CustomerHubAccountHealth{}, getErr
		}
	}
	searchScan, err := adapter.listSub2AccountsQueryScan(ctx, email)
	if err != nil {
		return CustomerHubAccountHealth{}, err
	}
	if searchScan.SearchTrusted {
		matches, matchErr := matchSub2AccountCandidates(ctx, adapter, searchScan.Accounts, email, workspaceID, details)
		if matchErr != nil {
			return CustomerHubAccountHealth{}, matchErr
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return CustomerHubAccountHealth{}, ErrCustomerHubAccountAmbiguous
		}
	}
	// Search is an optimization only. Older forks may ignore search, omit
	// pagination metadata, or return a partial envelope; a complete legacy
	// scan is the correctness fallback before declaring NotFound.
	fullScan, err := adapter.listSub2AccountsQueryScan(ctx, "")
	if err != nil {
		return CustomerHubAccountHealth{}, err
	}
	matches, err := matchSub2AccountCandidates(ctx, adapter, fullScan.Accounts, email, workspaceID, details)
	if err != nil {
		return CustomerHubAccountHealth{}, err
	}
	if len(matches) == 0 {
		return CustomerHubAccountHealth{}, ErrCustomerHubAccountNotFound
	}
	if len(matches) > 1 {
		return CustomerHubAccountHealth{}, ErrCustomerHubAccountAmbiguous
	}
	return matches[0], nil
}

func sub2AccountMatchesIdentity(account CustomerHubAccountHealth, email, workspaceID string) bool {
	return normalizedEmail(account.Email) == normalizedEmail(email) &&
		normalizeHubWorkspaceID(account.WorkspaceID) == normalizeHubWorkspaceID(workspaceID)
}

func matchSub2AccountCandidates(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	accounts []CustomerHubAccountHealth,
	email, workspaceID string,
	details map[int64]CustomerHubAccountHealth,
) ([]CustomerHubAccountHealth, error) {
	matches := make([]CustomerHubAccountHealth, 0, 1)
	for _, account := range accounts {
		if account.ID <= 0 {
			return nil, fmt.Errorf("%w: account list contained an invalid id", ErrSub2AccountListInconsistent)
		}
		if account.Email != "" && normalizedEmail(account.Email) != normalizedEmail(email) {
			continue
		}
		candidate := account
		if candidate.Email == "" || candidate.WorkspaceID == "" {
			if cached, ok := details[account.ID]; ok {
				candidate = cached
			} else {
				detail, err := adapter.GetSub2Account(ctx, account.ID)
				if err != nil {
					return nil, err
				}
				details[account.ID] = detail
				candidate = detail
			}
		}
		if sub2AccountMatchesIdentity(candidate, email, workspaceID) {
			matches = append(matches, candidate)
		}
	}
	return matches, nil
}

func (adapter *CustomerHubHTTPAdapter) TestSub2Account(ctx context.Context, id int64) (CustomerHubAccountTestResult, error) {
	if err := adapter.requireSub2HealthAdapter(); err != nil {
		return CustomerHubAccountTestResult{}, err
	}
	if id <= 0 {
		return CustomerHubAccountTestResult{}, errors.New("sub2 account id must be positive")
	}
	pathname := sub2HealthPath + "/" + strconv.FormatInt(id, 10) + sub2AccountTestPathSuffix
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, pathname, map[string]any{})
	if err != nil {
		return CustomerHubAccountTestResult{}, err
	}
	request.Header.Set("Accept", "text/event-stream")
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubAccountTestResult{}, err
	}
	result := CustomerHubAccountTestResult{
		HubStatusCode:   response.StatusCode,
		HubUnauthorized: response.StatusCode == http.StatusUnauthorized,
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		result.ErrorMessage = trimHubBody(body, response.Status)
		return result, nil
	}
	parseSub2AccountTestBody(body, &result)
	return result, nil
}

func (adapter *CustomerHubHTTPAdapter) requireSub2HealthAdapter() error {
	if adapter == nil {
		return errors.New("hub adapter is nil")
	}
	if adapter.config.HubType != "sub2api" {
		return errors.New("account health api is only available for sub2api hubs")
	}
	return nil
}

func newCustomerHubManagementError(operation string, statusCode int, body []byte, fallback string) error {
	return &CustomerHubManagementError{Operation: operation, StatusCode: statusCode, Message: trimHubBody(body, fallback)}
}

type sub2AccountResponseStats struct {
	BodyBytes   int64
	SummaryHash string
}

func newSub2AccountResponseStats(body []byte) sub2AccountResponseStats {
	return sub2AccountResponseStats{
		BodyBytes:   int64(len(body)),
		SummaryHash: fmt.Sprintf("%x", sha256.Sum256(body)),
	}
}

func (adapter *CustomerHubHTTPAdapter) logSub2AccountRead(operation string, page, pageSize int, response *http.Response, stats sub2AccountResponseStats, err error, duration time.Duration) {
	status := 0
	if response != nil {
		status = response.StatusCode
	}
	errorKind := "none"
	if err != nil {
		errorKind = "transport_or_decode"
		var tooLarge *CustomerHubResponseTooLargeError
		var management *CustomerHubManagementError
		switch {
		case errors.As(err, &tooLarge):
			errorKind = "response_too_large"
		case errors.As(err, &management) && management.ConfigurationBlocked():
			errorKind = "management_auth"
		case response != nil && sub2AccountHTTPStatusRetryable(response.StatusCode):
			errorKind = "http_retryable"
		}
	}
	log.Printf("customer hub sub2 read hub_public_id=%s operation=%s page=%d page_size=%d status=%d body_bytes=%d error_kind=%s duration_ms=%d response_sha256=%s",
		strings.TrimSpace(adapter.config.HubID), operation, page, pageSize, status,
		stats.BodyBytes, errorKind, duration.Milliseconds(), stats.SummaryHash)
}

func sub2AccountHTTPStatusRetryable(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

func sub2AccountReadRetryable(response *http.Response, err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var tooLarge *CustomerHubResponseTooLargeError
	if errors.As(err, &tooLarge) {
		return false
	}
	var management *CustomerHubManagementError
	if errors.As(err, &management) {
		return sub2AccountHTTPStatusRetryable(management.StatusCode)
	}
	if response == nil {
		return true
	}
	return response.StatusCode >= 200 && response.StatusCode < 300 || sub2AccountHTTPStatusRetryable(response.StatusCode)
}

func waitForSub2AccountRetry(ctx context.Context, response *http.Response, attempt int) error {
	delay := sub2AccountRetryBaseDelay * time.Duration(1<<attempt)
	if response != nil {
		if retryAfter, ok := sub2RetryAfterDelay(response.Header.Get("Retry-After"), time.Now()); ok && retryAfter > delay {
			delay = retryAfter
		}
	}
	if delay > sub2AccountRetryMaxDelay {
		delay = sub2AccountRetryMaxDelay
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func sub2RetryAfterDelay(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	if delay := when.Sub(now); delay > 0 {
		return delay, true
	}
	return 0, true
}

func decodeSub2AccountHealthPageResponse(response *http.Response, limit int64) (sub2AccountHealthPage, sub2AccountResponseStats, error) {
	if response == nil || response.Body == nil {
		return sub2AccountHealthPage{}, sub2AccountResponseStats{}, errors.New("sub2 account response body is unavailable")
	}
	if response.ContentLength > limit {
		return sub2AccountHealthPage{}, sub2AccountResponseStats{}, &CustomerHubResponseTooLargeError{
			Limit: limit, ContentLength: response.ContentLength,
		}
	}
	limited := &io.LimitedReader{R: response.Body, N: limit + 1}
	hash := sha256.New()
	reader := io.TeeReader(limited, hash)
	page, err := decodeSub2AccountHealthPageReader(reader)
	if err != nil {
		_, _ = io.Copy(io.Discard, reader)
	}
	readBytes := limit + 1 - limited.N
	stats := sub2AccountResponseStats{BodyBytes: readBytes, SummaryHash: fmt.Sprintf("%x", hash.Sum(nil))}
	if readBytes > limit {
		return sub2AccountHealthPage{}, stats, &CustomerHubResponseTooLargeError{
			Limit: limit, ContentLength: response.ContentLength,
		}
	}
	if err != nil {
		return sub2AccountHealthPage{}, stats, err
	}
	return page, stats, nil
}

type sub2AccountHealthPage struct {
	Items         []CustomerHubAccountHealth
	Total         int
	Pages         int
	Page          int
	PageSize      int
	HasItems      bool
	HasTotal      bool
	HasPages      bool
	HasPage       bool
	HasPageSize   bool
	EnvelopeError string
}

func parseSub2AccountHealthPage(body []byte) (sub2AccountHealthPage, error) {
	return decodeSub2AccountHealthPageReader(bytes.NewReader(body))
}

func decodeSub2AccountHealthPageReader(reader io.Reader) (sub2AccountHealthPage, error) {
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	opening, err := decoder.Token()
	if err != nil {
		return sub2AccountHealthPage{}, err
	}
	if delimiter, ok := opening.(json.Delim); !ok || delimiter != '{' {
		return sub2AccountHealthPage{}, errors.New("sub2 account response root is not an object")
	}
	root := newSub2AccountHealthPage()
	data := newSub2AccountHealthPage()
	var dataObject bool
	var envelopeCode int64
	var hasEnvelopeCode bool
	var envelopeSuccess bool
	var hasEnvelopeSuccess bool
	var envelopeMessage, envelopeDetail, envelopeError string
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return sub2AccountHealthPage{}, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return sub2AccountHealthPage{}, errors.New("sub2 account response contains a non-string field name")
		}
		switch key {
		case "data":
			value, err := decoder.Token()
			if err != nil {
				return sub2AccountHealthPage{}, err
			}
			if delimiter, ok := value.(json.Delim); ok && delimiter == '{' {
				dataObject = true
				if err := decodeSub2AccountHealthPageObject(decoder, &data); err != nil {
					return sub2AccountHealthPage{}, err
				}
			} else if err := skipSub2JSONValueAfterToken(decoder, value); err != nil {
				return sub2AccountHealthPage{}, err
			}
		case "code":
			raw, err := decodeSub2RawValue(decoder)
			if err != nil {
				return sub2AccountHealthPage{}, err
			}
			envelopeCode, hasEnvelopeCode = sub2RawInt64(raw)
		case "success":
			raw, err := decodeSub2RawValue(decoder)
			if err != nil {
				return sub2AccountHealthPage{}, err
			}
			envelopeSuccess, hasEnvelopeSuccess = sub2RawBool(raw)
		case "message":
			raw, err := decodeSub2RawValue(decoder)
			if err != nil {
				return sub2AccountHealthPage{}, err
			}
			envelopeMessage = sub2RawMessage(raw)
		case "detail":
			raw, err := decodeSub2RawValue(decoder)
			if err != nil {
				return sub2AccountHealthPage{}, err
			}
			envelopeDetail = sub2RawMessage(raw)
		case "error":
			raw, err := decodeSub2RawValue(decoder)
			if err != nil {
				return sub2AccountHealthPage{}, err
			}
			envelopeError = sub2RawMessage(raw)
		default:
			if err := decodeSub2AccountHealthPageField(decoder, &root, key); err != nil {
				return sub2AccountHealthPage{}, err
			}
		}
	}
	if _, err := decoder.Token(); err != nil {
		return sub2AccountHealthPage{}, err
	}
	if token, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return sub2AccountHealthPage{}, errors.New("sub2 account response contains multiple JSON values")
		}
		return sub2AccountHealthPage{}, err
	} else if token != nil {
		return sub2AccountHealthPage{}, errors.New("sub2 account response contains multiple JSON values")
	}
	page := root
	if dataObject && data.HasItems {
		page = data
	}
	if !page.HasItems {
		return sub2AccountHealthPage{}, errors.New("sub2 account response did not include data.items")
	}
	if hasEnvelopeCode && envelopeCode != 0 {
		page.EnvelopeError = firstNonEmptyAny(envelopeMessage, envelopeDetail, envelopeError, fmt.Sprintf("code=%d", envelopeCode))
	}
	if hasEnvelopeSuccess && !envelopeSuccess && page.EnvelopeError == "" {
		page.EnvelopeError = firstNonEmptyAny(envelopeMessage, envelopeDetail, envelopeError, "operation returned success=false")
	}
	return page, nil
}

func newSub2AccountHealthPage() sub2AccountHealthPage {
	return sub2AccountHealthPage{Total: -1}
}

func decodeSub2AccountHealthPageObject(decoder *json.Decoder, page *sub2AccountHealthPage) error {
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return errors.New("sub2 account page contains a non-string field name")
		}
		if err := decodeSub2AccountHealthPageField(decoder, page, key); err != nil {
			return err
		}
	}
	_, err := decoder.Token()
	return err
}

func decodeSub2AccountHealthPageField(decoder *json.Decoder, page *sub2AccountHealthPage, key string) error {
	switch key {
	case "items":
		if page.HasItems {
			return errors.New("sub2 account page contains duplicate items fields")
		}
		opening, err := decoder.Token()
		if err != nil {
			return err
		}
		if delimiter, ok := opening.(json.Delim); !ok || delimiter != '[' {
			return errors.New("sub2 account page items is not an array")
		}
		page.HasItems = true
		page.Items = make([]CustomerHubAccountHealth, 0)
		for decoder.More() {
			var wire sub2AccountHealthWire
			if err := decoder.Decode(&wire); err != nil {
				return err
			}
			account, err := wire.account()
			if err != nil {
				return err
			}
			page.Items = append(page.Items, account)
		}
		_, err = decoder.Token()
		return err
	case "total", "total_count":
		value, valid, err := decodeSub2Scalar(decoder)
		if err != nil {
			return err
		}
		if !valid {
			return errors.New("sub2 account page total is invalid")
		}
		total, ok := int64FromAny(value)
		if !ok || total > int64(^uint(0)>>1) {
			return errors.New("sub2 account page total is invalid")
		}
		page.Total = int(total)
		page.HasTotal = true
		return nil
	case "pages":
		value, valid, err := decodeSub2Scalar(decoder)
		if err != nil {
			return err
		}
		if !valid {
			return errors.New("sub2 account page pages is invalid")
		}
		pages, ok := int64FromAny(value)
		if !ok || pages > int64(^uint(0)>>1) {
			return errors.New("sub2 account page pages is invalid")
		}
		page.Pages = int(pages)
		page.HasPages = true
		return nil
	case "page":
		value, valid, err := decodeSub2Scalar(decoder)
		if err != nil {
			return err
		}
		if !valid {
			return errors.New("sub2 account page page is invalid")
		}
		current, ok := int64FromAny(value)
		if !ok || current > int64(^uint(0)>>1) {
			return errors.New("sub2 account page page is invalid")
		}
		page.Page = int(current)
		page.HasPage = true
		return nil
	case "page_size":
		value, valid, err := decodeSub2Scalar(decoder)
		if err != nil {
			return err
		}
		if !valid {
			return errors.New("sub2 account page page_size is invalid")
		}
		current, ok := int64FromAny(value)
		if !ok || current > int64(^uint(0)>>1) {
			return errors.New("sub2 account page page_size is invalid")
		}
		page.PageSize = int(current)
		page.HasPageSize = true
		return nil
	default:
		return skipSub2JSONValue(decoder)
	}
}

func decodeSub2Scalar(decoder *json.Decoder) (any, bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, false, err
	}
	if delimiter, ok := token.(json.Delim); ok {
		if err := skipSub2JSONValueAfterToken(decoder, delimiter); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	return token, token != nil, nil
}

func skipSub2JSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	return skipSub2JSONValueAfterToken(decoder, token)
}

func skipSub2JSONValueAfterToken(decoder *json.Decoder, token json.Token) error {
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		for decoder.More() {
			if _, err := decoder.Token(); err != nil {
				return err
			}
			if err := skipSub2JSONValue(decoder); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	case '[':
		for decoder.More() {
			if err := skipSub2JSONValue(decoder); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	default:
		return errors.New("sub2 account response contains an invalid JSON delimiter")
	}
}

func decodeSub2RawValue(decoder *json.Decoder) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

type sub2AccountHealthWire struct {
	ID                    json.RawMessage `json:"id"`
	Name                  json.RawMessage `json:"name"`
	Status                json.RawMessage `json:"status"`
	Disabled              json.RawMessage `json:"disabled"`
	DisabledReason        json.RawMessage `json:"disabled_reason"`
	StatusMessage         json.RawMessage `json:"status_message"`
	LastHTTPStatus        json.RawMessage `json:"last_http_status"`
	HTTPStatus            json.RawMessage `json:"http_status"`
	StatusCode            json.RawMessage `json:"status_code"`
	ErrorCode             json.RawMessage `json:"error_code"`
	LastError             json.RawMessage `json:"last_error"`
	Schedulable           json.RawMessage `json:"schedulable"`
	Email                 json.RawMessage `json:"email"`
	ParentEmail           json.RawMessage `json:"parent_email"`
	WorkspaceID           json.RawMessage `json:"workspace_id"`
	ChatGPTAccountID      json.RawMessage `json:"chatgpt_account_id"`
	AccountID             json.RawMessage `json:"account_id"`
	AccessToken           json.RawMessage `json:"access_token"`
	ExpiresAt             json.RawMessage `json:"expires_at"`
	ErrorMessage          json.RawMessage `json:"error_message"`
	HasRefreshToken       json.RawMessage `json:"has_refresh_token"`
	Credentials           json.RawMessage `json:"credentials"`
	CredentialsStatus     json.RawMessage `json:"credentials_status"`
	Extra                 json.RawMessage `json:"extra"`
	ProxyID               json.RawMessage `json:"proxy_id"`
	ProxyFallbackOriginID json.RawMessage `json:"proxy_fallback_origin_id"`
}

type sub2AccountCredentialsWire struct {
	Email            json.RawMessage `json:"email"`
	WorkspaceID      json.RawMessage `json:"workspace_id"`
	ChatGPTAccountID json.RawMessage `json:"chatgpt_account_id"`
	AccountID        json.RawMessage `json:"account_id"`
	AccessToken      json.RawMessage `json:"access_token"`
	HasRefreshToken  json.RawMessage `json:"has_refresh_token"`
}

func (wire sub2AccountHealthWire) account() (CustomerHubAccountHealth, error) {
	id, valid := sub2RawInt64(wire.ID)
	if !valid || id <= 0 {
		return CustomerHubAccountHealth{}, errors.New("sub2 account id is missing or invalid")
	}
	var credentials, credentialStatus, extra sub2AccountCredentialsWire
	_ = json.Unmarshal(wire.Credentials, &credentials)
	_ = json.Unmarshal(wire.CredentialsStatus, &credentialStatus)
	_ = json.Unmarshal(wire.Extra, &extra)
	email := firstNonEmptyAny(
		sub2RawString(wire.Email), sub2RawString(credentials.Email), sub2RawString(wire.ParentEmail),
	)
	workspaceID := firstNonEmptyAny(
		sub2RawString(wire.WorkspaceID), sub2RawString(wire.ChatGPTAccountID), sub2RawString(wire.AccountID),
		sub2RawString(credentials.WorkspaceID), sub2RawString(credentials.ChatGPTAccountID), sub2RawString(credentials.AccountID),
		sub2RawString(extra.WorkspaceID), sub2RawString(extra.ChatGPTAccountID),
	)
	if workspaceID == "" {
		workspaceID = WorkspaceFromAccessToken(firstNonEmptyAny(sub2RawString(wire.AccessToken), sub2RawString(credentials.AccessToken)))
	}
	hasRefreshToken, _ := sub2RawBool(wire.HasRefreshToken)
	if !hasRefreshToken {
		hasRefreshToken, _ = sub2RawBool(credentialStatus.HasRefreshToken)
	}
	if !hasRefreshToken {
		hasRefreshToken, _ = sub2RawBool(credentials.HasRefreshToken)
	}
	proxyID, proxyIDPresent := parseSub2ProxyIDRaw(wire.ProxyID)
	var proxyFallbackOriginID *int64
	if value, valid := sub2RawInt64(wire.ProxyFallbackOriginID); valid && value > 0 {
		proxyFallbackOriginID = &value
	}
	disabled, _ := sub2RawBool(wire.Disabled)
	status := strings.ToLower(strings.TrimSpace(sub2RawString(wire.Status)))
	if status == "disabled" {
		disabled = true
	}
	disabledReason := firstNonEmptyAny(
		sub2RawString(wire.DisabledReason), sub2RawString(wire.StatusMessage),
		sub2RawString(wire.LastError), sub2RawString(wire.ErrorMessage), sub2RawString(wire.ErrorCode),
	)
	lastHTTPStatus := 0
	for _, raw := range []json.RawMessage{wire.LastHTTPStatus, wire.HTTPStatus, wire.StatusCode, wire.ErrorCode} {
		if value, valid := sub2RawInt64(raw); valid && value >= 100 && value <= 599 {
			lastHTTPStatus = int(value)
			break
		}
	}
	return CustomerHubAccountHealth{
		ID: id, Name: sub2RawString(wire.Name), Status: status,
		Disabled: disabled, DisabledReason: disabledReason, LastHTTPStatus: lastHTTPStatus,
		Schedulable: sub2RawBoolValue(wire.Schedulable), Email: normalizedEmail(email),
		WorkspaceID: normalizeHubWorkspaceID(workspaceID), ExpiresAt: sub2RawExpiry(wire.ExpiresAt),
		ProxyIDPresent: proxyIDPresent, ProxyID: proxyID, ProxyFallbackOriginID: proxyFallbackOriginID,
		ErrorMessage: sub2RawString(wire.ErrorMessage), HasRefreshToken: hasRefreshToken,
	}, nil
}

func parseSub2ProxyIDRaw(raw json.RawMessage) (*int64, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, true
	}
	value, valid := sub2RawInt64(raw)
	if !valid || value < 0 {
		return nil, false
	}
	if value == 0 {
		return nil, true
	}
	return &value, true
}

func parseSub2ProxyIDField(object map[string]any) (*int64, bool) {
	if object == nil {
		return nil, false
	}
	raw, present := object["proxy_id"]
	if !present {
		return nil, false
	}
	if raw == nil {
		return nil, true
	}
	value, valid := int64FromAny(raw)
	if !valid || value < 0 {
		return nil, false
	}
	if value == 0 {
		return nil, true
	}
	return &value, true
}

func sub2RawAny(raw json.RawMessage) any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil
	}
	return value
}

func sub2RawString(raw json.RawMessage) string {
	return stringFromAny(sub2RawAny(raw))
}

func sub2RawInt64(raw json.RawMessage) (int64, bool) {
	return int64FromAny(sub2RawAny(raw))
}

func sub2RawBool(raw json.RawMessage) (bool, bool) {
	return boolFromAny(sub2RawAny(raw))
}

func sub2RawBoolValue(raw json.RawMessage) bool {
	value, _ := sub2RawBool(raw)
	return value
}

func sub2RawExpiry(raw json.RawMessage) *time.Time {
	return hubExpiryTime(sub2RawAny(raw))
}

func sub2RawMessage(raw json.RawMessage) string {
	value := sub2RawAny(raw)
	if message := stringFromAny(value); message != "" {
		return message
	}
	object := objectFromAny(value)
	if object == nil {
		return ""
	}
	return firstNonEmptyAny(object["message"], object["detail"], object["error"])
}

func parseSub2AccountHealthDetail(body []byte) (CustomerHubAccountHealth, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return CustomerHubAccountHealth{}, err
	}
	rawAccount := json.RawMessage(body)
	if rawData := root["data"]; len(rawData) > 0 && !bytes.Equal(bytes.TrimSpace(rawData), []byte("null")) {
		rawAccount = rawData
	}
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(rawAccount, &wrapper); err == nil {
		if nested := wrapper["account"]; len(nested) > 0 && !bytes.Equal(bytes.TrimSpace(nested), []byte("null")) {
			rawAccount = nested
		}
	}
	if len(rawAccount) > 0 && !bytes.Equal(bytes.TrimSpace(rawAccount), []byte("null")) {
		var wire sub2AccountHealthWire
		if err := json.Unmarshal(rawAccount, &wire); err != nil {
			return CustomerHubAccountHealth{}, err
		}
		return wire.account()
	}
	var wire sub2AccountHealthWire
	if err := json.Unmarshal(body, &wire); err != nil {
		return CustomerHubAccountHealth{}, err
	}
	return wire.account()
}

func parseSub2AccountTestBody(body []byte, result *CustomerHubAccountTestResult) {
	if result == nil {
		return
	}
	seenComplete := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			continue
		}
		eventType := strings.ToLower(stringFromAny(event["type"]))
		switch eventType {
		case "test_complete":
			seenComplete = boolValue(event["success"])
		case "error":
			result.ErrorMessage = sub2TestErrorMessage(event["error"])
			if result.ErrorMessage == "" {
				result.ErrorMessage = stringFromAny(event["message"])
			}
		}
	}
	if result.ErrorMessage != "" {
		if match := sub2TestHTTPStatusPattern.FindStringSubmatch(result.ErrorMessage); len(match) == 2 {
			result.AccountStatusCode, _ = strconv.Atoi(match[1])
		}
	}
	result.AccountUnauthorized = result.AccountStatusCode == http.StatusUnauthorized
	result.OK = seenComplete && result.ErrorMessage == ""
}

func sub2TestErrorMessage(value any) string {
	if text := stringFromAny(value); text != "" {
		return text
	}
	object := objectFromAny(value)
	if object == nil {
		return ""
	}
	return firstNonEmptyAny(object["message"], object["error"], object["detail"])
}

func hubExpiryTime(value any) *time.Time {
	if parsed, ok := timeFromAny(value); ok {
		parsed = parsed.UTC()
		return &parsed
	}
	seconds, ok := int64FromAny(value)
	if !ok || seconds <= 0 {
		return nil
	}
	parsed := time.Unix(seconds, 0).UTC()
	return &parsed
}

func objectFromAny(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func arrayFromAny(value any) ([]any, bool) {
	items, ok := value.([]any)
	return items, ok
}

func valueFromObject(object map[string]any, key string) any {
	if object == nil {
		return nil
	}
	return object[key]
}

func firstNonEmptyAny(values ...any) string {
	for _, value := range values {
		if text := stringFromAny(value); text != "" {
			return text
		}
	}
	return ""
}

func boolValue(value any) bool {
	parsed, _ := boolFromAny(value)
	return parsed
}

func int64FromAny(value any) (int64, bool) {
	switch typed := value.(type) {
	case float64:
		if typed < 0 || typed != float64(int64(typed)) {
			return 0, false
		}
		return int64(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		return parsed, err == nil && parsed >= 0
	case int:
		return int64(typed), typed >= 0
	case int64:
		return typed, typed >= 0
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		return parsed, err == nil && parsed >= 0
	default:
		return 0, false
	}
}
