package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOverviewReturnsArrayForEmptyJobs(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d", response.Code)
	}
	var payload struct {
		Jobs []Job `json:"jobs"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Jobs == nil || len(payload.Jobs) != 0 {
		t.Fatalf("expected empty jobs array, got %#v", payload.Jobs)
	}
}

func TestOperationsIndexServesGoConsole(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/operations/", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d", response.Code)
	}
	body := response.Body.String()
	for _, needle := range []string{
		"管理面板",
		"请求空间",
		"账号池",
		"Seed池",
		"接码设置",
		"Team开通",
		"req-mode",
		"barrier",
		"btn-start-request",
	} {
		if !strings.Contains(body, needle) {
			t.Fatalf("console missing %q", needle)
		}
	}
}

func TestAdminDashboardServesProtectedNavigation(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/", nil))
	for _, needle := range []string{"Commerce Admin", "Admin API Key", "/admin/operations/", "商品、加款、库存、客户开通"} {
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), needle) {
			t.Fatalf("admin commerce dashboard missing %q: status=%d body=%q", needle, response.Code, response.Body.String())
		}
	}
}

func TestAdminAPITokenExtraction(t *testing.T) {
	token, err := newAdminAPIToken()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "adm_") || len(token) < 32 {
		t.Fatalf("unexpected admin token format: %q", token)
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/api/products", nil)
	request.Header.Set("X-Admin-Token", token)
	if got := adminAPITokenFromRequest(request); got != token {
		t.Fatalf("X-Admin-Token extraction = %q, want token", got)
	}
	bearer := httptest.NewRequest(http.MethodGet, "/admin/api/products", nil)
	bearer.Header.Set("Authorization", "Bearer "+token)
	if got := adminAPITokenFromRequest(bearer); got != token {
		t.Fatalf("Bearer extraction = %q, want token", got)
	}
	customer := httptest.NewRequest(http.MethodGet, "/admin/api/products", nil)
	customer.Header.Set("Authorization", "Bearer cfk_not_admin")
	if got := adminAPITokenFromRequest(customer); got != "" {
		t.Fatalf("customer token must not authenticate admin api: %q", got)
	}
}

func TestCustomerPortalAndPublicStatus(t *testing.T) {
	t.Setenv("CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP", "")
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	page := httptest.NewRecorder()
	server.Handler().ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/", nil))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "BUGTEAM ACCESS") || !strings.Contains(page.Body.String(), "自动补池") || !strings.Contains(page.Body.String(), "/api/customer/register") || !strings.Contains(page.Body.String(), "/api/customer/auth/reset-password") || !strings.Contains(page.Body.String(), "忘记密码") {
		t.Fatalf("customer portal response = %d", page.Code)
	}
	status := httptest.NewRecorder()
	server.Handler().ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/api/public/status", nil))
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"status":"online"`) || !strings.Contains(status.Body.String(), `"register_email_otp_required":true`) {
		t.Fatalf("public status response = %d %s", status.Code, status.Body.String())
	}
	legacy := httptest.NewRecorder()
	server.Handler().ServeHTTP(legacy, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if legacy.Code != http.StatusNotFound {
		t.Fatalf("legacy operator API status = %d, want 404", legacy.Code)
	}
}

