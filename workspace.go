package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type ParsedToken struct {
	Email       string
	WorkspaceID string
	Token       string
}

type ParsedParentSession struct {
	Email       string
	Token       string
	WorkspaceID string
}

type WorkspaceClient struct {
	BaseURL string
	HTTP    *http.Client
}

type WorkspaceError struct {
	StatusCode int
	Body       string
}

type WorkspaceUser struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	SeatType string `json:"seat_type"`
}

func (e *WorkspaceError) Error() string {
	return fmt.Sprintf("空间接口返回 HTTP %d: %s", e.StatusCode, e.Body)
}

func ParseAccessTokens(input string) ([]ParsedToken, error) {
	seen := map[string]int{}
	var result []ParsedToken
	for index, raw := range strings.Split(input, "\n") {
		token := strings.TrimSpace(raw)
		if token == "" {
			continue
		}
		token = strings.TrimSpace(strings.TrimPrefix(token, "Bearer "))
		email, err := EmailFromAccessToken(token)
		if err != nil {
			return nil, fmt.Errorf("第 %d 行 AT 无效: %w", index+1, err)
		}
		workspaceID := WorkspaceFromAccessToken(token)
		if workspaceID == "" {
			return nil, fmt.Errorf("line %d access token is missing workspace_id", index+1)
		}
		item := ParsedToken{Email: email, WorkspaceID: workspaceID, Token: token}
		if existing, ok := seen[workspaceID]; ok {
			// Refreshed credentials for the same workspace replace the earlier line.
			result[existing] = item
		} else {
			seen[workspaceID] = len(result)
			result = append(result, item)
		}
	}
	if len(result) == 0 {
		return nil, errors.New("请至少录入一个有效的 access_token")
	}
	return result, nil
}

func ParseParentSessions(input string) ([]ParsedParentSession, error) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return nil, errors.New("母号会话数据为空")
	}
	if strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[") {
		var objects []json.RawMessage
		if strings.HasPrefix(raw, "[") {
			if err := json.Unmarshal([]byte(raw), &objects); err != nil {
				return nil, fmt.Errorf("母号会话 JSON 数组无效: %w", err)
			}
		} else {
			objects = []json.RawMessage{json.RawMessage(raw)}
		}
		result := make([]ParsedParentSession, 0, len(objects))
		seen := map[string]bool{}
		for index, object := range objects {
			var session struct {
				AccessToken       string `json:"accessToken"`
				LegacyAccessToken string `json:"access_token"`
				User              struct {
					Email string `json:"email"`
				} `json:"user"`
				Account struct {
					ID string `json:"id"`
				} `json:"account"`
			}
			if err := json.Unmarshal(object, &session); err != nil {
				return nil, fmt.Errorf("第 %d 个母号会话 JSON 无效: %w", index+1, err)
			}
			token := strings.TrimSpace(session.AccessToken)
			if token == "" {
				token = strings.TrimSpace(session.LegacyAccessToken)
			}
			if token == "" {
				return nil, fmt.Errorf("第 %d 个母号会话缺少 accessToken", index+1)
			}
			tokenEmail, err := EmailFromAccessToken(token)
			if err != nil {
				return nil, fmt.Errorf("第 %d 个母号 accessToken 无效: %w", index+1, err)
			}
			email := strings.TrimSpace(session.User.Email)
			if email == "" {
				email = tokenEmail
			}
			if !strings.EqualFold(email, tokenEmail) {
				return nil, fmt.Errorf("第 %d 个母号会话邮箱与 accessToken 不匹配", index+1)
			}
			workspaceID := strings.TrimSpace(session.Account.ID)
			if workspaceID == "" {
				workspaceID = WorkspaceFromAccessToken(token)
			}
			if workspaceID == "" {
				return nil, fmt.Errorf("第 %d 个母号会话缺少 account.id", index+1)
			}
			key := strings.ToLower(email) + "\x00" + workspaceID
			if !seen[key] {
				seen[key] = true
				result = append(result, ParsedParentSession{Email: email, Token: token, WorkspaceID: workspaceID})
			}
		}
		if len(result) == 0 {
			return nil, errors.New("母号会话 JSON 中没有有效账号")
		}
		return result, nil
	}

	tokens, err := ParseAccessTokens(raw)
	if err != nil {
		return nil, err
	}
	result := make([]ParsedParentSession, 0, len(tokens))
	for _, token := range tokens {
		result = append(result, ParsedParentSession{
			Email:       token.Email,
			Token:       token.Token,
			WorkspaceID: WorkspaceFromAccessToken(token.Token),
		})
	}
	return result, nil
}

func WorkspaceFromAccessToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	auth, _ := claims["https://api.openai.com/auth"].(map[string]any)
	workspaceID, _ := auth["chatgpt_account_id"].(string)
	return strings.TrimSpace(workspaceID)
}

func ParseProxyList(input string) ([]string, error) {
	seen := map[string]bool{}
	var result []string
	for index, raw := range strings.Split(input, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		normalized, err := normalizeProxy(line)
		if err != nil {
			return nil, fmt.Errorf("第 %d 行代理无效: %w", index+1, err)
		}
		if !seen[normalized] {
			seen[normalized] = true
			result = append(result, normalized)
		}
	}
	if len(result) == 0 {
		return nil, errors.New("代理列表为空")
	}
	return result, nil
}

func normalizeProxy(value string) (string, error) {
	raw := strings.TrimSpace(value)
	if !strings.Contains(raw, "://") {
		parts := strings.SplitN(raw, ":", 4)
		switch len(parts) {
		case 2:
			raw = "http://" + raw
		case 4:
			host, port, username, password := parts[0], parts[1], parts[2], parts[3]
			raw = (&url.URL{
				Scheme: "http",
				Host:   net.JoinHostPort(host, port),
				User:   url.UserPassword(username, password),
			}).String()
		default:
			return "", errors.New("应为 host:port 或 host:port:user:pass")
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.Port() == "" {
		return "", errors.New("缺少代理主机或端口")
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("代理端口无效")
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", errors.New("仅支持 http、https、socks5 或 socks5h")
	}
	return parsed.String(), nil
}

func EmailFromAccessToken(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return "", errors.New("不是 JWT 格式")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("JWT payload 无法解码")
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", errors.New("JWT payload 不是 JSON")
	}
	if email := stringClaim(claims, "email"); email != "" {
		return email, nil
	}
	if profile, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
		if email := stringClaim(profile, "email"); email != "" {
			return email, nil
		}
	}
	return "", errors.New("JWT 中没有邮箱字段")
}

func stringClaim(data map[string]any, key string) string {
	value, _ := data[key].(string)
	return strings.TrimSpace(value)
}

func NewHTTPClient(proxy string) (*http.Client, error) {
	return newHTTPClientWithOptions(proxy, httpClientOptions{
		Timeout:             35 * time.Second,
		MaxIdleConns:        0,
		MaxIdleConnsPerHost: 0,
		MaxConnsPerHost:     0,
	})
}

type httpClientOptions struct {
	Timeout             time.Duration
	MaxIdleConns        int
	MaxIdleConnsPerHost int
	MaxConnsPerHost     int
}

func NewBarrierHTTPClient(proxy string) (*http.Client, error) {
	return newHTTPClientWithOptions(proxy, httpClientOptions{
		Timeout:             12 * time.Second,
		MaxIdleConns:        2048,
		MaxIdleConnsPerHost: 1024,
		MaxConnsPerHost:     1024,
	})
}

func newHTTPClientWithOptions(proxy string, opts httpClientOptions) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if opts.MaxIdleConns > 0 {
		transport.MaxIdleConns = opts.MaxIdleConns
	}
	if opts.MaxIdleConnsPerHost > 0 {
		transport.MaxIdleConnsPerHost = opts.MaxIdleConnsPerHost
	}
	if opts.MaxConnsPerHost > 0 {
		transport.MaxConnsPerHost = opts.MaxConnsPerHost
	}
	if opts.Timeout > 0 && opts.Timeout <= 15*time.Second {
		// Keep barrier dials from hanging the whole warm wave.
		transport.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		transport.TLSHandshakeTimeout = 5 * time.Second
		transport.ResponseHeaderTimeout = opts.Timeout
		transport.ExpectContinueTimeout = 0
		transport.DisableCompression = true
	}
	if strings.TrimSpace(proxy) != "" {
		parsed, err := url.Parse(proxy)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return nil, errors.New("代理地址格式无效")
		}
		switch parsed.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, errors.New("代理仅支持 http、https、socks5 或 socks5h")
		}
		transport.Proxy = http.ProxyURL(parsed)
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 35 * time.Second
	}
	return &http.Client{Transport: transport, Timeout: timeout}, nil
}

