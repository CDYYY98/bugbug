package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestManualSupplyAccountBatchLimitsCoverFactoryVolley(t *testing.T) {
	for name, limit := range map[string]int{
		"resolve":   manualSupplyAccountBatchLimit,
		"scan":      manualSupplyAccountScanLimit,
		"propagate": manualSupplyAccountPropagationLimit,
	} {
		if limit < 5000 {
			t.Fatalf("%s limit = %d, want at least 5000", name, limit)
		}
	}
}

func TestManualSupplyAccountClockClampsStaleRequestTime(t *testing.T) {
	startedAt := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	readings := []time.Time{startedAt, startedAt, startedAt.Add(5 * time.Second)}
	index := 0
	source := func() time.Time {
		value := readings[index]
		index++
		return value
	}
	clock := newManualSupplyAccountClockFrom(startedAt.Add(-time.Minute), source)
	if got := clock(); !got.Equal(startedAt) {
		t.Fatalf("first clock reading = %s, want stale base clamped to %s", got, startedAt)
	}
	if got := clock(); !got.Equal(startedAt.Add(5 * time.Second)) {
		t.Fatalf("second clock reading = %s", got)
	}
}

func TestManualSupplyAccountClockPreservesFutureTestBase(t *testing.T) {
	startedAt := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	readings := []time.Time{startedAt, startedAt.Add(3 * time.Second)}
	index := 0
	source := func() time.Time {
		value := readings[index]
		index++
		return value
	}
	futureBase := startedAt.Add(time.Hour)
	clock := newManualSupplyAccountClockFrom(futureBase, source)
	if got := clock(); !got.Equal(futureBase.Add(3 * time.Second)) {
		t.Fatalf("clock reading = %s, want %s", got, futureBase.Add(3*time.Second))
	}
}

func TestManualSupplyAccountRequestSelectionPriority(t *testing.T) {
	explicit := []supplyAccountTarget{{WorkspaceID: "workspace-explicit", Email: "explicit@example.com"}}
	targets, precise, err := manualSupplyAccountPreciseTargets(supplyAccountWorkspaceRequest{
		Targets: explicit,
		// These fields must be ignored whenever explicit targets are present.
		WorkspaceIDs: []string{"invalid workspace"},
		Email:        "other@example.com",
	})
	if err != nil || !precise || len(targets) != 1 || targets[0] != explicit[0] {
		t.Fatalf("explicit selection = %#v precise=%v err=%v", targets, precise, err)
	}

	targets, precise, err = manualSupplyAccountPreciseTargets(supplyAccountWorkspaceRequest{
		WorkspaceIDs: []string{"workspace-one", "workspace-two"},
		Email:        " User@Example.COM ",
	})
	if err != nil || !precise || len(targets) != 2 {
		t.Fatalf("expanded selection = %#v precise=%v err=%v", targets, precise, err)
	}
	for index, workspaceID := range []string{"workspace-one", "workspace-two"} {
		if targets[index].WorkspaceID != workspaceID || targets[index].Email != "user@example.com" {
			t.Fatalf("target %d = %#v", index, targets[index])
		}
	}

	targets, precise, err = manualSupplyAccountPreciseTargets(supplyAccountWorkspaceRequest{WorkspaceIDs: []string{"workspace-all"}})
	if err != nil || precise || targets != nil {
		t.Fatalf("workspace-only selection = %#v precise=%v err=%v", targets, precise, err)
	}
}

