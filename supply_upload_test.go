package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseTeamSub2UploadExampleShapeUsesJWTWorkspace(t *testing.T) {
	token := supplyUploadTestJWT(t, map[string]any{
		"email": "operator-stock@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "workspace-from-jwt",
		},
	})
	payload := supplyUploadTestPayload(t, []map[string]any{{
		"credentials": map[string]any{
			"access_token":    token,
			"refresh_token":   "refresh-secret",
			"id_token":        "id-secret",
			"email":           "operator-stock@example.com",
			"organization_id": "organization-must-not-be-used",
			"expires_at":      1786212331,
			"plan_type":       "self_serve_business_usage_based",
		},
	}})

	items, err := ParseTeamSub2Upload(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("parsed %d accounts, want 1", len(items))
	}
	item := items[0]
	if item.RejectReason != "" {
		t.Fatalf("example account rejected: %s", item.RejectReason)
	}
	if item.WorkspaceID != "workspace-from-jwt" {
		t.Fatalf("workspace = %q, want JWT chatgpt_account_id", item.WorkspaceID)
	}
	if item.WorkspaceID == "organization-must-not-be-used" {
		t.Fatal("organization_id was incorrectly used as workspace_id")
	}
	if item.Email != "operator-stock@example.com" {
		t.Fatalf("email = %q", item.Email)
	}
	if item.CredentialExpiresAt == nil || item.CredentialExpiresAt.Unix() != 1786212331 {
		t.Fatalf("credential expiry = %#v", item.CredentialExpiresAt)
	}
	if len(item.CredentialFingerprint) != 64 {
		t.Fatalf("fingerprint length = %d", len(item.CredentialFingerprint))
	}
}

func TestParseTeamSub2UploadRejectsOrganizationWithoutJWTWorkspace(t *testing.T) {
	token := supplyUploadTestJWT(t, map[string]any{
		"email":                       "missing-workspace@example.com",
		"https://api.openai.com/auth": map[string]any{},
	})
	payload := supplyUploadTestPayload(t, []map[string]any{{
		"credentials": map[string]any{
			"access_token":    token,
			"email":           "missing-workspace@example.com",
			"organization_id": "organization-is-not-workspace",
		},
	}})

	items, err := ParseTeamSub2Upload(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].RejectReason == "" {
		t.Fatalf("missing workspace item = %#v", items)
	}
	if items[0].WorkspaceID != "" {
		t.Fatalf("workspace unexpectedly derived as %q", items[0].WorkspaceID)
	}
}

func TestParseTeamSub2UploadKeepsSameEmailDifferentWorkspaces(t *testing.T) {
	accounts := make([]map[string]any, 0, 2)
	for _, workspaceID := range []string{"workspace-one", "workspace-two"} {
		accounts = append(accounts, map[string]any{
			"credentials": map[string]any{
				"access_token": supplyUploadTestJWT(t, map[string]any{
					"email":                       "same@example.com",
					"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
				}),
				"email": "same@example.com",
			},
		})
	}
	items, err := ParseTeamSub2Upload(supplyUploadTestPayload(t, accounts))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].RejectReason != "" || items[1].RejectReason != "" {
		t.Fatalf("same-email workspaces were not independently accepted: %#v", items)
	}
	if items[0].WorkspaceID == items[1].WorkspaceID {
		t.Fatal("different workspace IDs collapsed during parsing")
	}
}

