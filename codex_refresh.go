package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultCodexOAuthClientID          = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultCodexRefreshTimeout         = 30 * time.Second
	DefaultCodexRefreshResponseMaxSize = int64(1 << 20)
)

var defaultCodexRefreshEndpoints = []string{
	"https://auth.openai.com/api/oauth/oauth2/token",
	"https://auth.openai.com/oauth/token",
}

// CodexRefreshTokenResponse is the normalized response returned by OpenAI's
// OAuth refresh-token endpoints. RefreshToken is always populated: when the
// server does not rotate it, the previous refresh token is retained.
type CodexRefreshTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	ExpiresIn    int64  `json:"expires_in,omitempty"`
}

// CodexRefreshClient is safe for concurrent use when its fields are not
// mutated after construction. HTTPClient and Endpoints are injectable so the
// caller can use httptest without changing production endpoint constants.
type CodexRefreshClient struct {
	HTTPClient       *http.Client
	ClientID         string
	Endpoints        []string
	Timeout          time.Duration
	MaxResponseBytes int64
}

func NewCodexRefreshClient(httpClient *http.Client, endpoints ...string) *CodexRefreshClient {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	if len(endpoints) == 0 {
		endpoints = append([]string(nil), defaultCodexRefreshEndpoints...)
	} else {
		endpoints = append([]string(nil), endpoints...)
	}
	return &CodexRefreshClient{
		HTTPClient:       httpClient,
		ClientID:         DefaultCodexOAuthClientID,
		Endpoints:        endpoints,
		Timeout:          DefaultCodexRefreshTimeout,
		MaxResponseBytes: DefaultCodexRefreshResponseMaxSize,
	}
}

type CodexInvalidGrantError struct {
	Endpoint    string
	StatusCode  int
	Description string
}

func (err *CodexInvalidGrantError) Error() string {
	return formatCodexRefreshError("refresh token was rejected (invalid_grant)", err.Endpoint, err.StatusCode, err.Description)
}

type CodexRateLimitError struct {
	Endpoint    string
	StatusCode  int
	RetryAfter  time.Duration
	Description string
}

func (err *CodexRateLimitError) Error() string {
	message := formatCodexRefreshError("token refresh was rate limited", err.Endpoint, err.StatusCode, err.Description)
	if err.RetryAfter > 0 {
		message += fmt.Sprintf("; retry_after=%s", err.RetryAfter)
	}
	return message
}

type CodexServerError struct {
	Endpoint    string
	StatusCode  int
	Description string
}

func (err *CodexServerError) Error() string {
	return formatCodexRefreshError("token endpoint server error", err.Endpoint, err.StatusCode, err.Description)
}

type CodexNetworkError struct {
	Endpoint string
	Err      error
}

func (err *CodexNetworkError) Error() string {
	if err == nil || err.Err == nil {
		return "token refresh network error"
	}
	return fmt.Sprintf("token refresh network error; endpoint=%s: %v", err.Endpoint, err.Err)
}

func (err *CodexNetworkError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Err
}

type CodexOAuthHTTPError struct {
	Endpoint    string
	StatusCode  int
	OAuthCode   string
	Description string
}

func (err *CodexOAuthHTTPError) Error() string {
	message := "token endpoint returned an unexpected HTTP status"
	if err.OAuthCode != "" {
		message += "; oauth_error=" + err.OAuthCode
	}
	return formatCodexRefreshError(message, err.Endpoint, err.StatusCode, err.Description)
}

type CodexOAuthResponseError struct {
	Endpoint   string
	StatusCode int
	Reason     string
	Err        error
}

func (err *CodexOAuthResponseError) Error() string {
	message := formatCodexRefreshError("invalid token endpoint response", err.Endpoint, err.StatusCode, err.Reason)
	if err.Err != nil {
		message += ": " + err.Err.Error()
	}
	return message
}

func (err *CodexOAuthResponseError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Err
}