func TestPublicStatusDisablesRegisterEmailOTP(t *testing.T) {
	t.Setenv("CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP", "0")
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	status := httptest.NewRecorder()
	server.Handler().ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/api/public/status", nil))
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"register_email_otp_required":false`) {
		t.Fatalf("public status response = %d %s", status.Code, status.Body.String())
	}
}

func TestRequestConfigReshufflePersistsAssignmentOrder(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/request-config/reshuffle", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	var config RequestConfig
	if err := json.Unmarshal(response.Body.Bytes(), &config); err != nil {
		t.Fatal(err)
	}
	if config.AssignmentOffset != 1 {
		t.Fatalf("expected offset 1, got %d", config.AssignmentOffset)
	}
	stored, err := store.GetRequestConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stored.AssignmentOffset != 1 {
		t.Fatalf("stored offset: %d", stored.AssignmentOffset)
	}
	if got := rotateIDs([]int64{1, 2, 3}, stored.AssignmentOffset); fmt.Sprint(got) != "[2 3 1]" {
		t.Fatalf("unexpected rotated order: %v", got)
	}
}

func waitForServerTestJobStatus(t *testing.T, store *Store, jobID string, want string) Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := store.GetJob(context.Background(), jobID, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == want {
			return got
		}
		if got.Status == "failed" || got.Status == "cancelled" {
			if got.Status != want {
				t.Fatalf("job reached %s, want %s: %s", got.Status, want, got.StatusLabel)
			}
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not reach %s", want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCreateJoinUsesSavedCountryAndSIDAttemptConfig(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	var csrfCalls atomic.Int32
	var lastAuth atomic.Value
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.String() == "http://chatgpt.test/api/auth/csrf" {
			csrfCalls.Add(1)
			lastAuth.Store(r.Header.Get("Proxy-Authorization"))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html>Cloudflare challenge</html>`))
			return
		}
		t.Fatalf("unexpected proxied request: %s %s", r.Method, r.URL.String())
	}))
	defer proxyServer.Close()
	if _, err := store.UpsertAccount(context.Background(), "config-chain@example.com", "workspace-config-chain", "config-token"); err != nil {
		t.Fatal(err)
	}
	proxyURL := "http://acct_custom_zone_US_sid_fixture_time_10:pass@" + strings.TrimPrefix(proxyServer.URL, "http://")
	if _, err := store.UpsertProxy(context.Background(), proxyURL); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	server.manager.workspaceBaseURL = "http://chatgpt.test"
	configReq := httptest.NewRequest(http.MethodPost, "/admin/api/request-config", strings.NewReader(`{"workspace_id":"workspace-test","concurrency":1,"mode":"barrier","use_stored":true,"use_stored_proxies":true,"country":"HK","max_sid_attempts":1}`))
	configReq.Header.Set("Content-Type", "application/json")
	configResp := httptest.NewRecorder()
	server.Handler().ServeHTTP(configResp, configReq)
	if configResp.Code != http.StatusOK {
		t.Fatalf("config status: %d body=%s", configResp.Code, configResp.Body.String())
	}
	var joinBody bytes.Buffer
	joinWriter := multipart.NewWriter(&joinBody)
	for key, value := range map[string]string{
		"workspace_id":       "workspace-test",
		"mode":               "barrier",
		"concurrency":        "1",
		"use_stored":         "true",
		"use_stored_proxies": "true",
	} {
		if err := joinWriter.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := joinWriter.Close(); err != nil {
		t.Fatal(err)
	}
	joinReq := httptest.NewRequest(http.MethodPost, "/admin/api/jobs/join", &joinBody)
	joinReq.Header.Set("Content-Type", joinWriter.FormDataContentType())
	joinResp := httptest.NewRecorder()
	server.Handler().ServeHTTP(joinResp, joinReq)
	if joinResp.Code != http.StatusAccepted {
		t.Fatalf("join status: %d body=%s", joinResp.Code, joinResp.Body.String())
	}
	var job Job
	if err := json.Unmarshal(joinResp.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	waitForServerTestJobStatus(t, store, job.ID, "failed")
	if csrfCalls.Load() != 1 {
		t.Fatalf("expected max_sid_attempts=1 to allow one probe, got %d", csrfCalls.Load())
	}
	rawAuth, _ := lastAuth.Load().(string)
	if rawAuth == "" || !strings.HasPrefix(rawAuth, "Basic ") {
		t.Fatalf("missing proxy auth: %q", rawAuth)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(rawAuth, "Basic "))
	if err != nil {
		t.Fatal(err)
	}
	credential := string(decoded)
	if !strings.Contains(credential, "acct_custom_zone_HK_sid_") || strings.Contains(credential, "sid_fixture") {
		t.Fatalf("join did not use saved country/runtime SID config: %s", credential)
	}
}

func TestDeleteProxyAPI(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	proxyID, err := store.UpsertProxy(context.Background(), "http://127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodDelete, "/admin/api/proxies/"+strconv.FormatInt(proxyID, 10), nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	proxies, err := store.ListProxyDetails(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(proxies) != 0 {
		t.Fatalf("proxy remained after deletion: %#v", proxies)
	}
}

func TestSeedAPICanonicalImportListAndDelete(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}

	body := strings.NewReader("seeds_text=socks5%3A%2F%2Facct_custom_zone_US_sid_fixture_time_10%3Apass%40proxy001.example%3A1080")
	request := httptest.NewRequest(http.MethodPost, "/admin/api/seeds", body)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("import status=%d body=%s", response.Code, response.Body.String())
	}

	listResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(listResponse, httptest.NewRequest(http.MethodGet, "/admin/api/seeds", nil))
	if listResponse.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", listResponse.Code, listResponse.Body.String())
	}
	var seeds []ProxyDetail
	if err := json.Unmarshal(listResponse.Body.Bytes(), &seeds); err != nil {
		t.Fatal(err)
	}
	if len(seeds) != 1 {
		t.Fatalf("expected 1 seed, got %#v", seeds)
	}
	if seeds[0].Style != proxyStyleKookeey || !seeds[0].Rotatable || seeds[0].Host != "proxy001.example:1080" {
		t.Fatalf("unexpected seed detail: %#v", seeds[0])
	}
	stored, err := store.ProxiesByIDs(context.Background(), []int64{seeds[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored[0].URL, "sid_fixture") {
		t.Fatalf("stored URL still contains sticky SID: %s", stored[0].URL)
	}

	deleteResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(deleteResponse, httptest.NewRequest(http.MethodDelete, "/admin/api/seeds/"+strconv.FormatInt(seeds[0].ID, 10), nil))
	if deleteResponse.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", deleteResponse.Code, deleteResponse.Body.String())
	}
}

