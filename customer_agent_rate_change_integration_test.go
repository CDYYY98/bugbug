package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestAgent_R_TREE_07_ratePreviewCommitRevaluesBalance(t *testing.T) {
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
	mustSeedAgentRateTiers(t, repo, now, 1.0, 1.2, 1.4, 1.6)

	parent := mustCreateAgentOrg(t, repo, "rate-parent", 1.0, true, "", 100000, now)
	child := mustCreateAgentOrg(t, repo, "rate-child", 1.4, false, parent.OrganizationID, 0, now)

	topup, err := repo.AgentTopup(ctx, parent, child.OrganizationPublic, 140000, "rate-revalue-topup", now)
	if err != nil {
		t.Fatal(err)
	}
	if topup.DebitFen != 100000 || topup.CreditFen != 140000 {
		t.Fatalf("topup debit/credit=%d/%d want 100000/140000", topup.DebitFen, topup.CreditFen)
	}

	preview, err := repo.PreviewChildRateChange(ctx, parent, child.OrganizationPublic, 1.2, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !preview.CanCommit || preview.NewAvailableFen != 120000 || preview.BurnedFen != 20000 {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	input := AgentRateChangeInput{
		ChildOrganizationPublic: child.OrganizationPublic,
		NewRate:                 1.2,
		ExpectedRate:            preview.CurrentRate,
		ExpectedAvailableFen:    preview.AvailableFen,
		ExpectedWalletVersion:   preview.WalletVersion,
		IdempotencyKey:          "rate-revalue-0001",
	}
	result, err := repo.CommitChildRateChange(ctx, parent, input, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.BurnedFen != 20000 || result.NewAvailableFen != 120000 {
		t.Fatalf("unexpected result: %+v", result)
	}
	assertAgentOrgRateAndBalance(t, database, child.OrganizationID, 1.2, 120000)

	replayed, err := repo.CommitChildRateChange(ctx, parent, input, now.Add(2*time.Second))
	if err != nil || replayed != result {
		t.Fatalf("idempotent replay=%+v err=%v", replayed, err)
	}

	noOpChild := mustCreateAgentOrg(t, repo, "rate-noop-child", 1.2, false, parent.OrganizationID, 777, now)
	noOpPreview, err := repo.PreviewChildRateChange(ctx, parent, noOpChild.OrganizationPublic, 1.2, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	noOpInput := AgentRateChangeInput{
		ChildOrganizationPublic: noOpChild.OrganizationPublic,
		NewRate:                 1.2,
		ExpectedRate:            noOpPreview.CurrentRate,
		ExpectedAvailableFen:    noOpPreview.AvailableFen,
		ExpectedWalletVersion:   noOpPreview.WalletVersion,
		IdempotencyKey:          "rate-noop-0001",
	}
	noOpResult, err := repo.CommitChildRateChange(ctx, parent, noOpInput, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	noOpReplay, err := repo.CommitChildRateChange(ctx, parent, noOpInput, now.Add(4*time.Second))
	if err != nil || noOpReplay != noOpResult {
		t.Fatalf("no-op replay=%+v err=%v", noOpReplay, err)
	}
	var auditCount int
	var walletVersion int64
	if err := database.pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM agent_rate_change_audits WHERE actor_organization_id=$1 AND idempotency_key=$2),
			(SELECT version FROM customer_wallets WHERE organization_id=$3)`,
		parent.OrganizationID, noOpInput.IdempotencyKey, noOpChild.OrganizationID).Scan(&auditCount, &walletVersion); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 || walletVersion != noOpPreview.WalletVersion {
		t.Fatalf("no-op audit/version=%d/%d want 1/%d", auditCount, walletVersion, noOpPreview.WalletVersion)
	}
	afterNoOp, err := repo.PreviewChildRateChange(ctx, parent, noOpChild.OrganizationPublic, 1.4, now.Add(4*time.Second))
	if err != nil || !afterNoOp.CanCommit {
		t.Fatalf("no-op must not start cooldown: preview=%+v err=%v", afterNoOp, err)
	}
}

func TestAgent_R_TREE_08_rateChangeCooldownAndUnusedCDKBlock(t *testing.T) {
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
	mustSeedAgentRateTiers(t, repo, now, 1.0, 1.2, 1.4, 1.6)

	parent := mustCreateAgentOrg(t, repo, "rate-guard-parent", 1.0, true, "", 0, now)
	child := mustCreateAgentOrg(t, repo, "rate-guard-child", 1.4, false, parent.OrganizationID, 100000, now)
	if _, err := repo.MintAgentRedeemCodes(ctx, child, AdminRedeemCodeInput{
		AmountFen: 1000, Quantity: 1, Label: "rate guard",
	}, now); err != nil {
		t.Fatal(err)
	}
	preview, err := repo.PreviewChildRateChange(ctx, parent, child.OrganizationPublic, 1.2, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if preview.CanCommit || len(preview.Blockers) == 0 {
		t.Fatalf("unused CDK must block decrease: %+v", preview)
	}
	_, err = repo.CommitChildRateChange(ctx, parent, AgentRateChangeInput{
		ChildOrganizationPublic: child.OrganizationPublic,
		NewRate:                 1.2,
		ExpectedRate:            preview.CurrentRate,
		ExpectedAvailableFen:    preview.AvailableFen,
		ExpectedWalletVersion:   preview.WalletVersion,
		IdempotencyKey:          "rate-unused-cdk",
	}, now.Add(time.Second))
	if !errors.Is(err, ErrAgentRateUnusedCDK) {
		t.Fatalf("commit error=%v want %v", err, ErrAgentRateUnusedCDK)
	}
}

func TestAgentRateFixtureReusesPublicTierIDs(t *testing.T) {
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
	defer resetCustomerTestData(t, database)

	rates := []float64{1.0, 1.2, 1.4, 1.6}
	before := make(map[int64]string, len(rates))
	for _, rate := range rates {
		var id string
		if err := database.pool.QueryRow(ctx, `
			SELECT id::text FROM agent_rate_tiers WHERE rate=$1 AND status='active'`, rate).Scan(&id); err != nil {
			t.Fatal(err)
		}
		before[rateToMicros(rate)] = id
	}

	resetCustomerTestData(t, database)
	mustSeedAgentRateTiers(t, NewCustomerRepository(database), time.Now().UTC(), rates...)

	for _, rate := range rates {
		var id string
		if err := database.pool.QueryRow(ctx, `
			SELECT id::text FROM agent_rate_tiers WHERE rate=$1 AND status='active'`, rate).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if id != before[rateToMicros(rate)] {
			t.Fatalf("public rate %.1f tier id changed from %s to %s", rate, before[rateToMicros(rate)], id)
		}
	}
	if err := database.ValidateAgentRateInvariants(ctx); err != nil {
		t.Fatalf("fixture broke public rate ladder: %v", err)
	}
}

func mustSeedAgentRateTiers(t *testing.T, repo *CustomerRepository, now time.Time, rates ...float64) {
	t.Helper()
	actor := AdminActor{Username: "agent-rate-test-admin", Role: adminRoleAdmin}
	for _, rate := range rates {
		var tier AgentRateTier
		if err := repo.database.pool.QueryRow(context.Background(), `
			SELECT id::text, name, rate::float8, open_fee_fen,
				allow_open_child, allow_change_rate, status, sort_order
			FROM agent_rate_tiers
			WHERE rate=$1 AND status='active'`, rate).Scan(
			&tier.ID, &tier.Name, &tier.Rate, &tier.OpenFeeFen,
			&tier.AllowOpenChild, &tier.AllowChangeRate, &tier.Status, &tier.SortOrder,
		); err != nil {
			t.Fatalf("load public rate %.6f: %v", rate, err)
		}
		if _, err := repo.UpsertAgentRateTier(context.Background(), actor, tier, now); err != nil {
			t.Fatalf("seed rate %.6f: %v", rate, err)
		}
	}
}

func assertAgentOrgRateAndBalance(t *testing.T, database *SupplyPostgres, organizationID string, wantRate float64, wantBalance int64) {
	t.Helper()
	var rate float64
	var balance int64
	if err := database.pool.QueryRow(context.Background(), `
		SELECT organization.rate::float8, wallet.posted_balance_fen
		FROM customer_organizations organization
		JOIN customer_wallets wallet ON wallet.organization_id = organization.id
		WHERE organization.id=$1`, organizationID).Scan(&rate, &balance); err != nil {
		t.Fatal(err)
	}
	if rateToMicros(rate) != rateToMicros(wantRate) || balance != wantBalance {
		t.Fatalf("rate/balance=%.6f/%d want %.6f/%d", rate, balance, wantRate, wantBalance)
	}
}
