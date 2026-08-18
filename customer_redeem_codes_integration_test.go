package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRedeemCodesPostgresLifecycleAndConcurrency(t *testing.T) {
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

	repository := NewCustomerRepository(database)
	now := time.Now().UTC().Truncate(time.Microsecond)
	admin := AdminActor{Username: "admin", Role: adminRoleAdmin}
	if _, err := repository.CreateRedeemCodes(ctx, AdminActor{Username: "operator", Role: adminRoleOperator}, AdminRedeemCodeInput{AmountFen: 100, Quantity: 1}, now); !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("non-admin generation error = %v, want forbidden", err)
	}
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "CDK Test", Email: "cdk@example.test", DisplayName: "CDK Owner", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_organizations
		SET rate=1.0, is_top_agent=FALSE, parent_organization_id=NULL, updated_at=$2
		WHERE id=$1`, principal.OrganizationID, now); err != nil {
		t.Fatal(err)
	}
	generated, err := repository.CreateRedeemCodes(ctx, admin, AdminRedeemCodeInput{AmountFen: 555, Quantity: 3, Label: "launch"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if generated.Batch.Quantity != 3 || generated.Batch.AmountFen != 555 || len(generated.Codes) != 3 {
		t.Fatalf("unexpected generated batch: %#v", generated)
	}
	var digest, prefix string
	if err := database.pool.QueryRow(ctx, `SELECT code_sha256, code_prefix FROM customer_redeem_codes ORDER BY created_at, id LIMIT 1`).Scan(&digest, &prefix); err != nil {
		t.Fatal(err)
	}
	if len(digest) != 64 || stringsContainsAnyCode(digest, generated.Codes) || prefix == "" {
		t.Fatalf("plaintext persistence check failed: digest=%q prefix=%q", digest, prefix)
	}
	if _, err := repository.RedeemCode(ctx, principal, generated.Codes[0], now.Add(30*time.Second)); !errors.Is(err, ErrAgentNotTopAgent) {
		t.Fatalf("ordinary agent platform redeem error = %v, want ErrAgentNotTopAgent", err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_organizations
		SET is_top_agent=TRUE, updated_at=$2
		WHERE id=$1`, principal.OrganizationID, now.Add(45*time.Second)); err != nil {
		t.Fatal(err)
	}
	result, err := repository.RedeemCode(ctx, principal, generated.Codes[0], now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if result.AmountFen != 555 || result.FaceFen != 555 || result.RateAdjusted || result.BalanceFen != 555 || result.AvailableFen != 555 {
		t.Fatalf("unexpected redeem result: %#v", result)
	}
	if _, err := repository.RedeemCode(ctx, principal, generated.Codes[0], now.Add(2*time.Minute)); !errors.Is(err, ErrRedeemCodeUsed) {
		t.Fatalf("second redeem error = %v, want used", err)
	}
	var ledgerKind, ledgerReason string
	var ledgerAmount int64
	if err := database.pool.QueryRow(ctx, `SELECT kind, reason, amount_fen FROM customer_wallet_ledger WHERE redeem_code_id IS NOT NULL`).Scan(&ledgerKind, &ledgerReason, &ledgerAmount); err != nil {
		t.Fatal(err)
	}
	if ledgerKind != "redeem" || ledgerReason != walletLedgerReasonCDKRedeem || ledgerAmount != 555 {
		t.Fatalf("unexpected redeem ledger: %s %s %d", ledgerKind, ledgerReason, ledgerAmount)
	}
	batches, err := repository.ListRedeemCodeBatches(ctx, admin, now.Add(2*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 1 || batches[0].RedeemedCount != 1 || batches[0].AvailableCount != 2 {
		t.Fatalf("unexpected batch stats: %#v", batches)
	}

	concurrent, err := repository.CreateRedeemCodes(ctx, admin, AdminRedeemCodeInput{AmountFen: 777, Quantity: 1, Label: "concurrency"}, now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	var succeeded atomic.Int32
	var failed atomic.Int32
	var wait sync.WaitGroup
	for index := 0; index < 16; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, redeemErr := repository.RedeemCode(context.Background(), principal, concurrent.Codes[0], now.Add(4*time.Minute))
			if redeemErr == nil {
				succeeded.Add(1)
				return
			}
			if errors.Is(redeemErr, ErrRedeemCodeUsed) {
				failed.Add(1)
				return
			}
			t.Errorf("unexpected concurrent redeem error: %v", redeemErr)
		}()
	}
	wait.Wait()
	if succeeded.Load() != 1 || failed.Load() != 15 {
		t.Fatalf("concurrent results success=%d used=%d", succeeded.Load(), failed.Load())
	}
	var balance int64
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id = $1`, principal.OrganizationID).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if balance != 1332 {
		t.Fatalf("wallet balance = %d, want 1332", balance)
	}

	expires := now.Add(5 * time.Minute)
	expired, err := repository.CreateRedeemCodes(ctx, admin, AdminRedeemCodeInput{AmountFen: 99, Quantity: 1, ExpiresAt: &expires}, now.Add(4*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.RedeemCode(ctx, principal, expired.Codes[0], expires); !errors.Is(err, ErrRedeemCodeExpired) {
		t.Fatalf("expired redeem error = %v, want expired", err)
	}
}

func stringsContainsAnyCode(value string, codes []string) bool {
	for _, code := range codes {
		if value == code {
			return true
		}
	}
	return false
}
