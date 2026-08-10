package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseProxySeedStripsKookeeySession(t *testing.T) {
	seed, err := ParseProxySeed("socks5://acct_custom_zone_US_sid_fixture_time_10:pass@proxy001.example:1080")
	if err != nil {
		t.Fatal(err)
	}
	if seed.Account != "acct" || seed.Password != "pass" || seed.Style != proxyStyleKookeey || seed.Protocol != "socks5" {
		t.Fatalf("unexpected seed: %#v", seed)
	}
	canonical := seed.CanonicalURL()
	if strings.Contains(canonical, "sid_fixture") || !strings.Contains(canonical, "acct:pass@") {
		t.Fatalf("canonical did not strip sticky SID: %s", canonical)
	}
}

func TestBuildProxySessionRotatesSIDByStyle(t *testing.T) {
	seed, err := ParseProxySeed("acct:pass@proxy001.example:1080")
	if err != nil {
		t.Fatal(err)
	}
	seed.Style = proxyStyleKookeey
	first, err := BuildProxySession(seed, "us", 10)
	if err != nil {
		t.Fatal(err)
	}
	second, err := RefreshProxySession(first, "US", 10)
	if err != nil {
		t.Fatal(err)
	}
	if first.SID == second.SID {
		t.Fatalf("expected rotated SID, got %s", first.SID)
	}
	if !strings.Contains(first.URL, "_custom_zone_US_sid_") || !strings.Contains(first.URL, "_time_10") {
		t.Fatalf("unexpected session URL: %s", first.URL)
	}
}

func TestProbeChatGPTSurfaceRequiresCSRFToken(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/auth/csrf" {
			t.Fatalf("unexpected probe request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("sec-ch-ua") == "" || r.Header.Get("oai-device-id") != "device-1" {
			t.Fatalf("probe missing L1 headers: %#v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"csrfToken":"ok"}`))
	}))
	defer upstream.Close()

	res, err := ProbeChatGPTSurface(context.Background(), upstream.Client(), upstream.URL, "device-1")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || !res.CSRFToken || res.StatusCode != http.StatusOK {
		t.Fatalf("unexpected probe result: %#v", res)
	}
}

func TestProbeChatGPTSurfaceRejectsCloudflareMarkers(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<html>Just a moment... Cloudflare challenge</html>`))
	}))
	defer upstream.Close()

	res, err := ProbeChatGPTSurface(context.Background(), upstream.Client(), upstream.URL, "device-1")
	if err == nil {
		t.Fatal("expected risk error")
	}
	if res.Risk == "" {
		t.Fatalf("missing risk classification: %#v", res)
	}
}
