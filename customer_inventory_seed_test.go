package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdminSeedInventoryEndpointIsDisabled(t *testing.T) {
	server := &Server{}
	request := httptest.NewRequest(http.MethodPost, "/admin/api/inventory/seed", strings.NewReader(`{"product_code":"sub2","quantity":5,"ttl_seconds":3600}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	server.adminSeedInventory(response, request)

	if response.Code != http.StatusGone {
		t.Fatalf("seed endpoint status = %d, want %d; body=%s", response.Code, http.StatusGone, response.Body.String())
	}
	body := response.Body.String()
	if !strings.Contains(body, "已停用") || !strings.Contains(body, "不可交付") {
		t.Fatalf("seed endpoint did not explain test-only safety boundary: %s", body)
	}
}

func TestLegacyTestInventoryQuarantineMigrationIsEmbedded(t *testing.T) {
	migrations, err := embeddedSupplyMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations {
		if migration.Name != "013_quarantine_legacy_test_inventory.sql" {
			continue
		}
		if !strings.Contains(migration.SQL, "identity.provider_code = 'owned'") ||
			!strings.Contains(migration.SQL, "status = 'quarantined'") ||
			!strings.Contains(migration.SQL, "unit.status = 'ready'") {
			t.Fatalf("quarantine migration lost its safety predicates: %s", migration.SQL)
		}
		return
	}
	t.Fatal("legacy test inventory quarantine migration is not embedded")
}
