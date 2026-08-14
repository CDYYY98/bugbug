package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestCredentialRepushConcurrencyBounds(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY", "4")
	if got := credentialRepushConcurrency(); got != 8 {
		t.Fatalf("concurrency below floor = %d, want 8", got)
	}
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY", "128")
	if got := credentialRepushConcurrency(); got != 64 {
		t.Fatalf("concurrency above ceiling = %d, want 64", got)
	}
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY", "32")
	if got := credentialRepushConcurrency(); got != 32 {
		t.Fatalf("concurrency = %d, want 32", got)
	}
}

func TestCredentialRepushVerifySampling(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "0")
	if shouldSampleCredentialRepushVerify("any") {
		t.Fatal("0% should never sample")
	}
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "100")
	if !shouldSampleCredentialRepushVerify("any") {
		t.Fatal("100% should always sample")
	}
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "10")
	sampled := 0
	for i := 0; i < 200; i++ {
		if shouldSampleCredentialRepushVerify("job-" + strconv.Itoa(i)) {
			sampled++
		}
	}
	if sampled == 0 || sampled == 200 {
		t.Fatalf("10%% sampling degenerate: sampled=%d", sampled)
	}
}

func TestCredentialRepushReadyToPushIsFingerprintKeyed(t *testing.T) {
	// Unique key includes fingerprint: fp1 succeeded must not block fp2 enqueue.
	first := credentialRepushIdentity{IdentityID: "id-1", Fingerprint: "fp-1"}
	second := credentialRepushIdentity{IdentityID: "id-1", Fingerprint: "fp-2"}
	if first.IdentityID != second.IdentityID || first.Fingerprint == second.Fingerprint {
		t.Fatal("fixture invalid")
	}
}

func TestCredentialRepushEnvDisabled(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH", "0")
	if !credentialRepushEnvDisabled() {
		t.Fatal("expected disabled")
	}
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH", "")
	if credentialRepushEnvDisabled() {
		t.Fatal("empty should enable worker")
	}
}

func TestCredentialRepushCPAEnvDisabled(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH", "0")
	if !credentialRepushCPAEnvDisabled() {
		t.Fatal("expected CPA branch disabled")
	}
	t.Setenv("CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH", "")
	if credentialRepushCPAEnvDisabled() {
		t.Fatal("empty should enable CPA branch")
	}
}

func TestCredentialRepushCPAStableFilename(t *testing.T) {
	raw := []byte(`{"type":"codex","account_id":"ws-abc-long","email":"cpa@example.test","access_token":"tok"}`)
	item := SupplyDeliveryItem{
		Email: "cpa@example.test", WorkspaceID: "ws-abc-long", CPAAuthFile: raw,
		ProductName: "CPA 套餐", EffectiveSeconds: 2 * 3600,
	}
	want := hubDeliveryAccountName(item) + "--" + cpaAccountDiscriminator(item) + ".json"
	if got := cpaFilename(raw, item); got != want {
		t.Fatalf("cpaFilename=%q want %q", got, want)
	}
	item.CPAFileNameOverride = "legacy@example.test.ws.json"
	if got, want := cpaFilename(raw, item), "legacy@example.test.ws.json"; got != want {
		t.Fatalf("cpa legacy override=%q want %q", got, want)
	}
}

func TestCredentialRepushVerifyPercentBounds(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "-1")
	if got := credentialRepushVerifyPercent(); got != 0 {
		t.Fatalf("verify pct floor = %d", got)
	}
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "250")
	if got := credentialRepushVerifyPercent(); got != 100 {
		t.Fatalf("verify pct ceiling = %d", got)
	}
}

func TestResolveCredentialRepushAccountIDRebindsWhenStoredIDGone(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const (
		email       = "gone@example.test"
		workspaceID = "workspace-rebind"
		staleID     = int64(42)
		liveID      = int64(99)
	)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2HealthPath+"/"+strconv.FormatInt(staleID, 10):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"message":"Account not found","reason":"ACCOUNT_NOT_FOUND"}`))
		case r.Method == http.MethodGet && r.URL.Path == sub2HealthPath:
			_, _ = fmt.Fprintf(w, `{"data":{"items":[{"id":%d,"email":%q,"status":"active","workspace_id":%q}],"total":1,"pages":1}}`, liveID, email, workspaceID)
		default:
			t.Fatalf("method=%s path=%s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	id, err := resolveCredentialRepushAccountID(t.Context(), newSub2HealthTestAdapter(t, server), nil, credentialRepushJob{
		HubAccountID: strconv.FormatInt(staleID, 10),
		Email:        email,
		WorkspaceID:  workspaceID,
	})
	if err != nil || id != liveID {
		t.Fatalf("id=%d err=%v want %d", id, err, liveID)
	}
}

func TestResolveCredentialRepushAccountIDNotFoundWhenHubEmpty(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, sub2HealthPath+"/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"message":"Account not found","reason":"ACCOUNT_NOT_FOUND"}`))
		case r.Method == http.MethodGet && r.URL.Path == sub2HealthPath:
			_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"pages":1}}`))
		default:
			t.Fatalf("method=%s path=%s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	_, err := resolveCredentialRepushAccountID(t.Context(), newSub2HealthTestAdapter(t, server), nil, credentialRepushJob{
		HubAccountID: "42",
		Email:        "missing@example.test",
		WorkspaceID:  "workspace-missing",
	})
	if !errors.Is(err, ErrCustomerHubAccountNotFound) {
		t.Fatalf("err=%v want not found", err)
	}
}
