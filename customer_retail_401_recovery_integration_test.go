package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type retail401Upstream struct {
	probeStatus   int32
	probeBody     atomic.Value
	refreshes     atomic.Int32
	probes        atomic.Int32
	refreshStatus int32
	refreshBody   atomic.Value
	onRefresh     atomic.Value
	newAccess     string
	newRefresh    string
	newIDToken    string
}

func newRetail401Upstream(probeStatus int, newAccess, newRefresh, newIDToken string) *retail401Upstream {
	up := &retail401Upstream{probeStatus: int32(probeStatus), newAccess: newAccess, newRefresh: newRefresh, newIDToken: newIDToken}
	up.probeBody.Store([]byte("data: {\"type\":\"response.completed\"}\n\n"))
	return up
}

func (up *retail401Upstream) setProbe(status int, body string) {
	atomic.StoreInt32(&up.probeStatus, int32(status))
	up.probeBody.Store([]byte(body))
}

func (up *retail401Upstream) setRefreshError(status int, body string) {
	atomic.StoreInt32(&up.refreshStatus, int32(status))
	up.refreshBody.Store([]byte(body))
}

func (up *retail401Upstream) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, "/oauth") || strings.Contains(r.URL.Path, "/token") {
		up.refreshes.Add(1)
		if hook, _ := up.onRefresh.Load().(func()); hook != nil {
			hook()
		}
		if status := atomic.LoadInt32(&up.refreshStatus); status != 0 && status != http.StatusOK {
			w.WriteHeader(int(status))
			body, _ := up.refreshBody.Load().([]byte)
			_, _ = w.Write(body)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": up.newAccess, "refresh_token": up.newRefresh, "id_token": up.newIDToken, "expires_in": 3600,
		})
		return
	}
	up.probes.Add(1)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(int(atomic.LoadInt32(&up.probeStatus)))
	body, _ := up.probeBody.Load().([]byte)
	_, _ = w.Write(body)
	_, _ = io.Copy(io.Discard, r.Body)
}

func openRetail401Repo(t *testing.T) (*SupplyPostgres, *Store, *CustomerRepository, context.Context) {
	t.Helper()
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	done := make(chan struct{})
	var stopWatchdog sync.Once
	stop := func() { stopWatchdog.Do(func() { close(done) }) }
	t.Cleanup(stop)
	go func() {
		select {
		case <-done:
		case <-time.After(70 * time.Second):
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			panic("retail 401 test hung: " + t.Name() + "\n" + string(buf[:n]))
		}
	}()
	t.Setenv("CODEXFLOW_RETAIL_401_RECOVERY", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))
	t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", "http://127.0.0.1:1")
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	store := openTestStore(t)
	t.Cleanup(func() { store.Close() })
	return database, store, NewCustomerRepository(database).WithStore(store), ctx
}

func seedRetail401DeliveredOrder(t *testing.T, ctx context.Context, database *SupplyPostgres, store *Store, repository *CustomerRepository, productCode, workspaceID, email, access, refresh, idToken, fingerprint string, now time.Time) (CustomerPrincipal, CustomerPickupOrder) {
	t.Helper()
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Retail 401 " + workspaceID,
		Email:            "retail-" + strings.ReplaceAll(workspaceID, "_", "-") + "@example.test",
		DisplayName:      "Retail 401",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Retail 401 Sub2", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "retail_401_test",
	}, now); err != nil {
		t.Fatal(err)
	}
	seedWarrantySub2Inventory(t, database, store, productCode, workspaceID, email, access, refresh, idToken, fingerprint, now)
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "retail-401-"+workspaceID, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	taken, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if taken.Status != "completed" {
		t.Fatalf("deliver = %#v", taken)
	}
	delivered, err := repository.PickupOrder(ctx, principal, order.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	return principal, delivered
}

func retail401IdentityID(t *testing.T, ctx context.Context, database *SupplyPostgres, workspaceID string) string {
	t.Helper()
	var id string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text FROM supply_identities WHERE workspace_external_id=$1`, workspaceID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func forceRetail401Due(t *testing.T, ctx context.Context, database *SupplyPostgres, workspaceID string, when time.Time) {
	t.Helper()
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_retail_401_probes probe
		SET next_probe_at=$2, lease_until=NULL, lease_token=NULL
		FROM supply_identities identity
		WHERE identity.id=probe.identity_id AND identity.workspace_external_id=$1`, workspaceID, when); err != nil {
		t.Fatal(err)
	}
}

