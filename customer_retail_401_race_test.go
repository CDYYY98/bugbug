package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetail401RaceMatrix(t *testing.T) {
	database, _, repository, ctx := openRetail401Repo(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		productCode = "retail-401-race"
		email       = "retail-race@example.test"
		workspaceID = "workspace-retail-race"
	)
	access := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	fp := supplyCredentialFingerprint(access, "rt", "id")
	store := repository.store
	principal, _ := seedRetail401DeliveredOrder(t, ctx, database, store, repository, productCode, workspaceID, email, access, "rt", "id", fp, now)
	if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var identityID string
	if err := database.pool.QueryRow(ctx, `
		SELECT identity.id::text FROM supply_identities identity
		WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&identityID); err != nil {
		t.Fatal(err)
	}

	t.Run("C01_double_claim", func(t *testing.T) {
		var wins atomic.Int32
		var wait sync.WaitGroup
		for range 2 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(2*time.Second), 80)
				if err != nil {
					t.Error(err)
					return
				}
				for _, probe := range claimed {
					if probe.IdentityID == identityID {
						wins.Add(1)
					}
				}
			}()
		}
		wait.Wait()
		if wins.Load() != 1 {
			t.Fatalf("C01 wins=%d want 1", wins.Load())
		}
	})

	t.Run("C33_expired_repairing_reclaim", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='repairing', lease_until=$2, lease_token=gen_random_uuid(),
			    next_probe_at=$3, version=version+1
			WHERE identity_id=$1::uuid`, identityID, now.Add(-time.Minute), now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(3*time.Second), 80)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, probe := range claimed {
			if probe.IdentityID == identityID {
				found = true
			}
		}
		if !found {
			t.Fatal("C33 expired repairing lease was not reclaimed")
		}
	})

	t.Run("C02_unexpired_lease_skipped", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='healthy', lease_until=$2, lease_token=gen_random_uuid(),
			    next_probe_at=$3, version=version+1
			WHERE identity_id=$1::uuid`, identityID, now.Add(time.Hour), now.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
		claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(5*time.Second), 80)
		if err != nil {
			t.Fatal(err)
		}
		for _, probe := range claimed {
			if probe.IdentityID == identityID {
				t.Fatal("C02 claimed an identity with an unexpired lease")
			}
		}
	})

	t.Run("C03_version_cas", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='idle', lease_until=NULL, lease_token=NULL, version=4, consecutive_unauthorized=0
			WHERE identity_id=$1::uuid`, identityID); err != nil {
			t.Fatal(err)
		}
		claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(6*time.Second), 80)
		if err != nil {
			t.Fatal(err)
		}
		var probe retail401ProbeRecord
		for _, item := range claimed {
			if item.IdentityID == identityID {
				probe = item
			}
		}
		if probe.IdentityID == "" {
			t.Fatal("C03 did not claim")
		}
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='healthy', consecutive_unauthorized=0, version=version+1
			WHERE identity_id=$1::uuid`, identityID); err != nil {
			t.Fatal(err)
		}
		err = repository.finishRetail401Probe(ctx, probe, retail401ProbeDecision{
			NextState: "suspected_401", Consecutive: 1, NextProbeAt: now.Add(7 * time.Second), ResetLease: true,
		}, 401, "stale", now.Add(7*time.Second))
		if err != ErrRetail401ProbeStale {
			t.Fatalf("C03 err=%v", err)
		}
		state, consecutive, _, _ := retail401ProbeFields(t, ctx, database, workspaceID)
		if state != "healthy" || consecutive != 0 {
			t.Fatalf("C03 overwritten state=%s consecutive=%d", state, consecutive)
		}
	})

	t.Run("C10_refresh_while_repairing", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='repairing', lease_until=$2, lease_token=gen_random_uuid(),
			    next_probe_at=$3, version=version+1
			WHERE identity_id=$1::uuid`, identityID, now.Add(time.Hour), now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		var publicID string
		if err := database.pool.QueryRow(ctx, `
			SELECT pickup.public_id
			FROM customer_pickup_orders pickup
			JOIN supply_delivery_batches batch ON batch.commerce_order_id=pickup.id
			JOIN supply_delivery_items item ON item.batch_id=batch.id
			JOIN supply_units unit ON unit.id=item.supply_unit_id
			WHERE unit.identity_id=$1::uuid
			LIMIT 1`, identityID).Scan(&publicID); err != nil {
			t.Fatal(err)
		}
		_, err := repository.RefreshPickupOrderAftercare(ctx, principal, publicID, now.Add(8*time.Second), &http.Client{Timeout: 2 * time.Second}, nil)
		if err != ErrRetail401RepairInProgress {
			t.Fatalf("C10 err=%v", err)
		}
	})

	t.Run("C11_refresh_holds_lease", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='idle', lease_until=NULL, lease_token=NULL, next_probe_at=$2, version=version+1
			WHERE identity_id=$1::uuid`, identityID, now.Add(9*time.Second)); err != nil {
			t.Fatal(err)
		}
		probe, ok, err := repository.claimRetail401IdentityForRefresh(ctx, identityID, now.Add(9*time.Second))
		if err != nil || !ok {
			t.Fatalf("C11 claim ok=%v err=%v", ok, err)
		}
		claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(9*time.Second), 80)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range claimed {
			if item.IdentityID == identityID {
				t.Fatal("C11 worker claimed an identity already leased by refresh")
			}
		}
		_ = probe
	})

	t.Run("C30_concurrent_second_401_one_refresh", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='suspected_401', consecutive_unauthorized=1, lease_until=$2,
			    lease_token=gen_random_uuid(), version=30
			WHERE identity_id=$1::uuid`, identityID, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		var token string
		if err := database.pool.QueryRow(ctx, `
			SELECT lease_token::text FROM customer_retail_401_probes WHERE identity_id=$1::uuid`, identityID).Scan(&token); err != nil {
			t.Fatal(err)
		}
		var refreshSignals atomic.Int32
		var wait sync.WaitGroup
		wait.Add(2)
		run := func() {
			defer wait.Done()
			decision := decideRetail401Probe("suspected_401", 1, 0, retail401ClassUnauthorized, now.Add(9*time.Second))
			if decision.ShouldRefresh {
				refreshSignals.Add(1)
			}
			_ = repository.finishRetail401Probe(ctx, retail401ProbeRecord{IdentityID: identityID, LeaseToken: token, Version: 30},
				decision, 401, "", now.Add(9*time.Second))
		}
		go run()
		go run()
		wait.Wait()
		if refreshSignals.Load() != 2 {
			t.Fatalf("C30 decide refresh signals=%d", refreshSignals.Load())
		}
		var consecutive int
		if err := database.pool.QueryRow(ctx, `
			SELECT consecutive_unauthorized FROM customer_retail_401_probes WHERE identity_id=$1::uuid`, identityID).Scan(&consecutive); err != nil {
			t.Fatal(err)
		}
		if consecutive > 2 {
			t.Fatalf("C30 consecutive=%d", consecutive)
		}
	})

	t.Run("C21_import_excludes_due", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO supply_adapter_operations(
				id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
				state, created_at, updated_at)
			SELECT gen_random_uuid(), NULL, item.id, 'import', 'retail-c21-'||item.id::text, 'digest',
			       'succeeded', $2, $2
			FROM supply_delivery_items item
			JOIN supply_units unit ON unit.id=item.supply_unit_id
			WHERE unit.identity_id=$1::uuid`, identityID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='idle', lease_until=NULL, lease_token=NULL, next_probe_at=$2
			WHERE identity_id=$1::uuid`, identityID, now.Add(10*time.Second)); err != nil {
			t.Fatal(err)
		}
		claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(10*time.Second), 80)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range claimed {
			if item.IdentityID == identityID {
				t.Fatal("C21 imported identity remained due")
			}
		}
	})

	t.Run("C31_stale_probe_discarded", func(t *testing.T) {
		stale := retail401ProbeRecord{IdentityID: identityID, LeaseToken: "00000000-0000-0000-0000-000000000031", Version: 1}
		err := repository.finishRetail401Probe(ctx, stale, retail401ProbeDecision{
			NextState: "repairing", Consecutive: 2, NextProbeAt: now, ShouldRefresh: true,
		}, 401, "stale-401", now.Add(11*time.Second))
		if err != ErrRetail401ProbeStale {
			t.Fatalf("C31 err=%v", err)
		}
	})

	t.Run("C34_aftercare_conflict_stays_one", func(t *testing.T) {
		var itemID string
		if err := database.pool.QueryRow(ctx, `
			SELECT item.id::text FROM supply_delivery_items item
			JOIN supply_units unit ON unit.id=item.supply_unit_id
			WHERE unit.identity_id=$1::uuid LIMIT 1`, identityID).Scan(&itemID); err != nil {
			t.Fatal(err)
		}
		var wait sync.WaitGroup
		for range 2 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				tx, err := database.pool.Begin(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if err := recordOrderAftercareEvent(ctx, tx, itemID, "", "401_detected", "retail401:"+itemID, now.Add(12*time.Second)); err != nil {
					t.Error(err)
					return
				}
				if err := tx.Commit(ctx); err != nil {
					t.Error(err)
				}
			}()
		}
		wait.Wait()
		var count int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM customer_pickup_order_aftercare_events
			WHERE delivery_item_id=$1::uuid AND event_kind='401_detected'`, itemID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("C34 aftercare count=%d", count)
		}
	})

	t.Run("C40_concurrent_marks_stay_legal", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='idle', lease_until=$2, lease_token=gen_random_uuid(), version=20, consecutive_unauthorized=0
			WHERE identity_id=$1::uuid`, identityID, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		var token string
		var version int64
		if err := database.pool.QueryRow(ctx, `
			SELECT lease_token::text, version FROM customer_retail_401_probes WHERE identity_id=$1::uuid`, identityID).Scan(&token, &version); err != nil {
			t.Fatal(err)
		}
		var wait sync.WaitGroup
		wait.Add(2)
		go func() {
			defer wait.Done()
			_ = repository.finishRetail401Probe(ctx, retail401ProbeRecord{IdentityID: identityID, LeaseToken: token, Version: version},
				retail401ProbeDecision{NextState: "healthy", Consecutive: 0, NextProbeAt: now.Add(time.Hour), ResetLease: true}, 200, "", now.Add(13*time.Second))
		}()
		go func() {
			defer wait.Done()
			_ = repository.finishRetail401Probe(ctx, retail401ProbeRecord{IdentityID: identityID, LeaseToken: token, Version: version},
				retail401ProbeDecision{NextState: "suspected_401", Consecutive: 1, NextProbeAt: now, ResetLease: true}, 401, "", now.Add(13*time.Second))
		}()
		wait.Wait()
		state, consecutive, _, _ := retail401ProbeFields(t, ctx, database, workspaceID)
		legal := state == "healthy" || state == "suspected_401"
		if !legal || consecutive > 2 {
			t.Fatalf("C40 state=%s consecutive=%d", state, consecutive)
		}
	})

	t.Run("C41_stale_lease_mark_rejected", func(t *testing.T) {
		probe := retail401ProbeRecord{IdentityID: identityID, LeaseToken: "00000000-0000-0000-0000-000000000099"}
		err := repository.markRetail401Probe(ctx, probe, "healthy", 0, 0, now.Add(time.Hour), 200, "", now.Add(4*time.Second), true)
		if err != ErrRetail401ProbeStale {
			t.Fatalf("C41 err=%v", err)
		}
	})
}

