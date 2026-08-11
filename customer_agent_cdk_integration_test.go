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
	top := mustCreateAgentOrg(t, repo, "cdk-top", 1.0, true, "", 0, now)
	low := mustCreateAgentOrg(t, repo, "cdk-low", 1.2, false, top.OrganizationID, 0, now)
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

func TestAgent_R_CDK_08_highRateCodeCannotRedeemDownward(t *testing.T) {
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
	top := mustCreateAgentOrg(t, repo, "cdk-rate-top", 1.0, true, "", 0, now)
	recipient := mustCreateAgentOrg(t, repo, "cdk-rate-recipient", 1.2, false, top.OrganizationID, 0, now)
	issuer := mustCreateAgentOrg(t, repo, "cdk-rate-issuer", 1.4, false, recipient.OrganizationID, 1000, now)
	generation, err := repo.MintAgentRedeemCodes(ctx, issuer, AdminRedeemCodeInput{
		AmountFen: 1000, Quantity: 1, Label: "high-rate",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RedeemCode(ctx, recipient, generation.Codes[0], now.Add(time.Second)); err != ErrAgentCDKRateInversion {
		t.Fatalf("redeem error=%v want %v", err, ErrAgentCDKRateInversion)
	}
}

func TestAgent_R_CDK_09_mintSerializesWithIssuerRateChange(t *testing.T) {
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
	top := mustCreateAgentOrg(t, repo, "cdk-lock-top", 1.0, true, "", 0, now)
	issuer := mustCreateAgentOrg(t, repo, "cdk-lock-issuer", 1.2, false, top.OrganizationID, 1000, now)

	rateTx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rateTx.Rollback(ctx) }()
	if _, err := rateTx.Exec(ctx, `
		UPDATE customer_organizations SET rate=1.4, updated_at=$2 WHERE id=$1`,
		issuer.OrganizationID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	type mintResult struct {
		generation AdminRedeemCodeGeneration
		err        error
	}
	resultCh := make(chan mintResult, 1)
	go func() {
		generation, mintErr := repo.MintAgentRedeemCodes(ctx, issuer, AdminRedeemCodeInput{
			AmountFen: 1000, Quantity: 1, Label: "serialized-rate",
		}, now.Add(2*time.Second))
		resultCh <- mintResult{generation: generation, err: mintErr}
	}()

	waitDeadline := time.Now().Add(3 * time.Second)
	blocked := false
	for time.Now().Before(waitDeadline) {
		select {
		case result := <-resultCh:
			t.Fatalf("mint completed before issuer rate transaction committed: result=%+v err=%v", result.generation, result.err)
		default:
		}
		var waiting int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_stat_activity
			WHERE datname=current_database()
			  AND wait_event_type='Lock'
			  AND query LIKE '%FROM customer_organizations%'
			  AND query LIKE '%FOR UPDATE%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			blocked = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("mint did not block on the issuer organization rate lock")
	}
	if err := rateTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var result mintResult
	select {
	case result = <-resultCh:
	case <-time.After(3 * time.Second):
		t.Fatal("mint did not complete after issuer rate transaction committed")
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	var snapshot float64
	if err := database.pool.QueryRow(ctx, `
		SELECT issuer_rate_snapshot::float8
		FROM customer_redeem_batches
		WHERE public_id=$1`, result.generation.Batch.PublicID).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	if rateToMicros(snapshot) != rateToMicros(1.4) {
		t.Fatalf("issuer snapshot=%v want 1.4", snapshot)
	}
}
