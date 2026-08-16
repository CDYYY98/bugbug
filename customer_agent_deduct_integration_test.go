package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAgent_R_DEDUCT_roundTripAndGuards(t *testing.T) {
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

	parent := mustCreateAgentOrg(t, repo, "deduct-parent", 1.0, true, "", 10000, now)
	child := mustCreateAgentOrg(t, repo, "deduct-child", 1.2, false, parent.OrganizationID, 0, now)
	otherRoot := mustCreateAgentOrg(t, repo, "deduct-other-root", 1.0, true, "", 0, now)
	peer := mustCreateAgentOrg(t, repo, "deduct-peer", 1.2, false, otherRoot.OrganizationID, 0, now)
	if _, err := repo.AgentTopup(ctx, parent, child.OrganizationPublic, 1200, "deduct-seed-topup", now); err != nil {
		t.Fatal(err)
	}

	preview, err := repo.PreviewAgentDeduct(ctx, parent, child.OrganizationPublic, 1200)
	if err != nil {
		t.Fatal(err)
	}
	if preview.RefundFen != 1000 || preview.DeductFen != 1200 || preview.EstimatedSpreadFen != 200 {
		t.Fatalf("R-DEDUCT-01 preview=%+v", preview)
	}
	if preview.ChildAvailableFen < 1200 {
		t.Fatalf("child available=%d want >= 1200", preview.ChildAvailableFen)
	}

	if _, err := repo.PreviewAgentDeduct(ctx, parent, parent.OrganizationPublic, 1200); err != ErrAgentSelfTopup {
		t.Fatalf("R-DEDUCT-06 self want self, got %v", err)
	}
	if _, err := repo.PreviewAgentDeduct(ctx, parent, peer.OrganizationPublic, 1200); err != ErrAgentNotDirectChild {
		t.Fatalf("R-DEDUCT-07 peer want not-direct, got %v", err)
	}
	if _, err := repo.PreviewAgentDeduct(ctx, parent, strconv.FormatInt(peer.Uid, 10), 1200); err != ErrAgentNotDirectChild {
		t.Fatalf("R-DEDUCT-07 peer uid want not-direct, got %v", err)
	}

	if _, err := repo.AgentDeductWithExpectedRefund(ctx, parent, child.OrganizationPublic, 1200, nil, "", "deduct-missing-preview", now.Add(time.Second)); err != ErrAgentDeductExpectedRequired {
		t.Fatalf("R-DEDUCT-10 missing expected refund error=%v", err)
	}
	stale := preview.RefundFen
	if _, err := database.pool.Exec(ctx, `UPDATE customer_organizations SET rate=1.4, updated_at=$2 WHERE id=$1`, child.OrganizationID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AgentDeductWithExpectedRefund(ctx, parent, child.OrganizationPublic, 1200, &stale, "", "deduct-stale-preview", now.Add(3*time.Second)); err != ErrAgentDeductExpectedConflict {
		t.Fatalf("R-DEDUCT-10 stale preview error=%v want %v", err, ErrAgentDeductExpectedConflict)
	}
	if _, err := database.pool.Exec(ctx, `UPDATE customer_organizations SET rate=1.2, updated_at=$2 WHERE id=$1`, child.OrganizationID, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}

	result, err := repo.AgentDeduct(ctx, parent, child.OrganizationPublic, 1200, "deduct-round-trip", now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.DeductFen != 1200 || result.RefundFen != 1000 {
		t.Fatalf("round-trip result=%+v", result)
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
		t.Fatalf("round-trip balances parent=%d child=%d", parentPosted, childPosted)
	}
	replay, err := repo.AgentDeduct(ctx, parent, child.OrganizationPublic, 1200, "deduct-round-trip", now.Add(6*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if replay.DeductFen != 1200 || replay.RefundFen != 1000 {
		t.Fatalf("idempotent replay=%+v", replay)
	}
	if _, err := repo.AgentDeduct(ctx, parent, child.OrganizationPublic, 600, "deduct-round-trip", now.Add(7*time.Second)); err != ErrAgentIdempotencyConflict {
		t.Fatalf("R-DEDUCT-09 conflict error=%v", err)
	}
}

func TestAgent_R_DEDUCT_02_03_availableAndHold(t *testing.T) {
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

	parent := mustCreateAgentOrg(t, repo, "deduct-hold-parent", 1.0, true, "", 10000, now)
	child := mustCreateAgentOrg(t, repo, "deduct-hold-child", 1.2, false, parent.OrganizationID, 1200, now)
	if _, err := repo.PreviewAgentDeduct(ctx, parent, child.OrganizationPublic, 1800); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AgentDeduct(ctx, parent, child.OrganizationPublic, 1800, "deduct-overdraw", now); err != ErrAgentInsufficientBalance {
		t.Fatalf("R-DEDUCT-02 overdraw error=%v want %v", err, ErrAgentInsufficientBalance)
	}

	var walletID string
	if err := database.pool.QueryRow(ctx, `SELECT id FROM customer_wallets WHERE organization_id=$1`, child.OrganizationID).Scan(&walletID); err != nil {
		t.Fatal(err)
	}
	holdID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_wallet_holds(id, wallet_id, original_fen, state, expires_at, created_at, updated_at)
		VALUES ($1,$2,700,'held',$3,$3,$3)`, holdID, walletID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AgentDeduct(ctx, parent, child.OrganizationPublic, 600, "deduct-hold-block", now.Add(time.Second)); err != ErrAgentInsufficientBalance {
		t.Fatalf("R-DEDUCT-03 hold block error=%v want %v", err, ErrAgentInsufficientBalance)
	}
	result, err := repo.AgentDeduct(ctx, parent, child.OrganizationPublic, 500, "deduct-hold-ok", now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.DeductFen != 500 || result.RefundFen != 417 {
		t.Fatalf("held available deduct result=%+v want deduct=500 refund=417", result)
	}
}

func TestAgent_R_DEDUCT_04_concurrent(t *testing.T) {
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

	parent := mustCreateAgentOrg(t, repo, "deduct-race-parent", 1.0, true, "", 0, now)
	child := mustCreateAgentOrg(t, repo, "deduct-race-child", 1.2, false, parent.OrganizationID, 1200, now)

	var success atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("deduct-race-%02d-xxxx", i)
			if _, err := repo.AgentDeduct(ctx, parent, child.OrganizationPublic, 1200, key, now); err == nil {
				success.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatalf("R-DEDUCT-04 expected exactly 1 success, got %d", success.Load())
	}
	var childPosted, parentPosted int64
	if err := database.pool.QueryRow(ctx, `
		SELECT
			(SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1),
			(SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$2)`,
		child.OrganizationID, parent.OrganizationID).Scan(&childPosted, &parentPosted); err != nil {
		t.Fatal(err)
	}
	if childPosted != 0 || parentPosted != 1000 {
		t.Fatalf("after race child=%d parent=%d want 0/1000", childPosted, parentPosted)
	}
}