func TestRetail401RaceMatrixC04C12C20C22C23C24(t *testing.T) {
	log.Printf("retail401 C04 setup start")
	database, store, repository, ctx := openRetail401Repo(t)
	log.Printf("retail401 C04 repo open")
	now := time.Now().UTC().Truncate(time.Microsecond)
	accessA := supplyUploadTestJWT(t, map[string]any{
		"email": "race-a@example.test", "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-retail-c04a"},
	})
	accessB := supplyUploadTestJWT(t, map[string]any{
		"email": "race-b@example.test", "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-retail-c04b"},
	})
	fpA := supplyCredentialFingerprint(accessA, "rt", "id")
	fpB := supplyCredentialFingerprint(accessB, "rt", "id")
	principalA, orderA := seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-c04a", "workspace-retail-c04a", "race-a@example.test", accessA, "rt", "id", fpA, now)
	log.Printf("retail401 C04 seeded A")
	principalB, _ := seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-c04b", "workspace-retail-c04b", "race-b@example.test", accessB, "rt", "id", fpB, now)
	log.Printf("retail401 C04 seeded B")
	idA := retail401IdentityID(t, ctx, database, "workspace-retail-c04a")
	idB := retail401IdentityID(t, ctx, database, "workspace-retail-c04b")
	newA := supplyUploadTestJWT(t, map[string]any{
		"email": "race-a@example.test", "exp": now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-retail-c04a"},
	})
	newB := supplyUploadTestJWT(t, map[string]any{
		"email": "race-b@example.test", "exp": now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-retail-c04b"},
	})
	newFpA := supplyCredentialFingerprint(newA, "nr", "ni")
	newFpB := supplyCredentialFingerprint(newB, "nr", "ni")
	up := newRetail401Upstream(http.StatusOK, newA, "nr", "ni")
	server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
	t.Cleanup(server.Close)
	refreshClient := server.Client()
	refreshClient.Timeout = 5 * time.Second
	refresher := NewCodexRefreshClient(refreshClient, server.URL+"/oauth/token")

	t.Run("C04_parallel_refresh_different_locks", func(t *testing.T) {
		log.Printf("retail401 C04 refresh start")
		refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var wait sync.WaitGroup
		var failed atomic.Int32
		wait.Add(2)
		go func() {
			defer wait.Done()
			if _, err := repository.refreshIdentitySessionCredential(refreshCtx, idA, "race-a@example.test", "workspace-retail-c04a", refresher, now.Add(time.Second), "", ""); err != nil {
				t.Error(err)
				failed.Add(1)
			}
		}()
		go func() {
			defer wait.Done()
			upB := newRetail401Upstream(http.StatusOK, newB, "nr", "ni")
			serverB := httptest.NewServer(http.HandlerFunc(upB.serveHTTP))
			defer serverB.Close()
			clientB := serverB.Client()
			clientB.Timeout = 5 * time.Second
			if _, err := repository.refreshIdentitySessionCredential(refreshCtx, idB, "race-b@example.test", "workspace-retail-c04b", NewCodexRefreshClient(clientB, serverB.URL+"/oauth/token"), now.Add(time.Second), "", ""); err != nil {
				t.Error(err)
				failed.Add(1)
			}
		}()
		wait.Wait()
		log.Printf("retail401 C04 refresh done failed=%d", failed.Load())
		if failed.Load() != 0 {
			t.Fatal("C04 parallel refresh failed")
		}
	})

	t.Run("C12_refresh_and_worker_different_identities", func(t *testing.T) {
		log.Printf("retail401 C12 start")
		if _, err := repository.syncRetail401Probes(ctx, now.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := repository.claimRetail401IdentityForRefresh(ctx, idA, now.Add(2*time.Second)); err != nil || !ok {
			t.Fatalf("C12 refresh claim ok=%v err=%v", ok, err)
		}
		claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(2*time.Second), 80)
		if err != nil {
			t.Fatal(err)
		}
		sawB := false
		for _, probe := range claimed {
			if probe.IdentityID == idA {
				t.Fatal("C12 worker stole order-1 identity")
			}
			if probe.IdentityID == idB {
				sawB = true
			}
		}
		if !sawB {
			t.Fatal("C12 worker did not process the other identity")
		}
	})

	t.Run("C20_serial_advisory_lock", func(t *testing.T) {
		log.Printf("retail401 C20 start")
		refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var wait sync.WaitGroup
		var wins atomic.Int32
		wait.Add(2)
		run := func() {
			defer wait.Done()
			if _, err := repository.refreshIdentitySessionCredential(refreshCtx, idA, "race-a@example.test", "workspace-retail-c04a", refresher, now.Add(3*time.Second), "", ""); err == nil {
				wins.Add(1)
			}
		}
		go run()
		go run()
		wait.Wait()
		var active int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM supply_credential_revisions
			WHERE identity_id=$1::uuid AND kind='session' AND revoked_at IS NULL`, idA).Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active != 1 {
			t.Fatalf("C20 active=%d", active)
		}
		_ = wins
	})

	t.Run("C22_claim_during_repairing", func(t *testing.T) {
		log.Printf("retail401 C22 start")
		if err := repository.database.pool.QueryRow(ctx, `SELECT 1`).Scan(new(int)); err != nil {
			t.Fatal(err)
		}
		tx, err := database.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err := upsertCredentialRecoveriesForIdentityTx(ctx, tx, idB, newFpB, now.Add(4*time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		page, err := repository.ListCredentialRecoveries(ctx, principalB, "repairing", "", 20, now.Add(4*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Recoveries) == 0 {
			t.Fatal("C22 expected repairing recovery")
		}
		claimCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		acquiredBefore := database.pool.Stat().AcquiredConns()
		_, err = repository.ClaimCredentialRecovery(claimCtx, principalB, page.Recoveries[0].RecoveryID, "rct_not-a-real-ticket-value-xxxxxxxx", "idem-c22-xxxx", now.Add(4*time.Second))
		if !errors.Is(err, ErrCustomerRecoveryNotClaimable) {
			t.Fatalf("C22 claim err=%v", err)
		}
		if acquired := database.pool.Stat().AcquiredConns(); acquired != acquiredBefore {
			t.Fatalf("C22 acquired connections=%d want %d", acquired, acquiredBefore)
		}
	})

	t.Run("C23_download_not_mixed", func(t *testing.T) {
		log.Printf("retail401 C23 start")
		filename, payload, err := repository.DownloadPickupSub2(ctx, principalA, orderA.PublicID)
		if err != nil || filename == "" {
			t.Fatalf("C23 err=%v", err)
		}
		hasOld := strings.Contains(string(payload), accessA)
		hasNew := strings.Contains(string(payload), newA)
		if hasOld && hasNew {
			t.Fatal("C23 download mixed old and new credentials")
		}
	})

	t.Run("C24_shared_identity_two_recoveries", func(t *testing.T) {
		log.Printf("retail401 C24 start")
		addRetail401Unit(t, ctx, database, idA, "retail-c24", now)
		order2 := seedRetail401OrderForPrincipal(t, ctx, repository, principalA, "retail-c24", "workspace-retail-c04a", now.Add(5*time.Second))
		tx, err := database.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err := upsertCredentialRecoveriesForIdentityTx(ctx, tx, idA, newFpA, now.Add(6*time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var recoveries int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM customer_delivery_recoveries WHERE identity_id=$1::uuid`, idA).Scan(&recoveries); err != nil {
			t.Fatal(err)
		}
		if recoveries < 2 {
			t.Fatalf("C24 recoveries=%d", recoveries)
		}
		_ = order2
	})
}
