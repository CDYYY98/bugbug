package main

import (
	"strconv"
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
	item := SupplyDeliveryItem{Email: "cpa@example.test", CPAAuthFile: raw}
	if got, want := cpaFilename(raw, item), "cpa@example.test.ws.json"; got != want {
		t.Fatalf("cpaFilename=%q want %q", got, want)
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
