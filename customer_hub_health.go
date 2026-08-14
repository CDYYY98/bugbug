package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	sub2AccountPageSize       = 100
	sub2AccountPageSafetyMax  = 1000
	sub2AccountTestPathSuffix = "/test"
)

var (
	ErrCustomerHubAccountNotFound  = errors.New("customer hub account not found")
	ErrCustomerHubAccountAmbiguous = errors.New("customer hub account match is ambiguous")
	sub2TestHTTPStatusPattern      = regexp.MustCompile(`(?i)(?:api returned|authentication failed(?:[^0-9]{0,32})|returned)[^0-9]{0,8}([1-5][0-9]{2})`)
)

// CustomerHubManagementError identifies a failure of the Hub management API
// itself. In particular, an HTTP 401 here means the configured management
// authentication was rejected (after the adapter's single Sub2 JWT refresh
// retry); it must not be confused with a tested account returning 401.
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

func (err *CustomerHubManagementError) NotFound() bool {
	return err != nil && err.StatusCode == http.StatusNotFound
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
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	Status          string     `json:"status"`
	Schedulable     bool       `json:"schedulable"`
	Email           string     `json:"email"`
	WorkspaceID     string     `json:"workspace_id"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	ErrorMessage    string     `json:"error_message"`
	HasRefreshToken bool       `json:"has_refresh_token"`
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
	if err := adapter.enableSub2AccountScheduling(ctx, id); err != nil {
		log.Printf("sub2 account %d credentials applied but enabling schedulable failed: %v", id, err)
		return err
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
	accounts := make([]CustomerHubAccountHealth, 0)
	for page := 1; page <= sub2AccountPageSafetyMax; page++ {
		pathname := fmt.Sprintf("%s?page=%d&page_size=%d", sub2HealthPath, page, sub2AccountPageSize)
		request, err := adapter.newJSONRequest(ctx, http.MethodGet, pathname, nil)
		if err != nil {
			return nil, err
		}
		response, body, err := adapter.do(request)
		if err != nil {
			return nil, err
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return nil, newCustomerHubManagementError("list_accounts", response.StatusCode, body, response.Status)
		}
		items, total, pages, err := parseSub2AccountHealthPage(body)
		if err != nil {
			return nil, fmt.Errorf("parse sub2 account page %d: %w", page, err)
		}
		accounts = append(accounts, items...)
		if pages > 0 && page >= pages {
			return accounts, nil
		}
		if total >= 0 && len(accounts) >= total {
			return accounts, nil
		}
		if pages == 0 && len(items) < sub2AccountPageSize {
			return accounts, nil
		}
	}
	return nil, errors.New("sub2 account pagination exceeds safety limit")
}

func (adapter *CustomerHubHTTPAdapter) GetSub2Account(ctx context.Context, id int64) (CustomerHubAccountHealth, error) {
	if err := adapter.requireSub2HealthAdapter(); err != nil {
		return CustomerHubAccountHealth{}, err
	}
	if id <= 0 {
		return CustomerHubAccountHealth{}, errors.New("sub2 account id must be positive")
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2HealthPath+"/"+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return CustomerHubAccountHealth{}, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubAccountHealth{}, err
	}
	if response.StatusCode == http.StatusNotFound {
		return CustomerHubAccountHealth{}, fmt.Errorf("%w: %s", ErrCustomerHubAccountNotFound, trimHubBody(body, response.Status))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return CustomerHubAccountHealth{}, newCustomerHubManagementError("get_account", response.StatusCode, body, response.Status)
	}
	account, err := parseSub2AccountHealthDetail(body)
	if err != nil {
		return CustomerHubAccountHealth{}, fmt.Errorf("parse sub2 account %d: %w", id, err)
	}
	return account, nil
}

// MatchSub2Account requires both normalized email and workspace_id. If the
// list response omits workspace identity, matching candidates are resolved
// through the account-detail endpoint before a result is accepted.
func (adapter *CustomerHubHTTPAdapter) MatchSub2Account(ctx context.Context, email, workspaceID string) (CustomerHubAccountHealth, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	workspaceID = strings.TrimSpace(workspaceID)
	if email == "" || workspaceID == "" {
		return CustomerHubAccountHealth{}, errors.New("email and workspace_id are required")
	}
	accounts, err := adapter.ListSub2Accounts(ctx)
	if err != nil {
		return CustomerHubAccountHealth{}, err
	}
	matches := make([]CustomerHubAccountHealth, 0, 1)
	for _, account := range accounts {
		if strings.ToLower(strings.TrimSpace(account.Email)) != email {
			continue
		}
		candidate := account
		if strings.TrimSpace(candidate.WorkspaceID) == "" {
			candidate, err = adapter.GetSub2Account(ctx, account.ID)
			if err != nil {
				return CustomerHubAccountHealth{}, err
			}
		}
		if strings.TrimSpace(candidate.WorkspaceID) == workspaceID {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return CustomerHubAccountHealth{}, ErrCustomerHubAccountNotFound
	}
	if len(matches) > 1 {
		return CustomerHubAccountHealth{}, ErrCustomerHubAccountAmbiguous
	}
	return matches[0], nil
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

func parseSub2AccountHealthPage(body []byte) ([]CustomerHubAccountHealth, int, int, error) {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, -1, 0, err
	}
	data := objectFromAny(root["data"])
	if data == nil {
		data = root
	}
	rawItems, ok := arrayFromAny(data["items"])
	if !ok {
		if direct, directOK := arrayFromAny(root["items"]); directOK {
			rawItems, ok = direct, true
		}
	}
	if !ok {
		return nil, -1, 0, errors.New("sub2 account response did not include data.items")
	}
	items := make([]CustomerHubAccountHealth, 0, len(rawItems))
	for _, raw := range rawItems {
		object := objectFromAny(raw)
		if object == nil {
			return nil, -1, 0, errors.New("sub2 account item is not an object")
		}
		account, err := parseSub2AccountHealthObject(object)
		if err != nil {
			return nil, -1, 0, err
		}
		items = append(items, account)
	}
	total := -1
	if value, valid := nonNegativeIntFromAny(data["total"]); valid {
		total = value
	} else if value, valid := nonNegativeIntFromAny(data["total_count"]); valid {
		total = value
	}
	pages, _ := nonNegativeIntFromAny(data["pages"])
	return items, total, pages, nil
}

func parseSub2AccountHealthDetail(body []byte) (CustomerHubAccountHealth, error) {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return CustomerHubAccountHealth{}, err
	}
	object := objectFromAny(root["data"])
	if object == nil {
		object = root
	}
	return parseSub2AccountHealthObject(object)
}

func parseSub2AccountHealthObject(object map[string]any) (CustomerHubAccountHealth, error) {
	id, valid := int64FromAny(object["id"])
	if !valid || id <= 0 {
		return CustomerHubAccountHealth{}, errors.New("sub2 account id is missing or invalid")
	}
	credentials := objectFromAny(object["credentials"])
	credentialStatus := objectFromAny(object["credentials_status"])
	extra := objectFromAny(object["extra"])

	email := firstNonEmptyAny(
		object["email"],
		valueFromObject(credentials, "email"),
		object["parent_email"],
	)
	workspaceID := firstNonEmptyAny(
		object["workspace_id"],
		object["chatgpt_account_id"],
		object["account_id"],
		valueFromObject(credentials, "workspace_id"),
		valueFromObject(credentials, "chatgpt_account_id"),
		valueFromObject(credentials, "account_id"),
		valueFromObject(extra, "workspace_id"),
		valueFromObject(extra, "chatgpt_account_id"),
	)
	if workspaceID == "" {
		accessToken := firstNonEmptyAny(object["access_token"], valueFromObject(credentials, "access_token"))
		workspaceID = WorkspaceFromAccessToken(accessToken)
	}

	hasRefreshToken, _ := boolFromAny(object["has_refresh_token"])
	if !hasRefreshToken {
		hasRefreshToken, _ = boolFromAny(valueFromObject(credentialStatus, "has_refresh_token"))
	}
	if !hasRefreshToken {
		hasRefreshToken, _ = boolFromAny(valueFromObject(credentials, "has_refresh_token"))
	}

	return CustomerHubAccountHealth{
		ID:              id,
		Name:            stringFromAny(object["name"]),
		Status:          stringFromAny(object["status"]),
		Schedulable:     boolValue(object["schedulable"]),
		Email:           strings.ToLower(strings.TrimSpace(email)),
		WorkspaceID:     strings.TrimSpace(workspaceID),
		ExpiresAt:       hubExpiryTime(object["expires_at"]),
		ErrorMessage:    stringFromAny(object["error_message"]),
		HasRefreshToken: hasRefreshToken,
	}, nil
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