func WarmHTTPClient(ctx context.Context, client *http.Client, baseURL string) error {
	if client == nil {
		return errors.New("http client is nil")
	}
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	warmCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(warmCtx, http.MethodHead, base+"/", nil)
	if err != nil {
		return err
	}
	applyBrowserHeaders(req, BrowserHeaderInput{
		Base:       base,
		Navigation: true,
		FetchSite:  "none",
	})
	resp, err := client.Do(req)
	if err != nil {
		// Some edges reject HEAD; fall back to GET with immediate body discard.
		req, reqErr := http.NewRequestWithContext(warmCtx, http.MethodGet, base+"/", nil)
		if reqErr != nil {
			return err
		}
		applyBrowserHeaders(req, BrowserHeaderInput{
			Base:       base,
			Navigation: true,
			FetchSite:  "none",
		})
		resp, err = client.Do(req)
		if err != nil {
			return err
		}
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return nil
}

func (c WorkspaceClient) RequestJoin(ctx context.Context, workspaceID, token, deviceID string) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	endpoint := base + "/backend-api/accounts/" + url.PathEscape(workspaceID) + "/invites/request"
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(nil))
		if err != nil {
			return err
		}
		setWorkspaceHeaders(req, base, token, deviceID)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
			if attempt < 2 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Second):
				}
				continue
			}
			return err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		text := strings.TrimSpace(string(body))
		if resp.StatusCode == http.StatusConflict && alreadySubmitted(text) {
			return nil
		}
		lastErr = &WorkspaceError{StatusCode: resp.StatusCode, Body: text}
		if resp.StatusCode != http.StatusTooManyRequests || attempt == 2 {
			return lastErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt*2) * time.Second):
		}
	}
	return lastErr
}

// RequestJoinOnce fires a single invites/request with no sleep/retry.
// Used by barrier mode where the hot path must only pay network cost.
func (c WorkspaceClient) RequestJoinOnce(ctx context.Context, workspaceID, token, deviceID string) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	endpoint := base + "/backend-api/accounts/" + url.PathEscape(workspaceID) + "/invites/request"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(nil))
	if err != nil {
		return err
	}
	setWorkspaceHeaders(req, base, token, deviceID)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if readErr != nil {
		return readErr
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	text := strings.TrimSpace(string(body))
	if resp.StatusCode == http.StatusConflict && alreadySubmitted(text) {
		return nil
	}
	return &WorkspaceError{StatusCode: resp.StatusCode, Body: text}
}

func (c WorkspaceClient) WaitForMembership(ctx context.Context, workspaceID, token, deviceID string, timeout time.Duration) error {
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		member, err := c.checkMembership(deadlineCtx, workspaceID, token, deviceID)
		if err == nil && member {
			return nil
		}
		var endpointErr *WorkspaceError
		if errors.As(err, &endpointErr) && endpointErr.StatusCode >= 400 && endpointErr.StatusCode < 500 && endpointErr.StatusCode != 429 {
			return err
		}
		select {
		case <-deadlineCtx.Done():
			return errors.New("等待空间成员状态超时")
		case <-time.After(2 * time.Second):
		}
	}
}

func (c WorkspaceClient) EnableAutoAuthorization(ctx context.Context, workspaceID, token, deviceID string) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	settings := []struct {
		key  string
		body string
	}{
		{key: "workspace_discoverable", body: `{"value":true,"use_workspace_name_for_discovery":true}`},
		{key: "auto_accept_requests", body: `{"value":true}`},
		{key: "auto_provision", body: `{"value":true}`},
	}
	for _, setting := range settings {
		endpoint := base + "/backend-api/accounts/" + url.PathEscape(workspaceID) + "/settings/" + setting.key
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(setting.body))
		if err != nil {
			return err
		}
		setWorkspaceHeaders(req, base, token, deviceID)
		req.Header.Set("chatgpt-account-id", workspaceID)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return &WorkspaceError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
		}
	}
	return nil
}

