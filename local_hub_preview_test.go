package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func localHubPreviewFixture() LocalHubPreviewSnapshot {
	observedAt := time.Date(2026, time.August, 15, 3, 4, 5, 0, time.UTC)
	return LocalHubPreviewSnapshot{
		Version: localHubPreviewVersion, GeneratedAt: observedAt,
		Hub: LocalHubPreviewHub{
			HubType: "sub2api", AccountConcurrency: 30, Available: 7,
			ObservedAt: observedAt, Status: "available", Note: "capacity snapshot completed",
		},
	}
}

func writeLocalHubPreviewFixture(t *testing.T, snapshot LocalHubPreviewSnapshot) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub-preview.json")
	if err := writeLocalHubPreviewSnapshot(snapshot, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadLocalHubPreviewSnapshotRejectsUnknownSensitiveFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-preview.json")
	payload := `{"version":1,"generated_at":"2026-08-15T03:04:05Z","hub":{"hub_type":"sub2api","account_concurrency":30,"available":7,"observed_at":"2026-08-15T03:04:05Z","status":"available","note":"ok","approximate":false,"api_key":"must-not-be-accepted"}}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadLocalHubPreviewSnapshot(path); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("sensitive field was accepted: %v", err)
	}
}

func TestLoadLocalHubPreviewSnapshotAcceptsForecastV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-preview-v2.json")
	payload := `{"version":2,"generated_at":"2026-08-16T12:00:00Z","dashboard":{"auto_replenish":{"enabled":true,"execution_mode":"preview","hub_id":"preview-sub2","replenish_on_eta":true,"low_watermark":1,"target_watermark":4,"forecast_lead_minutes":30}},"hubs":[{"hub_id":"preview-sub2","hub_type":"sub2api","label":"preview","api_key_configured":true,"account_concurrency":20,"live_push_enabled":false,"live_push_allowed":false,"last_validation_status":"healthy"}],"hub_status":{"selected_hub_id":"preview-sub2","live_read_enabled":true,"hubs":[{"hub_id":"preview-sub2","hub_type":"sub2api","label":"preview","state":"healthy","observed_at":"2026-08-16T12:00:00Z","schedulable_accounts":2,"account_concurrency":20,"configured_capacity":40,"monitor_group_configured":true,"usage":{"state":"ready","scope":"hub_instance","observed_at":"2026-08-16T12:00:00Z","window_start":"2026-08-16T00:00:00Z","window_end":"2026-08-16T12:00:00Z","granularity":"hour","points":[],"confidence":"cold_start"},"supply":{"state":"ready","observed_at":"2026-08-16T12:00:00Z","lead_minutes":30,"available_now":2,"projected_schedulable_at_lead":1,"points":[{"at":"2026-08-16T12:00:00Z","schedulable_accounts":2}],"confidence":"exact"}}]}}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := loadLocalHubPreviewSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Version != localHubPreviewVersion || snapshot.HubStatus.SelectedHubID != "preview-sub2" || snapshot.Hub.HubID != "preview-sub2" {
		t.Fatalf("normalized v2 snapshot=%+v", snapshot)
	}
	if snapshot.HubStatus.Hubs[0].Usage == nil || snapshot.HubStatus.Hubs[0].Supply == nil {
		t.Fatalf("forecast curves were not loaded: %+v", snapshot.HubStatus.Hubs[0])
	}
}

func TestWriteLocalHubPreviewSnapshotReplacesExistingFileWithPrivateMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-preview.json")
	if err := os.WriteFile(path, []byte("legacy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeLocalHubPreviewSnapshot(localHubPreviewFixture(), path); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"api_key", "base_url", "admin_email", "admin_password", "group_ids", "customer"} {
		if strings.Contains(string(payload), forbidden) {
			t.Fatalf("snapshot contains forbidden field %q: %s", forbidden, payload)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("snapshot permissions = %04o, want 0600", mode)
		}
	}
}

func TestLoadLocalHubPreviewForListenRejectsNonLoopbackHost(t *testing.T) {
	path := writeLocalHubPreviewFixture(t, localHubPreviewFixture())
	if _, err := loadLocalHubPreviewForListen("0.0.0.0", path); err == nil {
		t.Fatal("non-loopback preview listener was accepted")
	}
	if snapshot, err := loadLocalHubPreviewForListen("127.0.0.1", path); err != nil || snapshot == nil {
		t.Fatalf("loopback preview listener was rejected: snapshot=%#v err=%v", snapshot, err)
	}
}

func TestLocalHubPreviewSub2RequiresSavedMonitorGroup(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("read-only preview unexpectedly called %s %s", r.Method, r.URL.String())
	}))
	defer remote.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: remote.URL, APIKey: "test-key",
	}, remote.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = snapshotLocalHubPreviewCapacity(t.Context(), adapter, time.Now().UTC())
	if err == nil || !strings.Contains(err.Error(), "refusing to create") {
		t.Fatalf("missing monitor group error = %v", err)
	}
}

