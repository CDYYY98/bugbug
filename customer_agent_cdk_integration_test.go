package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
	result, err := repo.RedeemCode(ctx, top, gen.Codes[0], now)
	if err != nil {
		t.Fatalf("R-CDK-02 top redeem: %v", err)
	}
	if result.AmountFen != 1000 || result.FaceFen != 1000 || result.RateAdjusted {
		t.Fatalf("platform redeem result=%+v want amount=1000 face=1000 rate_adjusted=false", result)
	}
}

func TestAgent_R_CDK_08_highRateCodeConvertsDownward(t *testing.T) {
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
	result, err := repo.RedeemCode(ctx, recipient, generation.Codes[0], now.Add(time.Second))
	if err != nil {
		t.Fatalf("R-CDK-08 redeem: %v", err)
	}
	if result.AmountFen != 857 || result.FaceFen != 1000 || !result.RateAdjusted {
		t.Fatalf("redeem result=%+v want amount=857 face=1000 rate_adjusted", result)
	}
	var posted int64
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, recipient.OrganizationID).Scan(&posted); err != nil {
		t.Fatal(err)
	}
	if posted != 857 {
		t.Fatalf("recipient posted=%d want 857", posted)
	}
	var ledgerKind, ledgerReason string
	var ledgerAmount int64
	var ledgerNote string
	var counterparty *int64
	if err := database.pool.QueryRow(ctx, `
		SELECT kind, reason, amount_fen, note, counterparty_uid
		FROM customer_wallet_ledger
		WHERE wallet_id=(SELECT id FROM customer_wallets WHERE organization_id=$1)
		ORDER BY created_at DESC
		LIMIT 1`, recipient.OrganizationID).Scan(&ledgerKind, &ledgerReason, &ledgerAmount, &ledgerNote, &counterparty); err != nil {
		t.Fatal(err)
	}
	if ledgerKind != "redeem" || ledgerReason != walletLedgerReasonCDKRedeem || ledgerAmount != 857 {
		t.Fatalf("ledger kind=%s reason=%s amount=%d want redeem/cdk_redeem/857", ledgerKind, ledgerReason, ledgerAmount)
	}
	if counterparty == nil || *counterparty != issuer.Uid {
		t.Fatalf("counterparty=%v want issuer %d", counterparty, issuer.Uid)
	}
	if !strings.Contains(ledgerNote, "face=1000") || !strings.Contains(ledgerNote, "credit=857") {
		t.Fatalf("ledger note=%q want face/credit", ledgerNote)
	}
	var state string
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM customer_redeem_codes
		WHERE code_sha256=$1`, customerTokenDigest(generation.Codes[0])).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "redeemed" {
		t.Fatalf("code state=%s want redeemed", state)
	}
}

func TestAgent_R_CDK_sameRateCreditsFace(t *testing.T) {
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
	top := mustCreateAgentOrg(t, repo, "cdk-same-top", 1.0, true, "", 0, now)
	peer := mustCreateAgentOrg(t, repo, "cdk-same-peer", 1.2, false, top.OrganizationID, 0, now)
	issuer := mustCreateAgentOrg(t, repo, "cdk-same-issuer", 1.2, false, top.OrganizationID, 1000, now)
	generation, err := repo.MintAgentRedeemCodes(ctx, issuer, AdminRedeemCodeInput{
		AmountFen: 1000, Quantity: 1, Label: "same-rate",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	result, err := repo.RedeemCode(ctx, peer, generation.Codes[0], now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.AmountFen != 1000 || result.FaceFen != 1000 || result.RateAdjusted {
		t.Fatalf("same-rate result=%+v want amount=1000 face=1000 rate_adjusted=false", result)
	}
	var posted int64
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, peer.OrganizationID).Scan(&posted); err != nil {
		t.Fatal(err)
	}
	if posted != 1000 {
		t.Fatalf("peer posted=%d want 1000", posted)
	}
	var ledgerKind string
	var ledgerAmount int64
	var ledgerNote string
	if err := database.pool.QueryRow(ctx, `
		SELECT kind, amount_fen, note
		FROM customer_wallet_ledger
		WHERE wallet_id=(SELECT id FROM customer_wallets WHERE organization_id=$1)
		ORDER BY created_at DESC
		LIMIT 1`, peer.OrganizationID).Scan(&ledgerKind, &ledgerAmount, &ledgerNote); err != nil {
		t.Fatal(err)
	}
	if ledgerKind != "redeem" || ledgerAmount != 1000 {
		t.Fatalf("same-rate ledger kind=%s amount=%d want redeem/1000", ledgerKind, ledgerAmount)
	}
	if strings.Contains(ledgerNote, "face=") || strings.Contains(ledgerNote, "credit=") {
		t.Fatalf("same-rate ledger note=%q must not include face/credit", ledgerNote)
	}
}

func TestAgent_R_CDK_convertedCreditTooSmallKeepsUnused(t *testing.T) {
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
	top := mustCreateAgentOrg(t, repo, "cdk-tiny-top", 1.0, true, "", 0, now)
	issuer := mustCreateAgentOrg(t, repo, "cdk-tiny-issuer", 3.0, false, top.OrganizationID, 1, now)
	generation, err := repo.MintAgentRedeemCodes(ctx, issuer, AdminRedeemCodeInput{
		AmountFen: 1, Quantity: 1, Label: "tiny",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RedeemCode(ctx, top, generation.Codes[0], now.Add(time.Second)); err != ErrAgentCDKCreditTooSmall {
		t.Fatalf("redeem error=%v want %v", err, ErrAgentCDKCreditTooSmall)
	}
	var state string
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM customer_redeem_codes
		WHERE code_sha256=$1`, customerTokenDigest(generation.Codes[0])).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "unused" {
		t.Fatalf("code state=%s want unused", state)
	}
	var posted int64
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, top.OrganizationID).Scan(&posted); err != nil {
		t.Fatal(err)
	}
	if posted != 0 {
		t.Fatalf("top posted=%d want 0", posted)
	}
	var ledgerCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM customer_wallet_ledger
		WHERE wallet_id=(SELECT id FROM customer_wallets WHERE organization_id=$1)`, top.OrganizationID).Scan(&ledgerCount); err != nil {
		t.Fatal(err)
	}
	if ledgerCount != 0 {
		t.Fatalf("too-small redeem wrote %d ledger rows", ledgerCount)
	}
}

func TestAgent_R_CDK_upwardConvertCredits1143(t *testing.T) {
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
	top := mustCreateAgentOrg(t, repo, "cdk-up-top", 1.0, true, "", 0, now)
	issuer := mustCreateAgentOrg(t, repo, "cdk-up-issuer", 1.4, false, top.OrganizationID, 1000, now)
	recipient := mustCreateAgentOrg(t, repo, "cdk-up-recipient", 1.6, false, top.OrganizationID, 0, now)
	generation, err := repo.MintAgentRedeemCodes(ctx, issuer, AdminRedeemCodeInput{
		AmountFen: 1000, Quantity: 1, Label: "upward",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	result, err := repo.RedeemCode(ctx, recipient, generation.Codes[0], now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.AmountFen != 1143 || result.FaceFen != 1000 || !result.RateAdjusted {
		t.Fatalf("upward result=%+v want amount=1143 face=1000 rate_adjusted", result)
	}
	var posted, ledgerAmount int64
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, recipient.OrganizationID).Scan(&posted); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT amount_fen FROM customer_wallet_ledger
		WHERE wallet_id=(SELECT id FROM customer_wallets WHERE organization_id=$1)
		  AND kind='redeem'`, recipient.OrganizationID).Scan(&ledgerAmount); err != nil {
		t.Fatal(err)
	}
	if posted != 1143 || ledgerAmount != 1143 {
		t.Fatalf("upward posted=%d ledger=%d want 1143/1143", posted, ledgerAmount)
	}
}

