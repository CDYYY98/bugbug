package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func recoveryTestAccount(t *testing.T, email, workspaceID, accessToken, refreshToken, idToken string, expiresAt time.Time) json.RawMessage {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"name": email, "type": "codex", "platform": "openai",
		"credentials": map[string]any{
			"email": email, "workspace_id": workspaceID,
			"access_token": accessToken, "refresh_token": refreshToken,
			"id_token": idToken, "expires_at": expiresAt.Unix(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestRenderCustomerRecoverySub2ContainsOneOAuthAccount(t *testing.T) {
	now := time.Date(2026, 8, 14, 10, 30, 0, 0, time.UTC)
	const email = "recovery-one@example.test"
	const workspaceID = "workspace-recovery-one"
	accessToken := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"exp":                         now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	account := recoveryTestAccount(t, email, workspaceID, accessToken, "refresh-new", "id-new", now.Add(time.Hour))
	payload, err := renderCustomerRecoverySub2(account, now)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		t.Fatal(err)
	}
	if len(top) != 3 || top["accounts"] == nil || top["exported_at"] == nil || top["proxies"] == nil {
		t.Fatalf("recovery Sub2 keys=%v, want accounts/exported_at/proxies only", top)
	}
	var document Sub2Document
	if err := json.Unmarshal(payload, &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Accounts) != 1 {
		t.Fatalf("accounts=%d, want exactly one repaired account", len(document.Accounts))
	}
	var rendered struct {
		Type        string `json:"type"`
		Credentials struct {
			RefreshToken string `json:"refresh_token"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(document.Accounts[0], &rendered); err != nil {
		t.Fatal(err)
	}
	if rendered.Type != "oauth" || rendered.Credentials.RefreshToken != "refresh-new" {
		t.Fatalf("rendered account type/refresh=%q/%q", rendered.Type, rendered.Credentials.RefreshToken)
	}
}

func TestCustomerRecoveryNormalization(t *testing.T) {
	for _, state := range []string{"", "repairing", "claimable", "claimed", "manual_review", "expired"} {
		if got, err := normalizeCustomerRecoveryState(state); err != nil || got != state {
			t.Fatalf("state %q normalized to %q err=%v", state, got, err)
		}
	}
	for _, state := range []string{"resolved", "superseded", "refunded"} {
		if _, err := normalizeCustomerRecoveryState(state); !errors.Is(err, ErrCustomerRecoveryState) {
			t.Fatalf("invalid public state %q error=%v", state, err)
		}
	}
	if got := normalizeCustomerRecoveryLimit(0); got != customerRecoveryDefaultLimit {
		t.Fatalf("default limit=%d", got)
	}
	if got := normalizeCustomerRecoveryLimit(500); got != customerRecoveryMaxLimit {
		t.Fatalf("max limit=%d", got)
	}
}

func TestCustomerRecoveryDTOAndErrorContract(t *testing.T) {
	now := time.Date(2026, 8, 14, 10, 30, 0, 0, time.UTC)
	version := int64(2)
	payload, err := json.Marshal(CustomerCredentialRecoveryPage{
		Recoveries: []CustomerCredentialRecovery{{
			RecoveryID: "rec_contract", OrderID: "cus_contract", WorkspaceID: "workspace-contract",
			Product: "team-sub2-1h", ItemOrdinal: 1, DeliveryStatus: "claimable",
			CredentialVersion: &version, DetectedAt: now, ClaimableAt: &now,
			RecoveryExpiresAt: now.Add(time.Hour), ClaimURL: "/api/customer/recoveries/rec_contract/claim",
			ClaimTicket: "rct_contract", ClaimExpiresAt: ptrTime(now.Add(time.Hour)),
		}},
		NextBeforeID: nil,
		Limit:        50,
	})
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]json.RawMessage
	if err := json.Unmarshal(payload, &page); err != nil {
		t.Fatal(err)
	}
	if page["recoveries"] == nil || string(page["next_before_id"]) != "null" || string(page["limit"]) != "50" {
		t.Fatalf("page contract=%s", payload)
	}
	if page["items"] != nil {
		t.Fatalf("legacy items field leaked: %s", payload)
	}
	var recoveries []map[string]json.RawMessage
	if err := json.Unmarshal(page["recoveries"], &recoveries); err != nil || len(recoveries) != 1 {
		t.Fatalf("recoveries=%v err=%v", recoveries, err)
	}
	for _, forbidden := range []string{"email", "state", "repaired_at", "entitlement_expires_at"} {
		if recoveries[0][forbidden] != nil {
			t.Fatalf("public recovery leaked %q: %s", forbidden, payload)
		}
	}
	for _, required := range []string{"delivery_status", "product", "claimable_at", "recovery_expires_at"} {
		if recoveries[0][required] == nil {
			t.Fatalf("public recovery missing %q: %s", required, payload)
		}
	}

	cases := []struct {
		err    error
		status int
		code   string
	}{
		{ErrCustomerRecoveryCursor, http.StatusBadRequest, "recovery_query_invalid"},
		{ErrCustomerRecoveryTicketExpired, http.StatusConflict, "recovery_ticket_invalid"},
		{ErrCustomerRecoveryExpired, http.StatusConflict, "recovery_not_claimable"},
		{ErrCustomerRecoveryIdempotencyConflict, http.StatusConflict, "idempotency_conflict"},
		{ErrCustomerRecoveryUnavailable, http.StatusServiceUnavailable, "recovery_store_unavailable"},
	}
	for _, tc := range cases {
		recorder := httptest.NewRecorder()
		writeCustomerRecoveryError(recorder, tc.err)
		if recorder.Code != tc.status {
			t.Fatalf("error %v status=%d want %d", tc.err, recorder.Code, tc.status)
		}
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body.Code != tc.code {
			t.Fatalf("error %v body=%s code=%q err=%v", tc.err, recorder.Body.String(), body.Code, err)
		}
	}
	recorder := httptest.NewRecorder()
	setCustomerRecoveryResponseHeaders(recorder)
	if recorder.Header().Get("Cache-Control") != "no-store, private" || !strings.Contains(recorder.Header().Get("Vary"), "X-Customer-Token") {
		t.Fatalf("recovery response headers=%v", recorder.Header())
	}
}

func ptrTime(value time.Time) *time.Time { return &value }

func TestCustomerCredentialRecoveryClaimsOnlyTheRepaired401Account(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH", "0")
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
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const productCode = "customer-recovery-one-account"
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Recovery Integration",
		Email:            "recovery-owner@example.test",
		DisplayName:      "Recovery Owner",
		Password:         "recovery-integration-password",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Recovery Sub2", FulfillmentKind: supplyFormatSub2,
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "recovery_integration",
	}, now); err != nil {
		t.Fatal(err)
	}

	type seededAccount struct {
		email, workspace, access, refresh, idToken, fingerprint string
	}
	accounts := make([]seededAccount, 2)
	for index := range accounts {
		account := &accounts[index]
		account.email = fmt.Sprintf("recovery-item-%d@example.test", index+1)
		account.workspace = fmt.Sprintf("workspace-recovery-item-%d", index+1)
		account.refresh = fmt.Sprintf("old-refresh-%d", index+1)
		account.idToken = fmt.Sprintf("old-id-%d", index+1)
		account.access = supplyUploadTestJWT(t, map[string]any{
			"email":                       account.email,
			"exp":                         now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account.workspace},
		})
		account.fingerprint = supplyCredentialFingerprint(account.access, account.refresh, account.idToken)
		seedWarrantySub2Inventory(
			t, database, store, productCode, account.workspace, account.email,
			account.access, account.refresh, account.idToken, account.fingerprint, now,
		)
	}
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 2, "recovery-two-account-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	taken, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if taken.Order.State != "completed" || taken.Order.DeliveredQuantity != 2 {
		t.Fatalf("delivered order=%#v", taken.Order)
	}
	var orderInternalID string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text FROM customer_pickup_orders WHERE public_id=$1`, order.PublicID).Scan(&orderInternalID); err != nil {
		t.Fatal(err)
	}

	target := accounts[0]
	var deliveryItemID, identityID, sourceRevisionID string
	if err := database.pool.QueryRow(ctx, `
		SELECT delivery.id::text,
		       COALESCE(delivery.identity_id_snapshot, unit.identity_id)::text,
		       revision.id::text
		FROM supply_delivery_items delivery
		JOIN supply_delivery_batches batch ON batch.id=delivery.batch_id
		JOIN supply_units unit ON unit.id=delivery.supply_unit_id
		JOIN supply_identities identity ON identity.id=COALESCE(delivery.identity_id_snapshot, unit.identity_id)
		JOIN supply_credential_revisions revision
		  ON revision.identity_id=COALESCE(delivery.identity_id_snapshot, unit.identity_id)
		 AND revision.kind='session' AND revision.revoked_at IS NULL
		WHERE batch.commerce_order_id=$1
		  AND COALESCE(NULLIF(delivery.workspace_id_snapshot,''), identity.workspace_external_id)=$2
		LIMIT 1`, orderInternalID, target.workspace).Scan(&deliveryItemID, &identityID, &sourceRevisionID); err != nil {
		t.Fatal(err)
	}
	_ = sourceRevisionID

	newRefresh := "new-refresh-only-for-401-item"
	newIDToken := "new-id-only-for-401-item"
	newAccess := supplyUploadTestJWT(t, map[string]any{
		"email":                       target.email,
		"exp":                         now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": target.workspace},
	})
	newFingerprint := supplyCredentialFingerprint(newAccess, newRefresh, newIDToken)
	newAccount := recoveryTestAccount(t, target.email, target.workspace, newAccess, newRefresh, newIDToken, now.Add(2*time.Hour))
	repairedAt := now.Add(5 * time.Second)
	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := upsertCredentialRecoveryForDeliveryItemTx(ctx, tx, deliveryItemID, target.fingerprint, repairedAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, target.workspace, target.email, newAccount, repairedAt.Format(time.RFC3339Nano)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_credential_revisions
		SET revoked_at=$2
		WHERE identity_id=$1::uuid AND kind='session' AND revoked_at IS NULL`, identityID, repairedAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	targetRevisionID, err := newSupplyID()
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_credential_revisions(
			id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, created_at)
		VALUES ($1,$2::uuid,'session',$3,$4,$5,$6,$6)`,
		targetRevisionID, identityID, sub2PersonSecretRef(target.workspace, target.email),
		newFingerprint, now.Add(2*time.Hour), repairedAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_identities
		SET current_fingerprint=$2, current_secret_ref=$3,
		    updated_at=$4, version=version+1
		WHERE id=$1::uuid`, identityID, newFingerprint, sub2PersonSecretRef(target.workspace, target.email), repairedAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := attachCredentialRecoveryTargetForDeliveryItemTx(
		ctx, tx, deliveryItemID, target.fingerprint, targetRevisionID, newFingerprint, repairedAt,
	); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := verifyCredentialRecoveryForDeliveryItemTx(ctx, tx, deliveryItemID, newFingerprint, repairedAt.Add(time.Second)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var page CustomerCredentialRecoveryPage
	var firstIssuedTicket string
	for attempt := 0; attempt < customerRecoveryMaxTickets+2; attempt++ {
		page, err = repository.ListCredentialRecoveries(
			ctx, principal, "claimable", "", 50,
			repairedAt.Add(2*time.Second+time.Duration(attempt)*time.Millisecond),
		)
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 0 && len(page.Recoveries) == 1 {
			firstIssuedTicket = page.Recoveries[0].ClaimTicket
		}
	}
	if len(page.Recoveries) != 1 {
		t.Fatalf("claimable recoveries=%d, want only the repaired 401 account", len(page.Recoveries))
	}
	recovery := page.Recoveries[0]
	if recovery.WorkspaceID != target.workspace || recovery.CredentialVersion == nil || *recovery.CredentialVersion != 2 || recovery.ClaimTicket == "" || firstIssuedTicket == "" {
		t.Fatalf("recovery=%#v", recovery)
	}
	var activeTicketCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM customer_delivery_recovery_tickets
		WHERE recovery_id=$1::uuid AND consumed_at IS NULL`, recovery.internalID).Scan(&activeTicketCount); err != nil {
		t.Fatal(err)
	}
	if activeTicketCount != customerRecoveryMaxTickets {
		t.Fatalf("active recovery tickets=%d, want bounded at %d", activeTicketCount, customerRecoveryMaxTickets)
	}
	if _, err := repository.ClaimCredentialRecovery(
		ctx, principal, recovery.RecoveryID, firstIssuedTicket, "pruned-ticket-check",
		repairedAt.Add(2500*time.Millisecond),
	); !errors.Is(err, ErrCustomerRecoveryTicket) {
		t.Fatalf("pruned ticket error=%v, want invalid ticket", err)
	}
	apiCredential, err := repository.CreateAPICredential(ctx, principal, "recovery-integration", repairedAt.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &Server{customers: repository}
	cookieOnly := httptest.NewRequest(http.MethodGet, "/api/customer/recoveries", nil)
	cookieOnly.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: "cookie-must-not-authorize-recovery"})
	cookieOnlyResponse := httptest.NewRecorder()
	httpServer.customerListCredentialRecoveries(cookieOnlyResponse, cookieOnly)
	if cookieOnlyResponse.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only recovery status=%d body=%s", cookieOnlyResponse.Code, cookieOnlyResponse.Body.String())
	}
	missingTicket := httptest.NewRequest(http.MethodPost, "/api/customer/recoveries/"+recovery.RecoveryID+"/claim", nil)
	missingTicket.Header.Set("X-Customer-Token", apiCredential.Token)
	missingTicket.SetPathValue("id", recovery.RecoveryID)
	missingTicketResponse := httptest.NewRecorder()
	httpServer.customerClaimCredentialRecovery(missingTicketResponse, missingTicket)
	if missingTicketResponse.Code != http.StatusBadRequest || !strings.Contains(missingTicketResponse.Body.String(), "recovery_ticket_required") {
		t.Fatalf("missing ticket status=%d body=%s", missingTicketResponse.Code, missingTicketResponse.Body.String())
	}
	missingIdempotency := httptest.NewRequest(http.MethodPost, "/api/customer/recoveries/"+recovery.RecoveryID+"/claim", nil)
	missingIdempotency.Header.Set("X-Customer-Token", apiCredential.Token)
	missingIdempotency.Header.Set("X-Recovery-Ticket", recovery.ClaimTicket)
	missingIdempotency.SetPathValue("id", recovery.RecoveryID)
	missingIdempotencyResponse := httptest.NewRecorder()
	httpServer.customerClaimCredentialRecovery(missingIdempotencyResponse, missingIdempotency)
	if missingIdempotencyResponse.Code != http.StatusBadRequest || !strings.Contains(missingIdempotencyResponse.Body.String(), "idempotency_key_required") {
		t.Fatalf("missing idempotency status=%d body=%s", missingIdempotencyResponse.Code, missingIdempotencyResponse.Body.String())
	}

	// Claim reads the encrypted secret while holding the same account mutation
	// lock as manual/automatic credential writers. It must wait for that lock
	// before locking the recovery row, otherwise the two paths can deadlock.
	lockConnection, err := database.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mutationKey := supplyAccountMutationLockKey(target.workspace, target.email)
	if _, err := lockConnection.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1,0))`, mutationKey); err != nil {
		lockConnection.Release()
		t.Fatal(err)
	}
	lockHeld := true
	connectionReleased := false
	defer func() {
		if !connectionReleased {
			if lockHeld {
				_, _ = lockConnection.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1,0))`, mutationKey)
			}
			lockConnection.Release()
		}
	}()
	claimProbeCtx, cancelClaimProbe := context.WithTimeout(ctx, 10*time.Second)
	defer cancelClaimProbe()
	claimProbeDone := make(chan error, 1)
	go func() {
		_, claimErr := repository.ClaimCredentialRecovery(
			claimProbeCtx, principal, recovery.RecoveryID,
			"rct_invalid_ticket_that_is_long_enough_for_lock_probe",
			"mutation-lock-probe", repairedAt.Add(2500*time.Millisecond),
		)
		claimProbeDone <- claimErr
	}()
	waitingForAdvisory := false
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		if err := database.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE pid<>pg_backend_pid()
				  AND wait_event_type='Lock'
				  AND wait_event='advisory'
				  AND query ILIKE '%pg_advisory_xact_lock%'
			)`).Scan(&waitingForAdvisory); err != nil {
			t.Fatal(err)
		}
		if waitingForAdvisory {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var rowUpdateErr error
	if waitingForAdvisory {
		updateCtx, cancelUpdate := context.WithTimeout(ctx, 2*time.Second)
		_, rowUpdateErr = database.pool.Exec(updateCtx, `
			UPDATE customer_delivery_recoveries
			SET updated_at=updated_at
			WHERE id=$1::uuid`, recovery.internalID)
		cancelUpdate()
	}
	_, unlockErr := lockConnection.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1,0))`, mutationKey)
	lockHeld = false
	lockConnection.Release()
	connectionReleased = true
	claimProbeErr := <-claimProbeDone
	if !waitingForAdvisory {
		t.Fatal("recovery claim did not wait on the account mutation advisory lock")
	}
	if rowUpdateErr != nil {
		t.Fatalf("recovery claim held the row lock while waiting for advisory lock: %v", rowUpdateErr)
	}
	if unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if !errors.Is(claimProbeErr, ErrCustomerRecoveryTicket) {
		t.Fatalf("claim lock probe error=%v, want invalid ticket", claimProbeErr)
	}

	type claimResult struct {
		claim CustomerCredentialRecoveryClaim
		err   error
		key   string
	}
	const workers = 12
	start := make(chan struct{})
	results := make(chan claimResult, workers)
	var wait sync.WaitGroup
	for index := range workers {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			<-start
			key := fmt.Sprintf("recovery-claim-%02d", index)
			claim, err := repository.ClaimCredentialRecovery(
				ctx, principal, recovery.RecoveryID, recovery.ClaimTicket, key,
				repairedAt.Add(3*time.Second),
			)
			results <- claimResult{claim: claim, err: err, key: key}
		}(index)
	}
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	conflicts := 0
	winner := claimResult{}
	for result := range results {
		if result.err == nil {
			successes++
			winner = result
			continue
		}
		if errors.Is(result.err, ErrCustomerRecoveryAlreadyClaimed) {
			conflicts++
			continue
		}
		t.Fatalf("unexpected concurrent claim error: %v", result.err)
	}
	if successes != 1 || conflicts != workers-1 {
		t.Fatalf("concurrent claims successes/conflicts=%d/%d", successes, conflicts)
	}
	var document Sub2Document
	if err := json.Unmarshal(winner.claim.Payload, &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Accounts) != 1 {
		t.Fatalf("claimed accounts=%d, want one", len(document.Accounts))
	}
	claimedRefresh, err := sub2AccountCredentialString(document.Accounts[0], "refresh_token")
	if err != nil || claimedRefresh != newRefresh {
		t.Fatalf("claimed refresh=%q err=%v", claimedRefresh, err)
	}
	if bytes.Contains(winner.claim.Payload, []byte(accounts[1].refresh)) {
		t.Fatal("single-account recovery leaked the healthy order account")
	}
	replayed, err := repository.ClaimCredentialRecovery(
		ctx, principal, recovery.RecoveryID, recovery.ClaimTicket, winner.key,
		repairedAt.Add(4*time.Second),
	)
	if err != nil || !bytes.Equal(replayed.Payload, winner.claim.Payload) {
		t.Fatalf("idempotent replay err=%v equal=%v", err, bytes.Equal(replayed.Payload, winner.claim.Payload))
	}
	var consumedTickets, unconsumedTickets int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE ticket.consumed_at IS NOT NULL),
		       count(*) FILTER (WHERE ticket.consumed_at IS NULL)
		FROM customer_delivery_recovery_tickets ticket
		JOIN customer_delivery_recoveries recovery ON recovery.id=ticket.recovery_id
		WHERE recovery.public_id=$1`, recovery.RecoveryID).Scan(&consumedTickets, &unconsumedTickets); err != nil {
		t.Fatal(err)
	}
	if consumedTickets != 1 || unconsumedTickets != 0 {
		t.Fatalf("claimed recovery tickets consumed/unconsumed=%d/%d, want 1/0", consumedTickets, unconsumedTickets)
	}
	httpClaim := httptest.NewRequest(http.MethodPost, "/api/customer/recoveries/"+recovery.RecoveryID+"/claim", nil)
	httpClaim.Header.Set("X-Customer-Token", apiCredential.Token)
	httpClaim.Header.Set("X-Recovery-Ticket", recovery.ClaimTicket)
	httpClaim.Header.Set("Idempotency-Key", winner.key)
	httpClaim.SetPathValue("id", recovery.RecoveryID)
	httpClaimResponse := httptest.NewRecorder()
	httpServer.customerClaimCredentialRecovery(httpClaimResponse, httpClaim)
	if httpClaimResponse.Code != http.StatusOK ||
		httpClaimResponse.Header().Get("X-Content-SHA256") != winner.claim.ContentSHA256 ||
		!strings.Contains(httpClaimResponse.Header().Get("Content-Disposition"), winner.claim.Filename) ||
		!bytes.Equal(httpClaimResponse.Body.Bytes(), winner.claim.Payload) {
		t.Fatalf("HTTP replay status=%d headers=%v body_equal=%v", httpClaimResponse.Code, httpClaimResponse.Header(), bytes.Equal(httpClaimResponse.Body.Bytes(), winner.claim.Payload))
	}
	if _, err := repository.ClaimCredentialRecovery(
		ctx, principal, recovery.RecoveryID, "rct_wrong_ticket_for_replay", winner.key,
		repairedAt.Add(4*time.Second),
	); !errors.Is(err, ErrCustomerRecoveryTicket) {
		t.Fatalf("replay with a different ticket error=%v", err)
	}
	foreign := principal
	foreign.OrganizationID = "00000000-0000-4000-8000-000000000099"
	if _, err := repository.ClaimCredentialRecovery(
		ctx, foreign, recovery.RecoveryID, recovery.ClaimTicket, "foreign-recovery-claim",
		repairedAt.Add(4*time.Second),
	); !errors.Is(err, ErrCustomerRecoveryNotFound) {
		t.Fatalf("cross-organization claim error=%v", err)
	}

	// A delayed automatic callback for version B must not supersede a newer
	// B->C recovery that another operator already installed.
	thirdRefresh := "third-refresh-after-manual-repair"
	thirdIDToken := "third-id-after-manual-repair"
	thirdAccess := supplyUploadTestJWT(t, map[string]any{
		"email":                       target.email,
		"exp":                         now.Add(3 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": target.workspace},
	})
	thirdFingerprint := supplyCredentialFingerprint(thirdAccess, thirdRefresh, thirdIDToken)
	thirdAccount := recoveryTestAccount(t, target.email, target.workspace, thirdAccess, thirdRefresh, thirdIDToken, now.Add(3*time.Hour))
	thirdAt := repairedAt.Add(6 * time.Second)
	tx, err = database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := upsertCredentialRecoveryForDeliveryItemTx(ctx, tx, deliveryItemID, newFingerprint, thirdAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, target.workspace, target.email, thirdAccount, thirdAt.Format(time.RFC3339Nano)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_credential_revisions SET revoked_at=$2
		WHERE identity_id=$1::uuid AND kind='session' AND revoked_at IS NULL`, identityID, thirdAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	thirdRevisionID, err := newSupplyID()
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_credential_revisions(
			id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, created_at)
		VALUES ($1,$2::uuid,'session',$3,$4,$5,$6,$6)`,
		thirdRevisionID, identityID, sub2PersonSecretRef(target.workspace, target.email),
		thirdFingerprint, now.Add(3*time.Hour), thirdAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_identities
		SET current_fingerprint=$2, current_secret_ref=$3, updated_at=$4, version=version+1
		WHERE id=$1::uuid`, identityID, thirdFingerprint, sub2PersonSecretRef(target.workspace, target.email), thirdAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := attachCredentialRecoveryTargetForDeliveryItemTx(
		ctx, tx, deliveryItemID, newFingerprint, thirdRevisionID, thirdFingerprint, thirdAt,
	); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The original idempotent response is an immutable encrypted artifact. A
	// later credential rotation must not change or invalidate the replay.
	replayedAfterRotation, err := repository.ClaimCredentialRecovery(
		ctx, principal, recovery.RecoveryID, recovery.ClaimTicket, winner.key,
		thirdAt.Add(time.Second),
	)
	if err != nil || !bytes.Equal(replayedAfterRotation.Payload, winner.claim.Payload) || replayedAfterRotation.ContentSHA256 != winner.claim.ContentSHA256 {
		t.Fatalf("replay after credential rotation err=%v equal=%v sha=%s/%s", err, bytes.Equal(replayedAfterRotation.Payload, winner.claim.Payload), replayedAfterRotation.ContentSHA256, winner.claim.ContentSHA256)
	}

	tx, err = database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyCredentialRecoveryForDeliveryItemTx(ctx, tx, deliveryItemID, newFingerprint, thirdAt.Add(time.Second)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var latestState string
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM customer_delivery_recoveries
		WHERE delivery_item_id=$1::uuid ORDER BY credential_version DESC LIMIT 1`, deliveryItemID).Scan(&latestState); err != nil {
		t.Fatal(err)
	}
	if latestState != "repairing" {
		t.Fatalf("stale callback changed newer recovery state=%q, want repairing", latestState)
	}
	tx, err = database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyCredentialRecoveryForDeliveryItemTx(ctx, tx, deliveryItemID, thirdFingerprint, thirdAt.Add(2*time.Second)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM customer_delivery_recoveries
		WHERE delivery_item_id=$1::uuid ORDER BY credential_version DESC LIMIT 1`, deliveryItemID).Scan(&latestState); err != nil {
		t.Fatal(err)
	}
	if latestState != "claimable" {
		t.Fatalf("current callback recovery state=%q, want claimable", latestState)
	}
	thirdPage, err := repository.ListCredentialRecoveries(ctx, principal, "claimable", "", 50, thirdAt.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(thirdPage.Recoveries) != 1 || thirdPage.Recoveries[0].ClaimTicket == "" {
		t.Fatalf("third recovery page=%#v", thirdPage)
	}
	if _, err := repository.ClaimCredentialRecovery(
		ctx, principal, thirdPage.Recoveries[0].RecoveryID, thirdPage.Recoveries[0].ClaimTicket,
		winner.key, thirdAt.Add(4*time.Second),
	); !errors.Is(err, ErrCustomerRecoveryIdempotencyConflict) {
		t.Fatalf("cross-recovery idempotency reuse error=%v", err)
	}

	// If a 401 clears without any credential replacement, healthy polling must
	// resolve the recovery instead of leaving it repairing until expiry.
	var unchangedDeliveryItemID, unchangedIdentityID string
	if err := database.pool.QueryRow(ctx, `
		SELECT delivery.id::text,
		       COALESCE(delivery.identity_id_snapshot, unit.identity_id)::text
		FROM supply_delivery_items delivery
		JOIN supply_delivery_batches batch ON batch.id=delivery.batch_id
		JOIN supply_units unit ON unit.id=delivery.supply_unit_id
		JOIN supply_identities identity ON identity.id=COALESCE(delivery.identity_id_snapshot, unit.identity_id)
		WHERE batch.commerce_order_id=$1::uuid
		  AND COALESCE(NULLIF(delivery.workspace_id_snapshot,''), identity.workspace_external_id)=$2
		LIMIT 1`, orderInternalID, accounts[1].workspace).Scan(&unchangedDeliveryItemID, &unchangedIdentityID); err != nil {
		t.Fatal(err)
	}
	tx, err = database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := upsertCredentialRecoveryForDeliveryItemTx(ctx, tx, unchangedDeliveryItemID, accounts[1].fingerprint, thirdAt); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := attachCredentialRecoveryTargetsForIdentityTx(
		ctx, tx, unchangedIdentityID, accounts[1].fingerprint,
		thirdRevisionID, thirdFingerprint, thirdAt.Add(500*time.Millisecond),
	); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	var wronglyAttachedRevision *string
	if err := tx.QueryRow(ctx, `
		SELECT target_revision_id::text
		FROM customer_delivery_recoveries
		WHERE delivery_item_id=$1::uuid AND state='repairing'`, unchangedDeliveryItemID).Scan(&wronglyAttachedRevision); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if wronglyAttachedRevision != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("cross-identity target revision was attached: %v", *wronglyAttachedRevision)
	}
	if err := resolveCredentialRecoveryIfUnchangedForDeliveryItemTx(ctx, tx, unchangedDeliveryItemID, accounts[1].fingerprint, thirdAt.Add(time.Second)); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM customer_delivery_recoveries
		WHERE delivery_item_id=$1::uuid ORDER BY credential_version DESC LIMIT 1`, unchangedDeliveryItemID).Scan(&latestState); err != nil {
		t.Fatal(err)
	}
	if latestState != "resolved" {
		t.Fatalf("unchanged healthy recovery state=%q, want resolved", latestState)
	}

	var manualReviewID string
	var manualReviewExpiresAt time.Time
	if err := database.pool.QueryRow(ctx, `
		UPDATE customer_delivery_recoveries
		SET state='manual_review', updated_at=$2, version=version+1
		WHERE public_id=$1
		RETURNING id::text, recovery_expires_at`, thirdPage.Recoveries[0].RecoveryID, thirdAt.Add(4*time.Second)).Scan(
		&manualReviewID, &manualReviewExpiresAt,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ListCredentialRecoveries(
		ctx, principal, "expired", "", 50, manualReviewExpiresAt.Add(time.Second),
	); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM customer_delivery_recoveries WHERE id=$1::uuid`, manualReviewID).Scan(&latestState); err != nil {
		t.Fatal(err)
	}
	if latestState != "expired" {
		t.Fatalf("expired manual-review recovery state=%q, want expired", latestState)
	}
}
