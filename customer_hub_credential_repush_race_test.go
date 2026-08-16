package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Concurrent / race matrix for Hub credential repush.
// Requires CODEXFLOW_TEST_DATABASE_URL (same as other customer integration tests).
func TestCredentialRepushRaceMatrix(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Run("reclaim_expired_applying", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "reclaim")
		defer fx.cleanup()
		now := fx.now
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(7*time.Second))
		enqueued, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(8*time.Second))
		if err != nil || enqueued != 1 {
			t.Fatalf("enqueue = %d err=%v", enqueued, err)
		}
		// Simulate a crashed worker: applying with expired lease.
		if _, err := fx.database.pool.Exec(fx.ctx, `
			UPDATE customer_hub_credential_repush
			SET state='applying', attempt_count=1, lease_until=$1, updated_at=$1
			WHERE fingerprint=$2`, now.Add(9*time.Second).Add(-2*time.Minute), strings.ToLower(fx.fp2)); err != nil {
			t.Fatal(err)
		}
		processed, err := fx.repository.ProcessCredentialRepushRound(fx.ctx, now.Add(10*time.Second), fx.hubServer.Client())
		if err != nil || processed < 1 {
			t.Fatalf("reclaim process=%d err=%v", processed, err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "succeeded")
		assertWarrantyFingerprint(t, fx.ctx, fx.database, fx.fp2)
		if applies, _ := fx.hub.snapshot(); applies != 1 {
			t.Fatalf("applies=%d want 1 after reclaim", applies)
		}
	})

	t.Run("supersede_older_queued_fingerprint", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "supersede")
		defer fx.cleanup()
		now := fx.now
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(7*time.Second))
		if _, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access3, fx.refresh3, fx.id3, fx.fp3, now.Add(9*time.Second))
		enqueued, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp3},
		}, "", now.Add(10*time.Second))
		if err != nil || enqueued != 1 {
			t.Fatalf("enqueue fp3 = %d err=%v", enqueued, err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "skipped")
		processed, err := fx.repository.ProcessCredentialRepushRound(fx.ctx, now.Add(11*time.Second), fx.hubServer.Client())
		if err != nil || processed < 1 {
			t.Fatalf("process fp3=%d err=%v", processed, err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp3, "succeeded")
		assertWarrantyFingerprint(t, fx.ctx, fx.database, fx.fp3)
		if applies, _ := fx.hub.snapshot(); applies != 1 {
			t.Fatalf("applies=%d want 1 (fp2 superseded before apply)", applies)
		}
	})

	t.Run("stale_in_flight_skipped_by_freshness_cas", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "stale-cas")
		defer fx.cleanup()
		now := fx.now
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(7*time.Second))
		if _, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		jobs, err := fx.repository.claimCredentialRepushJobs(fx.ctx, now.Add(9*time.Second), 10)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim fp2 jobs=%d err=%v", len(jobs), err)
		}
		// Newer credential wins while fp2 is applying.
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access3, fx.refresh3, fx.id3, fx.fp3, now.Add(10*time.Second))
		fx.repository.applyCredentialRepushJob(fx.ctx, mustRepushAdapter(t, jobs[0], fx.hubServer.Client()), jobs[0], fx.hub.accountID, now.Add(11*time.Second))
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "skipped")
		assertWarrantyFingerprint(t, fx.ctx, fx.database, fx.fp1) // unchanged from initial push
		if applies, _ := fx.hub.snapshot(); applies != 0 {
			t.Fatalf("stale apply must not hit Hub, applies=%d", applies)
		}
	})

	t.Run("concurrent_claim_single_winner", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "claim-race")
		defer fx.cleanup()
		now := fx.now
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(7*time.Second))
		if _, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		var (
			wait    sync.WaitGroup
			claimed atomic.Int64
			errs    = make(chan error, 8)
		)
		for range 8 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				jobs, err := fx.repository.claimCredentialRepushJobs(fx.ctx, now.Add(9*time.Second), 10)
				if err != nil {
					errs <- err
					return
				}
				claimed.Add(int64(len(jobs)))
			}()
		}
		wait.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if got := claimed.Load(); got != 1 {
			t.Fatalf("concurrent claim total=%d want 1", got)
		}
	})

	t.Run("concurrent_process_rounds_single_apply", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "process-race")
		defer fx.cleanup()
		now := fx.now
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(7*time.Second))
		if _, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		var wait sync.WaitGroup
		errs := make(chan error, 4)
		for range 4 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				_, err := fx.repository.ProcessCredentialRepushRound(fx.ctx, now.Add(9*time.Second), fx.hubServer.Client())
				if err != nil {
					errs <- err
				}
			}()
		}
		wait.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "succeeded")
		assertWarrantyFingerprint(t, fx.ctx, fx.database, fx.fp2)
		if applies, _ := fx.hub.snapshot(); applies != 1 {
			t.Fatalf("concurrent process applies=%d want 1", applies)
		}
	})

	t.Run("auto_repush_gate_off", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "gate-off")
		defer fx.cleanup()
		now := fx.now
		settings, err := fx.repository.AutoReplenishSettings(fx.ctx, fx.principal, now.Add(7*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		settings.AutoRepushOnCredentialUpdate = false
		if _, err := fx.repository.SaveAutoReplenishSettings(fx.ctx, fx.principal, settings, now.Add(7*time.Second)); err != nil {
			t.Fatal(err)
		}
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(8*time.Second))
		enqueued, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(9*time.Second))
		if err != nil || enqueued != 1 {
			t.Fatalf("gate off enqueue=%d err=%v", enqueued, err)
		}
		if _, err := fx.repository.ProcessCredentialRepushRound(fx.ctx, now.Add(10*time.Second), fx.hubServer.Client()); err != nil {
			t.Fatal(err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "deferred")
	})

	t.Run("live_push_gate_off_enqueue", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "live-push-off")
		defer fx.cleanup()
		now := fx.now
		if _, err := fx.database.pool.Exec(fx.ctx, `
			UPDATE customer_auto_replenish_settings
			SET auto_push_enabled=FALSE, updated_at=$2, version=version+1
			WHERE organization_id=$1`, fx.principal.OrganizationID, now.Add(7*time.Second)); err != nil {
			t.Fatal(err)
		}
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(8*time.Second))
		enqueued, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(9*time.Second))
		if err != nil || enqueued != 1 {
			t.Fatalf("live push off enqueue=%d err=%v", enqueued, err)
		}
		if _, err := fx.repository.ProcessCredentialRepushRound(fx.ctx, now.Add(10*time.Second), fx.hubServer.Client()); err != nil {
			t.Fatal(err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "deferred")
	})

	t.Run("manual_request_bypasses_auto_repush_gate", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "manual-gate")
		defer fx.cleanup()
		now := fx.now
		settings, err := fx.repository.AutoReplenishSettings(fx.ctx, fx.principal, now.Add(7*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		settings.AutoRepushOnCredentialUpdate = false
		if _, err := fx.repository.SaveAutoReplenishSettings(fx.ctx, fx.principal, settings, now.Add(7*time.Second)); err != nil {
			t.Fatal(err)
		}
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(8*time.Second))
		enqueued, err := fx.repository.enqueueCredentialRepushForUpdatedIdentities(
			fx.ctx, fx.database.pool, []credentialRepushIdentity{{IdentityID: fx.identityID, Fingerprint: fx.fp2}},
			"", now.Add(9*time.Second), true,
		)
		if err != nil || enqueued != 1 {
			t.Fatalf("manual enqueue=%d err=%v", enqueued, err)
		}
		if _, err := fx.repository.processManualCredentialRepushIdentities(
			fx.ctx, now.Add(10*time.Second), fx.hubServer.Client(), []string{fx.identityID},
		); err != nil {
			t.Fatal(err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "succeeded")
	})

	t.Run("accepted_before_expiry_completes_after_expiry", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "accepted-expiry")
		defer fx.cleanup()
		now := fx.now
		acceptedAt := now.Add(8 * time.Second)
		expiresAt := acceptedAt.Add(time.Second)
		const warrantyLeaseToken = "00000000-0000-4000-8000-000000000091"
		var warrantyID string
		if err := fx.database.pool.QueryRow(fx.ctx, `
			UPDATE customer_delivery_warranties
			SET warranty_expires_at=$1, lease_token=$2::uuid, lease_until=$3,
			    updated_at=$4, version=version+1
			RETURNING id::text`,
			expiresAt, warrantyLeaseToken, expiresAt.Add(time.Minute), now.Add(7*time.Second),
		).Scan(&warrantyID); err != nil {
			t.Fatal(err)
		}
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(7*time.Second))
		enqueued, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", acceptedAt)
		if err != nil || enqueued != 1 {
			t.Fatalf("enqueue before expiry=%d err=%v", enqueued, err)
		}
		if expired, err := fx.repository.markDeliveryWarrantiesExpired(
			fx.ctx, []string{warrantyID}, expiresAt.Add(time.Second),
		); err != nil || expired != 1 {
			t.Fatalf("expire warranty=%d err=%v", expired, err)
		}
		if _, err := fx.repository.ProcessCredentialRepushRound(
			fx.ctx, expiresAt.Add(2*time.Second), fx.hubServer.Client(),
		); err != nil {
			t.Fatal(err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "succeeded")
		assertWarrantyFingerprint(t, fx.ctx, fx.database, fx.fp2)
		var state string
		var leaseToken *string
		if err := fx.database.pool.QueryRow(fx.ctx, `
			SELECT state, lease_token::text
			FROM customer_delivery_warranties
			WHERE id=$1::uuid`, warrantyID).Scan(&state, &leaseToken); err != nil {
			t.Fatal(err)
		}
		if state != "expired" || leaseToken != nil {
			t.Fatalf("warranty state=%s lease_token=%v want expired/nil", state, leaseToken)
		}
	})

	t.Run("claim_respects_live_push_disable", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "claim-live-off")
		defer fx.cleanup()
		now := fx.now
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(7*time.Second))
		if _, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.database.pool.Exec(fx.ctx, `
			UPDATE customer_auto_replenish_settings
			SET auto_push_enabled=FALSE, updated_at=$2, version=version+1
			WHERE organization_id=$1`, fx.principal.OrganizationID, now.Add(9*time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.repository.ProcessCredentialRepushRound(fx.ctx, now.Add(10*time.Second), fx.hubServer.Client()); err != nil {
			t.Fatal(err)
		}
		if applies, _ := fx.hub.snapshot(); applies != 0 {
			t.Fatalf("applies=%d want 0 after live push disabled", applies)
		}
		var state, lastError string
		if err := fx.database.pool.QueryRow(fx.ctx, `
			SELECT state, COALESCE(last_error, '') FROM customer_hub_credential_repush WHERE fingerprint=$1`,
			strings.ToLower(fx.fp2)).Scan(&state, &lastError); err != nil {
			t.Fatal(err)
		}
		if state != "deferred" {
			t.Fatalf("state=%s want deferred", state)
		}
		if !strings.Contains(lastError, "gates closed") {
			t.Fatalf("last_error=%q want gates closed", lastError)
		}
	})

	t.Run("dual_verify_skip_locked", func(t *testing.T) {
		fx := newCredentialRepushRaceFixture(t, databaseURL, "verify-race")
		defer fx.cleanup()
		t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "100")
		now := fx.now
		rotateRepushCredential(t, fx.ctx, fx.database, fx.store, fx.identityID, fx.workspaceID, fx.email,
			fx.access2, fx.refresh2, fx.id2, fx.fp2, now.Add(7*time.Second))
		if _, err := fx.repository.EnqueueCredentialRepushForUpdatedIdentities(fx.ctx, []credentialRepushIdentity{
			{IdentityID: fx.identityID, Fingerprint: fx.fp2},
		}, "", now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.repository.ProcessCredentialRepushRound(fx.ctx, now.Add(9*time.Second), fx.hubServer.Client()); err != nil {
			t.Fatal(err)
		}
		assertRepushJobState(t, fx.ctx, fx.database, fx.fp2, "succeeded")
		var verifyState string
		if err := fx.database.pool.QueryRow(fx.ctx, `
			SELECT verify_state FROM customer_hub_credential_repush WHERE fingerprint=$1`,
			strings.ToLower(fx.fp2)).Scan(&verifyState); err != nil {
			t.Fatal(err)
		}
		if verifyState != "pending" && verifyState != "ok" {
			t.Fatalf("verify_state=%s want pending|ok", verifyState)
		}
		if verifyState == "ok" {
			// First round already verified; force pending to exercise dual claim.
			if _, err := fx.database.pool.Exec(fx.ctx, `
				UPDATE customer_hub_credential_repush
				SET verify_state='pending', lease_until=NULL, updated_at=$1
				WHERE fingerprint=$2`, now.Add(10*time.Second), strings.ToLower(fx.fp2)); err != nil {
				t.Fatal(err)
			}
		}
		fx.hub.resetTests()
		var wait sync.WaitGroup
		for range 4 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				_, _ = fx.repository.processCredentialRepushVerifies(fx.ctx, now.Add(11*time.Second), fx.hubServer.Client())
			}()
		}
		wait.Wait()
		if tests := fx.hub.testCount(); tests != 0 {
			t.Fatalf("B-ID-02: verify must not probe TestSub2Account, tests=%d", tests)
		}
		if err := fx.database.pool.QueryRow(fx.ctx, `
			SELECT verify_state FROM customer_hub_credential_repush WHERE fingerprint=$1`,
			strings.ToLower(fx.fp2)).Scan(&verifyState); err != nil {
			t.Fatal(err)
		}
		if verifyState != "ok" {
			t.Fatalf("verify_state=%s want ok", verifyState)
		}
	})
}

