package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSeatLimitErrorDetection(t *testing.T) {
	err := errors.New("Team has reached maximum paid seats allowed for this subscription before true up: paid_seat_count=280, seats_entitled=171")
	if !isSeatLimitError(err) {
		t.Fatal("expected paid seat limit error to be detected")
	}
	if isSeatLimitError(errors.New("temporary proxy timeout")) {
		t.Fatal("temporary errors should not trigger global stop")
	}
}

func waitForJobStatus(t *testing.T, store *Store, jobID string, want string) Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := store.GetJob(context.Background(), jobID, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == want {
			return got
		}
		if got.Status == "failed" || got.Status == "cancelled" {
			if got.Status != want {
				t.Fatalf("job reached %s, want %s: %s", got.Status, want, got.StatusLabel)
			}
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not reach %s", want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNormalizeJoinMode(t *testing.T) {
	if got := normalizeJoinMode(""); got != joinModeBatch {
		t.Fatalf("empty mode => batch, got %s", got)
	}
	if got := normalizeJoinMode("BARRIER"); got != joinModeBarrier {
		t.Fatalf("barrier mode, got %s", got)
	}
	if got := normalizeJoinMode("nope"); got != joinModeBatch {
		t.Fatalf("unknown mode => batch, got %s", got)
	}
}

func TestCreateJoinJobBarrierForcesOneShotFlags(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	id, err := store.UpsertAccount(ctx, "barrier@example.com", "workspace-barrier", "tok")
	if err != nil {
		t.Fatal(err)
	}
	manager := NewJobManager(store)
	job, err := manager.CreateJoinJob(ctx, []int64{id}, JoinConfig{
		WorkspaceID:   "ws-barrier-test",
		Concurrency:   1500, // clamped to 1000 internally
		Mode:          joinModeBarrier,
		WaitMember:    true,
		RetryAttempts: 9,
		MemberTimeout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(job.Name, "齐射") {
		t.Fatalf("barrier job name should mention 齐射: %s", job.Name)
	}
	// Cancel immediately so warm/fire against real network does not run long in CI.
	manager.Cancel(job.ID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, err := store.GetJob(ctx, job.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "cancelled" || got.Status == "failed" || got.Status == "succeeded" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestJoinSchedulersAgainstLocalWorkspace(t *testing.T) {
	for _, mode := range []string{joinModeBatch, joinModeBarrier} {
		t.Run(mode, func(t *testing.T) {
			store := openTestStore(t)
			defer store.Close()
			var posts atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead && r.URL.Path == "/" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Method == http.MethodGet && r.URL.Path == "/api/auth/csrf" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"csrfToken":"ok"}`))
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/backend-api/accounts/workspace-test/invites/request" {
					t.Fatalf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
				}
				posts.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer upstream.Close()
			ctx := context.Background()
			firstID, err := store.UpsertAccount(ctx, "first@example.com", "workspace-first", "first-token")
			if err != nil {
				t.Fatal(err)
			}
			secondID, err := store.UpsertAccount(ctx, "second@example.com", "workspace-second", "second-token")
			if err != nil {
				t.Fatal(err)
			}
			manager := newJobManagerWithBaseURL(store, upstream.URL)
			job, err := manager.CreateJoinJob(ctx, []int64{firstID, secondID}, JoinConfig{
				WorkspaceID: "workspace-test",
				Concurrency: 2,
				Mode:        mode,
				WaitMember:  false,
			})
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				got, err := store.GetJob(ctx, job.ID, false)
				if err != nil {
					t.Fatal(err)
				}
				if got.Status == "succeeded" {
					break
				}
				if got.Status == "failed" || got.Status == "cancelled" {
					t.Fatalf("job %s ended %s: %s", mode, got.Status, got.StatusLabel)
				}
				if time.Now().After(deadline) {
					t.Fatalf("job %s did not finish", mode)
				}
				time.Sleep(20 * time.Millisecond)
			}
			results, err := store.ListJoinResultsByJob(ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if posts.Load() != 2 || len(results) != 2 {
				t.Fatalf("mode %s requests=%d results=%#v", mode, posts.Load(), results)
			}
			for _, result := range results {
				if result.Status != "requested" {
					t.Fatalf("mode %s unexpected result: %#v", mode, result)
				}
			}
		})
	}
}

func TestBarrierWarmGateExcludesFailedProbeWithoutGlobalFailure(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	var csrfCalls atomic.Int32
	var posts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/auth/csrf":
			if csrfCalls.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"csrfToken":"ok"}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html>Just a moment... Cloudflare challenge</html>`))
			return
		case r.Method == http.MethodHead && r.URL.Path == "/":
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/backend-api/accounts/workspace-test/invites/request":
			posts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		default:
			t.Fatalf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer upstream.Close()

	ctx := context.Background()
	firstID, err := store.UpsertAccount(ctx, "warm-ready@example.com", "workspace-warm-ready", "first-token")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := store.UpsertAccount(ctx, "warm-fail@example.com", "workspace-warm-fail", "second-token")
	if err != nil {
		t.Fatal(err)
	}
	manager := newJobManagerWithBaseURL(store, upstream.URL)
	job, err := manager.CreateJoinJob(ctx, []int64{firstID, secondID}, JoinConfig{WorkspaceID: "workspace-test", Concurrency: 2, Mode: joinModeBarrier})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := store.GetJob(ctx, job.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "succeeded" {
			break
		}
		if got.Status == "failed" || got.Status == "cancelled" {
			t.Fatalf("barrier job must not globally fail on one warm failure: %s %s", got.Status, got.StatusLabel)
		}
		if time.Now().After(deadline) {
			t.Fatal("barrier job did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if posts.Load() != 1 {
		t.Fatalf("expected exactly one ready shot to fire, got %d", posts.Load())
	}
	results, err := store.ListJoinResultsByJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	requested, warmFailed := 0, 0
	for _, result := range results {
		if result.Status == "requested" {
			requested++
		}
		if result.Status == "failed" && strings.Contains(result.Error, "warm_failed") {
			warmFailed++
		}
	}
	if requested != 1 || warmFailed != 1 {
		t.Fatalf("expected one requested and one warm_failed, got requested=%d warmFailed=%d results=%#v", requested, warmFailed, results)
	}
}

func TestBarrierRetriesNewSIDAfterProbeChallenge(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	var csrfCalls atomic.Int32
	var posts atomic.Int32
	var authMu sync.Mutex
	auths := make([]string, 0, 2)
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != "http://chatgpt.test/api/auth/csrf" && r.URL.String() != "http://chatgpt.test/" && r.URL.String() != "http://chatgpt.test/backend-api/accounts/workspace-test/invites/request" {
			t.Fatalf("unexpected proxied request: %s %s", r.Method, r.URL.String())
		}
		auth := r.Header.Get("Proxy-Authorization")
		if auth == "" {
			t.Fatal("missing proxy authorization")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.String() == "http://chatgpt.test/api/auth/csrf":
			authMu.Lock()
			auths = append(auths, auth)
			authMu.Unlock()
			if csrfCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<html>Just a moment... Cloudflare challenge</html>`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"csrfToken":"ok"}`))
			return
		case r.Method == http.MethodHead && r.URL.String() == "http://chatgpt.test/":
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodPost && r.URL.String() == "http://chatgpt.test/backend-api/accounts/workspace-test/invites/request":
			posts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		default:
			t.Fatalf("unexpected proxied request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer proxyServer.Close()
	proxyURL := strings.TrimPrefix(proxyServer.URL, "http://")
	seedID, err := store.UpsertProxy(context.Background(), "http://acct_custom_zone_US_sid_fixture_time_10:pass@"+proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := store.UpsertAccount(context.Background(), "barrier-retry@example.com", "workspace-barrier-retry", "retry-token")
	if err != nil {
		t.Fatal(err)
	}
	manager := newJobManagerWithBaseURL(store, "http://chatgpt.test")
	job, err := manager.CreateJoinJob(context.Background(), []int64{accountID}, JoinConfig{WorkspaceID: "workspace-test", ProxyIDs: []int64{seedID}, Concurrency: 1, Mode: joinModeBarrier, Country: "JP", MaxSIDAttempts: 2})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := store.GetJob(context.Background(), job.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "succeeded" {
			break
		}
		if got.Status == "failed" || got.Status == "cancelled" {
			t.Fatalf("barrier job should retry SID and succeed: %s %s", got.Status, got.StatusLabel)
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if csrfCalls.Load() != 2 || posts.Load() != 1 {
		t.Fatalf("expected two csrf probes and one fire, got csrf=%d posts=%d", csrfCalls.Load(), posts.Load())
	}
	authMu.Lock()
	defer authMu.Unlock()
	if len(auths) != 2 {
		t.Fatalf("expected two proxy auth credentials, got %d", len(auths))
	}
	if auths[0] == auths[1] {
		t.Fatalf("second SID attempt reused first proxy credential: %s", auths[0])
	}
	for _, auth := range auths {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic "))
		if err != nil {
			t.Fatal(err)
		}
		credential := string(decoded)
		if !strings.Contains(credential, "acct_custom_zone_JP_sid_") || strings.Contains(credential, "sid_fixture") {
			t.Fatalf("unexpected derived credential: %s", credential)
		}
	}
}

func TestBarrierDistributesShotsEvenlyAcrossSeeds(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	newSeedProxy := func(posts *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.String() == "http://chatgpt.test/api/auth/csrf":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"csrfToken":"ok"}`))
				return
			case r.Method == http.MethodHead && r.URL.String() == "http://chatgpt.test/":
				w.WriteHeader(http.StatusNoContent)
				return
			case r.Method == http.MethodPost && r.URL.String() == "http://chatgpt.test/backend-api/accounts/workspace-test/invites/request":
				posts.Add(1)
				w.WriteHeader(http.StatusNoContent)
				return
			default:
				t.Fatalf("unexpected proxied request: %s %s", r.Method, r.URL.String())
			}
		}))
	}
	var postsA atomic.Int32
	var postsB atomic.Int32
	proxyA := newSeedProxy(&postsA)
	defer proxyA.Close()
	proxyB := newSeedProxy(&postsB)
	defer proxyB.Close()
	seedURL := func(account string, serverURL string) string {
		return "http://" + account + "_custom_zone_US_sid_fixture_time_10:pass@" + strings.TrimPrefix(serverURL, "http://")
	}
	seedA, err := store.UpsertProxy(context.Background(), seedURL("seedA", proxyA.URL))
	if err != nil {
		t.Fatal(err)
	}
	seedB, err := store.UpsertProxy(context.Background(), seedURL("seedB", proxyB.URL))
	if err != nil {
		t.Fatal(err)
	}
	accountIDs := make([]int64, 0, 4)
	for i := 0; i < 4; i++ {
		id, err := store.UpsertAccount(context.Background(), fmt.Sprintf("even-%d@example.com", i), fmt.Sprintf("workspace-%d", i), fmt.Sprintf("token-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		accountIDs = append(accountIDs, id)
	}
	manager := newJobManagerWithBaseURL(store, "http://chatgpt.test")
	job, err := manager.CreateJoinJob(context.Background(), accountIDs, JoinConfig{WorkspaceID: "workspace-test", ProxyIDs: []int64{seedA, seedB}, Concurrency: 4, Mode: joinModeBarrier, Country: "JP", MaxSIDAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := store.GetJob(context.Background(), job.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "succeeded" {
			break
		}
		if got.Status == "failed" || got.Status == "cancelled" {
			t.Fatalf("barrier job failed: %s %s", got.Status, got.StatusLabel)
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if postsA.Load() != 2 || postsB.Load() != 2 {
		t.Fatalf("expected even fire distribution 2/2, got seedA=%d seedB=%d", postsA.Load(), postsB.Load())
	}
}

func TestBarrierFailsOverToNextSeedAfterSIDAttemptsExhausted(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	var badCSRF atomic.Int32
	var badPosts atomic.Int32
	badProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.String() == "http://chatgpt.test/backend-api/accounts/workspace-test/invites/request" {
			badPosts.Add(1)
		}
		if r.Method == http.MethodGet && r.URL.String() == "http://chatgpt.test/api/auth/csrf" {
			badCSRF.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html>Attention required - Cloudflare challenge</html>`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer badProxy.Close()
	var goodCSRF atomic.Int32
	var goodPosts atomic.Int32
	goodProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.String() == "http://chatgpt.test/api/auth/csrf":
			goodCSRF.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"csrfToken":"ok"}`))
			return
		case r.Method == http.MethodHead && r.URL.String() == "http://chatgpt.test/":
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodPost && r.URL.String() == "http://chatgpt.test/backend-api/accounts/workspace-test/invites/request":
			goodPosts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		default:
			t.Fatalf("unexpected good proxy request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer goodProxy.Close()
	seedURL := func(account string, serverURL string) string {
		return "http://" + account + "_custom_zone_US_sid_fixture_time_10:pass@" + strings.TrimPrefix(serverURL, "http://")
	}
	badSeed, err := store.UpsertProxy(context.Background(), seedURL("badseed", badProxy.URL))
	if err != nil {
		t.Fatal(err)
	}
	goodSeed, err := store.UpsertProxy(context.Background(), seedURL("goodseed", goodProxy.URL))
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := store.UpsertAccount(context.Background(), "failover@example.com", "workspace-failover", "failover-token")
	if err != nil {
		t.Fatal(err)
	}
	manager := newJobManagerWithBaseURL(store, "http://chatgpt.test")
	job, err := manager.CreateJoinJob(context.Background(), []int64{accountID}, JoinConfig{WorkspaceID: "workspace-test", ProxyIDs: []int64{badSeed, goodSeed}, Concurrency: 1, Mode: joinModeBarrier, Country: "JP", MaxSIDAttempts: 2})
	if err != nil {
		t.Fatal(err)
	}
	waitForJobStatus(t, store, job.ID, "succeeded")
	if badCSRF.Load() != 2 || goodCSRF.Load() != 1 || badPosts.Load() != 0 || goodPosts.Load() != 1 {
		t.Fatalf("expected bad seed exhausted then good seed fired; badCSRF=%d goodCSRF=%d badPosts=%d goodPosts=%d", badCSRF.Load(), goodCSRF.Load(), badPosts.Load(), goodPosts.Load())
	}
}

func TestBarrierAllWarmFailedDoesNotFireAndFailsJob(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	var csrfCalls atomic.Int32
	var posts atomic.Int32
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.String() == "http://chatgpt.test/backend-api/accounts/workspace-test/invites/request" {
			posts.Add(1)
		}
		if r.Method == http.MethodGet && r.URL.String() == "http://chatgpt.test/api/auth/csrf" {
			csrfCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html>Just a moment... Cloudflare challenge</html>`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxyServer.Close()
	seedURL := "http://deadseed_custom_zone_US_sid_fixture_time_10:pass@" + strings.TrimPrefix(proxyServer.URL, "http://")
	seedID, err := store.UpsertProxy(context.Background(), seedURL)
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := store.UpsertAccount(context.Background(), "all-warm-fail@example.com", "workspace-all-warm-fail", "fail-token")
	if err != nil {
		t.Fatal(err)
	}
	manager := newJobManagerWithBaseURL(store, "http://chatgpt.test")
	job, err := manager.CreateJoinJob(context.Background(), []int64{accountID}, JoinConfig{WorkspaceID: "workspace-test", ProxyIDs: []int64{seedID}, Concurrency: 1, Mode: joinModeBarrier, Country: "JP", MaxSIDAttempts: 2})
	if err != nil {
		t.Fatal(err)
	}
	waitForJobStatus(t, store, job.ID, "failed")
	if csrfCalls.Load() != 2 || posts.Load() != 0 {
		t.Fatalf("expected two warm attempts and zero fires, got csrf=%d posts=%d", csrfCalls.Load(), posts.Load())
	}
	results, err := store.ListJoinResultsByJob(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != "failed" || !strings.Contains(results[0].Error, "warm_failed") {
		t.Fatalf("expected one warm_failed result, got %#v", results)
	}
}

func TestBatchJoinDerivesRuntimeSIDFromStoredSeed(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	var proxyAuth atomic.Value
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.String() != "http://chatgpt.test/backend-api/accounts/workspace-test/invites/request" {
			t.Fatalf("unexpected proxied request: %s %s", r.Method, r.URL.String())
		}
		proxyAuth.Store(r.Header.Get("Proxy-Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxyServer.Close()
	proxyURL := strings.TrimPrefix(proxyServer.URL, "http://")
	seedID, err := store.UpsertProxy(context.Background(), "http://acct_custom_zone_US_sid_fixture_time_10:pass@"+proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	accountID, err := store.UpsertAccount(context.Background(), "batch-seed@example.com", "workspace-batch-seed", "batch-token")
	if err != nil {
		t.Fatal(err)
	}
	manager := newJobManagerWithBaseURL(store, "http://chatgpt.test")
	job, err := manager.CreateJoinJob(context.Background(), []int64{accountID}, JoinConfig{WorkspaceID: "workspace-test", ProxyIDs: []int64{seedID}, Concurrency: 1, Mode: joinModeBatch, Country: "JP"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := store.GetJob(context.Background(), job.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "succeeded" {
			break
		}
		if got.Status == "failed" || got.Status == "cancelled" {
			t.Fatalf("job failed: %s %s", got.Status, got.StatusLabel)
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	rawAuth, _ := proxyAuth.Load().(string)
	if rawAuth == "" || !strings.HasPrefix(rawAuth, "Basic ") {
		t.Fatalf("missing proxy authorization: %q", rawAuth)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(rawAuth, "Basic "))
	if err != nil {
		t.Fatal(err)
	}
	credential := string(decoded)
	if strings.Contains(credential, "sid_fixture") {
		t.Fatalf("batch used persisted sticky SID instead of runtime SID: %s", credential)
	}
	if !strings.Contains(credential, "acct_custom_zone_JP_sid_") || !strings.Contains(credential, ":pass") {
		t.Fatalf("batch did not derive JP runtime SID credential: %s", credential)
	}
}

func TestImportSub2FileRecordsAuthorizedAccounts(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	accountID, err := store.UpsertAccount(ctx, "imported@example.com", "workspace-imported", "account-token")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "team-sub2.json")
	sub2Token := testToken(t, "imported@example.com", "workspace-imported")
	content := fmt.Sprintf(`{"accounts":[{"name":"imported@example.com","type":"codex","credentials":{"email":"imported@example.com","access_token":%q}}],"exported_at":"2026-07-30T00:00:00Z","proxies":[]}`, sub2Token)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	count, err := ImportSub2File(ctx, store, path)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("unexpected import count: %d", count)
	}
	accounts, missing, err := store.AuthorizedSub2AccountsByIDs(ctx, []int64{accountID})
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || len(missing) != 0 {
		t.Fatalf("unexpected imported accounts: %s missing=%v", accounts, missing)
	}
}