func TestLocalHubPreviewHandlerIsLoopbackOnlyAndReadOnly(t *testing.T) {
	server, err := NewLocalHubPreviewServer(localHubPreviewFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	request := httptest.NewRequest(http.MethodGet, "/api/customer/local-hub-preview", nil)
	request.RemoteAddr = "127.0.0.1:12345"
	request.Host = "127.0.0.1:8443"
	request.Header.Set(localHubPreviewTokenHeader, server.localHubPreviewToken)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("local preview response = %d %s", response.Code, response.Body.String())
	}
	for _, forbidden := range []string{`"api_key":`, `"base_url":`, `"admin_email":`, `"admin_password":`, `"group_ids":`, `"last_validation_note":`, `"customer":`, "cipher"} {
		if strings.Contains(response.Body.String(), forbidden) {
			t.Fatalf("preview response leaks %q: %s", forbidden, response.Body.String())
		}
	}
	var payload localHubPreviewPayload
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.LocalPreview || payload.HubPreview.Available != 7 || payload.HubPreview.AccountConcurrency != 30 {
		t.Fatalf("unexpected preview payload: %#v", payload)
	}

	page := httptest.NewRequest(http.MethodGet, "/", nil)
	page.RemoteAddr = "[::1]:12345"
	page.Host = "localhost:8443"
	pageResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(pageResponse, page)
	if pageResponse.Code != http.StatusOK || !strings.Contains(pageResponse.Body.String(), localHubPreviewTokenHeader) ||
		!strings.Contains(pageResponse.Body.String(), server.localHubPreviewToken) {
		t.Fatalf("local preview page bootstrap = %d", pageResponse.Code)
	}
	for _, marker := range []string{"const method=String", "method!=='GET'", "status:405", "本机 Hub 预览为只读模式"} {
		if !strings.Contains(pageResponse.Body.String(), marker) {
			t.Fatalf("local preview page is missing write guard %q", marker)
		}
	}

	missingToken := httptest.NewRequest(http.MethodGet, "/api/customer/local-hub-preview", nil)
	missingToken.RemoteAddr = "127.0.0.1:12345"
	missingToken.Host = "localhost:8443"
	missingTokenResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(missingTokenResponse, missingToken)
	if missingTokenResponse.Code != http.StatusNotFound {
		t.Fatalf("missing preview token response = %d", missingTokenResponse.Code)
	}

	wrongHost := httptest.NewRequest(http.MethodGet, "/api/customer/local-hub-preview", nil)
	wrongHost.RemoteAddr = "127.0.0.1:12345"
	wrongHost.Host = "preview.example.test"
	wrongHost.Header.Set(localHubPreviewTokenHeader, server.localHubPreviewToken)
	wrongHostResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(wrongHostResponse, wrongHost)
	if wrongHostResponse.Code != http.StatusNotFound {
		t.Fatalf("non-loopback Host response = %d", wrongHostResponse.Code)
	}

	remote := httptest.NewRequest(http.MethodGet, "/api/customer/local-hub-preview", nil)
	remote.RemoteAddr = "192.0.2.10:12345"
	remote.Host = "localhost:8443"
	remote.Header.Set(localHubPreviewTokenHeader, server.localHubPreviewToken)
	remoteResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(remoteResponse, remote)
	if remoteResponse.Code != http.StatusNotFound {
		t.Fatalf("remote preview response = %d", remoteResponse.Code)
	}

	write := httptest.NewRequest(http.MethodPost, "/api/customer/redeem", nil)
	write.RemoteAddr = "127.0.0.1:12345"
	write.Host = "localhost:8443"
	writeResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(writeResponse, write)
	if writeResponse.Code != http.StatusMethodNotAllowed {
		t.Fatalf("local preview write response = %d %s", writeResponse.Code, writeResponse.Body.String())
	}

	otherCustomerAPI := httptest.NewRequest(http.MethodGet, "/api/customer/dashboard", nil)
	otherCustomerAPI.RemoteAddr = "127.0.0.1:12345"
	otherCustomerAPI.Host = "localhost:8443"
	otherResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(otherResponse, otherCustomerAPI)
	if otherResponse.Code != http.StatusNotFound {
		t.Fatalf("ordinary customer endpoint response = %d", otherResponse.Code)
	}
}

func TestLocalHubPreviewServerUsesPerProcessRandomToken(t *testing.T) {
	first, err := NewLocalHubPreviewServer(localHubPreviewFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := NewLocalHubPreviewServer(localHubPreviewFixture())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if first.localHubPreviewToken == "" || second.localHubPreviewToken == "" ||
		first.localHubPreviewToken == second.localHubPreviewToken {
		t.Fatal("local preview tokens must be non-empty and unique per server")
	}
	if !localHubPreviewTokenMatches(first.localHubPreviewToken, first.localHubPreviewToken) ||
		localHubPreviewTokenMatches(first.localHubPreviewToken, second.localHubPreviewToken) {
		t.Fatal("local preview token comparison is invalid")
	}
}
