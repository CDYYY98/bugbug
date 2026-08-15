package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDeliveryWarrantyEnabledRequiresExplicitOne(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	for _, test := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "unset", value: "", want: false},
		{name: "zero", value: "0", want: false},
		{name: "true", value: "true", want: false},
		{name: "one", value: "1", want: true},
		{name: "trimmed one", value: " 1 ", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("CODEXFLOW_DELIVERY_WARRANTY_ENABLED", test.value)
			if got := deliveryWarrantyEnabled(); got != test.want {
				t.Fatalf("deliveryWarrantyEnabled() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestReplaceSub2AccountTokensPreservesShapeAndValidatesIdentity(t *testing.T) {
	now := time.Date(2026, time.August, 1, 12, 0, 0, 0, time.UTC)
	email := "repair@example.test"
	workspaceID := "workspace-repair-one"
	oldToken := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	newExpiry := now.Add(time.Hour).Unix()
	newToken := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"exp":                         newExpiry,
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	raw := json.RawMessage(`{"name":"keep-me","notes":"preserved","credentials":{"access_token":"` + oldToken + `","refresh_token":"old-rt","id_token":"old-id","email":"` + email + `"}}`)
	updated, expiresAt, err := replaceSub2AccountTokens(raw, email, workspaceID, CodexRefreshTokenResponse{
		AccessToken: newToken, RefreshToken: "new-rt", ExpiresIn: 3600,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if expiresAt == nil || expiresAt.Unix() != newExpiry {
		t.Fatalf("expiry = %#v", expiresAt)
	}
	text := string(updated)
	for _, want := range []string{`"name":"keep-me"`, `"notes":"preserved"`, `"access_token":"` + newToken + `"`, `"refresh_token":"new-rt"`, `"id_token":"old-id"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("updated account missing %s: %s", want, text)
		}
	}
	mismatch := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-other"},
	})
	if _, _, err := replaceSub2AccountTokens(raw, email, workspaceID, CodexRefreshTokenResponse{AccessToken: mismatch, RefreshToken: "rt"}, now); err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("workspace mismatch error = %v", err)
	}
	wrongEmail := supplyUploadTestJWT(t, map[string]any{
		"email":                       "wrong@example.test",
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	if _, _, err := replaceSub2AccountTokens(raw, email, workspaceID, CodexRefreshTokenResponse{AccessToken: wrongEmail, RefreshToken: "rt"}, now); err == nil || !strings.Contains(err.Error(), "email") {
		t.Fatalf("email mismatch error = %v", err)
	}
}

func TestDeliveryWarrantySignalsOnlyRepairAuthenticationFailures(t *testing.T) {
	if !accountSignalsHealthy(CustomerHubAccountHealth{Status: "active", Schedulable: true}) {
		t.Fatal("active account was not healthy")
	}
	unauthorized := CustomerHubAccountHealth{Status: "error", ErrorMessage: "API returned 401: unauthorized"}
	if accountSignalsHealthy(unauthorized) || !accountSignalsUnauthorized(unauthorized) {
		t.Fatal("401 account classification failed")
	}
	rateLimited := CustomerHubAccountHealth{Status: "error", ErrorMessage: "API returned 429: rate limited"}
	if accountSignalsUnauthorized(rateLimited) {
		t.Fatal("429 was incorrectly classified as an authentication failure")
	}
	if !validWarrantyFingerprint(strings.Repeat("a", 64)) || validWarrantyFingerprint("test-fingerprint") || validWarrantyFingerprint(strings.Repeat("A", 64)) {
		t.Fatal("warranty fingerprint validation failed")
	}
}

func TestDeliveryWarrantyCredentialResolutionReusesNewerActiveRevision(t *testing.T) {
	oldFingerprint := strings.Repeat("a", 64)
	activeFingerprint := strings.Repeat("b", 64)
	if deliveryWarrantyCredentialNeedsRefresh(oldFingerprint, activeFingerprint) {
		t.Fatal("stale Hub credential should reuse the newer active revision")
	}
	if !deliveryWarrantyCredentialNeedsRefresh(activeFingerprint, activeFingerprint) {
		t.Fatal("a 401 on the active revision should perform one new refresh")
	}
	if deliveryWarrantyCredentialNeedsRefresh("", activeFingerprint) {
		t.Fatal("an unknown Hub fingerprint should reapply the active revision before refreshing")
	}
}

func TestDeliveryWarrantyRepairIdempotencyIsScopedPerHubWarranty(t *testing.T) {
	fingerprint := strings.Repeat("c", 64)
	first := deliveryWarrantyRepairIdempotencyKey("warranty-a", fingerprint)
	second := deliveryWarrantyRepairIdempotencyKey("warranty-b", fingerprint)
	if first == second {
		t.Fatalf("repair keys collided across Hub warranties: %q", first)
	}
	if first != deliveryWarrantyRepairIdempotencyKey("warranty-a", strings.ToUpper(fingerprint)) {
		t.Fatal("repair key did not normalize the fingerprint")
	}
}

func TestDeliveryWarrantyHubAccountReferenceSeparatesSub2AndCPA(t *testing.T) {
	tests := []struct {
		name              string
		hubType           string
		sub2AccountID     int64
		externalReference string
		want              string
	}{
		{
			name:              "sub2 numeric binding",
			hubType:           "sub2api",
			sub2AccountID:     71,
			externalReference: "user@example.test.workspace",
			want:              "71",
		},
		{
			name:              "sub2 never falls back to display name",
			hubType:           "sub2api",
			externalReference: "12345",
			want:              "",
		},
		{
			name:              "cpa keeps filename",
			hubType:           "cpa",
			sub2AccountID:     71,
			externalReference: "12345.json",
			want:              "12345.json",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := deliveryWarrantyHubAccountReference(test.hubType, test.sub2AccountID, test.externalReference); got != test.want {
				t.Fatalf("reference=%q want %q", got, test.want)
			}
		})
	}
}

func TestMatchDeliveryWarrantyAccountFallsBackFromWrongStoredID(t *testing.T) {
	account, err := matchDeliveryWarrantyAccount(t.Context(), &CustomerHubHTTPAdapter{}, []CustomerHubAccountHealth{
		{ID: 41, Email: "other@example.test", WorkspaceID: "workspace-other"},
		{ID: 99, Email: "wanted@example.test", WorkspaceID: "workspace-wanted"},
	}, deliveryWarrantyRecord{
		HubAccountID: "41",
		Email:        "wanted@example.test",
		WorkspaceID:  "workspace-wanted",
	})
	if err != nil {
		t.Fatal(err)
	}
	if account.ID != 99 {
		t.Fatalf("account id=%d want 99", account.ID)
	}
}
