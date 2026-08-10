package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLowerAdminRole(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		actor  string
		wanted string
	}{
		{name: "key ceiling", key: adminRoleViewer, actor: adminRoleAdmin, wanted: adminRoleViewer},
		{name: "supplier operator ceiling on admin", key: adminRoleOperator, actor: adminRoleAdmin, wanted: adminRoleOperator},
		{name: "operator downgrade", key: adminRoleAdmin, actor: adminRoleOperator, wanted: adminRoleOperator},
		{name: "same finance", key: adminRoleFinance, actor: adminRoleFinance, wanted: adminRoleFinance},
		{name: "invalid key", key: "unknown", actor: adminRoleAdmin, wanted: ""},
		{name: "invalid operator", key: adminRoleAdmin, actor: "", wanted: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := lowerAdminRole(test.key, test.actor); got != test.wanted {
				t.Fatalf("lowerAdminRole(%q, %q) = %q, want %q", test.key, test.actor, got, test.wanted)
			}
		})
	}
}

func TestCreateAdminAPICredentialRequiresAdminBeforeRepository(t *testing.T) {
	var repository *CustomerRepository
	_, err := repository.CreateAdminAPICredential(context.Background(), AdminActor{
		Username: "operator",
		Role:     adminRoleOperator,
	}, "operator", "automation", adminRoleViewer, adminCredentialScopeAdmin, time.Now())
	if !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("non-admin create error = %v, want forbidden", err)
	}
}

func TestNormalizeAdminAPIKeyName(t *testing.T) {
	tests := []struct {
		name        string
		keyName     string
		legacyLabel string
		want        string
		wantErr     bool
	}{
		{name: "canonical key name", keyName: "  一号供货员  ", want: "一号供货员"},
		{name: "legacy label", legacyLabel: " supplier-a ", want: "supplier-a"},
		{name: "matching aliases", keyName: "supplier-a", legacyLabel: "supplier-a", want: "supplier-a"},
		{name: "missing", wantErr: true},
		{name: "conflicting aliases", keyName: "supplier-a", legacyLabel: "supplier-b", wantErr: true},
		{name: "control character", keyName: "supplier\nkey", wantErr: true},
		{name: "too long", keyName: strings.Repeat("供", adminAPIKeyNameMaxLength+1), wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := normalizeAdminAPIKeyName(test.keyName, test.legacyLabel)
			if test.wantErr {
				if !errors.Is(err, ErrAdminAPICredential) {
					t.Fatalf("normalize error = %v, want ErrAdminAPICredential", err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("normalize = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestAdminAPICredentialListJSONUsesNamedMetadataWithoutToken(t *testing.T) {
	payload, err := json.Marshal(AdminAPICredential{
		ID:      "key-id",
		KeyName: "一号供货员",
		Label:   "一号供货员",
		Prefix:  "adm_prefix",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(payload)
	for _, required := range []string{`"key_name":"一号供货员"`, `"label":"一号供货员"`, `"prefix":"adm_prefix"`} {
		if !strings.Contains(text, required) {
			t.Fatalf("credential JSON missing %s: %s", required, text)
		}
	}
	if strings.Contains(text, `"token"`) {
		t.Fatalf("credential list JSON leaked plaintext token: %s", text)
	}
}

func TestAdminAPICredentialScopeMigrationIsForwardCompatible(t *testing.T) {
	migrations, err := embeddedSupplyMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations {
		if migration.Name != "015_admin_api_credential_scope.sql" {
			continue
		}
		for _, required := range []string{
			"ADD COLUMN IF NOT EXISTS scope",
			"ALTER COLUMN scope SET DEFAULT 'admin'",
			"SET scope = 'admin'",
			"ALTER COLUMN scope SET NOT NULL",
			"scope IN ('admin', 'supplier')",
			"scope <> 'supplier' OR role IN ('viewer', 'operator')",
		} {
			if !strings.Contains(migration.SQL, required) {
				t.Fatalf("credential scope migration missing %q", required)
			}
		}
		return
	}
	t.Fatal("credential scope migration is not embedded")
}

func TestAdminAPIOperatorBindingMigrationIsForwardCompatible(t *testing.T) {
	migrations, err := embeddedSupplyMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations {
		if migration.Name != "014_admin_api_operator_binding.sql" {
			continue
		}
		for _, required := range []string{
			"ADD COLUMN IF NOT EXISTS operator_username",
			"SET operator_username = lower(btrim(created_by))",
			"ALTER COLUMN operator_username SET NOT NULL",
		} {
			if !strings.Contains(migration.SQL, required) {
				t.Fatalf("operator binding migration missing %q", required)
			}
		}
		return
	}
	t.Fatal("operator binding migration is not embedded")
}
