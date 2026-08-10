package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildBrowserHeadersChromeIdentityLockstep(t *testing.T) {
	id := defaultBrowserIdentity()
	if id.UserAgent == "" || id.SecChUAFullVersion == "" {
		t.Fatal("default identity incomplete")
	}
	if !strings.Contains(id.UserAgent, "Chrome/"+id.SecChUAFullVersion) {
		t.Fatalf("UA/CH version mismatch: ua=%q full=%q", id.UserAgent, id.SecChUAFullVersion)
	}
	if got := chromeFullVersionFromUA(id.UserAgent); got != id.SecChUAFullVersion {
		t.Fatalf("chromeFullVersionFromUA=%q want %q", got, id.SecChUAFullVersion)
	}

	h := BuildBrowserHeaders(BrowserHeaderInput{
		Base:        "https://chatgpt.com",
		Token:       "tok",
		DeviceID:    "dev-1",
		Accept:      "*/*",
		ContentType: "application/json",
	})

	required := []string{
		"User-Agent",
		"Accept",
		"Accept-Language",
		"Authorization",
		"Content-Type",
		"Origin",
		"Referer",
		"oai-device-id",
		"oai-language",
		"sec-ch-ua",
		"sec-ch-ua-mobile",
		"sec-ch-ua-platform",
		"sec-ch-ua-arch",
		"sec-ch-ua-bitness",
		"sec-ch-ua-full-version",
		"sec-ch-ua-platform-version",
		"sec-ch-ua-full-version-list",
		"Sec-Fetch-Dest",
		"Sec-Fetch-Mode",
		"Sec-Fetch-Site",
	}
	for _, key := range required {
		if h.Get(key) == "" {
			t.Fatalf("missing required header %q", key)
		}
	}
	if h.Get("Authorization") != "Bearer tok" {
		t.Fatalf("authorization=%q", h.Get("Authorization"))
	}
	if h.Get("oai-device-id") != "dev-1" {
		t.Fatalf("device=%q", h.Get("oai-device-id"))
	}
	if h.Get("Cookie") != "oai-did=dev-1" {
		t.Fatalf("cookie=%q", h.Get("Cookie"))
	}
	if h.Get("Sec-Fetch-Mode") != "cors" || h.Get("Sec-Fetch-Site") != "same-origin" {
		t.Fatalf("fetch meta mode=%q site=%q", h.Get("Sec-Fetch-Mode"), h.Get("Sec-Fetch-Site"))
	}
	if h.Get("sec-ch-ua-full-version") != `"`+id.SecChUAFullVersion+`"` {
		t.Fatalf("full-version=%q", h.Get("sec-ch-ua-full-version"))
	}
	// L3 default off: builder itself never invents sentinel.
	if h.Get("openai-sentinel-token") != "" || h.Get("OpenAI-Sentinel-Token") != "" {
		t.Fatal("sentinel token must not be set by BuildBrowserHeaders")
	}
	if h.Get("x-datadog-trace-id") == "" || h.Get("traceparent") == "" {
		t.Fatal("expected datadog headers when default FingerprintOptions.Datadog=true")
	}
}

func TestBuildBrowserHeadersDatadogOptional(t *testing.T) {
	prev := activeFingerprint
	defer func() { activeFingerprint = prev }()
	activeFingerprint.Datadog = false

	h := BuildBrowserHeaders(BrowserHeaderInput{Base: "https://chatgpt.com", Token: "t", DeviceID: "d"})
	if h.Get("x-datadog-trace-id") != "" || h.Get("traceparent") != "" {
		t.Fatal("datadog headers must be absent when disabled")
	}
}

func TestRequestJoinOnceSendsL1HeadersWithoutSentinel(t *testing.T) {
	var saw http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		saw = r.Header.Clone()
		if r.Method != http.MethodPost {
			t.Errorf("method=%s", r.Method)
		}
		if r.URL.Path != "/backend-api/accounts/ws-1/invites/request" {
			t.Errorf("path=%s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	client := WorkspaceClient{BaseURL: upstream.URL, HTTP: upstream.Client()}
	if err := client.RequestJoinOnce(context.Background(), "ws-1", "join-at", "device-xyz"); err != nil {
		t.Fatal(err)
	}
	if saw == nil {
		t.Fatal("no request observed")
	}
	if got := saw.Get("Authorization"); got != "Bearer join-at" {
		t.Fatalf("authorization=%q", got)
	}
	if got := saw.Get("oai-device-id"); got != "device-xyz" {
		t.Fatalf("device=%q", got)
	}
	if got := saw.Get("sec-ch-ua"); got == "" {
		t.Fatal("missing sec-ch-ua on join")
	}
	if got := saw.Get("Sec-Fetch-Mode"); got != "cors" {
		t.Fatalf("Sec-Fetch-Mode=%q", got)
	}
	if saw.Get("openai-sentinel-token") != "" {
		t.Fatal("join must not send openai-sentinel-token by default")
	}
	// join default: no chatgpt-account-id (D-F9)
	if saw.Get("chatgpt-account-id") != "" {
		t.Fatal("join must not send chatgpt-account-id by default")
	}
	id := defaultBrowserIdentity()
	if !strings.Contains(saw.Get("User-Agent"), id.SecChUAFullVersion) {
		t.Fatalf("UA not lockstep with identity: %q", saw.Get("User-Agent"))
	}
}

func TestWarmHTTPClientUsesNavigationFingerprint(t *testing.T) {
	var method string
	var saw http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		saw = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	if err := WarmHTTPClient(context.Background(), upstream.Client(), upstream.URL); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodHead && method != http.MethodGet {
		t.Fatalf("unexpected warm method %s", method)
	}
	if saw.Get("User-Agent") == "" {
		t.Fatal("warm missing User-Agent")
	}
	if saw.Get("sec-ch-ua") == "" {
		t.Fatal("warm missing sec-ch-ua")
	}
	if saw.Get("Sec-Fetch-Mode") != "navigate" {
		t.Fatalf("warm Sec-Fetch-Mode=%q want navigate", saw.Get("Sec-Fetch-Mode"))
	}
	if saw.Get("openai-sentinel-token") != "" {
		t.Fatal("warm must not attach sentinel")
	}
}

func TestSetWorkspaceHeadersNoLongerThinOnly(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	setWorkspaceHeaders(req, "https://chatgpt.com", "abc", "did-9")
	if req.Header.Get("sec-ch-ua-platform") == "" {
		t.Fatal("expected client hints on setWorkspaceHeaders")
	}
	if req.Header.Get("oai-device-id") != "did-9" {
		t.Fatal("device id missing")
	}
	if req.Header.Get("Cookie") != "oai-did=did-9" {
		t.Fatalf("cookie=%q", req.Header.Get("Cookie"))
	}
}
