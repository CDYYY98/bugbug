package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseSub2ProxyURL(t *testing.T) {
	spec, fingerprint, err := parseSub2ProxyURL("socks5://user:p%40ss@proxy.example:1080/")
	if err != nil {
		t.Fatal(err)
	}
	if spec.Protocol != "socks5" || spec.Host != "proxy.example" || spec.Port != 1080 || spec.Username != "user" || spec.Password != "p@ss" {
		t.Fatalf("unexpected proxy spec: %#v", spec)
	}
	if len(fingerprint) != 64 {
		t.Fatalf("fingerprint length = %d", len(fingerprint))
	}
	for _, raw := range []string{"ftp://proxy.example:21", "socks5://proxy.example:1080/path", "socks5://proxy.example:70000", "socks5://proxy.example:1080?q=1"} {
		if _, _, err := parseSub2ProxyURL(raw); err == nil {
			t.Fatalf("invalid proxy URL accepted: %s", raw)
		}
	}
}

func TestKeyedSub2ProxyFingerprintDoesNotStorePlainDigest(t *testing.T) {
	t.Setenv("CODEXFLOW_MASTER_KEY", strings.Repeat("01", 32))
	spec, plainDigest, err := parseSub2ProxyURL("socks5://user:weak-password@proxy.example:1080")
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := keyedSub2ProxyFingerprint(spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(fingerprint) != 64 || fingerprint == plainDigest {
		t.Fatalf("keyed fingerprint = %q, plain digest = %q", fingerprint, plainDigest)
	}
}

func TestSub2ProxyListIsSanitizedAndCreateUsesAPIKey(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	created := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "admin-key" {
			t.Fatalf("x-api-key missing")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2ProxyAllPath:
			if created {
				_, _ = w.Write([]byte(`{"code":0,"data":[{"id":11,"name":"existing","protocol":"http","host":"proxy.example","port":8080,"username":"","password":"secret","status":"active"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == sub2ProxiesPath:
			if !strings.HasPrefix(r.Header.Get("Idempotency-Key"), "bugteam-sub2-proxy-direct-v1-") {
				t.Fatalf("unexpected idempotency key: %q", r.Header.Get("Idempotency-Key"))
			}
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload["password"] != "secret" || payload["fallback_mode"] != "direct" {
				t.Fatalf("unexpected create payload: %#v", payload)
			}
			created = true
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":12,"name":"created","protocol":"socks5","host":"proxy.example","port":1080,"username":"u","password":"secret","status":"active","fallback_mode":"direct"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: server.URL, APIKey: "admin-key"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	options, err := adapter.ListSub2Proxies(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(options) != 0 {
		t.Fatalf("initial options = %#v", options)
	}
	spec, fingerprint, err := parseSub2ProxyURL("socks5://u:secret@proxy.example:1080")
	if err != nil {
		t.Fatal(err)
	}
	option, err := adapter.ensureSub2Proxy(t.Context(), spec, "created", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if option.ID != 12 || !option.UsernameConfigured {
		t.Fatalf("unexpected created option: %#v", option)
	}
	if strings.Contains(option.Name, "secret") || strings.Contains(option.Address, "secret") {
		t.Fatalf("proxy secret leaked: %#v", option)
	}
}

func TestSub2ProxyListFiltersInactiveAndExpired(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "admin-key" {
			http.Error(w, "missing admin key", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":[
			{"id":1,"name":"active","protocol":"http","host":"one.example","port":8080,"status":"active","expires_at":"2999-01-01T00:00:00Z"},
			{"id":2,"name":"inactive","protocol":"http","host":"two.example","port":8080,"status":"inactive","expires_at":"2999-01-01T00:00:00Z"},
			{"id":3,"name":"expired","protocol":"http","host":"three.example","port":8080,"status":"active","expires_at":"2000-01-01T00:00:00Z"},
			{"id":4,"name":"legacy","protocol":"socks5","host":"four.example","port":1080,"status":""}
		]}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: server.URL, APIKey: "admin-key"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	options, err := adapter.ListSub2Proxies(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(options) != 2 || options[0].ID != 1 || options[1].ID != 4 {
		t.Fatalf("selectable options = %#v", options)
	}
}

func TestSub2ProxyListRejectsManagementEnvelopeError(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sub2ProxyAllPath {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"code":1,"message":"invalid api key","data":[]}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "admin-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.ListSub2Proxies(t.Context()); err == nil {
		t.Fatal("management envelope error was accepted as an empty proxy list")
	}
}

func TestEnsureSub2ProxyDoesNotReuseLegacyNoFallbackRoute(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var creates atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2ProxyAllPath:
			_, _ = w.Write([]byte(`{"code":0,"data":[{"id":21,"name":"legacy","protocol":"socks5","host":"proxy.example","port":1080,"username":"u","password":"secret","status":"active","fallback_mode":"none"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == sub2ProxiesPath:
			creates.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":22,"name":"direct","protocol":"socks5","host":"proxy.example","port":1080,"username":"u","password":"secret","status":"active","fallback_mode":"direct"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "admin-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	spec, fingerprint, err := parseSub2ProxyURL("socks5://u:secret@proxy.example:1080")
	if err != nil {
		t.Fatal(err)
	}
	option, err := adapter.ensureSub2Proxy(t.Context(), spec, "direct", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if option.ID != 22 || creates.Load() != 1 {
		t.Fatalf("resolved option=%#v creates=%d", option, creates.Load())
	}
}

func TestSub2ProxyHealthUsesAdminAPIAndCachesSuccess(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != sub2ProxiesPath+"/88"+sub2ProxyTestPathSuffix {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-api-key") != "health-admin-key" {
			http.Error(w, "missing admin key", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"success":true,"message":"Proxy is accessible","latency_ms":42}}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "health-admin-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	first, err := adapter.TestSub2Proxy(t.Context(), 88)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Healthy || !first.Success || first.Cached || first.StatusCode != http.StatusOK || first.LatencyMS == nil || *first.LatencyMS != 42 {
		t.Fatalf("first health result = %#v", first)
	}
	second, err := adapter.CheckSub2ProxyHealth(t.Context(), 88)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Healthy || !second.Cached || calls.Load() != 1 {
		t.Fatalf("cached health result = %#v calls=%d", second, calls.Load())
	}
}

func TestSub2ProxyHealthNestedFailureWinsAndIsCached(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"success":true,"data":{"success":false,"message":"dial socks5://user:secret@proxy.example:1080 failed"}}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "failure-admin-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	first, err := adapter.TestSub2Proxy(t.Context(), 89)
	if err != nil {
		t.Fatal(err)
	}
	if first.Healthy || first.Success || first.Cached {
		t.Fatalf("failure health result = %#v", first)
	}
	if strings.Contains(first.Message, "secret") || strings.Contains(first.Message, "proxy.example") {
		t.Fatalf("proxy secret leaked in health result: %#v", first)
	}
	second, err := adapter.TestSub2Proxy(t.Context(), 89)
	if err != nil {
		t.Fatal(err)
	}
	if second.Healthy || !second.Cached || calls.Load() != 1 {
		t.Fatalf("cached failure result = %#v calls=%d", second, calls.Load())
	}
}

func TestSub2ProxyHealthFailsClosedOnHTTPAndMalformedResponses(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       string
	}{
		{name: "http error", statusCode: http.StatusBadGateway, body: `proxy password=secret`, want: "proxy test http_502"},
		{name: "malformed success", statusCode: http.StatusOK, body: `not-json`, want: "proxy test returned invalid response"},
		{name: "missing success", statusCode: http.StatusOK, body: `{"code":0,"data":{"message":"done"}}`, want: "proxy test response omitted success status"},
		{name: "management envelope error", statusCode: http.StatusOK, body: `{"code":1,"data":{"success":false,"message":"invalid api key"}}`, want: "proxy test management error"},
	}
	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(test.statusCode)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
				HubType: "sub2api", BaseURL: server.URL, APIKey: "closed-admin-key",
			}, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			result, err := adapter.TestSub2Proxy(t.Context(), int64(100+index))
			if err != nil {
				t.Fatal(err)
			}
			if result.Healthy || result.Success || result.ProbeKnown || result.Message != test.want {
				t.Fatalf("health result = %#v, want message %q", result, test.want)
			}
		})
	}
}

func TestSub2ProxyHealthCacheTTL(t *testing.T) {
	base := time.Date(2026, 8, 16, 0, 0, 0, 0, time.UTC)
	successKey := "test-success-ttl"
	storeSub2ProxyHealth(successKey, CustomerHubProxyTestResult{ProxyID: 1, Healthy: true, Success: true, CheckedAt: base}, base)
	if _, ok := cachedSub2ProxyHealth(successKey, base.Add(29*time.Second)); !ok {
		t.Fatal("successful proxy test expired before 30 seconds")
	}
	if _, ok := cachedSub2ProxyHealth(successKey, base.Add(31*time.Second)); ok {
		t.Fatal("successful proxy test remained cached after 30 seconds")
	}

	failureKey := "test-failure-ttl"
	storeSub2ProxyHealth(failureKey, CustomerHubProxyTestResult{ProxyID: 2, Healthy: false, CheckedAt: base}, base)
	if _, ok := cachedSub2ProxyHealth(failureKey, base.Add(119*time.Second)); !ok {
		t.Fatal("failed proxy test expired before 2 minutes")
	}
	if _, ok := cachedSub2ProxyHealth(failureKey, base.Add(121*time.Second)); ok {
		t.Fatal("failed proxy test remained cached after 2 minutes")
	}
}

func TestAutoReplenishProxyForHubScopesProxyToBoundHub(t *testing.T) {
	proxyID := int64(502)

	if got := autoReplenishProxyForHub(&proxyID, "hub-primary", "hub-secondary"); got != nil {
		t.Fatalf("proxy for a different Hub = %v, want nil", *got)
	}
	got := autoReplenishProxyForHub(&proxyID, " hub-primary ", "HUB-PRIMARY")
	if got == nil || *got != proxyID {
		t.Fatalf("proxy for matching Hub = %v, want %d", got, proxyID)
	}
	if got == &proxyID {
		t.Fatal("matching proxy result aliases caller storage")
	}
}

func TestAutoReplenishSub2ProxyPersistsAndSnapshotsOnPostgres(t *testing.T) {
	database, repository, principal, _, now := setupAutoReplenishIntegrationTest(t, "sub2-proxy", 100_000)
	t.Setenv("CODEXFLOW_HUB_ALLOW_INSECURE", "1")

	var creates atomic.Int32
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "proxy-admin-key" {
			http.Error(w, "missing admin key", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2ProxyAllPath:
			if creates.Load() == 0 {
				_, _ = w.Write([]byte(`{"code":0,"data":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":[{"id":502,"name":"created","protocol":"socks5","host":"proxy.example","port":1080,"username":"u","password":"secret","status":"active","fallback_mode":"direct"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == sub2ProxiesPath:
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if payload["protocol"] != "socks5" || payload["username"] != "u" || payload["password"] != "secret" {
				http.Error(w, "unexpected proxy payload", http.StatusBadRequest)
				return
			}
			creates.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":502,"name":"created","protocol":"socks5","host":"proxy.example","port":1080,"username":"u","password":"secret","status":"active","fallback_mode":"direct"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(proxyServer.Close)

	livePush := true
	hub, err := repository.UpsertHubConnection(context.Background(), principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "proxy-settings", BaseURL: proxyServer.URL,
		APIKey: "proxy-admin-key", GroupIDs: []int{1}, AccountConcurrency: 1,
		LivePushEnabled: &livePush,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	productCode := "auto-replenish-sub2-proxy"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 10_000)
	settings.Sub2ProxyMode = autoReplenishSub2ProxyCustom
	settings.Sub2ProxyURL = "socks5://u:secret@proxy.example:1080"
	type saveResult struct {
		settings CustomerAutoReplenishSettings
		err      error
	}
	start := make(chan struct{})
	results := make(chan saveResult, 2)
	for range 2 {
		go func() {
			<-start
			saved, saveErr := repository.SaveAutoReplenishSettings(context.Background(), principal, settings, now.Add(time.Second))
			results <- saveResult{settings: saved, err: saveErr}
		}()
	}
	close(start)
	var saved CustomerAutoReplenishSettings
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		saved = result.settings
	}
	if creates.Load() != 1 || !saved.Sub2ProxyConfigured || saved.Sub2ProxyID == nil || *saved.Sub2ProxyID != 502 {
		t.Fatalf("saved proxy = %#v creates=%d", saved, creates.Load())
	}
	encodedSettings, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Sub2ProxyURL != "" || strings.Contains(string(encodedSettings), "sub2_proxy_fingerprint") || strings.Contains(string(encodedSettings), "secret") {
		t.Fatalf("write-only proxy material leaked through settings response: %s", encodedSettings)
	}

	var hubInternalID, mode, fingerprint string
	var proxyID int64
	var settingsVersion int64
	if err := database.pool.QueryRow(context.Background(), `
		SELECT settings.version, settings.hub_connection_id::text, settings.sub2_proxy_mode,
		       settings.sub2_proxy_id, settings.sub2_proxy_fingerprint
		FROM customer_auto_replenish_settings settings
		WHERE settings.organization_id=$1`, principal.OrganizationID).Scan(
		&settingsVersion, &hubInternalID, &mode, &proxyID, &fingerprint,
	); err != nil {
		t.Fatal(err)
	}
	if mode != autoReplenishSub2ProxyCustom || proxyID != 502 || len(fingerprint) != 64 || strings.Contains(fingerprint, "secret") {
		t.Fatalf("stored mode/id/fingerprint = %q/%d/%q", mode, proxyID, fingerprint)
	}

	created, err := repository.insertAutoReplenishRun(context.Background(), liveAutoReplenishPolicy{
		Principal: principal, SettingsVersion: settingsVersion,
		HubInternalID: hubInternalID, HubPublicID: hub.PublicID,
		ProductCode: productCode, PollIntervalSeconds: 5, CooldownMinutes: settings.CooldownMinutes,
		MaxBudgetFen: settings.MaxBudgetFen, AutoPush: true, Sub2ProxyID: saved.Sub2ProxyID,
	}, "proxy_snapshot_test", 0, 1, 500, now.Add(2*time.Second))
	if err != nil || !created {
		t.Fatalf("insert proxy snapshot run: created=%v err=%v", created, err)
	}
	order, err := repository.CreatePickupOrder(context.Background(), principal, productCode, 1, "proxy-binding-order", now.Add(2500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(context.Background(), `
		UPDATE customer_auto_replenish_runs
		SET pickup_order_public_id=$2
		WHERE organization_id=$1 AND trigger_reason='proxy_snapshot_test'`, principal.OrganizationID, order.PublicID); err != nil {
		t.Fatal(err)
	}
	boundProxyID, boundHubID, bound, err := repository.activeAutoReplenishPushBinding(context.Background(), principal, order.PublicID, hub.PublicID)
	if err != nil || !bound || boundProxyID == nil || *boundProxyID != 502 || boundHubID != hub.PublicID {
		t.Fatalf("active push binding = %v/%q/%v err=%v", boundProxyID, boundHubID, bound, err)
	}
	secondaryLivePush := false
	secondaryHub, err := repository.UpsertHubConnection(context.Background(), principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "proxy-secondary", BaseURL: proxyServer.URL,
		APIKey: "proxy-admin-key", GroupIDs: []int{1}, AccountConcurrency: 1,
		LivePushEnabled: &secondaryLivePush,
	}, now.Add(2501*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	unboundProxyID, unboundHubID, unbound, err := repository.activeAutoReplenishPushBinding(context.Background(), principal, order.PublicID, secondaryHub.PublicID)
	if err != nil || unbound || unboundProxyID != nil || unboundHubID != "" {
		t.Fatalf("secondary Hub push binding = %v/%q/%v err=%v, want no binding", unboundProxyID, unboundHubID, unbound, err)
	}

	settings = saved
	settings.Sub2ProxyMode = autoReplenishSub2ProxyNone
	settings.Sub2ProxyID = nil
	if _, err := repository.SaveAutoReplenishSettings(context.Background(), principal, settings, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	var runProxyID int64
	if err := database.pool.QueryRow(context.Background(), `
		SELECT sub2_proxy_id FROM customer_auto_replenish_runs
		WHERE organization_id=$1 AND trigger_reason='proxy_snapshot_test'`, principal.OrganizationID).Scan(&runProxyID); err != nil {
		t.Fatal(err)
	}
	if runProxyID != 502 {
		t.Fatalf("run proxy snapshot = %d, want 502", runProxyID)
	}
	if creates.Load() != 1 {
		t.Fatalf("proxy create count = %d, want 1", creates.Load())
	}
}

func TestAutoReplenishSub2ProxySaveSerializesAcrossModes(t *testing.T) {
	_, repository, principal, _, now := setupAutoReplenishIntegrationTest(t, "sub2-proxy-mode-race", 100_000)
	t.Setenv("CODEXFLOW_HUB_ALLOW_INSECURE", "1")

	listStarted := make(chan struct{})
	releaseList := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseList) }) })
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "proxy-admin-key" {
			http.Error(w, "missing admin key", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2ProxyAllPath:
			startOnce.Do(func() { close(listStarted) })
			select {
			case <-releaseList:
				_, _ = w.Write([]byte(`{"code":0,"data":[]}`))
			case <-r.Context().Done():
			}
		case r.Method == http.MethodPost && r.URL.Path == sub2ProxiesPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":701,"name":"created","protocol":"socks5","host":"proxy.example","port":1080,"username":"u","password":"secret","status":"active","fallback_mode":"direct"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(proxyServer.Close)

	livePush := true
	hub, err := repository.UpsertHubConnection(context.Background(), principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "proxy-mode-race", BaseURL: proxyServer.URL,
		APIKey: "proxy-admin-key", GroupIDs: []int{1}, AccountConcurrency: 1,
		LivePushEnabled: &livePush,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	custom := liveAutoReplenishTestSettings("auto-replenish-sub2-proxy-mode-race", hub.PublicID, 10_000)
	custom.Sub2ProxyMode = autoReplenishSub2ProxyCustom
	custom.Sub2ProxyURL = "socks5://u:secret@proxy.example:1080"
	none := custom
	none.Sub2ProxyMode = autoReplenishSub2ProxyNone
	none.Sub2ProxyURL = ""
	none.Sub2ProxyID = nil

	customResult := make(chan error, 1)
	go func() {
		_, saveErr := repository.SaveAutoReplenishSettings(context.Background(), principal, custom, now.Add(time.Second))
		customResult <- saveErr
	}()
	select {
	case <-listStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("custom proxy save did not reach remote list call")
	}

	noneResult := make(chan error, 1)
	go func() {
		_, saveErr := repository.SaveAutoReplenishSettings(context.Background(), principal, none, now.Add(2*time.Second))
		noneResult <- saveErr
	}()
	select {
	case saveErr := <-noneResult:
		t.Fatalf("none-mode save bypassed organization lock: %v", saveErr)
	case <-time.After(200 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(releaseList) })

	for name, result := range map[string]<-chan error{"custom": customResult, "none": noneResult} {
		select {
		case saveErr := <-result:
			if saveErr != nil {
				t.Fatalf("%s save: %v", name, saveErr)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s save timed out", name)
		}
	}
	saved, err := repository.AutoReplenishSettings(context.Background(), principal, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Sub2ProxyMode != autoReplenishSub2ProxyNone || saved.Sub2ProxyID != nil || saved.Sub2ProxyConfigured {
		t.Fatalf("final proxy mode = %#v, want none", saved)
	}
}

func TestAutoReplenishSettingsPartialUpdatesAreSerialized(t *testing.T) {
	_, repository, principal, _, now := setupAutoReplenishIntegrationTest(t, "settings-partial-race", 100_000)
	initial := liveAutoReplenishTestSettings("auto-replenish-settings-partial-race", "", 10_000)
	initial.Enabled = false
	initial.LivePush = false
	initial.TargetWatermark = 10
	initial.CooldownMinutes = 5
	if _, err := repository.SaveAutoReplenishSettings(context.Background(), principal, initial, now); err != nil {
		t.Fatal(err)
	}

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var closeOnce sync.Once
	t.Cleanup(func() { closeOnce.Do(func() { close(releaseFirst) }) })
	firstResult := make(chan error, 1)
	go func() {
		_, err := repository.updateAutoReplenishSettings(context.Background(), principal, now.Add(time.Second), func(settings *CustomerAutoReplenishSettings) error {
			close(firstEntered)
			<-releaseFirst
			settings.TargetWatermark = 25
			return nil
		})
		firstResult <- err
	}()
	select {
	case <-firstEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("first partial update did not acquire organization lock")
	}

	secondEntered := make(chan struct{})
	secondResult := make(chan error, 1)
	go func() {
		_, err := repository.updateAutoReplenishSettings(context.Background(), principal, now.Add(2*time.Second), func(settings *CustomerAutoReplenishSettings) error {
			close(secondEntered)
			settings.CooldownMinutes = 30
			return nil
		})
		secondResult <- err
	}()
	select {
	case <-secondEntered:
		t.Fatal("second partial update bypassed organization lock")
	case <-time.After(200 * time.Millisecond):
	}
	closeOnce.Do(func() { close(releaseFirst) })

	for name, result := range map[string]<-chan error{"first": firstResult, "second": secondResult} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("%s partial update: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s partial update timed out", name)
		}
	}
	final, err := repository.AutoReplenishSettings(context.Background(), principal, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if final.TargetWatermark != 25 || final.CooldownMinutes != 30 {
		t.Fatalf("final partial settings = target %d cooldown %d", final.TargetWatermark, final.CooldownMinutes)
	}
}