func retail401ProbeFields(t *testing.T, ctx context.Context, database *SupplyPostgres, workspaceID string) (state string, consecutive, repairCount int, updatedAt time.Time) {
	t.Helper()
	if err := database.pool.QueryRow(ctx, `
		SELECT probe.state, probe.consecutive_unauthorized, probe.repair_count, probe.updated_at
		FROM customer_retail_401_probes probe
		JOIN supply_identities identity ON identity.id=probe.identity_id
		WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&state, &consecutive, &repairCount, &updatedAt); err != nil {
		t.Fatal(err)
	}
	return state, consecutive, repairCount, updatedAt
}

func addRetail401Unit(t *testing.T, ctx context.Context, database *SupplyPostgres, identityID, productCode string, now time.Time) {
	t.Helper()
	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		UPDATE supply_units
		SET status='retired', updated_at=$2
		WHERE identity_id=$1::uuid AND status<>'retired'`, identityID, now.UTC()); err != nil {
		t.Fatal(err)
	}
	unitID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_units(id, identity_id, capability_code, status, effective_from, expires_at, created_at, updated_at)
		VALUES ($1,$2,$3,'ready',$4,$5,$4,$4)`, unitID, identityID, productCode, now.UTC(), now.Add(time.Hour).UTC()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func seedRetail401OrderForPrincipal(t *testing.T, ctx context.Context, repository *CustomerRepository, principal CustomerPrincipal, productCode, workspaceID string, now time.Time) CustomerPickupOrder {
	t.Helper()
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Retail 401 Sub2 " + productCode, FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "retail-401-"+productCode, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	taken, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if taken.Status != "completed" {
		t.Fatalf("deliver = %#v", taken)
	}
	delivered, err := repository.PickupOrder(ctx, principal, order.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	return delivered
}

func newRetail401APIServer(repository *CustomerRepository) *Server {
	return &Server{customers: repository, apiLimiter: newCustomerAPILimiter()}
}

func retail401SessionCookie(t *testing.T, ctx context.Context, repository *CustomerRepository, principal CustomerPrincipal, now time.Time) *http.Cookie {
	t.Helper()
	token, err := repository.CreateSession(ctx, principal, now)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: customerSessionCookie, Value: token}
}

func TestRetail401AcceptanceMatrixIntegration(t *testing.T) {
	database, store, repository, ctx := openRetail401Repo(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		productCode = "retail-401-a"
		email       = "retail-401@example.test"
		workspaceID = "workspace-retail-401"
		oldRefresh  = "old-refresh-token"
		newRefresh  = "rotated-refresh-token"
		oldIDToken  = "old-id-token"
		newIDToken  = "new-id-token"
	)
	oldAccess := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	newAccess := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	oldFingerprint := supplyCredentialFingerprint(oldAccess, oldRefresh, oldIDToken)
	newFingerprint := supplyCredentialFingerprint(newAccess, newRefresh, newIDToken)
	principal, order := seedRetail401DeliveredOrder(t, ctx, database, store, repository, productCode, workspaceID, email, oldAccess, oldRefresh, oldIDToken, oldFingerprint, now)

	var artifactBefore string
	if err := database.pool.QueryRow(ctx, `SELECT artifact_json::text FROM customer_pickup_takes WHERE pickup_order_id=$1::uuid`, order.InternalID).Scan(&artifactBefore); err != nil {
		t.Fatal(err)
	}
	var balanceBefore int64
	if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, principal.OrganizationID).Scan(&balanceBefore); err != nil {
		t.Fatal(err)
	}

	up := newRetail401Upstream(http.StatusOK, newAccess, newRefresh, newIDToken)
	server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
	t.Cleanup(server.Close)
	t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
	refresher := NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")

	t.Run("A01_enroll_idle", func(t *testing.T) {
		inserted, err := repository.syncRetail401Probes(ctx, now.Add(3*time.Second))
		if err != nil || inserted < 1 {
			t.Fatalf("sync = %d err=%v", inserted, err)
		}
		var state string
		if err := database.pool.QueryRow(ctx, `
			SELECT probe.state FROM customer_retail_401_probes probe
			JOIN supply_identities identity ON identity.id=probe.identity_id
			WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&state); err != nil || state != "idle" {
			t.Fatalf("A01 state=%s err=%v", state, err)
		}
	})

	t.Run("A10_healthy_no_refresh", func(t *testing.T) {
		processed, err := repository.ProcessRetail401Round(ctx, now.Add(4*time.Second), server.Client(), refresher)
		if err != nil || processed < 1 {
			t.Fatalf("A10 processed=%d err=%v", processed, err)
		}
		if up.refreshes.Load() != 0 {
			t.Fatalf("A10 refresh=%d", up.refreshes.Load())
		}
		var state string
		var consecutive int
		if err := database.pool.QueryRow(ctx, `
			SELECT probe.state, probe.consecutive_unauthorized
			FROM customer_retail_401_probes probe
			JOIN supply_identities identity ON identity.id=probe.identity_id
			WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&state, &consecutive); err != nil {
			t.Fatal(err)
		}
		if state != "healthy" || consecutive != 0 {
			t.Fatalf("A10 state=%s consecutive=%d", state, consecutive)
		}
	})

	t.Run("A11_first_401_no_refresh", func(t *testing.T) {
		up.setProbe(http.StatusUnauthorized, `{"error":"unauthorized"}`)
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes probe
			SET next_probe_at=$2, lease_until=NULL, lease_token=NULL
			FROM supply_identities identity
			WHERE identity.id=probe.identity_id AND identity.workspace_external_id=$1`, workspaceID, now.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(5*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		if up.refreshes.Load() != 0 {
			t.Fatalf("A11 refresh=%d", up.refreshes.Load())
		}
		var state string
		var consecutive int
		if err := database.pool.QueryRow(ctx, `
			SELECT probe.state, probe.consecutive_unauthorized
			FROM customer_retail_401_probes probe
			JOIN supply_identities identity ON identity.id=probe.identity_id
			WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&state, &consecutive); err != nil {
			t.Fatal(err)
		}
		if state != "suspected_401" || consecutive != 1 {
			t.Fatalf("A11 state=%s consecutive=%d", state, consecutive)
		}
	})

	t.Run("A12_A20_A30_A33_second_401_repairs", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes probe
			SET next_probe_at=$2, lease_until=NULL, lease_token=NULL
			FROM supply_identities identity
			WHERE identity.id=probe.identity_id AND identity.workspace_external_id=$1`, workspaceID, now.Add(6*time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(6*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		if up.refreshes.Load() != 1 {
			t.Fatalf("A12 refresh=%d", up.refreshes.Load())
		}
		var recoveryState string
		if err := database.pool.QueryRow(ctx, `
			SELECT state FROM customer_delivery_recoveries
			WHERE pickup_order_id=$1::uuid`, order.InternalID).Scan(&recoveryState); err != nil {
			t.Fatal(err)
		}
		if recoveryState != "claimable" {
			t.Fatalf("A12 recovery=%s", recoveryState)
		}
		var activeFingerprint string
		var activeCount int
		if err := database.pool.QueryRow(ctx, `
			SELECT min(fingerprint), count(*)
			FROM supply_credential_revisions revision
			JOIN supply_identities identity ON identity.id=revision.identity_id
			WHERE identity.workspace_external_id=$1 AND revision.kind='session' AND revision.revoked_at IS NULL`, workspaceID).Scan(&activeFingerprint, &activeCount); err != nil {
			t.Fatal(err)
		}
		if activeCount != 1 || activeFingerprint != newFingerprint {
			t.Fatalf("A20 active=%d fp=%s want %s", activeCount, activeFingerprint, newFingerprint)
		}
		filename, payload, err := repository.DownloadPickupSub2(ctx, principal, order.PublicID)
		if err != nil || filename == "" {
			t.Fatalf("A30 download err=%v", err)
		}
		gotFP := supplyCredentialFingerprint(newAccess, newRefresh, newIDToken)
		if !strings.Contains(string(payload), newAccess) {
			t.Fatal("A30 download missing new access token")
		}
		_ = gotFP
		var artifactAfter string
		if err := database.pool.QueryRow(ctx, `SELECT artifact_json::text FROM customer_pickup_takes WHERE pickup_order_id=$1::uuid`, order.InternalID).Scan(&artifactAfter); err != nil {
			t.Fatal(err)
		}
		if artifactAfter != artifactBefore {
			t.Fatal("A30 artifact_json changed")
		}
		loaded, err := repository.PickupOrder(ctx, principal, order.PublicID)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.AftercareSummary.Detected401 < 1 || loaded.AftercareSummary.Reauthorized < 1 || loaded.AftercareSummary.Repushed != 0 {
			t.Fatalf("A33 aftercare=%#v", loaded.AftercareSummary)
		}
		var imports int
		if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM supply_adapter_operations WHERE operation='import'`).Scan(&imports); err != nil {
			t.Fatal(err)
		}
		if imports != 0 {
			t.Fatalf("A51 imports=%d", imports)
		}
		var balanceAfter int64
		if err := database.pool.QueryRow(ctx, `SELECT posted_balance_fen FROM customer_wallets WHERE organization_id=$1`, principal.OrganizationID).Scan(&balanceAfter); err != nil {
			t.Fatal(err)
		}
		if balanceAfter != balanceBefore {
			t.Fatalf("A53 balance %d -> %d", balanceBefore, balanceAfter)
		}
	})

	t.Run("A08_flag_off_noop", func(t *testing.T) {
		t.Setenv("CODEXFLOW_RETAIL_401_RECOVERY", "0")
		processed, err := repository.ProcessRetail401Round(ctx, now.Add(7*time.Second), server.Client(), refresher)
		if err != nil || processed != 0 {
			t.Fatalf("A08 processed=%d err=%v", processed, err)
		}
		_, err = repository.RefreshPickupOrderAftercare(ctx, principal, order.PublicID, now.Add(7*time.Second), server.Client(), refresher)
		if !errorsIsRetailDisabled(err) {
			t.Fatalf("A40 refresh err=%v", err)
		}
	})
}

func errorsIsRetailDisabled(err error) bool {
	return err != nil && (err == ErrRetail401RecoveryDisabled || strings.Contains(err.Error(), "disabled"))
}

func TestRetail401A02ExcludesSucceededImport(t *testing.T) {
	database, store, repository, ctx := openRetail401Repo(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		productCode = "retail-401-hub"
		email       = "retail-hub@example.test"
		workspaceID = "workspace-retail-hub"
	)
	access := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	fp := supplyCredentialFingerprint(access, "rt", "id")
	_, order := seedRetail401DeliveredOrder(t, ctx, database, store, repository, productCode, workspaceID, email, access, "rt", "id", fp, now)
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_adapter_operations(
			id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
			state, created_at, updated_at)
		SELECT gen_random_uuid(), NULL, item.id, 'import', 'retail-excl-'||item.id::text, 'digest',
		       'succeeded', $2, $2
		FROM supply_delivery_batches batch
		JOIN supply_delivery_items item ON item.batch_id=batch.id
		WHERE batch.commerce_order_id=$1::uuid`, order.InternalID, now); err != nil {
		t.Fatal(err)
	}
	inserted, err := repository.syncRetail401Probes(ctx, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var enrolled int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*) FROM customer_retail_401_probes probe
		JOIN supply_identities identity ON identity.id=probe.identity_id
		WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&enrolled); err != nil {
		t.Fatal(err)
	}
	if enrolled != 0 || inserted != 0 {
		t.Fatalf("A02 enrolled=%d inserted=%d", enrolled, inserted)
	}
}

func TestRetail401A02A50CrossOrderImportBlocksRefresh(t *testing.T) {
	database, store, repository, ctx := openRetail401Repo(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		email       = "retail-cross-import@example.test"
		workspaceID = "workspace-retail-cross-import"
	)
	access := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	fp := supplyCredentialFingerprint(access, "rt", "id")
	principal, orderA := seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-cross-a", workspaceID, email, access, "rt", "id", fp, now)
	if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	identityID := retail401IdentityID(t, ctx, database, workspaceID)
	addRetail401Unit(t, ctx, database, identityID, "retail-cross-b", now)
	orderB := seedRetail401OrderForPrincipal(t, ctx, repository, principal, "retail-cross-b", workspaceID, now.Add(2*time.Second))
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO supply_adapter_operations(
			id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
			state, created_at, updated_at)
		SELECT gen_random_uuid(), NULL, item.id, 'import', 'retail-cross-'||item.id::text, 'digest',
		       'succeeded', $2, $2
		FROM supply_delivery_batches batch
		JOIN supply_delivery_items item ON item.batch_id=batch.id
		WHERE batch.commerce_order_id=$1::uuid`, orderB.InternalID, now); err != nil {
		t.Fatal(err)
	}
	up := newRetail401Upstream(http.StatusUnauthorized, access, "rt", "id")
	server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
	t.Cleanup(server.Close)
	t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
	refresher := NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")
	if _, err := repository.RefreshPickupOrderAftercare(ctx, principal, orderA.PublicID, now.Add(4*time.Second), server.Client(), refresher); err != nil {
		t.Fatal(err)
	}
	if up.probes.Load() != 0 || up.refreshes.Load() != 0 {
		t.Fatalf("A02/A50 cross-order refresh probed=%d refreshed=%d", up.probes.Load(), up.refreshes.Load())
	}
	forceRetail401Due(t, ctx, database, workspaceID, now.Add(5*time.Second))
	claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(5*time.Second), 80)
	if err != nil {
		t.Fatal(err)
	}
	for _, probe := range claimed {
		if probe.IdentityID == identityID {
			t.Fatal("A50 cross-order imported identity was claimed")
		}
	}
}

func TestRetail401A40DisabledRefresh(t *testing.T) {
	t.Setenv("CODEXFLOW_RETAIL_401_RECOVERY", "")
	repository := &CustomerRepository{}
	_, err := repository.RefreshPickupOrderAftercare(context.Background(), CustomerPrincipal{OrganizationID: "x"}, "cus_x", time.Now(), nil, nil)
	if err != ErrRetail401RecoveryDisabled {
		t.Fatalf("A40 err=%v", err)
	}
}

func TestRetail401EnrollmentExclusionsA03A04A05A06A07(t *testing.T) {
	database, store, repository, ctx := openRetail401Repo(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("A03_expired_not_enrolled", func(t *testing.T) {
		const workspaceID = "workspace-retail-a03"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": "a03@example.test", "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		_, _ = seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a03", workspaceID, "a03@example.test", access, "rt", "id", fp, now)
		if _, err := database.pool.Exec(ctx, `
			UPDATE supply_units SET effective_from=$2, expires_at=$3
			WHERE identity_id=(SELECT id FROM supply_identities WHERE workspace_external_id=$1)`,
			workspaceID, now.Add(-2*time.Hour), now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			UPDATE supply_delivery_items item
			SET expires_at_snapshot=$2
			FROM supply_units unit
			WHERE unit.id=item.supply_unit_id
			  AND unit.identity_id=(SELECT id FROM supply_identities WHERE workspace_external_id=$1)`, workspaceID, now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.syncRetail401Probes(ctx, now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		var enrolled int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM customer_retail_401_probes probe
			JOIN supply_identities identity ON identity.id=probe.identity_id
			WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&enrolled); err != nil {
			t.Fatal(err)
		}
		if enrolled != 0 {
			t.Fatalf("A03 enrolled=%d", enrolled)
		}
	})

	t.Run("A04_chatgpt_kill", func(t *testing.T) {
		const workspaceID = "workspace-retail-a04"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": "a04@example.test", "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		_, _ = seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a04", workspaceID, "a04@example.test", access, "rt", "id", fp, now)
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO chatgpt_workspace_kill(workspace_id, first_hub_type, reason, probe_id, killed_at)
			VALUES ($1, 'cpa', 'test', '', $2)`, strings.ToLower(workspaceID), now); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.syncRetail401Probes(ctx, now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		var enrolled int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM customer_retail_401_probes probe
			JOIN supply_identities identity ON identity.id=probe.identity_id
			WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&enrolled); err != nil {
			t.Fatal(err)
		}
		if enrolled != 0 {
			t.Fatalf("A04 enrolled=%d", enrolled)
		}
	})

	t.Run("A05_hub_kill", func(t *testing.T) {
		const workspaceID = "workspace-retail-a05"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": "a05@example.test", "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		principal, _ := seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a05", workspaceID, "a05@example.test", access, "rt", "id", fp, now)
		hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
			HubType: "sub2api", Label: "retail-a05", BaseURL: "https://a05.example.invalid", APIKey: "temporary-admin-api-key",
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO hub_workspace_kill(hub_connection_id, workspace_id, hub_type, workspace_short, state, next_probe_at, created_at, updated_at)
			SELECT id, $2, 'sub2api', '', 'killed', $3, $3, $3
			FROM customer_hub_connections WHERE public_id=$1`, hub.PublicID, strings.ToLower(workspaceID), now); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.syncRetail401Probes(ctx, now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		var enrolled int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM customer_retail_401_probes probe
			JOIN supply_identities identity ON identity.id=probe.identity_id
			WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&enrolled); err != nil {
			t.Fatal(err)
		}
		if enrolled != 0 {
			t.Fatalf("A05 enrolled=%d", enrolled)
		}
	})

	t.Run("A06_not_delivered", func(t *testing.T) {
		const workspaceID = "workspace-retail-a06"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": "a06@example.test", "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		_, order := seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a06", workspaceID, "a06@example.test", access, "rt", "id", fp, now)
		if _, err := database.pool.Exec(ctx, `
			UPDATE supply_delivery_items item SET state='cancelled'
			FROM supply_delivery_batches batch
			WHERE item.batch_id=batch.id AND batch.commerce_order_id=$1::uuid`, order.InternalID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			DELETE FROM customer_retail_401_probes probe
			USING supply_identities identity
			WHERE identity.id=probe.identity_id AND identity.workspace_external_id=$1`, workspaceID); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.syncRetail401Probes(ctx, now.Add(4*time.Second)); err != nil {
			t.Fatal(err)
		}
		var enrolled int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM customer_retail_401_probes probe
			JOIN supply_identities identity ON identity.id=probe.identity_id
			WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&enrolled); err != nil {
			t.Fatal(err)
		}
		if enrolled != 0 {
			t.Fatalf("A06 enrolled=%d", enrolled)
		}
	})

	t.Run("A07_two_orders_one_probe", func(t *testing.T) {
		const (
			workspaceID = "workspace-retail-a07"
			email       = "a07@example.test"
		)
		access := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		principal, order1 := seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a07a", workspaceID, email, access, "rt", "id", fp, now)
		identityID := retail401IdentityID(t, ctx, database, workspaceID)
		addRetail401Unit(t, ctx, database, identityID, "retail-a07b", now)
		order2 := seedRetail401OrderForPrincipal(t, ctx, repository, principal, "retail-a07b", workspaceID, now.Add(3*time.Second))
		if _, err := repository.syncRetail401Probes(ctx, now.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
		var probes int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM customer_retail_401_probes WHERE identity_id=$1::uuid`, identityID).Scan(&probes); err != nil {
			t.Fatal(err)
		}
		if probes != 1 {
			t.Fatalf("A07 probes=%d", probes)
		}
		_ = order1
		_ = order2
	})
}

func TestRetail401RefreshFailuresA13A21A22A23A24A25(t *testing.T) {
	database, store, repository, ctx := openRetail401Repo(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("A13_usage_unauthorized", func(t *testing.T) {
		const workspaceID = "workspace-retail-a13"
		email := "a13@example.test"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		_, _ = seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a13", workspaceID, email, access, "rt", "id", fp, now)
		up := newRetail401Upstream(http.StatusOK, access, "rt", "id")
		up.setProbe(http.StatusUnauthorized, `{"error":"unauthorized"}`)
		server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
		t.Cleanup(server.Close)
		t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
		if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(2*time.Second), server.Client(), NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")); err != nil {
			t.Fatal(err)
		}
		state, consecutive, _, _ := retail401ProbeFields(t, ctx, database, workspaceID)
		if state != "suspected_401" || consecutive != 1 || up.refreshes.Load() != 0 {
			t.Fatalf("A13 state=%s consecutive=%d refresh=%d", state, consecutive, up.refreshes.Load())
		}
	})

	t.Run("A21_invalid_grant", func(t *testing.T) {
		const workspaceID = "workspace-retail-a21"
		email := "a21@example.test"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		_, _ = seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a21", workspaceID, email, access, "rt", "id", fp, now)
		up := newRetail401Upstream(http.StatusUnauthorized, access, "rt", "id")
		up.setRefreshError(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"revoked"}`)
		server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
		t.Cleanup(server.Close)
		t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
		refresher := NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")
		if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(2*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		forceRetail401Due(t, ctx, database, workspaceID, now.Add(3*time.Second))
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(3*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		state, _, _, _ := retail401ProbeFields(t, ctx, database, workspaceID)
		if state != "manual_review" {
			t.Fatalf("A21 state=%s refresh=%d", state, up.refreshes.Load())
		}
		var active int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM supply_credential_revisions revision
			JOIN supply_identities identity ON identity.id=revision.identity_id
			WHERE identity.workspace_external_id=$1 AND revision.kind='session' AND revision.revoked_at IS NULL`, workspaceID).Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active != 1 {
			t.Fatalf("A21 active revisions=%d", active)
		}
	})

	t.Run("A22_missing_refresh_token", func(t *testing.T) {
		const workspaceID = "workspace-retail-a22"
		email := "a22@example.test"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "", "id")
		_, _ = seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a22", workspaceID, email, access, "", "id", fp, now)
		up := newRetail401Upstream(http.StatusUnauthorized, access, "nr", "id")
		server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
		t.Cleanup(server.Close)
		t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
		refresher := NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")
		if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(2*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		forceRetail401Due(t, ctx, database, workspaceID, now.Add(3*time.Second))
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(3*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		state, _, _, _ := retail401ProbeFields(t, ctx, database, workspaceID)
		if state != "manual_review" || up.refreshes.Load() != 0 {
			t.Fatalf("A22 state=%s refresh=%d", state, up.refreshes.Load())
		}
	})

	t.Run("A23_email_mismatch_rolls_back", func(t *testing.T) {
		const workspaceID = "workspace-retail-a23"
		email := "a23@example.test"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		wrong := supplyUploadTestJWT(t, map[string]any{
			"email": "other@example.test", "exp": now.Add(2 * time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		_, _ = seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a23", workspaceID, email, access, "rt", "id", fp, now)
		up := newRetail401Upstream(http.StatusUnauthorized, wrong, "new-rt", "new-id")
		server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
		t.Cleanup(server.Close)
		t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
		refresher := NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")
		if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(2*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		forceRetail401Due(t, ctx, database, workspaceID, now.Add(3*time.Second))
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(3*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		state, _, _, _ := retail401ProbeFields(t, ctx, database, workspaceID)
		if state != "manual_review" {
			t.Fatalf("A23 state=%s", state)
		}
		secrets, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(workspaceID, email)})
		if err != nil || len(secrets) != 1 {
			t.Fatalf("A23 redis err=%v n=%d", err, len(secrets))
		}
		got, err := sub2AccountCredentialString(secrets[0].Account, "access_token")
		if err != nil || got != access {
			t.Fatalf("A23 redis rolled back? got=%q", got)
		}
	})

	t.Run("A24_repair_limit_no_refresh", func(t *testing.T) {
		const workspaceID = "workspace-retail-a24"
		email := "a24@example.test"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		_, _ = seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a24", workspaceID, email, access, "rt", "id", fp, now)
		if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes probe
			SET state='suspected_401', consecutive_unauthorized=1, repair_count=3, next_probe_at=$2
			FROM supply_identities identity
			WHERE identity.id=probe.identity_id AND identity.workspace_external_id=$1`, workspaceID, now.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}
		up := newRetail401Upstream(http.StatusUnauthorized, access, "rt", "id")
		server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
		t.Cleanup(server.Close)
		t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(2*time.Second), server.Client(), NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")); err != nil {
			t.Fatal(err)
		}
		state, _, _, _ := retail401ProbeFields(t, ctx, database, workspaceID)
		if state != "manual_review" || up.refreshes.Load() != 0 {
			t.Fatalf("A24 state=%s refresh=%d", state, up.refreshes.Load())
		}
		var recoveryState string
		if err := database.pool.QueryRow(ctx, `
			SELECT recovery.state
			FROM customer_delivery_recoveries recovery
			JOIN supply_identities identity ON identity.id=recovery.identity_id
			WHERE identity.workspace_external_id=$1
			ORDER BY recovery.detected_at DESC
			LIMIT 1`, workspaceID).Scan(&recoveryState); err != nil {
			t.Fatalf("A24 recovery: %v", err)
		}
		if recoveryState != "manual_review" {
			t.Fatalf("A24 recovery state=%s", recoveryState)
		}
	})

	t.Run("A25_fingerprint_changed_during_refresh", func(t *testing.T) {
		const workspaceID = "workspace-retail-a25"
		email := "a25@example.test"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		newer := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(3 * time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		newFP := supplyCredentialFingerprint(newer, "put-rt", "put-id")
		_, _ = seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a25", workspaceID, email, access, "rt", "id", fp, now)
		up := newRetail401Upstream(http.StatusUnauthorized, newer, "rotated", "rotated-id")
		up.onRefresh.Store(func() {
			if _, err := database.pool.Exec(ctx, `
				UPDATE supply_credential_revisions revision
				SET fingerprint=$2
				FROM supply_identities identity
				WHERE identity.id=revision.identity_id
				  AND identity.workspace_external_id=$1
				  AND revision.kind='session' AND revision.revoked_at IS NULL`, workspaceID, strings.ToLower(newFP)); err != nil {
				t.Error(err)
			}
		})
		server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
		t.Cleanup(server.Close)
		t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
		refresher := NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")
		if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(2*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		forceRetail401Due(t, ctx, database, workspaceID, now.Add(3*time.Second))
		if _, err := repository.ProcessRetail401Round(ctx, now.Add(3*time.Second), server.Client(), refresher); err != nil {
			t.Fatal(err)
		}
		var activeFP string
		if err := database.pool.QueryRow(ctx, `
			SELECT revision.fingerprint
			FROM supply_credential_revisions revision
			JOIN supply_identities identity ON identity.id=revision.identity_id
			WHERE identity.workspace_external_id=$1 AND revision.kind='session' AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC LIMIT 1`, workspaceID).Scan(&activeFP); err != nil {
			t.Fatal(err)
		}
		if activeFP != strings.ToLower(newFP) {
			t.Fatalf("A25 active=%s want put fingerprint %s", activeFP, newFP)
		}
	})
}

func TestRetail401CustomerExitsA31A32A35A36A37A41A42A44A50A54(t *testing.T) {
	database, store, repository, ctx := openRetail401Repo(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		productCode = "retail-401-exits"
		email       = "retail-exits@example.test"
		workspaceID = "workspace-retail-exits"
		oldRefresh  = "old-refresh-token"
		newRefresh  = "rotated-refresh-token"
		oldIDToken  = "old-id-token"
		newIDToken  = "new-id-token"
	)
	oldAccess := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	newAccess := supplyUploadTestJWT(t, map[string]any{
		"email": email, "exp": now.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	oldFingerprint := supplyCredentialFingerprint(oldAccess, oldRefresh, oldIDToken)
	principal, order := seedRetail401DeliveredOrder(t, ctx, database, store, repository, productCode, workspaceID, email, oldAccess, oldRefresh, oldIDToken, oldFingerprint, now)
	var expiresBefore time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT unit.expires_at FROM supply_units unit
		JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&expiresBefore); err != nil {
		t.Fatal(err)
	}

	up := newRetail401Upstream(http.StatusUnauthorized, newAccess, newRefresh, newIDToken)
	server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
	t.Cleanup(server.Close)
	t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)
	refresher := NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token")
	if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ProcessRetail401Round(ctx, now.Add(2*time.Second), server.Client(), refresher); err != nil {
		t.Fatal(err)
	}
	forceRetail401Due(t, ctx, database, workspaceID, now.Add(3*time.Second))
	if _, err := repository.ProcessRetail401Round(ctx, now.Add(3*time.Second), server.Client(), refresher); err != nil {
		t.Fatal(err)
	}

	t.Run("A54_expires_unchanged", func(t *testing.T) {
		var expiresAfter time.Time
		if err := database.pool.QueryRow(ctx, `
			SELECT unit.expires_at FROM supply_units unit
			JOIN supply_identities identity ON identity.id=unit.identity_id
			WHERE identity.workspace_external_id=$1`, workspaceID).Scan(&expiresAfter); err != nil {
			t.Fatal(err)
		}
		if !expiresAfter.Equal(expiresBefore) {
			t.Fatalf("A54 expires %s -> %s", expiresBefore, expiresAfter)
		}
	})

	t.Run("A31_A32_A44_recoveries_need_cfk", func(t *testing.T) {
		api, err := repository.CreateAPICredential(ctx, principal, "retail-401", now.Add(4*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		page, err := repository.ListCredentialRecoveries(ctx, principal, "claimable", "", 20, now.Add(4*time.Second))
		if err != nil || len(page.Recoveries) != 1 || page.Recoveries[0].ClaimTicket == "" {
			t.Fatalf("A31 list=%#v err=%v", page, err)
		}
		httpServer := newRetail401APIServer(repository)
		cookie := retail401SessionCookie(t, ctx, repository, principal, now.Add(4*time.Second))
		listReq := httptest.NewRequest(http.MethodGet, "/api/customer/recoveries?state=claimable", nil)
		listReq.AddCookie(cookie)
		listRec := httptest.NewRecorder()
		httpServer.customerListCredentialRecoveries(listRec, listReq)
		if listRec.Code != http.StatusUnauthorized {
			t.Fatalf("A31 session list status=%d body=%s", listRec.Code, listRec.Body.String())
		}
		tokenReq := httptest.NewRequest(http.MethodGet, "/api/customer/recoveries?state=claimable", nil)
		tokenReq.Header.Set("Authorization", "Bearer "+api.Token)
		tokenRec := httptest.NewRecorder()
		httpServer.customerListCredentialRecoveries(tokenRec, tokenReq)
		if tokenRec.Code != http.StatusOK || !strings.Contains(tokenRec.Body.String(), order.PublicID) {
			t.Fatalf("A31 cfk list status=%d body=%s", tokenRec.Code, tokenRec.Body.String())
		}
		claim1, err := repository.ClaimCredentialRecovery(ctx, principal, page.Recoveries[0].RecoveryID, page.Recoveries[0].ClaimTicket, "idem-retail-401", now.Add(5*time.Second))
		if err != nil || !strings.Contains(string(claim1.Payload), newAccess) {
			t.Fatalf("A32 claim err=%v", err)
		}
		claim2, err := repository.ClaimCredentialRecovery(ctx, principal, page.Recoveries[0].RecoveryID, page.Recoveries[0].ClaimTicket, "idem-retail-401", now.Add(6*time.Second))
		if err != nil || string(claim2.Payload) != string(claim1.Payload) {
			t.Fatalf("A32 replay err=%v equal=%v", err, string(claim2.Payload) == string(claim1.Payload))
		}
		up.setProbe(http.StatusOK, "data: {\"type\":\"response.completed\"}\n\n")
		refreshReq := httptest.NewRequest(http.MethodPost, "/api/customer/pickup/orders/"+order.PublicID+"/aftercare/refresh", nil)
		refreshReq.SetPathValue("id", order.PublicID)
		refreshReq.AddCookie(cookie)
		refreshRec := httptest.NewRecorder()
		t.Setenv("CODEXFLOW_RETAIL_401_RECOVERY", "1")
		httpServer.customerRefreshPickupOrderAftercare(refreshRec, refreshReq)
		if refreshRec.Code != http.StatusGone || !strings.Contains(refreshRec.Body.String(), "aftercare_refresh_retired") {
			t.Fatalf("A44 session refresh status=%d body=%s", refreshRec.Code, refreshRec.Body.String())
		}
	})

	t.Run("A35_refresh_only_this_order", func(t *testing.T) {
		const otherWS = "workspace-retail-a35"
		otherEmail := "a35@example.test"
		otherAccess := supplyUploadTestJWT(t, map[string]any{
			"email": otherEmail, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": otherWS},
		})
		otherFP := supplyCredentialFingerprint(otherAccess, "rt", "id")
		seedWarrantySub2Inventory(t, database, store, "retail-a35", otherWS, otherEmail, otherAccess, "rt", "id", otherFP, now)
		_ = seedRetail401OrderForPrincipal(t, ctx, repository, principal, "retail-a35", otherWS, now.Add(7*time.Second))
		if _, err := repository.syncRetail401Probes(ctx, now.Add(8*time.Second)); err != nil {
			t.Fatal(err)
		}
		_, _, _, updatedBefore := retail401ProbeFields(t, ctx, database, otherWS)
		if _, err := repository.RefreshPickupOrderAftercare(ctx, principal, order.PublicID, now.Add(9*time.Second), server.Client(), refresher); err != nil && err != ErrRetail401RepairInProgress {
			t.Fatal(err)
		}
		_, _, _, updatedAfter := retail401ProbeFields(t, ctx, database, otherWS)
		if !updatedAfter.Equal(updatedBefore) {
			t.Fatalf("A35 other probe updated %s -> %s", updatedBefore, updatedAfter)
		}
	})

	t.Run("A36_imported_order_no_probe", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO supply_adapter_operations(
				id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
				state, created_at, updated_at)
			SELECT gen_random_uuid(), NULL, item.id, 'import', 'retail-a36-'||item.id::text, 'digest',
			       'succeeded', $2, $2
			FROM supply_delivery_batches batch
			JOIN supply_delivery_items item ON item.batch_id=batch.id
			WHERE batch.commerce_order_id=$1::uuid`, order.InternalID, now); err != nil {
			t.Fatal(err)
		}
		before := up.refreshes.Load()
		got, err := repository.RefreshPickupOrderAftercare(ctx, principal, order.PublicID, now.Add(10*time.Second), server.Client(), refresher)
		if err != nil {
			t.Fatal(err)
		}
		if up.refreshes.Load() != before {
			t.Fatalf("A36 refreshed after import")
		}
		_ = got
	})

	t.Run("A50_imported_not_in_worker", func(t *testing.T) {
		forceRetail401Due(t, ctx, database, workspaceID, now.Add(11*time.Second))
		claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(11*time.Second), 80)
		if err != nil {
			t.Fatal(err)
		}
		identityID := retail401IdentityID(t, ctx, database, workspaceID)
		for _, probe := range claimed {
			if probe.IdentityID == identityID {
				t.Fatal("A50 imported identity was claimed")
			}
		}
	})

	t.Run("A37_expired_order_refresh", func(t *testing.T) {
		const expiredWS = "workspace-retail-a37"
		expiredEmail := "a37@example.test"
		access := supplyUploadTestJWT(t, map[string]any{
			"email": expiredEmail, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": expiredWS},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		expiredPrincipal, expiredOrder := seedRetail401DeliveredOrder(t, ctx, database, store, repository, "retail-a37", expiredWS, expiredEmail, access, "rt", "id", fp, now)
		if _, err := database.pool.Exec(ctx, `
			UPDATE supply_units SET effective_from=$2, expires_at=$3
			WHERE identity_id=(SELECT id FROM supply_identities WHERE workspace_external_id=$1)`,
			expiredWS, now.Add(-2*time.Hour), now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			UPDATE supply_delivery_items item SET expires_at_snapshot=$2
			FROM supply_units unit
			WHERE unit.id=item.supply_unit_id
			  AND unit.identity_id=(SELECT id FROM supply_identities WHERE workspace_external_id=$1)`, expiredWS, now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		_, err := repository.RefreshPickupOrderAftercare(ctx, expiredPrincipal, expiredOrder.PublicID, now.Add(12*time.Second), server.Client(), refresher)
		if err != ErrRetail401OrderExpired {
			t.Fatalf("A37 err=%v", err)
		}
	})

	t.Run("A41_A42_http", func(t *testing.T) {
		httpServer := newRetail401APIServer(repository)
		unauth := httptest.NewRequest(http.MethodPost, "/api/customer/pickup/orders/"+order.PublicID+"/aftercare/refresh", nil)
		unauth.SetPathValue("id", order.PublicID)
		unauthRec := httptest.NewRecorder()
		httpServer.customerRefreshPickupOrderAftercare(unauthRec, unauth)
		if unauthRec.Code != http.StatusUnauthorized || !strings.Contains(unauthRec.Body.String(), "请先登录") {
			t.Fatalf("A41 status=%d body=%s", unauthRec.Code, unauthRec.Body.String())
		}
		other, err := repository.CreateCustomer(ctx, CreateCustomerInput{
			OrganizationName: "Retail 401 other",
			Email:            "retail-other-org@example.test",
			DisplayName:      "Other",
			Password:         "correct-horse-battery-staple",
		}, now.Add(13*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		cookie := retail401SessionCookie(t, ctx, repository, other, now.Add(13*time.Second))
		foreign := httptest.NewRequest(http.MethodPost, "/api/customer/pickup/orders/"+order.PublicID+"/aftercare/refresh", nil)
		foreign.SetPathValue("id", order.PublicID)
		foreign.AddCookie(cookie)
		foreignRec := httptest.NewRecorder()
		httpServer.customerRefreshPickupOrderAftercare(foreignRec, foreign)
		if foreignRec.Code != http.StatusGone {
			t.Fatalf("A42 status=%d body=%s", foreignRec.Code, foreignRec.Body.String())
		}
	})
}