func (c WorkspaceClient) SetDefaultChatGPTSeat(ctx context.Context, workspaceID, token, deviceID string) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	endpoint := base + "/backend-api/accounts/" + url.PathEscape(workspaceID) + "/settings/default_seat_type"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(`{"value":"default"}`))
	if err != nil {
		return err
	}
	setWorkspaceHeaders(req, base, token, deviceID)
	req.Header.Set("chatgpt-account-id", workspaceID)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if readErr != nil {
		return readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &WorkspaceError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	return nil
}

func (c WorkspaceClient) ListWorkspaceUsers(ctx context.Context, workspaceID, token, deviceID string) ([]WorkspaceUser, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	const limit = 100
	users := make([]WorkspaceUser, 0)
	for offset := 0; ; offset += limit {
		endpoint := base + "/backend-api/accounts/" + url.PathEscape(workspaceID) + "/users"
		query := url.Values{}
		query.Set("offset", strconv.Itoa(offset))
		query.Set("limit", strconv.Itoa(limit))
		query.Set("query", "")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil)
		if err != nil {
			return nil, err
		}
		setWorkspaceHeaders(req, base, token, deviceID)
		req.Header.Set("chatgpt-account-id", workspaceID)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &WorkspaceError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
		}
		var page struct {
			Items []WorkspaceUser `json:"items"`
			Total int             `json:"total"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("解析 Workspace 成员列表失败: %w", err)
		}
		users = append(users, page.Items...)
		if len(users) >= page.Total || len(page.Items) == 0 {
			return users, nil
		}
	}
}

func (c WorkspaceClient) SetWorkspaceUserSeatType(
	ctx context.Context,
	workspaceID string,
	user WorkspaceUser,
	seatType string,
	token string,
	deviceID string,
) error {
	if seatType != "default" && seatType != "usage_based" {
		return errors.New("席位类型无效")
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	endpoint := base + "/backend-api/accounts/" + url.PathEscape(workspaceID) + "/users/" + url.PathEscape(user.ID)
	body, err := json.Marshal(map[string]string{"seat_type": seatType})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	setWorkspaceHeaders(req, base, token, deviceID)
	req.Header.Set("chatgpt-account-id", workspaceID)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if readErr != nil {
		return readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &WorkspaceError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(responseBody))}
	}
	return nil
}

func (c WorkspaceClient) checkMembership(ctx context.Context, workspaceID, token, deviceID string) (bool, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/backend-api/accounts/check/v4-2023-04-27", nil)
	if err != nil {
		return false, err
	}
	setWorkspaceHeaders(req, base, token, deviceID)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, &WorkspaceError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return false, err
	}
	return containsWorkspace(data, workspaceID), nil
}

func setWorkspaceHeaders(req *http.Request, base, token, deviceID string) {
	applyBrowserHeaders(req, BrowserHeaderInput{
		Base:        base,
		Token:       token,
		DeviceID:    deviceID,
		Accept:      "*/*",
		ContentType: "application/json",
		FetchDest:   "empty",
		FetchMode:   "cors",
		FetchSite:   "same-origin",
	})
}

func alreadySubmitted(body string) bool {
	lower := strings.ToLower(body)
	for _, marker := range []string{"already", "pending", "member", "request"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func containsWorkspace(value any, workspaceID string) bool {
	switch item := value.(type) {
	case map[string]any:
		for _, key := range []string{"account_id", "accountId", "workspace_id", "workspaceId", "id"} {
			if fmt.Sprint(item[key]) == workspaceID {
				return true
			}
		}
		for _, child := range item {
			if containsWorkspace(child, workspaceID) {
				return true
			}
		}
	case []any:
		for _, child := range item {
			if containsWorkspace(child, workspaceID) {
				return true
			}
		}
	}
	return false
}

func randomDeviceID() string {
	data := make([]byte, 16)
	if _, err := rand.Read(data); err != nil {
		return ""
	}
	data[6] = (data[6] & 0x0f) | 0x40
	data[8] = (data[8] & 0x3f) | 0x80
	hexValue := hex.EncodeToString(data)
	return hexValue[0:8] + "-" + hexValue[8:12] + "-" + hexValue[12:16] + "-" + hexValue[16:20] + "-" + hexValue[20:]
}
