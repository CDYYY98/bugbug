package main

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestWalletLedgerReasonWriteAndList(t *testing.T) {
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

	now := time.Now().UTC()
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Ledger List", Email: "ledger-list@example.test", DisplayName: "Ledger", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{Account: principal.Email, AmountFen: 1200, Note: "admin_topup"}, now); err != nil {
		t.Fatal(err)
	}
	listed, err := repository.ListLedger(ctx, principal, CustomerLedgerListQuery{Page: 1, PageSize: 20, Tab: "topup"})
	if err != nil {
		t.Fatal(err)
	}
	if listed.Total != 1 || listed.LastPage != 1 || len(listed.Entries) != 1 {
		t.Fatalf("listed=%+v", listed)
	}
	entry := listed.Entries[0]
	if entry.Kind != "adjustment" || entry.Reason != walletLedgerReasonAdminTopup || entry.ReasonLabel != "后台加款" || entry.AmountFen != 1200 {
		t.Fatalf("entry=%+v", entry)
	}
	if entry.CounterpartyUID != nil {
		t.Fatalf("admin topup should have no counterparty, got %v", entry.CounterpartyUID)
	}
	empty, err := repository.ListLedger(ctx, principal, CustomerLedgerListQuery{Page: 1, PageSize: 20, Tab: "order"})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Total != 0 || len(empty.Entries) != 0 {
		t.Fatalf("order tab should be empty: %+v", empty)
	}
}

func TestWalletLedgerBackfillFromHistoricalNotes(t *testing.T) {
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

	now := time.Now().UTC()
	repository := NewCustomerRepository(database)
	parent := mustCreateAgentOrg(t, repository, "ledger-parent", 1.0, true, "", 0, now)
	child := mustCreateAgentOrg(t, repository, "ledger-child", 1.2, false, parent.OrganizationID, 0, now)

	var parentWallet, childWallet string
	if err := database.pool.QueryRow(ctx, `SELECT id FROM customer_wallets WHERE organization_id=$1`, parent.OrganizationID).Scan(&parentWallet); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT id FROM customer_wallets WHERE organization_id=$1`, child.OrganizationID).Scan(&childWallet); err != nil {
		t.Fatal(err)
	}
	debitID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	creditID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	feeID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	note := "agent_topup uid=0 payer_uid=" + itoa64(parent.Uid) + " child=" + child.OrganizationPublic + " credit=800 cross=false"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at,reason)
		VALUES ($1,$2,'agent_topup_debit',-960,$3,$4,'legacy_unknown'),
		       ($5,$6,'agent_topup_credit',800,$3,$4,'legacy_unknown'),
		       ($7,$2,'agent_open_fee',-100,$8,$4,'legacy_unknown')`,
		debitID, parentWallet, note, now, creditID, childWallet, feeID, "open_child "+child.OrganizationPublic); err != nil {
		t.Fatal(err)
	}
	if err := applyWalletLedgerReasonBackfill(ctx, database); err != nil {
		t.Fatal(err)
	}

	var debitReason string
	var debitUID *int64
	if err := database.pool.QueryRow(ctx, `SELECT reason, counterparty_uid FROM customer_wallet_ledger WHERE id=$1`, debitID).Scan(&debitReason, &debitUID); err != nil {
		t.Fatal(err)
	}
	if debitReason != walletLedgerReasonChildTopup || debitUID == nil || *debitUID != child.Uid {
		t.Fatalf("debit reason=%s uid=%v want child_topup/%d", debitReason, debitUID, child.Uid)
	}
	var creditReason string
	var creditUID *int64
	if err := database.pool.QueryRow(ctx, `SELECT reason, counterparty_uid FROM customer_wallet_ledger WHERE id=$1`, creditID).Scan(&creditReason, &creditUID); err != nil {
		t.Fatal(err)
	}
	if creditReason != walletLedgerReasonParentTopup || creditUID == nil || *creditUID != parent.Uid {
		t.Fatalf("credit reason=%s uid=%v want parent_topup/%d", creditReason, creditUID, parent.Uid)
	}
	var feeReason string
	var feeUID *int64
	if err := database.pool.QueryRow(ctx, `SELECT reason, counterparty_uid FROM customer_wallet_ledger WHERE id=$1`, feeID).Scan(&feeReason, &feeUID); err != nil {
		t.Fatal(err)
	}
	if feeReason != walletLedgerReasonOpenFee || feeUID == nil || *feeUID != child.Uid {
		t.Fatalf("fee reason=%s uid=%v want open_fee/%d", feeReason, feeUID, child.Uid)
	}
}

func applyWalletLedgerReasonBackfill(ctx context.Context, database *SupplyPostgres) error {
	statements := []string{
		`UPDATE customer_wallet_ledger SET reason = 'order_hold' WHERE kind = 'hold'`,
		`UPDATE customer_wallet_ledger SET reason = 'order_capture' WHERE kind = 'capture'`,
		`UPDATE customer_wallet_ledger SET reason = 'order_release' WHERE kind = 'release'`,
		`UPDATE customer_wallet_ledger SET reason = 'cdk_redeem' WHERE kind = 'redeem'`,
		`UPDATE customer_wallet_ledger SET reason = 'admin_topup' WHERE kind = 'adjustment'`,
		`UPDATE customer_wallet_ledger SET reason = 'parent_topup' WHERE kind = 'agent_topup_credit'`,
		`UPDATE customer_wallet_ledger SET reason = 'child_topup' WHERE kind = 'agent_topup_debit'`,
		`UPDATE customer_wallet_ledger SET reason = 'parent_deduct' WHERE kind = 'agent_deduct_debit'`,
		`UPDATE customer_wallet_ledger SET reason = 'child_deduct' WHERE kind = 'agent_deduct_credit'`,
		`UPDATE customer_wallet_ledger SET reason = 'open_fee' WHERE kind = 'agent_open_fee'`,
		`UPDATE customer_wallet_ledger SET reason = 'cdk_mint' WHERE kind = 'agent_cdk_mint'`,
		`UPDATE customer_wallet_ledger SET reason = 'cdk_mint_refund' WHERE kind = 'agent_cdk_mint_refund'`,
		`UPDATE customer_wallet_ledger SET reason = 'rate_burn' WHERE kind = 'agent_rate_revaluation_burn'`,
		`UPDATE customer_wallet_ledger SET counterparty_uid = NULLIF(substring(note FROM 'payer_uid=([0-9]+)')::bigint, 0) WHERE kind = 'agent_topup_credit' AND note LIKE 'agent_topup %' AND substring(note FROM 'payer_uid=([0-9]+)') IS NOT NULL`,
		`UPDATE customer_wallet_ledger ledger SET counterparty_uid = COALESCE(NULLIF(substring(ledger.note FROM 'agent_topup uid=([0-9]+)')::bigint, 0), (SELECT organization.uid FROM customer_organizations organization WHERE organization.public_id = substring(ledger.note FROM 'child=(cus_[A-Za-z0-9_-]+)'))) WHERE ledger.kind = 'agent_topup_debit' AND ledger.note LIKE 'agent_topup %'`,
		`UPDATE customer_wallet_ledger ledger SET counterparty_uid = organization.uid FROM customer_organizations organization WHERE ledger.kind = 'agent_open_fee' AND ledger.note LIKE 'open_child %' AND organization.public_id = substring(ledger.note FROM 'open_child (cus_[A-Za-z0-9_-]+)')`,
	}
	for _, statement := range statements {
		if _, err := database.pool.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func itoa64(value int64) string {
	return strconv.FormatInt(value, 10)
}
