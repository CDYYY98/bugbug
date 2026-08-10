package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAgent_R_TOPUP_04_concurrent(t *testing.T) {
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

	parent := mustCreateAgentOrg(t, repo, "agent-parent", 0.4, true, "", 5000, now)
	child := mustCreateAgentOrg(t, repo, "agent-child", 0.8, false, parent.OrganizationID, 0, now)

	var success atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("topup-race-%02d-xxxx", i)
			// credit 10000 => debit 5000 at 0.4/0.8; parent starts with 5000 so at most one succeeds.
			_, err := repo.AgentTopup(ctx, parent, child.OrganizationPublic, 10000, key, now)
			if err == nil {
				success.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatalf("R-TOPUP-04 expected exactly 1 success, got %d", success.Load())
	}
	var posted int64
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, parent.OrganizationID).Scan(&posted); err != nil {
		t.Fatal(err)
	}
	if posted != 0 {
		t.Fatalf("parent posted=%d want 0", posted)
	}
}

func mustCreateAgentOrg(t *testing.T, repo *CustomerRepository, login string, rate float64, isTop bool, parentID string, balance int64, now time.Time) CustomerPrincipal {
	t.Helper()
	ctx := context.Background()
	orgID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	userID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	walletID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	publicID, err := newCustomerPublicID()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := hashPasswordForCustomer("Aa1bbbbb")
	if err != nil {
		t.Fatal(err)
	}
	var parent any
	if parentID != "" {
		parent = parentID
	}
	email := login + "@example.com"
	if _, err := repo.database.pool.Exec(ctx, `
		INSERT INTO customer_organizations(id, public_id, display_name, status, parent_organization_id, rate, is_top_agent, created_at, updated_at)
		VALUES ($1,$2,$3,'active',$4,$5,$6,$7,$7)`, orgID, publicID, login, parent, rate, isTop, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.database.pool.Exec(ctx, `
		INSERT INTO customer_users(id, organization_id, email_normalized, login_normalized, display_name, password_hash, role_code, status, email_verified_at, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,'customer_owner','active',$7,$7,$7)`, userID, orgID, email, login, login, hash, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.database.pool.Exec(ctx, `
		INSERT INTO customer_wallets(id, organization_id, currency, posted_balance_fen, created_at, updated_at)
		VALUES ($1,$2,'CNY',$3,$4,$4)`, walletID, orgID, balance, now); err != nil {
		t.Fatal(err)
	}
	return CustomerPrincipal{
		UserID: userID, OrganizationID: orgID, OrganizationPublic: publicID, OrganizationName: login,
		Account: login, Email: email, DisplayName: login, Role: "customer_owner", EmailVerified: true,
		Rate: rate, IsTopAgent: isTop,
	}
}
