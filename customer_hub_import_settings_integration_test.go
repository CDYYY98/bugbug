package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestCustomerHubImportSettingsPersistAndPreserveOnLegacyUpdate(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))

	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Microsecond)
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Hub import settings",
		Email:            "hub-import-settings@example.test",
		DisplayName:      "Hub import settings owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	loadFactor, monitorInterval := 81, 15
	passthrough := true
	longContextBilling := true
	updateExisting := true
	created, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType:                         "sub2api",
		Label:                           "settings",
		BaseURL:                         "https://hub-import-settings.example.invalid",
		APIKey:                          "test-admin-api-key",
		GroupIDs:                        []int{11},
		AccountConcurrency:              30,
		AccountPriority:                 3,
		AccountLoadFactor:               &loadFactor,
		ImportModels:                    []string{"gpt-5.6-sol", "gpt-5.4"},
		OpenAIPassthrough:               &passthrough,
		OpenAILongContextBillingEnabled: &longContextBilling,
		MonitorIntervalSeconds:          &monitorInterval,
		UpdateExisting:                  &updateExisting,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if created.UpdateExisting {
		t.Fatalf("Hub create accepted deprecated update_existing=true: %#v", created)
	}
	var storedUpdateExisting bool
	if err := database.pool.QueryRow(ctx, `
		SELECT update_existing
		FROM customer_hub_connections
		WHERE organization_id=$1 AND public_id=$2`,
		principal.OrganizationID, created.PublicID,
	).Scan(&storedUpdateExisting); err != nil {
		t.Fatal(err)
	}
	if storedUpdateExisting {
		t.Fatal("Hub create persisted deprecated update_existing=true")
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET update_existing=TRUE
		WHERE organization_id=$1 AND public_id=$2`, principal.OrganizationID, created.PublicID); err != nil {
		t.Fatal(err)
	}
	listed, err := repository.ListHubConnections(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].UpdateExisting {
		t.Fatalf("legacy true value leaked through Hub listing: %#v", listed)
	}

	// An older caller that omits the new fields must not reset a customer's
	// import strategy while changing a legacy Hub setting.
	updated, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "settings", BaseURL: "https://hub-import-settings.example.invalid",
		AccountConcurrency: 31,
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if updated.UpdateExisting {
		t.Fatalf("Hub update returned update_existing=true: %#v", updated)
	}
	if updated.PublicID != created.PublicID || updated.AccountLoadFactor != loadFactor ||
		updated.MonitorIntervalSeconds != monitorInterval || !updated.OpenAIPassthrough ||
		!updated.OpenAILongContextBillingEnabled ||
		len(updated.ImportModels) != 2 || updated.ImportModels[0] != "gpt-5.6-sol" || updated.ImportModels[1] != "gpt-5.4" {
		t.Fatalf("legacy Hub update reset import settings: %#v", updated)
	}

	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, created.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if config.APIKey == "" || config.AccountLoadFactor != loadFactor || config.MonitorIntervalSeconds != monitorInterval ||
		!config.OpenAIPassthrough || !config.OpenAILongContextBillingEnabled ||
		len(config.ImportModels) != 2 || config.ImportModels[0] != "gpt-5.6-sol" || config.ImportModels[1] != "gpt-5.4" {
		t.Fatalf("adapter config did not retain import settings (key_configured=%t load=%d interval=%d passthrough=%t long_context=%t models=%v)",
			config.APIKey != "", config.AccountLoadFactor, config.MonitorIntervalSeconds, config.OpenAIPassthrough, config.OpenAILongContextBillingEnabled, config.ImportModels)
	}

	clearedLoadFactor, clearedInterval := 7, 8
	passthrough = false
	longContextBilling = false
	cleared, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType:                         "sub2api",
		Label:                           "settings",
		BaseURL:                         "https://hub-import-settings.example.invalid",
		AccountLoadFactor:               &clearedLoadFactor,
		ImportModels:                    []string{},
		OpenAIPassthrough:               &passthrough,
		OpenAILongContextBillingEnabled: &longContextBilling,
		MonitorIntervalSeconds:          &clearedInterval,
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if cleared.AccountLoadFactor != clearedLoadFactor || cleared.MonitorIntervalSeconds != clearedInterval ||
		cleared.OpenAIPassthrough || cleared.OpenAILongContextBillingEnabled || len(cleared.ImportModels) != 0 {
		t.Fatalf("explicit Hub import settings update failed: %#v", cleared)
	}
}