func TestParseTeamSub2UploadAcceptsFactoryBatchAndPreservesEveryItem(t *testing.T) {
	const accountCount = 3000
	accounts := make([]map[string]any, 0, accountCount)
	for index := 0; index < accountCount; index++ {
		email := fmt.Sprintf("factory-%04d@example.test", index)
		workspaceID := fmt.Sprintf("workspace-factory-%04d", index)
		accounts = append(accounts, map[string]any{
			"credentials": map[string]any{
				"access_token": supplyUploadTestJWT(t, map[string]any{
					"email":                       email,
					"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
				}),
				"refresh_token": fmt.Sprintf("refresh-%04d", index),
				"email":         email,
			},
		})
	}

	items, err := ParseTeamSub2Upload(supplyUploadTestPayload(t, accounts))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != accountCount {
		t.Fatalf("parsed %d accounts, want %d", len(items), accountCount)
	}
	seen := make(map[string]struct{}, accountCount)
	for index, item := range items {
		if item.Index != index+1 {
			t.Fatalf("item %d index = %d, want %d", index, item.Index, index+1)
		}
		if item.RejectReason != "" {
			t.Fatalf("item %d rejected: %s", item.Index, item.RejectReason)
		}
		key := item.WorkspaceID + "|" + item.Email
		if _, duplicate := seen[key]; duplicate {
			t.Fatalf("item %d collapsed duplicate identity %q", item.Index, key)
		}
		seen[key] = struct{}{}
		if len(item.accountJSON) == 0 {
			t.Fatalf("item %d lost its source account JSON", item.Index)
		}
	}
}

func TestParseTeamSub2UploadReturnsStableAccountLimitError(t *testing.T) {
	var payload strings.Builder
	payload.WriteString(`{"accounts":[`)
	for index := 0; index <= maxSupplyUploadAccounts; index++ {
		if index > 0 {
			payload.WriteByte(',')
		}
		payload.WriteString(`{}`)
	}
	payload.WriteString(`]}`)

	_, err := ParseTeamSub2Upload([]byte(payload.String()))
	if !errors.Is(err, ErrSupplyUploadTooManyAccounts) {
		t.Fatalf("account-limit error = %v, want %v", err, ErrSupplyUploadTooManyAccounts)
	}
	if err == nil || err.Error() != "team-sub2 upload contains more than 10000 accounts" {
		t.Fatalf("account-limit message = %q", err)
	}
	wrapped := invalidSupplyUploadInput(err)
	if !errors.Is(wrapped, ErrSupplyUploadInvalidInput) || !errors.Is(wrapped, ErrSupplyUploadTooManyAccounts) {
		t.Fatalf("wrapped account-limit error lost classification: %v", wrapped)
	}
}

func TestSupplyUploadOwnerMatchingAndStableMismatchReason(t *testing.T) {
	if !supplyUploadOwnerMatches(" Alice ", "alice") {
		t.Fatal("owner comparison must be case-insensitive and trim whitespace")
	}
	for _, pair := range [][2]string{{"alice", "bob"}, {"", "alice"}, {"alice", ""}} {
		if supplyUploadOwnerMatches(pair[0], pair[1]) {
			t.Fatalf("owner %q unexpectedly matched operator %q", pair[0], pair[1])
		}
	}
	if safeSupplyUploadRejectReason(ErrSupplyUploadOperatorMismatch) != "supply upload operator does not own account" {
		t.Fatalf("operator mismatch reason changed: %q", safeSupplyUploadRejectReason(ErrSupplyUploadOperatorMismatch))
	}
}

