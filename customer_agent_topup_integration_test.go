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

	parent := mustCreateAgentOrg(t, repo, "agent-parent", 1.0, true, "", 5000, now)
	child := mustCreateAgentOrg(t, repo, "agent-child", 1.2, false, parent.OrganizationID, 0, now)

	var success atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("topup-race-%02d-xxxx", i)
			// credit 6000 => debit 5000 at 1.0/1.2; parent starts with 5000 so at most one succeeds.
			_, err := repo.AgentTopup(ctx, parent, child.OrganizationPublic, 6000, key, now)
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

func TestAgent_R_TOPUP_10_requiresFreshExpectedDebit(t *testing.T) {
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

	parent := mustCreateAgentOrg(t, repo, "topup-preview-parent", 1.0, true, "", 10000, now)
	child := mustCreateAgentOrg(t, repo, "topup-preview-child", 1.2, false, parent.OrganizationID, 0, now)
	preview, err := repo.PreviewAgentTopup(ctx, parent, child.OrganizationPublic, 1200)
	if err != nil {
		t.Fatal(err)
	}
	if preview.DebitFen != 1000 {
		t.Fatalf("preview debit=%d want 1000", preview.DebitFen)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_organizations SET rate=1.4, updated_at=$2 WHERE id=$1`,
		child.OrganizationID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AgentTopupWithExpectedDebit(
		ctx, parent, child.OrganizationPublic, 1200, &preview.DebitFen, "topup-stale-preview", now.Add(2*time.Second),
	); err != ErrAgentTopupExpectedConflict {
		t.Fatalf("stale preview error=%v want %v", err, ErrAgentTopupExpectedConflict)
	}
	if _, err := repo.AgentTopupWithExpectedDebit(
		ctx, parent, child.OrganizationPublic, 1200, nil, "topup-missing-preview", now.Add(3*time.Second),
	); err != ErrAgentTopupExpectedRequired {
		t.Fatalf("missing expected debit error=%v want %v", err, ErrAgentTopupExpectedRequired)
	}
	var parentPosted, childPosted int64
	if err := database.pool.QueryRow(ctx, `
		SELECT
			(SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1),
			(SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$2)`,
		parent.OrganizationID, child.OrganizationID).Scan(&parentPosted, &childPosted); err != nil {
		t.Fatal(err)
	}
	if parentPosted != 10000 || childPosted != 0 {
		t.Fatalf("stale/missing quote changed balances: parent=%d child=%d", parentPosted, childPosted)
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
	var uid int64
	if err := repo.database.pool.QueryRow(ctx, `SELECT uid FROM customer_organizations WHERE id=$1`, orgID).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	return CustomerPrincipal{
		UserID: userID, OrganizationID: orgID, OrganizationPublic: publicID, OrganizationName: login,
		Account: login, Email: email, DisplayName: login, Role: "customer_owner", EmailVerified: true,
		Rate: rate, IsTopAgent: isTop, Uid: uid,
	}
}
