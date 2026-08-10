package main

import (
	"encoding/base64"
	"encoding/json"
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
