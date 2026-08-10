package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMissingRequestedWorkspacesRejectsPartialTypo(t *testing.T) {
	accounts := []centralSupplyAccount{
		{WorkspaceID: "ws-good", Email: "a@example.com"},
		{WorkspaceID: "ws-good", Email: "b@example.com"},
	}
	missing := missingRequestedWorkspaces([]string{"ws-good", "ws-typo"}, accounts)
	if len(missing) != 1 || missing[0] != "ws-typo" {
		t.Fatalf("missing=%v", missing)
	}
	if got := missingRequestedWorkspaces([]string{"ws-good"}, accounts); len(got) != 0 {
		t.Fatalf("expected no missing, got %v", got)
	}
	if got := missingRequestedWorkspaces([]string{"ws-a", "ws-b"}, nil); len(got) != 2 {
		t.Fatalf("expected both missing, got %v", got)
	}
}

func TestProbeCentralSupplyAccountUsesCodexResponsesSSE(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/backend-api/codex/responses" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Fatalf("authorization = %q", got)
		}
		if got := r.Header.Get("chatgpt-account-id"); got != "workspace-test" {
			t.Fatalf("workspace header = %q", got)
		}
		if got := r.Header.Get("OpenAI-Beta"); got != "responses=experimental" {
			t.Fatalf("OpenAI-Beta = %q", got)
		}
		if got := r.Header.Get("Originator"); got != "codex_cli_rs" {
			t.Fatalf("Originator = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "codex_cli_rs" {
			t.Fatalf("User-Agent = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["model"] != "gpt-5.4" || body["stream"] != true || body["store"] != false {
			t.Fatalf("unexpected probe body: %#v", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.created\"}\n\n"))
	}))
	defer server.Close()

	result := probeCentralSupplyAccount(t.Context(), server.Client(), server.URL, "workspace-test", "access-token")
	if !result.Healthy || result.StatusCode != http.StatusOK || result.Message != "" {
		t.Fatalf("probe result = %#v", result)
	}
}

func TestProbeCentralSupplyAccountHTTP200Error401IsUnauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"error\",\"error\":{\"code\":401,\"message\":\"unauthorized\"}}\n\n"))
	}))
	defer server.Close()

	result := probeCentralSupplyAccount(t.Context(), server.Client(), server.URL, "workspace-test", "access-token")
	if result.Healthy || result.StatusCode != http.StatusUnauthorized {
		t.Fatalf("probe result = %#v", result)
	}
	if result.Message != "central account SSE reported unauthorized" {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestCentralProbeDoesNotTreatArbitraryJSONAsHealthy(t *testing.T) {
	healthy, status, message := classifyCentralProbeSSE([]byte("data: {\"hello\":\"world\"}\n\n"))
	if healthy || status != 0 || !strings.Contains(message, "no recognized") {
		t.Fatalf("classification = healthy:%v status:%d message:%q", healthy, status, message)
	}
}

func TestProbeCentralSupplyAccountHTTP200Error429IsRateLimited(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":429,\"message\":\"rate limit\"}}}\n\n"))
	}))
	defer server.Close()
	result := probeCentralSupplyAccount(t.Context(), server.Client(), server.URL, "workspace-test", "access-token")
	if result.Healthy || result.StatusCode != http.StatusTooManyRequests || result.Message != "central account SSE reported rate limited" {
		t.Fatalf("probe result = %#v", result)
	}
}

func TestSafeManualAccountErrorRedactsReusableTokens(t *testing.T) {
	raw := `Bearer aaa.bbb.ccc access_token=access-secret refresh_token:refresh-secret {"id_token":"id-secret"}`
	redacted := safeManualAccountError(raw)
	for _, secret := range []string{"aaa.bbb.ccc", "access-secret", "refresh-secret", "id-secret"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("redacted error leaked %q: %s", secret, redacted)
		}
	}
}