func TestAgent_R_CDK_usesSnapshotNotLiveIssuerRate(t *testing.T) {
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
	top := mustCreateAgentOrg(t, repo, "cdk-snap-top", 1.0, true, "", 0, now)
	recipient := mustCreateAgentOrg(t, repo, "cdk-snap-recipient", 1.2, false, top.OrganizationID, 0, now)
	issuer := mustCreateAgentOrg(t, repo, "cdk-snap-issuer", 1.4, false, recipient.OrganizationID, 1000, now)
	generation, err := repo.MintAgentRedeemCodes(ctx, issuer, AdminRedeemCodeInput{
		AmountFen: 1000, Quantity: 1, Label: "snapshot-lock",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_organizations SET rate=1.6, updated_at=$2 WHERE id=$1`,
		issuer.OrganizationID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	result, err := repo.RedeemCode(ctx, recipient, generation.Codes[0], now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result.AmountFen != 857 {
		t.Fatalf("snapshot redeem amount=%d want 857 (live 1.6 would be 750)", result.AmountFen)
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

func TestAgentCDKBatchesPagination(t *testing.T) {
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
	top := mustCreateAgentOrg(t, repo, "cdk-page-top", 1.0, true, "", 0, now)
	issuer := mustCreateAgentOrg(t, repo, "cdk-page-issuer", 1.2, false, top.OrganizationID, 100000, now)
	for i := 0; i < 3; i++ {
		if _, err := repo.MintAgentRedeemCodes(ctx, issuer, AdminRedeemCodeInput{
			AmountFen: 100, Quantity: 1, Label: "page-batch",
		}, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.ListAgentCDKBatches(ctx, issuer, AgentCDKBatchListQuery{Page: 1, PageSize: 1000}, now); err != ErrAgentListQueryInvalid {
		t.Fatalf("illegal page_size want invalid, got %v", err)
	}
	page1, err := repo.ListAgentCDKBatches(ctx, issuer, AgentCDKBatchListQuery{Page: 1, PageSize: 2}, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if page1.Total != 3 || page1.Page != 1 || page1.PageSize != 2 || page1.LastPage != 2 || len(page1.Batches) != 2 {
		t.Fatalf("page1=%+v", page1)
	}
	page2, err := repo.ListAgentCDKBatches(ctx, issuer, AgentCDKBatchListQuery{Page: 2, PageSize: 2}, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if page2.Total != 3 || len(page2.Batches) != 1 {
		t.Fatalf("page2=%+v", page2)
	}
	seen := map[string]bool{}
	for _, batch := range append(append([]AdminRedeemCodeBatch{}, page1.Batches...), page2.Batches...) {
		if seen[batch.PublicID] {
			t.Fatalf("duplicate batch %s", batch.PublicID)
		}
		seen[batch.PublicID] = true
		if batch.Quantity != 1 || batch.AvailableCount != 1 {
			t.Fatalf("batch counts=%+v", batch)
		}
	}
	token, err := repo.CreateSession(ctx, issuer, now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/customer/agent/cdk/batches?page=1&page_size=2", nil)
	request.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	response := httptest.NewRecorder()
	(&Server{customers: repo}).customerAgentCDKBatches(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body CustomerAgentCDKBatchesResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Total != 3 || body.PageSize != 2 || len(body.Batches) != 2 {
		t.Fatalf("http list=%+v", body)
	}
	bad := httptest.NewRequest(http.MethodGet, "/api/customer/agent/cdk/batches?page_size=1000", nil)
	bad.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	badRec := httptest.NewRecorder()
	(&Server{customers: repo}).customerAgentCDKBatches(badRec, bad)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("illegal page_size status=%d body=%s", badRec.Code, badRec.Body.String())
	}
}