type credentialRepushRaceFixture struct {
	t                            *testing.T
	ctx                          context.Context
	database                     *SupplyPostgres
	store                        *Store
	repository                   *CustomerRepository
	principal                    CustomerPrincipal
	hub                          *credentialRepushIntegrationHub
	hubServer                    *httptest.Server
	now                          time.Time
	identityID                   string
	email, workspaceID           string
	access1, access2, access3    string
	refresh1, refresh2, refresh3 string
	id1, id2, id3                string
	fp1, fp2, fp3                string
}

func newCredentialRepushRaceFixture(t *testing.T, databaseURL, suffix string) *credentialRepushRaceFixture {
	t.Helper()
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_VERIFY_PCT", "0")
	t.Setenv("CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY", "16")
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))

	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ApplyMigrations(ctx); err != nil {
		database.Close()
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)

	now := time.Now().UTC().Truncate(time.Microsecond)
	productCode := "repush-race-" + suffix
	email := fmt.Sprintf("repush-%s@example.test", suffix)
	workspaceID := "workspace-repush-" + suffix
	hubAPIKey := "repush-race-" + suffix
	const hubAccountID = int64(77)
	refresh1, refresh2, refresh3 := "r1-"+suffix, "r2-"+suffix, "r3-"+suffix
	id1, id2, id3 := "i1-"+suffix, "i2-"+suffix, "i3-"+suffix
	access1 := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	access2 := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	access3 := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(3 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	fp1 := supplyCredentialFingerprint(access1, refresh1, id1)
	fp2 := supplyCredentialFingerprint(access2, refresh2, id2)
	fp3 := supplyCredentialFingerprint(access3, refresh3, id3)

	hub := &credentialRepushIntegrationHub{
		email: email, workspaceID: workspaceID, apiKey: hubAPIKey, accountID: hubAccountID,
	}
	hubServer := httptest.NewTLSServer(http.HandlerFunc(hub.serveHTTP))
	store := openTestStore(t)
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Repush Race " + suffix,
		Email:            fmt.Sprintf("repush-%s-customer@example.test", suffix),
		DisplayName:      "Race",
		Password:         "integration-test-password-123",
	}, now)
	if err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Race", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "race",
	}, now); err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	seedWarrantySub2Inventory(t, database, store, productCode, workspaceID, email, access1, refresh1, id1, fp1, now)
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "race-"+suffix, now.Add(time.Second))
	if err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	enabled := true
	hubConn, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "race-hub-" + suffix, BaseURL: hubServer.URL,
		APIKey: hubAPIKey, GroupIDs: []int{1}, AccountConcurrency: 4,
		UpdateExisting: &enabled, LivePushEnabled: &enabled,
	}, now.Add(3*time.Second))
	if err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.PushPickupOrderToHub(ctx, principal, order.PublicID, hubConn.PublicID, now.Add(4*time.Second), hubServer.Client()); err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.syncDeliveryWarranties(ctx, now.Add(5*time.Second)); err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, CustomerAutoReplenishSettings{
		Enabled: true, ProductCode: productCode, LowWatermark: 1, TargetWatermark: 5,
		ReplenishLimit: 10, ReplenishOnETA: true, ForecastLeadMinutes: 30,
		ScheduleIntervalMinutes: 50, ScheduleQuantity: 1, PollIntervalSeconds: 60,
		ExecutionMode: "live", HubID: hubConn.PublicID, LivePush: true,
		MaxBudgetFen: 5000, PreferFreshQueue: true, FreshWindowMinutes: 20,
		AutoRepushOnCredentialUpdate: true, CooldownMinutes: 15,
	}, now.Add(6*time.Second)); err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	var identityID string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text FROM supply_identities
		WHERE workspace_external_id=$1 AND canonical_email_normalized=$2`, workspaceID, email).Scan(&identityID); err != nil {
		hubServer.Close()
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	// Initial push may have applied once; reset counters for race assertions.
	hub.mu.Lock()
	hub.applies = 0
	hub.tests = 0
	hub.mu.Unlock()

	return &credentialRepushRaceFixture{
		t: t, ctx: ctx, database: database, store: store, repository: repository,
		principal: principal, hub: hub, hubServer: hubServer, now: now, identityID: identityID,
		email: email, workspaceID: workspaceID,
		access1: access1, access2: access2, access3: access3,
		refresh1: refresh1, refresh2: refresh2, refresh3: refresh3,
		id1: id1, id2: id2, id3: id3, fp1: fp1, fp2: fp2, fp3: fp3,
	}
}

func (fx *credentialRepushRaceFixture) cleanup() {
	resetCustomerTestData(fx.t, fx.database)
	resetSupplyTestData(fx.t, fx.database)
	fx.hubServer.Close()
	fx.store.Close()
	fx.database.Close()
}

func mustRepushAdapter(t *testing.T, job credentialRepushJob, client *http.Client) *CustomerHubHTTPAdapter {
	t.Helper()
	adapter, err := NewCustomerHubHTTPAdapter(job.Config, client)
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func (hub *credentialRepushIntegrationHub) resetTests() {
	hub.mu.Lock()
	hub.tests = 0
	hub.mu.Unlock()
}

func (hub *credentialRepushIntegrationHub) testCount() int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.tests
}