func TestNormalizeManualSupplyAccountTargetsDeduplicatesIdentity(t *testing.T) {
	targets, err := normalizeManualSupplyAccountTargets([]supplyAccountTarget{
		{WorkspaceID: "workspace-one", Email: "User@Example.COM"},
		{WorkspaceID: "workspace-one", Email: " user@example.com "},
		{WorkspaceID: "workspace-one", Email: "other@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 || targets[0].Email != "user@example.com" || targets[1].Email != "other@example.com" {
		t.Fatalf("targets = %#v", targets)
	}
}

func TestDecodeManualSupplyAccountJSONAcceptsFiveThousandTargets(t *testing.T) {
	targets := make([]supplyAccountTarget, 5000)
	for index := range targets {
		targets[index] = supplyAccountTarget{
			WorkspaceID: "workspace-" + strconv.Itoa(index),
			Email:       "person-" + strconv.Itoa(index) + "@example.com",
		}
	}
	payload, err := json.Marshal(supplyAccountWorkspaceRequest{Targets: targets})
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) <= 32<<10 {
		t.Fatalf("test payload is only %d bytes; it does not cover the former decoder limit", len(payload))
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/supply/accounts/scan", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	response := httptest.NewRecorder()
	decoded, ok := decodeManualSupplyAccountJSON[supplyAccountWorkspaceRequest](response, request)
	if !ok || response.Code != http.StatusOK {
		t.Fatalf("decode failed: status=%d body=%s", response.Code, response.Body.String())
	}
	if len(decoded.Targets) != len(targets) {
		t.Fatalf("decoded target count=%d", len(decoded.Targets))
	}
	if decoded.Targets[4999] != targets[4999] {
		t.Fatalf("decoded last target=%#v", decoded.Targets[4999])
	}
}

func TestDecodeManualSupplyAccountJSONAcceptsTeamproEmailFields(t *testing.T) {
	scanRequest := httptest.NewRequest(http.MethodPost, "/admin/api/supply/accounts/scan", strings.NewReader(`{
		"workspace_ids":["workspace-one"],"email":"User@Example.com"
	}`))
	scanRequest.Header.Set("Content-Type", "application/json")
	scanResponse := httptest.NewRecorder()
	scanBody, ok := decodeManualSupplyAccountJSON[supplyAccountWorkspaceRequest](scanResponse, scanRequest)
	if !ok || scanBody.Email != "User@Example.com" {
		t.Fatalf("scan decode status=%d body=%#v error=%s", scanResponse.Code, scanBody, scanResponse.Body.String())
	}

	credentialRequest := httptest.NewRequest(http.MethodPut, "/admin/api/supply/accounts/workspace-one/credentials", strings.NewReader(`{
		"account":{"credentials":{}},"email":"user@example.com"
	}`))
	credentialRequest.Header.Set("Content-Type", "application/json")
	credentialResponse := httptest.NewRecorder()
	credentialBody, ok := decodeManualSupplyAccountJSON[supplyAccountCredentialRequest](credentialResponse, credentialRequest)
	if !ok || credentialBody.Email != "user@example.com" || len(credentialBody.Account) == 0 {
		t.Fatalf("credential decode status=%d body=%#v error=%s", credentialResponse.Code, credentialBody, credentialResponse.Body.String())
	}
}

func TestResolveManualSupplyCredentialEmail(t *testing.T) {
	tests := []struct {
		name, query, body, want string
		wantError               bool
	}{
		{name: "query", query: "Query@Example.com", want: "query@example.com"},
		{name: "body fallback", body: "Body@Example.com", want: "body@example.com"},
		{name: "same normalized", query: "same@example.com", body: " SAME@example.com ", want: "same@example.com"},
		{name: "conflict", query: "one@example.com", body: "two@example.com", wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveManualSupplyCredentialEmail(test.query, test.body)
			if test.wantError {
				if err == nil {
					t.Fatalf("email=%q, want conflict", got)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("email=%q err=%v want=%q", got, err, test.want)
			}
		})
	}
}

func TestManualSupplyCredentialUpdateDecision(t *testing.T) {
	updatedAt := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	// A committed PUT changes health to unknown before the response reaches the caller.
	// Retrying that exact fingerprint must therefore be a successful no-op.
	idempotent, err := manualSupplyCredentialUpdateDecision("unknown", "same", "same", &updatedAt)
	if err != nil || !idempotent {
		t.Fatalf("retry decision = idempotent:%v err:%v", idempotent, err)
	}
	// Fingerprint change is allowed from healthy (teampro already reauthed locally).
	if idempotent, err = manualSupplyCredentialUpdateDecision("healthy", "old", "new", &updatedAt); idempotent || err != nil {
		t.Fatalf("healthy replacement decision = idempotent:%v err:%v", idempotent, err)
	}
	if idempotent, err = manualSupplyCredentialUpdateDecision("unauthorized", "old", "new", nil); idempotent || err != nil {
		t.Fatalf("401 replacement decision = idempotent:%v err:%v", idempotent, err)
	}
	if idempotent, err = manualSupplyCredentialUpdateDecision("unauthorized", "same", "same", nil); idempotent || !errors.Is(err, ErrSupplyAccountNotRepairable) {
		t.Fatalf("unchanged 401 decision = idempotent:%v err:%v", idempotent, err)
	}
	if idempotent, err = manualSupplyCredentialUpdateDecision("unauthorized", "same", "same", &updatedAt); err != nil || !idempotent {
		t.Fatalf("reconfirmed same fp decision = idempotent:%v err:%v", idempotent, err)
	}
}

func TestManualSupplyAccountScanWorkerCountIsBounded(t *testing.T) {
	if got := manualSupplyAccountScanWorkerCount(0); got != 0 {
		t.Fatalf("zero worker count = %d", got)
	}
	if got := manualSupplyAccountScanWorkerCount(3); got != 3 {
		t.Fatalf("small worker count = %d", got)
	}
	if got := manualSupplyAccountScanWorkerCount(5000); got != manualSupplyAccountScanWorkers {
		t.Fatalf("large worker count = %d want=%d", got, manualSupplyAccountScanWorkers)
	}
}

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

func TestProbeCentralSupplyUsageUsesWhamGET(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/backend-api/wham/usage" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Fatalf("authorization = %q", got)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != "workspace-test" {
			t.Fatalf("workspace header = %q", got)
		}
		if got := r.Header.Get("OpenAI-Beta"); got != "codex-1" {
			t.Fatalf("OpenAI-Beta = %q", got)
		}
		if got := r.Header.Get("Originator"); got != "Codex Desktop" {
			t.Fatalf("Originator = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rate_limit":{"allowed":false,"limit_reached":true}}`))
	}))
	defer server.Close()

	result := probeCentralSupplyUsage(t.Context(), server.Client(), server.URL, "workspace-test", "access-token")
	if !result.Healthy || result.StatusCode != http.StatusOK {
		t.Fatalf("quota-blocked 200 must stay alive: %#v", result)
	}
}

func TestProbeCentralSupplyUsageClassifiesStatus(t *testing.T) {
	cases := []struct {
		status  int
		body    string
		healthy bool
		want    int
	}{
		{http.StatusPaymentRequired, `{"error":{"code":"payment_required"}}`, false, http.StatusPaymentRequired},
		{http.StatusOK, `{"error":"deactivated_workspace"}`, false, http.StatusPaymentRequired},
		{http.StatusUnauthorized, `{"error":"unauthorized"}`, false, http.StatusUnauthorized},
		{http.StatusTooManyRequests, `{"error":"rate_limit"}`, false, http.StatusTooManyRequests},
	}
	for _, tc := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/backend-api/wham/usage" {
				t.Fatalf("request = %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		result := probeCentralSupplyUsage(t.Context(), server.Client(), server.URL, "workspace-test", "access-token")
		server.Close()
		if result.Healthy != tc.healthy || result.StatusCode != tc.want {
			t.Fatalf("status %d body %q => %#v", tc.status, tc.body, result)
		}
	}
}

func TestClassifyCentralUsageProbe(t *testing.T) {
	if classifyCentralUsageProbe(centralAccountProbeResult{Healthy: true, StatusCode: http.StatusOK}) != "healthy" {
		t.Fatal("usage 200 must be healthy")
	}
	if classifyCentralUsageProbe(centralAccountProbeResult{StatusCode: http.StatusUnauthorized}) != "unauthorized" {
		t.Fatal("usage 401 must be unauthorized")
	}
	if classifyCentralUsageProbe(centralAccountProbeResult{StatusCode: http.StatusTooManyRequests}) != "rate_limited" {
		t.Fatal("usage 429 must be rate_limited")
	}
	if classifyCentralUsageProbe(centralAccountProbeResult{StatusCode: http.StatusPaymentRequired, Message: "payment required"}) != "transient" {
		t.Fatal("usage 402 must not be healthy or unauthorized")
	}
}

func TestWorkspaceUsageDeadCache(t *testing.T) {
	var cache workspaceUsageDeadCache
	if _, ok := cache.get("ws-a"); ok {
		t.Fatal("empty cache hit")
	}
	cache.note("ws-a", centralAccountProbeResult{Healthy: true, StatusCode: http.StatusOK})
	if _, ok := cache.get("ws-a"); ok {
		t.Fatal("200 must not cache as dead")
	}
	dead := centralAccountProbeResult{StatusCode: http.StatusPaymentRequired, Message: "payment required"}
	cache.note("WS-A", dead)
	got, ok := cache.get("ws-a")
	if !ok || got.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("402 cache = %#v ok=%v", got, ok)
	}
}

func TestScanAndRetail401UseUsageProbe(t *testing.T) {
	health, err := os.ReadFile("supply_account_manual_health.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(health), "probeCentralSupplyAccount(") || strings.Contains(string(health), "/backend-api/codex/responses") {
		t.Fatal("scan must not POST /codex/responses")
	}
	if !strings.Contains(string(health), "probeCentralSupplyUsage(") {
		t.Fatal("scan must use GET /wham/usage")
	}
	retail, err := os.ReadFile("customer_retail_401_recovery.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(retail), "probeCentralSupplyAccount(") || strings.Contains(string(retail), "/backend-api/codex/responses") {
		t.Fatal("retail 401 probe must not POST /codex/responses")
	}
	if !strings.Contains(string(retail), "probeCentralSupplyUsage(") {
		t.Fatal("retail 401 probe must use GET /wham/usage")
	}
}

func TestScanAccountsUsage200IsHealthyDespiteResponses400(t *testing.T) {
	if classifyCentralUsageProbe(centralAccountProbeResult{Healthy: true, StatusCode: http.StatusOK}) != "healthy" {
		t.Fatal("usage 200 must be healthy even when Codex responses would be 400")
	}
}

func TestScanAccountsUsage402IsNotHealthy(t *testing.T) {
	if classifyCentralUsageProbe(centralAccountProbeResult{StatusCode: http.StatusPaymentRequired}) == "healthy" {
		t.Fatal("usage 402 must not be healthy")
	}
	if classifyCentralUsageProbe(centralAccountProbeResult{StatusCode: http.StatusPaymentRequired}) == "unauthorized" {
		t.Fatal("usage 402 must not be treated as 401")
	}
}

func TestScanAccountsCachesUsageProbePerWorkspace(t *testing.T) {
	var cache workspaceUsageDeadCache
	dead := centralAccountProbeResult{StatusCode: http.StatusPaymentRequired, Message: "payment required"}
	cache.note("ws-one", dead)
	got, ok := cache.get("WS-ONE")
	if !ok || got.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("same-workspace 402 must be reused: %#v ok=%v", got, ok)
	}
	if _, hit := cache.get("ws-two"); hit {
		t.Fatal("dead cache must stay per workspace")
	}
}

func TestSafeManualAccountErrorRedactsReusableTokens(t *testing.T) {
	raw := `Bearer aaa.bbb.ccc access_token=access-secret refresh_token:refresh-secret {"id_token":"id-secret","api_key":"api-secret","password":"pw-secret","client_secret":"client-secret"} cookie: session= cookie-secret; theme=dark`
	redacted := safeManualAccountError(raw)
	for _, secret := range []string{"aaa.bbb.ccc", "access-secret", "refresh-secret", "id-secret", "api-secret", "pw-secret", "client-secret", "cookie-secret"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("redacted error leaked %q: %s", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("redacted error did not include a visible marker: %s", redacted)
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

func TestPropagationGlobalFailureUsesSpecificHTTPError(t *testing.T) {
	response := httptest.NewRecorder()
	writeSupplyAccountPropagationResponse(response, nil, ErrCustomerHubLivePushDisabled)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), `"partial":true`) {
		t.Fatalf("global failure was mislabeled partial: %s", response.Body.String())
	}
}