func TestSeedProbeAPIUsesDerivedSessionAndSurfaceProbe(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.String(), "/api/auth/csrf") {
			t.Fatalf("unexpected proxied request: %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("sec-ch-ua") == "" {
			t.Fatal("probe request missing browser fingerprint")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"csrfToken":"ok"}`))
	}))
	defer proxy.Close()
	seedID, err := store.UpsertProxy(context.Background(), proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	server.manager.workspaceBaseURL = "http://chatgpt.test"

	request := httptest.NewRequest(http.MethodPost, "/admin/api/seeds/"+strconv.FormatInt(seedID, 10)+"/probe", strings.NewReader("country=US"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("probe status=%d body=%s", response.Code, response.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["ok"] != true || payload["country"] != "US" || payload["sid"] == "" {
		t.Fatalf("unexpected probe payload: %#v", payload)
	}
}

func TestSeedProbeAPIReturnsFailurePayloadOnChallenge(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html>Attention required - Cloudflare challenge</html>`))
	}))
	defer proxy.Close()
	seedID, err := store.UpsertProxy(context.Background(), proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	server.manager.workspaceBaseURL = "http://chatgpt.test"

	request := httptest.NewRequest(http.MethodPost, "/admin/api/seeds/"+strconv.FormatInt(seedID, 10)+"/probe", strings.NewReader("country=JP"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusBadGateway {
		t.Fatalf("probe challenge status=%d body=%s", response.Code, response.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["ok"] == true || payload["risk"] == "" || payload["error"] == "" {
		t.Fatalf("unexpected failure payload: %#v", payload)
	}
}

func TestRequestConfigJSONPatchPreservesFieldsAndRejectsInvalidConcurrency(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	seed := RequestConfig{
		WorkspaceID:      "workspace-one",
		Concurrency:      100,
		Mode:             joinModeBarrier,
		ExportFormat:     "sub2",
		AutoExtract:      true,
		UseStored:        true,
		UseProxies:       true,
		AssignmentOffset: 7,
	}
	if err := store.SaveRequestConfig(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	invalid := httptest.NewRequest(http.MethodPost, "/admin/api/request-config", strings.NewReader(`{"concurrency":0}`))
	invalid.Header.Set("Content-Type", "application/json")
	invalidResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(invalidResponse, invalid)
	if invalidResponse.Code != http.StatusBadRequest {
		t.Fatalf("invalid concurrency status: %d body=%s", invalidResponse.Code, invalidResponse.Body.String())
	}
	unchanged, err := store.GetRequestConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Concurrency != seed.Concurrency || unchanged.AssignmentOffset != seed.AssignmentOffset || unchanged.WorkspaceID != seed.WorkspaceID {
		t.Fatalf("invalid patch mutated config: %#v", unchanged)
	}
	valid := httptest.NewRequest(http.MethodPost, "/admin/api/request-config", strings.NewReader(`{"concurrency":99}`))
	valid.Header.Set("Content-Type", "application/json")
	validResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(validResponse, valid)
	if validResponse.Code != http.StatusOK {
		t.Fatalf("valid patch status: %d body=%s", validResponse.Code, validResponse.Body.String())
	}
	var updated RequestConfig
	if err := json.Unmarshal(validResponse.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Concurrency != 99 || updated.WorkspaceID != seed.WorkspaceID || !updated.AutoExtract || !updated.UseStored || !updated.UseProxies || updated.AssignmentOffset != seed.AssignmentOffset {
		t.Fatalf("valid patch did not merge: %#v", updated)
	}
	roundTrip := httptest.NewRequest(http.MethodPost, "/admin/api/request-config", bytes.NewReader(validResponse.Body.Bytes()))
	roundTrip.Header.Set("Content-Type", "application/json")
	roundTripResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(roundTripResponse, roundTrip)
	if roundTripResponse.Code != http.StatusOK {
		t.Fatalf("config round trip status: %d body=%s", roundTripResponse.Code, roundTripResponse.Body.String())
	}
}

func TestRequestConfigRejectsInvalidMaxSIDAttempts(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	seed := RequestConfig{
		WorkspaceID:    "workspace-one",
		Concurrency:    100,
		Mode:           joinModeBarrier,
		ExportFormat:   "sub2",
		UseStored:      true,
		UseProxies:     true,
		Country:        "JP",
		MaxSIDAttempts: 5,
	}
	if err := store.SaveRequestConfig(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		body        string
		contentType string
	}{
		{name: "json zero", body: `{"max_sid_attempts":0}`, contentType: "application/json"},
		{name: "json too high", body: `{"max_sid_attempts":21}`, contentType: "application/json"},
		{name: "form invalid", body: "max_sid_attempts=abc", contentType: "application/x-www-form-urlencoded"},
		{name: "form too high", body: "max_sid_attempts=99", contentType: "application/x-www-form-urlencoded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/admin/api/request-config", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", tc.contentType)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			stored, err := store.GetRequestConfig(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if stored.MaxSIDAttempts != seed.MaxSIDAttempts || stored.Country != seed.Country || stored.Concurrency != seed.Concurrency {
				t.Fatalf("invalid SID attempts mutated config: %#v", stored)
			}
		})
	}
	valid := httptest.NewRequest(http.MethodPost, "/admin/api/request-config", strings.NewReader(`{"max_sid_attempts":20,"country":"us"}`))
	valid.Header.Set("Content-Type", "application/json")
	validResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(validResponse, valid)
	if validResponse.Code != http.StatusOK {
		t.Fatalf("valid max SID status=%d body=%s", validResponse.Code, validResponse.Body.String())
	}
	var updated RequestConfig
	if err := json.Unmarshal(validResponse.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.MaxSIDAttempts != 20 || updated.Country != "US" {
		t.Fatalf("valid max SID/country not persisted: %#v", updated)
	}
}

func TestAdminWriteAllowsSameOriginHTTPAndRejectsCrossSite(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	sameOrigin := httptest.NewRequest(http.MethodPost, "/admin/api/request-config", strings.NewReader(`{"max_sid_attempts":99}`))
	sameOrigin.Host = "198.51.100.30:8000"
	sameOrigin.Header.Set("Origin", "http://198.51.100.30:8000")
	sameOrigin.Header.Set("Content-Type", "application/json")
	sameOriginResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(sameOriginResponse, sameOrigin)
	if sameOriginResponse.Code != http.StatusBadRequest || !strings.Contains(sameOriginResponse.Body.String(), "SID") {
		t.Fatalf("same-origin HTTP should reach handler validation, status=%d body=%s", sameOriginResponse.Code, sameOriginResponse.Body.String())
	}
	crossSite := httptest.NewRequest(http.MethodPost, "/admin/api/request-config", strings.NewReader(`{"max_sid_attempts":5}`))
	crossSite.Host = "198.51.100.30:8000"
	crossSite.Header.Set("Origin", "http://evil.example")
	crossSite.Header.Set("Content-Type", "application/json")
	crossSiteResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(crossSiteResponse, crossSite)
	if crossSiteResponse.Code != http.StatusForbidden || !strings.Contains(crossSiteResponse.Body.String(), "跨站写请求被拒绝") {
		t.Fatalf("cross-site write should be rejected, status=%d body=%s", crossSiteResponse.Code, crossSiteResponse.Body.String())
	}
}

func TestAccountDetailReportsMailCredentialMatchWithoutSecrets(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	accountID, err := store.UpsertAccount(context.Background(), "matched@example.com", "workspace-matched", "account-token")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMailCredential(context.Background(), MailCredential{
		Email: "matched@example.com", Password: "mail-password", ClientID: "mail-client", RefreshToken: "mail-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/api/accounts/"+strconv.FormatInt(accountID, 10), nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d", response.Code)
	}
	body := response.Body.String()
	if !strings.Contains(body, `"mail_matched":true`) {
		t.Fatal("mail credential match missing from account detail")
	}
	for _, secret := range []string{"account-token", "mail-password", "mail-refresh"} {
		if strings.Contains(body, secret) {
			t.Fatalf("account detail leaked secret %q", secret)
		}
	}
}

func TestTeamAuthRejectsAccountWithoutMatchedMailCredential(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	accountID, err := store.UpsertAccount(context.Background(), "unmatched@example.com", "workspace-unmatched", "account-token")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, value := range map[string]string{
		"workspace_id": "team-workspace",
		"account_ids":  strconv.FormatInt(accountID, 10),
		"concurrency":  "1",
		"retries":      "0",
	} {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/jobs/team-auth", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "unmatched@example.com") {
		t.Fatalf("missing unmatched account error: %s", response.Body.String())
	}
}

func TestCreateJoinRejectsInvalidMode(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, value := range map[string]string{
		"workspace_id":  "team-workspace",
		"mode":          "ddos",
		"concurrency":   "10",
		"access_tokens": testToken(t, "mode@example.com"),
	} {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/jobs/join", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "mode") {
		t.Fatalf("expected mode error, got %s", response.Body.String())
	}
}

func TestCreateJoinBarrierAcceptsConcurrency1000(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, value := range map[string]string{
		"workspace_id":    "team-workspace",
		"mode":            "barrier",
		"concurrency":     "1000",
		"wait_membership": "true",
		"retry_attempts":  "5",
		"access_tokens":   testToken(t, "barrier-api@example.com", "workspace-barrier-api"),
	} {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/jobs/join", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	var job Job
	if err := json.Unmarshal(response.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(job.Name, "齐射") {
		t.Fatalf("expected barrier job name, got %s", job.Name)
	}
	server.manager.Cancel(job.ID)
}

func TestCreateJoinBatchRejectsConcurrencyAbove200(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, value := range map[string]string{
		"workspace_id":  "team-workspace",
		"mode":          "batch",
		"concurrency":   "500",
		"access_tokens": testToken(t, "batch-limit@example.com"),
	} {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/jobs/join", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
}

func TestAccountsAPIExcludesAccessToken(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	if _, err := store.UpsertAccount(context.Background(), "safe@example.com", "workspace-safe", "must-not-be-returned"); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d", response.Code)
	}
	body := response.Body.String()
	if strings.Contains(body, "must-not-be-returned") {
		t.Fatal("accounts API leaked access token")
	}
	if !strings.Contains(body, "safe@example.com") {
		t.Fatal("accounts API did not return parsed email")
	}
}

func TestImportAccountsDeduplicatesByWorkspace(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"access_tokens": []string{
		testToken(t, "same@example.com", "workspace-import-1"),
		testToken(t, "same@example.com", "workspace-import-2"),
		testToken(t, "renamed@example.com", "workspace-import-1"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/import", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		Saved    int `json:"saved"`
		Accounts []struct {
			ID          int64  `json:"id"`
			Email       string `json:"email"`
			WorkspaceID string `json:"workspace_id"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Saved != 2 || len(result.Accounts) != 2 {
		t.Fatalf("unexpected import result: %#v", result)
	}
	if result.Accounts[0].WorkspaceID != "workspace-import-1" || result.Accounts[0].Email != "renamed@example.com" {
		t.Fatalf("latest token did not replace same workspace: %#v", result.Accounts[0])
	}
	count, err := store.AccountCount(context.Background())
	if err != nil || count != 2 {
		t.Fatalf("unexpected account count: count=%d err=%v", count, err)
	}
}

func TestImportAccountsRejectsTokenWithoutWorkspace(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"access_tokens": []string{testToken(t, "missing@example.com")}})
	request := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/import", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "workspace_id") {
		t.Fatalf("unexpected response: status=%d body=%s", response.Code, response.Body.String())
	}
	count, err := store.AccountCount(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("invalid token changed account pool: count=%d err=%v", count, err)
	}
}

func TestImportAccountsAcceptsMultipartText(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("access_tokens", testToken(t, "form@example.com", "workspace-form")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusCreated || !strings.Contains(response.Body.String(), "workspace-form") {
		t.Fatalf("unexpected response: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestParentsAPIExcludesAccessToken(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	if _, err := store.UpsertParentSession(context.Background(), "owner@example.com", "parent-token-secret", "workspace-owner"); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/api/parents", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d", response.Code)
	}
	body := response.Body.String()
	if strings.Contains(body, "parent-token-secret") {
		t.Fatal("parents API leaked access token")
	}
	if !strings.Contains(body, "owner@example.com") {
		t.Fatal("parents API did not return parsed email")
	}
}

func TestCreateParentImportsSessionJSONAndBindsWorkspace(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	sessionJSON, err := json.Marshal(map[string]any{
		"user":         map[string]any{"email": "owner@example.com"},
		"account":      map[string]any{"id": "workspace-123"},
		"accessToken":  testToken(t, "owner@example.com"),
		"sessionToken": "session-secret-must-not-be-stored",
	})
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("parent_sessions", string(sessionJSON)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/parents", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}

	listRequest := httptest.NewRequest(http.MethodGet, "/admin/api/parents", nil)
	listResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(listResponse, listRequest)
	result := listResponse.Body.String()
	if !strings.Contains(result, `"workspace_id":"workspace-123"`) {
		t.Fatalf("workspace binding missing: %s", result)
	}
	if strings.Contains(result, "session-secret") || strings.Contains(result, "accessToken") {
		t.Fatalf("parents API leaked session secret: %s", result)
	}
}

func TestDeleteParentAPI(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	id, err := store.UpsertParentSession(context.Background(), "delete@example.com", "delete-secret", "workspace-delete")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodDelete, "/admin/api/parents/"+strconv.FormatInt(id, 10), nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"deleted":true`) || strings.Contains(response.Body.String(), "delete-secret") {
		t.Fatalf("unexpected response: %s", response.Body.String())
	}
	if _, err := store.ParentAccountByID(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("parent should be deleted, got %v", err)
	}
}

func TestExportSelectedSub2UsesReferenceFormat(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	accountID, err := store.UpsertAccount(ctx, "export@example.com", "workspace-export", "account-token")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"auto_pause_on_expired":true,"concurrency":1,"confirm_mixed_channel_risk":false,"credentials":{"access_token":"export-secret","email":"export@example.com","organization_id":"workspace-123","plan_type":"team","refresh_token":"rt"},"name":"export@example.com","platform":"openai","priority":0,"rate_multiplier":1,"type":"codex"}`)
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-export", "export@example.com", raw, nowISO()); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("account_ids", strconv.FormatInt(accountID, 10)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/sub2-export", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	var document Sub2Document
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Accounts) != 1 || document.Proxies == nil || !strings.Contains(string(document.Accounts[0]), "export-secret") {
		t.Fatalf("unexpected export: %s", response.Body.String())
	}
	if response.Header().Get("X-Exported-Count") != "1" || response.Header().Get("X-Skipped-Count") != "0" {
		t.Fatalf("unexpected count headers: %#v", response.Header())
	}
}

func TestExportSelectedSub2ZIP(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	accountID, err := store.UpsertAccount(ctx, "zip@example.com", "workspace-zip", "account-token")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"name":"zip@example.com","credentials":{"email":"zip@example.com","access_token":"zip-secret"}}`)
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-zip", "zip@example.com", raw, nowISO()); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("account_ids", strconv.FormatInt(accountID, 10)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/accounts/sub2-export-zip", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("unexpected content type: %q", response.Header().Get("Content-Type"))
	}
	reader, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(reader.File) != 1 || reader.File[0].Name != "sub2.json" {
		t.Fatalf("unexpected archive entries: %#v", reader.File)
	}
	file, err := reader.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "zip-secret") {
		t.Fatalf("missing exported account: %s", content)
	}
}

func TestDeleteSelectedAccountsAPI(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	firstID, err := store.UpsertAccount(ctx, "delete-first@example.com", "workspace-delete-first", "first-secret")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := store.UpsertAccount(ctx, "delete-second@example.com", "workspace-delete-second", "second-secret")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("account_ids", fmt.Sprintf("%d,%d", firstID, secondID)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodDelete, "/admin/api/accounts", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d body=%s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"deleted":2`) || strings.Contains(response.Body.String(), "secret") {
		t.Fatalf("unexpected response: %s", response.Body.String())
	}
	accounts, err := store.ListAccountDetails(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 0 {
		t.Fatalf("accounts should be deleted: %#v", accounts)
	}
}

func TestApplyCustomerPreviewRuntimePreservesFutureSchedule(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	next := now.Add(45 * time.Minute)
	last := now.Add(-5 * time.Minute)
	current := CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: "team-sub2", ReplenishLimit: 10, ReplenishMinimum: 1,
		ProjectedInterruptionEnabled: true, ReplenishOnETA: true,
		InterruptionLeadMinutes: 10, ForecastLeadMinutes: 10,
		ReplenishOnSchedule: true, ScheduleIntervalMinutes: 45, ScheduleQuantity: 2,
		PollIntervalSeconds: 60, ExecutionMode: "live", HubID: "hub_test", LivePush: true,
		TargetWatermark: 5, CooldownMinutes: 15, MaxBudgetFen: 500, FreshWindowMinutes: 20,
		TargetHubIDs: []string{"hub_test", "hub_backup"}, NextScheduleAt: &next, LastExecutionAt: &last,
	}
	draft, err := normalizeAutoReplenishSettings(current, now)
	if err != nil {
		t.Fatal(err)
	}
	if draft.NextScheduleAt != nil || draft.LastExecutionAt != nil {
		t.Fatal("normalization precondition changed: expected runtime fields to require restoration")
	}
	applyCustomerPreviewRuntime(&draft, current, now)
	if draft.NextScheduleAt == nil || !draft.NextScheduleAt.Equal(next) {
		t.Fatalf("future schedule slot lost in draft preview: got %v, want %v", draft.NextScheduleAt, next)
	}
	if draft.LastExecutionAt == nil || !draft.LastExecutionAt.Equal(last) {
		t.Fatalf("last execution lost in draft preview: got %v, want %v", draft.LastExecutionAt, last)
	}
	if len(draft.TargetHubIDs) != 2 || draft.TargetHubIDs[0] != "hub_test" || draft.TargetHubIDs[1] != "hub_backup" {
		t.Fatalf("selected Hub targets lost in draft preview: got %#v", draft.TargetHubIDs)
	}
}

func TestApplyCustomerPreviewRuntimeResetsChangedScheduleAfterFullInterval(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	oldNext := now.Add(10 * time.Minute)
	current := CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: "team-sub2", HubID: "hub_test",
		ReplenishOnSchedule: true, ScheduleIntervalMinutes: 30, ScheduleQuantity: 1,
		NextScheduleAt: &oldNext, ScheduleRemaining: 1,
	}
	draft := current
	draft.ScheduleIntervalMinutes = 90
	applyCustomerPreviewRuntime(&draft, current, now)
	want := now.Add(90 * time.Minute)
	if draft.NextScheduleAt == nil || !draft.NextScheduleAt.Equal(want) || draft.ScheduleRemaining != 0 || draft.ScheduleCycleStartedAt != nil {
		t.Fatalf("changed draft schedule=%v remaining=%d cycle=%v, want %v/0/nil", draft.NextScheduleAt, draft.ScheduleRemaining, draft.ScheduleCycleStartedAt, want)
	}
}
