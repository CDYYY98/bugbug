package main

import (
	"testing"
)

func TestParseCustomerLedgerListQuery(t *testing.T) {
	ok, err := parseCustomerLedgerListQuery(httptestRequest("/api/customer/ledger"))
	if err != nil {
		t.Fatal(err)
	}
	if ok.Page != 1 || ok.PageSize != 20 || ok.Tab != "all" || ok.Reason != "" {
		t.Fatalf("defaults = %+v", ok)
	}

	paged, err := parseCustomerLedgerListQuery(httptestRequest("/api/customer/ledger?page=3&page_size=50&tab=topup&reason=cdk_redeem"))
	if err != nil {
		t.Fatal(err)
	}
	if paged.Page != 3 || paged.PageSize != 50 || paged.Tab != "topup" || paged.Reason != "cdk_redeem" {
		t.Fatalf("paged = %+v", paged)
	}

	for _, raw := range []string{
		"/api/customer/ledger?page=0",
		"/api/customer/ledger?page_size=15",
		"/api/customer/ledger?page_size=1000",
		"/api/customer/ledger?tab=income",
		"/api/customer/ledger?tab=order&reason=cdk_redeem",
		"/api/customer/ledger?reason=not_a_reason",
	} {
		if _, err := parseCustomerLedgerListQuery(httptestRequest(raw)); err != ErrWalletLedgerQueryInvalid {
			t.Fatalf("%s want invalid, got %v", raw, err)
		}
	}
}

func TestWalletLedgerReasonLabelsAndTabs(t *testing.T) {
	if walletLedgerReasonLabel(walletLedgerReasonParentTopup) != "上级加款" {
		t.Fatalf("parent_topup label=%q", walletLedgerReasonLabel(walletLedgerReasonParentTopup))
	}
	if walletLedgerReasonLabel("missing") != "历史未知" {
		t.Fatalf("unknown label=%q", walletLedgerReasonLabel("missing"))
	}
	if !reasonAllowedForWalletLedgerTab("all", walletLedgerReasonLegacyUnknown) {
		t.Fatal("all tab should accept legacy_unknown")
	}
	if reasonAllowedForWalletLedgerTab("topup", walletLedgerReasonOrderHold) {
		t.Fatal("topup tab should reject order_hold")
	}
	options := walletLedgerTabReasonOptions("agent")
	if len(options) != 6 {
		t.Fatalf("agent options=%d want 6", len(options))
	}
}

func TestInsertWalletLedgerRejectsLegacyUnknown(t *testing.T) {
	err := insertWalletLedger(nil, nil, walletLedgerWrite{
		WalletID: "w", Kind: "redeem", Reason: walletLedgerReasonLegacyUnknown, AmountFen: 1,
	})
	if err == nil {
		t.Fatal("expected invalid reason")
	}
}