func TestApplySupplyUploadDryRunStateMatchesOrderedImportSemantics(t *testing.T) {
	newIdentity := &supplyUploadDryRunIdentityState{}
	statuses := []string{
		applySupplyUploadDryRunState(newIdentity, "alice", "fingerprint-v1"),
		applySupplyUploadDryRunState(newIdentity, "alice", "fingerprint-v1"),
		applySupplyUploadDryRunState(newIdentity, "alice", "fingerprint-v2"),
		applySupplyUploadDryRunState(newIdentity, "alice", "fingerprint-v2"),
	}
	want := []string{
		supplyUploadStatusInserted,
		supplyUploadStatusDuplicate,
		supplyUploadStatusUpdated,
		supplyUploadStatusDuplicate,
	}
	for index := range want {
		if statuses[index] != want[index] {
			t.Fatalf("ordered dry-run status %d = %q, want %q", index, statuses[index], want[index])
		}
	}
	if newIdentity.owner != "alice" || newIdentity.fingerprint != "fingerprint-v2" {
		t.Fatalf("virtual identity state = %#v", newIdentity)
	}

	foreignIdentity := &supplyUploadDryRunIdentityState{
		exists:      true,
		owner:       "alice",
		fingerprint: "fingerprint-v1",
	}
	if status := applySupplyUploadDryRunState(foreignIdentity, "bob", "fingerprint-v2"); status != supplyUploadStatusRejected {
		t.Fatalf("foreign operator status = %q, want rejected", status)
	}
	if foreignIdentity.fingerprint != "fingerprint-v1" {
		t.Fatalf("foreign operator mutated virtual fingerprint to %q", foreignIdentity.fingerprint)
	}
}

func TestSupplyUploadCandidateJSONDoesNotExposeCredentials(t *testing.T) {
	token := supplyUploadTestJWT(t, map[string]any{
		"email":                       "safe@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-safe"},
	})
	items, err := ParseTeamSub2Upload(supplyUploadTestPayload(t, []map[string]any{{
		"credentials": map[string]any{
			"access_token":  token,
			"refresh_token": "refresh-must-not-leak",
			"email":         "safe@example.com",
		},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(items[0])
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, secret := range []string{token, "refresh-must-not-leak", "accessToken", "accountJSON"} {
		if strings.Contains(text, secret) {
			t.Fatalf("serialized candidate leaked %q: %s", secret, text)
		}
	}
}

func TestParseSupplyCredentialExpiryRFC3339(t *testing.T) {
	want := time.Date(2026, 8, 1, 2, 3, 4, 0, time.UTC)
	raw, _ := json.Marshal(want.Format(time.RFC3339))
	got := parseSupplyCredentialExpiry(raw)
	if got == nil || !got.Equal(want) {
		t.Fatalf("expiry = %#v, want %s", got, want)
	}
}

func TestSupplyUploadReadScopeUsesAdminGlobalAndSelfOnlyCompatibility(t *testing.T) {
	tests := []struct {
		actor        AdminActor
		wantOperator string
		wantAll      bool
		wantErr      bool
	}{
		{actor: AdminActor{Username: "Root", Role: adminRoleAdmin}, wantAll: true},
		{actor: AdminActor{Username: "Alice", Role: adminRoleOperator}, wantOperator: "alice"},
		{actor: AdminActor{Username: "Legacy-Viewer", Role: adminRoleViewer}, wantOperator: "legacy-viewer"},
		{actor: AdminActor{Username: "Finance-Bot", Role: adminRoleFinance}, wantOperator: "finance-bot"},
		{actor: AdminActor{Username: "unknown", Role: "unknown"}, wantErr: true},
		{actor: AdminActor{Role: adminRoleAdmin}, wantErr: true},
	}
	for _, test := range tests {
		operator, all, err := supplyUploadReadScope(test.actor)
		if test.wantErr {
			if err == nil {
				t.Fatalf("actor %#v unexpectedly received read scope", test.actor)
			}
			continue
		}
		if err != nil || operator != test.wantOperator || all != test.wantAll {
			t.Fatalf("actor %#v scope = operator %q all %v err %v", test.actor, operator, all, err)
		}
	}
}

func TestAdminRoleIncludesSupplyUploadPermission(t *testing.T) {
	actor := AdminActor{Username: "admin-user", Role: adminRoleAdmin, Scope: adminCredentialScopeAdmin}
	if !actor.can(adminRoleOperator) {
		t.Fatal("admin role must include operator-level supply upload permission")
	}
}

func supplyUploadTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func supplyUploadTestPayload(t *testing.T, accounts []map[string]any) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"accounts":    accounts,
		"exported_at": "2026-07-30T02:05:11Z",
		"proxies":     []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}
