package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

func TestAgent_R_TREE_07_rateDecreaseForbidden(t *testing.T) {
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
	mustSeedAgentRateTiers(t, repo, now, 0.2, 0.4, 0.8, 1.0)

	parent := mustCreateAgentOrg(t, repo, "rate-parent", 0.2, true, "", 20000, now)
	child := mustCreateAgentOrg(t, repo, "rate-child", 1.0, false, parent.OrganizationID, 0, now)

	topup, err := repo.AgentTopup(ctx, parent, child.OrganizationPublic, 100000, "rate-arbitrage-topup", now)
	if err != nil {
		t.Fatal(err)
	}
	if topup.DebitFen != 20000 || topup.CreditFen != 100000 {
		t.Fatalf("topup debit/credit=%d/%d want 20000/100000", topup.DebitFen, topup.CreditFen)
	}

	err = repo.ChangeChildRate(ctx, parent, child.OrganizationPublic, 0.2, now.Add(time.Second))
	if !errors.Is(err, ErrAgentRateDecreaseForbidden) {
		t.Fatalf("rate decrease error=%v want %v", err, ErrAgentRateDecreaseForbidden)
	}
	assertAgentOrgRateAndBalance(t, database, child.OrganizationID, 1.0, 100000)

	zeroBalanceChild := mustCreateAgentOrg(t, repo, "rate-zero-child", 1.0, false, parent.OrganizationID, 0, now)
	err = repo.ChangeChildRate(ctx, parent, zeroBalanceChild.OrganizationPublic, 0.2, now.Add(2*time.Second))
	if !errors.Is(err, ErrAgentRateDecreaseForbidden) {
		t.Fatalf("zero-balance rate decrease error=%v want %v", err, ErrAgentRateDecreaseForbidden)
	}
	assertAgentOrgRateAndBalance(t, database, zeroBalanceChild.OrganizationID, 1.0, 0)

	increaseChild := mustCreateAgentOrg(t, repo, "rate-increase-child", 0.4, false, parent.OrganizationID, 100000, now)
	if err := repo.ChangeChildRate(ctx, parent, increaseChild.OrganizationPublic, 0.8, now.Add(3*time.Second)); err != nil {
		t.Fatalf("numerically higher rate must remain allowed: %v", err)
	}
	assertAgentOrgRateAndBalance(t, database, increaseChild.OrganizationID, 0.8, 100000)
	if err := repo.ChangeChildRate(ctx, parent, increaseChild.OrganizationPublic, 0.8, now.Add(4*time.Second)); err != nil {
		t.Fatalf("same-rate request must be idempotent: %v", err)
	}
}

func TestAgent_R_TREE_08_concurrentRateChangesRemainMonotonic(t *testing.T) {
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
	mustSeedAgentRateTiers(t, repo, now, 0.2, 0.4, 0.6, 0.8)

	parent := mustCreateAgentOrg(t, repo, "rate-race-parent", 0.2, true, "", 0, now)
	child := mustCreateAgentOrg(t, repo, "rate-race-child", 0.4, false, parent.OrganizationID, 0, now)

	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, rate := range []float64{0.6, 0.8} {
		rate := rate
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- repo.ChangeChildRate(ctx, parent, child.OrganizationPublic, rate, now.Add(time.Second))
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	for changeErr := range results {
		if changeErr != nil && !errors.Is(changeErr, ErrAgentRateDecreaseForbidden) {
			t.Fatalf("unexpected concurrent change error: %v", changeErr)
		}
	}
	assertAgentOrgRateAndBalance(t, database, child.OrganizationID, 0.8, 0)
}

func mustSeedAgentRateTiers(t *testing.T, repo *CustomerRepository, now time.Time, rates ...float64) {
	t.Helper()
	actor := AdminActor{Username: "agent-rate-test-admin", Role: adminRoleAdmin}
	for index, rate := range rates {
		if _, err := repo.UpsertAgentRateTier(context.Background(), actor, AgentRateTier{
			Name:            "test-tier",
			Rate:            rate,
			AllowOpenChild:  true,
			AllowChangeRate: true,
			Status:          "active",
			SortOrder:       index,
		}, now); err != nil {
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
