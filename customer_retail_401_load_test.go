package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetail401LoadMatrix(t *testing.T) {
	database, store, repository, ctx := openRetail401Repo(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const n = 12
	up := newRetail401Upstream(http.StatusOK, "na", "nr", "ni")
	server := httptest.NewServer(http.HandlerFunc(up.serveHTTP))
	t.Cleanup(server.Close)
	t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", server.URL)

	for i := 0; i < n; i++ {
		email := fmt.Sprintf("retail-load-%02d@example.test", i)
		workspaceID := fmt.Sprintf("workspace-retail-load-%02d", i)
		access := supplyUploadTestJWT(t, map[string]any{
			"email": email, "exp": now.Add(time.Hour).Unix(),
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
		})
		fp := supplyCredentialFingerprint(access, "rt", "id")
		product := fmt.Sprintf("retail-load-%02d", i)
		seedRetail401DeliveredOrder(t, ctx, database, store, repository, product, workspaceID, email, access, "rt", "id", fp, now.Add(time.Duration(i)*time.Millisecond))
	}
	if _, err := repository.syncRetail401Probes(ctx, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	t.Run("L01_round_probes_each_once", func(t *testing.T) {
		up.probes.Store(0)
		processed, err := repository.ProcessRetail401Round(ctx, now.Add(2*time.Second), server.Client(), NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token"))
		if err != nil {
			t.Fatal(err)
		}
		if processed != n {
			t.Fatalf("L01 processed=%d want %d", processed, n)
		}
		if up.probes.Load() != int32(n) {
			t.Fatalf("L01 probes=%d want %d", up.probes.Load(), n)
		}
		if up.refreshes.Load() != 0 {
			t.Fatalf("L01 refresh=%d", up.refreshes.Load())
		}
	})

	t.Run("L03_L20_parallel_rounds_no_double_claim", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET next_probe_at=$1, lease_until=NULL, lease_token=NULL, state='healthy'`, now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		var total atomic.Int32
		var wait sync.WaitGroup
		for range 2 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(3*time.Second), 80)
				if err != nil {
					t.Error(err)
					return
				}
				total.Add(int32(len(claimed)))
			}()
		}
		wait.Wait()
		if total.Load() != int32(n) {
			t.Fatalf("L20 claimed=%d want %d", total.Load(), n)
		}
	})

	t.Run("L02_first_round_401_no_refresh", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET next_probe_at=$1, lease_until=NULL, lease_token=NULL, state='idle',
			    consecutive_unauthorized=0`, now.Add(4*time.Second)); err != nil {
			t.Fatal(err)
		}
		up.setProbe(http.StatusUnauthorized, `{"error":"unauthorized"}`)
		up.probes.Store(0)
		up.refreshes.Store(0)
		processed, err := repository.ProcessRetail401Round(ctx, now.Add(4*time.Second), server.Client(), NewCodexRefreshClient(server.Client(), server.URL+"/oauth/token"))
		if err != nil {
			t.Fatal(err)
		}
		if processed != n || up.refreshes.Load() != 0 {
			t.Fatalf("L02 processed=%d refresh=%d", processed, up.refreshes.Load())
		}
		var suspected int
		if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM customer_retail_401_probes WHERE state='suspected_401'`).Scan(&suspected); err != nil {
			t.Fatal(err)
		}
		if suspected != n {
			t.Fatalf("L02 suspected=%d want %d", suspected, n)
		}
	})

	t.Run("L04_slow_probe_does_not_serialize", func(t *testing.T) {
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/oauth") {
				w.WriteHeader(http.StatusOK)
				return
			}
			time.Sleep(400 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"type\":\"response.completed\"}\n\n"))
		}))
		t.Cleanup(slow.Close)
		t.Setenv("CODEXFLOW_CHATGPT_BASE_URL", slow.URL)
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET next_probe_at=$1, lease_until=NULL, lease_token=NULL, state='healthy'`, now.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		processed, err := repository.ProcessRetail401Round(ctx, now.Add(5*time.Second), slow.Client(), NewCodexRefreshClient(slow.Client(), slow.URL+"/oauth/token"))
		elapsed := time.Since(started)
		if err != nil {
			t.Fatal(err)
		}
		if processed != n {
			t.Fatalf("L04 processed=%d", processed)
		}
		serial := 400 * time.Millisecond * time.Duration(n)
		if elapsed >= serial {
			t.Fatalf("L04 elapsed %s serialized like %s", elapsed, serial)
		}
	})

	t.Run("L12_global_api_independent", func(t *testing.T) {
		limiter := newCustomerAPILimiter()
		now := time.Now().UTC()
		if ok, _ := limiter.allowRetail401Refresh("org-l12", now); !ok {
			t.Fatal("L12 refresh should pass")
		}
		if ok, _ := limiter.allow("org:org-l12", now); !ok {
			t.Fatal("L12 GET-equivalent global slot should still pass")
		}
	})

	t.Run("L21_expired_repairing_reclaimed_once", func(t *testing.T) {
		if _, err := database.pool.Exec(ctx, `
			UPDATE customer_retail_401_probes
			SET state='repairing', lease_until=$1, lease_token=gen_random_uuid(),
			    next_probe_at=$2, consecutive_unauthorized=2`, now.Add(-time.Minute), now.Add(6*time.Second)); err != nil {
			t.Fatal(err)
		}
		var total atomic.Int32
		var wait sync.WaitGroup
		for range 2 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				claimed, err := repository.claimDueRetail401Probes(ctx, now.Add(6*time.Second), 80)
				if err != nil {
					t.Error(err)
					return
				}
				total.Add(int32(len(claimed)))
			}()
		}
		wait.Wait()
		if total.Load() != int32(n) {
			t.Fatalf("L21 claimed=%d want %d", total.Load(), n)
		}
	})

	t.Run("L30_L31_L32_gates", func(t *testing.T) {
		var active int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM supply_credential_revisions
			WHERE kind='session' AND revoked_at IS NULL`).Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active < n {
			t.Fatalf("L32 active revisions=%d", active)
		}
		var imports int
		if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM supply_adapter_operations WHERE operation='import'`).Scan(&imports); err != nil {
			t.Fatal(err)
		}
		if imports != 0 {
			t.Fatalf("L32 imports=%d", imports)
		}
		var leaked int
		if err := database.pool.QueryRow(ctx, `
			SELECT count(*) FROM customer_retail_401_probes
			WHERE last_error ILIKE '%access_token=%' OR last_error ILIKE '%refresh_token%' OR last_error ILIKE '%id_token=%'`).Scan(&leaked); err != nil {
			t.Fatal(err)
		}
		if leaked != 0 {
			t.Fatalf("L31 leaked token rows=%d", leaked)
		}
	})

	t.Run("L10_refresh_limiter", func(t *testing.T) {
		limiter := newCustomerAPILimiter()
		now := time.Now().UTC()
		var okCount atomic.Int32
		var wait sync.WaitGroup
		for range 16 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				if ok, _ := limiter.allowRetail401Refresh("org-load", now); ok {
					okCount.Add(1)
				}
			}()
		}
		wait.Wait()
		if okCount.Load() != 1 {
			t.Fatalf("L10 ok=%d want 1", okCount.Load())
		}
	})
}
