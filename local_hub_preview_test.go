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

	remote := httptest.NewRequest(http.MethodGet, "/api/customer/local-hub-preview", nil)
	remote.RemoteAddr = "192.0.2.10:12345"
	remoteResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(remoteResponse, remote)
	if remoteResponse.Code != http.StatusNotFound {
		t.Fatalf("remote preview response = %d", remoteResponse.Code)
	}

	write := httptest.NewRequest(http.MethodPost, "/api/customer/redeem", nil)
	write.RemoteAddr = "127.0.0.1:12345"
	writeResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(writeResponse, write)
	if writeResponse.Code != http.StatusMethodNotAllowed {
		t.Fatalf("local preview write response = %d %s", writeResponse.Code, writeResponse.Body.String())
	}

	otherCustomerAPI := httptest.NewRequest(http.MethodGet, "/api/customer/dashboard", nil)
	otherCustomerAPI.RemoteAddr = "127.0.0.1:12345"
	otherResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(otherResponse, otherCustomerAPI)
	if otherResponse.Code != http.StatusNotFound {
		t.Fatalf("ordinary customer endpoint response = %d", otherResponse.Code)
	}
}