// Refresh exchanges refreshToken for a new access token. Endpoints are tried
// in order, allowing the current /api/oauth/oauth2/token route to fall back to
// the legacy /oauth/token route.
func (client *CodexRefreshClient) Refresh(ctx context.Context, refreshToken string) (CodexRefreshTokenResponse, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return CodexRefreshTokenResponse{}, errors.New("codex refresh token is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	config := client.normalized()
	if len(config.Endpoints) == 0 {
		return CodexRefreshTokenResponse{}, errors.New("codex refresh endpoint is required")
	}

	var bestErr error
	bestPriority := -1
	for _, endpoint := range config.Endpoints {
		endpoint = strings.TrimSpace(endpoint)
		if endpoint == "" {
			continue
		}
		response, err := config.refreshEndpoint(ctx, endpoint, refreshToken)
		if err == nil {
			return response, nil
		}
		if priority := codexRefreshErrorPriority(err); priority > bestPriority {
			bestErr = err
			bestPriority = priority
		}
	}
	if bestErr == nil {
		bestErr = errors.New("codex refresh endpoint is required")
	}
	return CodexRefreshTokenResponse{}, bestErr
}

func (client *CodexRefreshClient) normalized() *CodexRefreshClient {
	if client == nil {
		return NewCodexRefreshClient(nil)
	}
	copyClient := *client
	if copyClient.HTTPClient == nil {
		copyClient.HTTPClient = &http.Client{}
	}
	if strings.TrimSpace(copyClient.ClientID) == "" {
		copyClient.ClientID = DefaultCodexOAuthClientID
	}
	if copyClient.Timeout <= 0 {
		copyClient.Timeout = DefaultCodexRefreshTimeout
	}
	if copyClient.MaxResponseBytes <= 0 {
		copyClient.MaxResponseBytes = DefaultCodexRefreshResponseMaxSize
	}
	copyClient.Endpoints = append([]string(nil), copyClient.Endpoints...)
	if len(copyClient.Endpoints) == 0 {
		copyClient.Endpoints = append([]string(nil), defaultCodexRefreshEndpoints...)
	}
	return &copyClient
}

func (client *CodexRefreshClient) refreshEndpoint(ctx context.Context, endpoint, refreshToken string) (CodexRefreshTokenResponse, error) {
	parsedEndpoint, err := url.Parse(endpoint)
	if err != nil || parsedEndpoint.Host == "" || (parsedEndpoint.Scheme != "https" && parsedEndpoint.Scheme != "http") {
		return CodexRefreshTokenResponse{}, &CodexOAuthResponseError{Endpoint: endpoint, Reason: "invalid endpoint URL", Err: err}
	}

	requestCtx, cancel := context.WithTimeout(ctx, client.Timeout)
	defer cancel()
	body := url.Values{
		"client_id":     {strings.TrimSpace(client.ClientID)},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}.Encode()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, parsedEndpoint.String(), strings.NewReader(body))
	if err != nil {
		return CodexRefreshTokenResponse{}, &CodexOAuthResponseError{Endpoint: endpoint, Reason: "build request", Err: err}
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	safeHTTPClient := *client.HTTPClient
	safeHTTPClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	response, err := safeHTTPClient.Do(request)
	if err != nil {
		return CodexRefreshTokenResponse{}, &CodexNetworkError{Endpoint: endpoint, Err: err}
	}
	responseBody, readErr := readCodexRefreshResponse(response.Body, client.MaxResponseBytes)
	if readErr != nil {
		return CodexRefreshTokenResponse{}, &CodexOAuthResponseError{Endpoint: endpoint, StatusCode: response.StatusCode, Reason: "read response", Err: readErr}
	}

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return CodexRefreshTokenResponse{}, classifyCodexRefreshHTTPError(endpoint, response, responseBody, refreshToken)
	}

	var payload CodexRefreshTokenResponse
	if err := json.Unmarshal(responseBody, &payload); err != nil {
		return CodexRefreshTokenResponse{}, &CodexOAuthResponseError{Endpoint: endpoint, StatusCode: response.StatusCode, Reason: "response is not valid JSON", Err: err}
	}
	payload.AccessToken = strings.TrimSpace(payload.AccessToken)
	if payload.AccessToken == "" {
		return CodexRefreshTokenResponse{}, &CodexOAuthResponseError{Endpoint: endpoint, StatusCode: response.StatusCode, Reason: "response is missing access_token"}
	}
	payload.RefreshToken = strings.TrimSpace(payload.RefreshToken)
	if payload.RefreshToken == "" {
		payload.RefreshToken = refreshToken
	}
	return payload, nil
}

