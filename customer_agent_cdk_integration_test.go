package main

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestAgent_R_CDK_01_platformRedeemRequiresTop(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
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
	defer resetCustomerTestData(t, database)
	repo := NewCustomerRepository(database)
	now := time.Now().UTC()
	top := mustCreateAgentOrg(t, repo, "cdk-top", 0.4, true, "", 0, now)
	low := mustCreateAgentOrg(t, repo, "cdk-low", 0.8, false, top.OrganizationID, 0, now)
	gen, err := repo.CreateRedeemCodes(ctx, AdminActor{Username: "admin", Role: adminRoleAdmin}, AdminRedeemCodeInput{AmountFen: 1000, Quantity: 1, Label: "platform"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(gen.Codes) != 1 {
		t.Fatal("expected one code")
	}
	if _, err := repo.RedeemCode(ctx, low, gen.Codes[0], now); err == nil || err != ErrAgentNotTopAgent {
		t.Fatalf("R-CDK-01 want ErrAgentNotTopAgent, got %v", err)
	}
	if _, err := repo.RedeemCode(ctx, top, gen.Codes[0], now); err != nil {
		t.Fatalf("R-CDK-02 top redeem: %v", err)
	}
}
