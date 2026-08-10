package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type SurfaceProbeResult struct {
	OK         bool
	StatusCode int
	Risk       string
	CSRFToken  bool
	Duration   time.Duration
}

func ProbeChatGPTSurface(ctx context.Context, client *http.Client, baseURL, deviceID string) (SurfaceProbeResult, error) {
	start := time.Now()
	result := SurfaceProbeResult{}
	if client == nil {
		return result, errors.New("http client is nil")
	}
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		base = "https://chatgpt.com"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base+"/api/auth/csrf", nil)
	if err != nil {
		return result, err
	}
	applyBrowserHeaders(req, BrowserHeaderInput{
		Base:      base,
		DeviceID:  deviceID,
		Accept:    "application/json",
		FetchDest: "empty",
		FetchMode: "cors",
		FetchSite: "same-origin",
	})
	resp, err := client.Do(req)
	if err != nil {
		result.Duration = time.Since(start)
		return result, err
	}
	defer resp.Body.Close()
	result.StatusCode = resp.StatusCode
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	result.Duration = time.Since(start)
	if readErr != nil {
		return result, readErr
	}
	if risk := classifySurfaceRisk(resp, body); risk != "" {
		result.Risk = risk
		return result, fmt.Errorf("surface probe blocked: %s", risk)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return result, fmt.Errorf("surface probe HTTP %d", resp.StatusCode)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return result, errors.New("surface probe csrf response is not JSON")
	}
	if token, _ := payload["csrfToken"].(string); strings.TrimSpace(token) == "" {
		return result, errors.New("surface probe missing csrfToken")
	}
	result.OK = true
	result.CSRFToken = true
	return result, nil
}

func classifySurfaceRisk(resp *http.Response, body []byte) string {
	if resp != nil {
		server := strings.ToLower(resp.Header.Get("server"))
		if strings.Contains(server, "cloudflare") {
			return "cloudflare_server"
		}
		if resp.StatusCode == http.StatusForbidden {
			return "http_403"
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			return "http_429"
		}
		if resp.StatusCode == http.StatusServiceUnavailable {
			return "http_503"
		}
	}
	text := strings.ToLower(string(body))
	markers := []string{
		"just a moment",
		"attention required",
		"cf-browser-verification",
		"cloudflare",
		"access denied",
		"challenge",
		"turnstile",
		"unusual activity",
		"suspicious",
		"不允许",
		"停止该目标 profile",
	}
	for _, marker := range markers {
		if strings.Contains(text, marker) {
			return marker
		}
	}
	return ""
}