func readCodexRefreshResponse(body io.ReadCloser, limit int64) ([]byte, error) {
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}

type codexOAuthErrorPayload struct {
	Code        string
	Description string
}

func parseCodexOAuthError(body []byte, secret string) codexOAuthErrorPayload {
	var payload struct {
		Error            json.RawMessage `json:"error"`
		ErrorDescription string          `json:"error_description"`
		Message          string          `json:"message"`
	}
	result := codexOAuthErrorPayload{}
	if json.Unmarshal(body, &payload) == nil {
		var code string
		if json.Unmarshal(payload.Error, &code) == nil {
			result.Code = strings.TrimSpace(code)
		} else {
			var nested struct {
				Code        string `json:"code"`
				Type        string `json:"type"`
				Message     string `json:"message"`
				Description string `json:"description"`
			}
			if json.Unmarshal(payload.Error, &nested) == nil {
				result.Code = strings.TrimSpace(firstCodexRefreshText(nested.Code, nested.Type))
				result.Description = firstCodexRefreshText(nested.Message, nested.Description)
			}
		}
		result.Description = firstCodexRefreshText(result.Description, payload.ErrorDescription, payload.Message)
	}
	if result.Description == "" {
		result.Description = strings.TrimSpace(string(body))
	}
	result.Description = redactCodexRefreshSecret(result.Description, secret)
	if len(result.Description) > 512 {
		result.Description = result.Description[:512]
	}
	return result
}

func classifyCodexRefreshHTTPError(endpoint string, response *http.Response, body []byte, secret string) error {
	oauthErr := parseCodexOAuthError(body, secret)
	if strings.EqualFold(oauthErr.Code, "invalid_grant") {
		return &CodexInvalidGrantError{Endpoint: endpoint, StatusCode: response.StatusCode, Description: oauthErr.Description}
	}
	if response.StatusCode == http.StatusTooManyRequests {
		return &CodexRateLimitError{
			Endpoint:    endpoint,
			StatusCode:  response.StatusCode,
			RetryAfter:  parseCodexRetryAfter(response.Header.Get("Retry-After"), time.Now()),
			Description: oauthErr.Description,
		}
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return &CodexServerError{Endpoint: endpoint, StatusCode: response.StatusCode, Description: oauthErr.Description}
	}
	return &CodexOAuthHTTPError{
		Endpoint:    endpoint,
		StatusCode:  response.StatusCode,
		OAuthCode:   oauthErr.Code,
		Description: oauthErr.Description,
	}
}

func parseCodexRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if retryAt, err := http.ParseTime(value); err == nil && retryAt.After(now) {
		return retryAt.Sub(now)
	}
	return 0
}

func codexRefreshErrorPriority(err error) int {
	var invalidGrant *CodexInvalidGrantError
	if errors.As(err, &invalidGrant) {
		return 50
	}
	var rateLimit *CodexRateLimitError
	if errors.As(err, &rateLimit) {
		return 40
	}
	var serverErr *CodexServerError
	if errors.As(err, &serverErr) {
		return 30
	}
	var networkErr *CodexNetworkError
	if errors.As(err, &networkErr) {
		return 20
	}
	return 10
}

func formatCodexRefreshError(message, endpoint string, statusCode int, description string) string {
	if endpoint != "" {
		message += "; endpoint=" + endpoint
	}
	if statusCode != 0 {
		message += fmt.Sprintf("; status=%d", statusCode)
	}
	if description != "" {
		message += "; description=" + description
	}
	return message
}

func firstCodexRefreshText(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func redactCodexRefreshSecret(value, secret string) string {
	if secret == "" {
		return value
	}
	return strings.ReplaceAll(value, secret, "[redacted]")
}