func TestManualSupplyAccountScopeKeepsViewerReadOnlyAndFixedOwnerRoles(t *testing.T) {
	operator, all, err := manualSupplyAccountScope(AdminActor{Username: "Alice", Role: adminRoleOperator}, true)
	if err != nil || all || operator != "alice" {
		t.Fatalf("operator scope = %q %v %v", operator, all, err)
	}
	operator, all, err = manualSupplyAccountScope(AdminActor{Username: "Root", Role: adminRoleAdmin}, true)
	if err != nil || !all || operator != "" {
		t.Fatalf("admin scope = %q %v %v", operator, all, err)
	}
	if _, _, err := manualSupplyAccountScope(AdminActor{Username: "Read", Role: adminRoleViewer}, true); err != ErrAdminForbidden {
		t.Fatalf("viewer mutate error = %v", err)
	}
	operator, all, err = manualSupplyAccountScope(AdminActor{Username: "Read", Role: adminRoleViewer}, false)
	if err != nil || all || operator != "read" {
		t.Fatalf("viewer read scope = %q %v %v", operator, all, err)
	}
}

func TestParseManualSub2CredentialLocksEmailAndWorkspace(t *testing.T) {
	token := supplyUploadTestJWT(t, map[string]any{
		"email":                       "owner@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-one"},
	})
	raw, err := json.Marshal(map[string]any{"credentials": map[string]any{
		"access_token": token, "refresh_token": "updated-rt", "id_token": "updated-id",
		"email": "owner@example.com", "expires_at": time.Now().Add(time.Hour).Unix(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	canonical, fingerprint, _, err := parseManualSub2Credential(raw, "owner@example.com", "workspace-one")
	if err != nil || len(canonical) == 0 || len(fingerprint) != 64 {
		t.Fatalf("valid credential = bytes:%d fp:%q err:%v", len(canonical), fingerprint, err)
	}
	if _, _, _, err := parseManualSub2Credential(raw, "other@example.com", "workspace-one"); err == nil {
		t.Fatal("email-changing credential was accepted")
	}
	if _, _, _, err := parseManualSub2Credential(raw, "owner@example.com", "workspace-two"); err == nil {
		t.Fatal("workspace-changing credential was accepted")
	}
}

func TestAdminScanSupplyAccountsRequiresExplicitSelection(t *testing.T) {
	server := &Server{customers: &CustomerRepository{}}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/supply/accounts/scan", bytes.NewBufferString(`{"workspace_ids":[]}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.adminScanSupplyAccounts(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestAdminCredentialUpdateRejectsMissingAccount(t *testing.T) {
	server := &Server{customers: &CustomerRepository{}}
	request := httptest.NewRequest(http.MethodPut, "/admin/api/supply/accounts/workspace-one/credentials", bytes.NewBufferString(`{"account":null}`))
	request.SetPathValue("id", "workspace-one")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.adminUpdateSupplyAccountCredentials(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestSupplyAccountPropagationRequiresPostUpdateHealthyScan(t *testing.T) {
	updated := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	before := updated.Add(-time.Second)
	after := updated.Add(time.Second)
	if supplyAccountReadyToPropagate("unknown", &updated, &after, nil) {
		t.Fatal("unknown account was allowed to propagate")
	}
	if supplyAccountReadyToPropagate("healthy", &updated, &before, nil) {
		t.Fatal("pre-update health check was accepted")
	}
	if !supplyAccountReadyToPropagate("healthy", &updated, &after, nil) {
		t.Fatal("post-update healthy scan was rejected")
	}
	if supplyAccountReadyToPropagate("healthy", &updated, &after, &after) {
		t.Fatal("already propagated credential was accepted again")
	}
}

func TestPropagationFailuresProducePartialErrorAndHTTP207(t *testing.T) {
	result := SupplyAccountPropagationResult{WorkspaceID: "workspace-one", Targets: 1, Failed: 1, State: "transient"}
	err := supplyAccountPropagationResultError(result, []error{errors.New("Hub verification failed")})
	if err == nil {
		t.Fatal("failed propagation result returned nil error")
	}
	response := httptest.NewRecorder()
	writeSupplyAccountPropagationResponse(response, []SupplyAccountPropagationResult{result}, err)
	if response.Code != http.StatusMultiStatus {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Partial bool `json:"partial"`
	}
	if json.Unmarshal(response.Body.Bytes(), &payload) != nil || !payload.Partial {
		t.Fatalf("response did not expose partial=true: %s", response.Body.String())
	}
	if supplyAccountPropagationResultError(SupplyAccountPropagationResult{Skipped: 1}, nil) != nil {
		t.Fatal("idempotent skipped success was treated as a failure")
	}
}
