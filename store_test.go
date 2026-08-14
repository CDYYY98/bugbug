package main

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	redisServer := miniredis.RunT(t)
	store, err := OpenStoreWithRedis(t.TempDir(), "redis://"+redisServer.Addr()+"/0", "codexflow-test")
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestParseAnySub2SecretRefSupportsLegacyAndVersionedRefs(t *testing.T) {
	const workspaceID = "workspace-versioned"
	const email = "person@example.test"
	const fingerprint = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for name, secretRef := range map[string]string{
		"legacy":    sub2PersonSecretRef(workspaceID, email),
		"versioned": sub2VersionedSecretRef(workspaceID, email, fingerprint),
	} {
		gotWorkspace, gotEmail, err := parseAnySub2SecretRef(secretRef)
		if err != nil {
			t.Fatalf("%s ref: %v", name, err)
		}
		if gotWorkspace != workspaceID || gotEmail != email {
			t.Fatalf("%s ref parsed as %q/%q", name, gotWorkspace, gotEmail)
		}
	}
}

func TestStoreEncryptsSensitiveValues(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	const token = "plain-access-token-must-not-appear-in-redis"
	const proxyURL = "http://proxy-user:proxy-password@127.0.0.1:7890"
	id, err := store.UpsertAccount(context.Background(), "user@example.com", "workspace-user", token)
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := store.AccountsByIDs(context.Background(), []int64{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].Token != token {
		t.Fatal("encrypted token did not round trip")
	}
	proxyID, err := store.UpsertProxy(context.Background(), proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	proxies, err := store.ProxiesByIDs(context.Background(), []int64{proxyID})
	if err != nil {
		t.Fatal(err)
	}
	if len(proxies) != 1 || proxies[0].URL != proxyURL {
		t.Fatal("encrypted proxy did not round trip")
	}

	accountFields, err := store.client.HGetAll(context.Background(), store.key("account:"+strconv.FormatInt(id, 10))).Result()
	if err != nil {
		t.Fatal(err)
	}
	proxyFields, err := store.client.HGetAll(context.Background(), store.key("proxy:"+strconv.FormatInt(proxyID, 10))).Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, fields := range []map[string]string{accountFields, proxyFields} {
		for _, value := range fields {
			if strings.Contains(value, token) || strings.Contains(value, proxyURL) {
				t.Fatal("plaintext credential found in Redis")
			}
		}
	}
}

func TestCustomerRecoveryReplayPayloadRoundTripAndVersionIsolation(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	const recoveryID = "0190f62a-a04a-7ef2-aedd-cdb3420613f0"
	first := []byte(`{"accounts":[{"credentials":{"access_token":"recovery-secret-one"}}]}`)
	second := []byte(`{"accounts":[{"credentials":{"access_token":"recovery-secret-two"}}]}`)
	firstSHA := sha256Hex(first)
	secondSHA := sha256Hex(second)
	replayUntil := time.Now().Add(5 * time.Minute)

	if err := store.PutCustomerRecoveryReplayPayload(ctx, recoveryID, 1, firstSHA, first, replayUntil); err != nil {
		t.Fatal(err)
	}
	if err := store.PutCustomerRecoveryReplayPayload(ctx, recoveryID, 2, secondSHA, second, replayUntil); err != nil {
		t.Fatal(err)
	}
	// Retrying the same artifact replaces only its randomized ciphertext.
	if err := store.PutCustomerRecoveryReplayPayload(ctx, recoveryID, 1, firstSHA, first, replayUntil); err != nil {
		t.Fatal(err)
	}

	firstLoaded, err := store.CustomerRecoveryReplayPayload(ctx, recoveryID, 1, firstSHA)
	if err != nil {
		t.Fatal(err)
	}
	secondLoaded, err := store.CustomerRecoveryReplayPayload(ctx, recoveryID, 2, secondSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstLoaded, first) || !bytes.Equal(secondLoaded, second) {
		t.Fatalf("replay artifacts collided: first=%s second=%s", firstLoaded, secondLoaded)
	}
	firstLoaded[0] = 'X'
	loadedAgain, err := store.CustomerRecoveryReplayPayload(ctx, recoveryID, 1, firstSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(loadedAgain, first) {
		t.Fatalf("caller mutation changed stored replay payload: %s", loadedAgain)
	}

	firstKey, err := store.customerRecoveryReplayPayloadKey(recoveryID, 1, firstSHA)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := store.client.Get(ctx, firstKey).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, first) || bytes.Contains(raw, []byte("recovery-secret-one")) {
		t.Fatal("customer recovery replay payload was stored in plaintext")
	}
	ttl, err := store.client.PTTL(ctx, firstKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	if ttl <= 0 || ttl > 5*time.Minute {
		t.Fatalf("replay artifact ttl = %s, want (0, 5m]", ttl)
	}
}

func TestCustomerRecoveryReplayPayloadRejectsInvalidAndTamperedData(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	const recoveryID = "0190f62a-a04a-7ef2-aedd-cdb3420613f1"
	payload := []byte(`{"accounts":[]}`)
	responseSHA := sha256Hex(payload)

	if err := store.PutCustomerRecoveryReplayPayload(ctx, recoveryID, 1, responseSHA, []byte(`not-json`), time.Now().Add(time.Minute)); err == nil {
		t.Fatal("invalid json replay payload was accepted")
	}
	if err := store.PutCustomerRecoveryReplayPayload(ctx, recoveryID, 1, strings.Repeat("0", 64), payload, time.Now().Add(time.Minute)); err == nil {
		t.Fatal("mismatched replay payload sha256 was accepted")
	}
	if err := store.PutCustomerRecoveryReplayPayload(ctx, recoveryID, 1, responseSHA, payload, time.Now()); err == nil {
		t.Fatal("expired replay payload was accepted")
	}
	if _, err := store.CustomerRecoveryReplayPayload(ctx, recoveryID, 1, responseSHA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing replay payload error = %v, want ErrNotFound", err)
	}

	if err := store.PutCustomerRecoveryReplayPayload(ctx, recoveryID, 1, responseSHA, payload, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	key, err := store.customerRecoveryReplayPayloadKey(recoveryID, 1, responseSHA)
	if err != nil {
		t.Fatal(err)
	}
	tamperedCiphertext, err := store.encrypt(`{"accounts":[{"tampered":true}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.client.Set(ctx, key, tamperedCiphertext, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CustomerRecoveryReplayPayload(ctx, recoveryID, 1, responseSHA); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered replay payload error = %v, want sha256 validation failure", err)
	}
}

func TestAuthorizedSub2AccountsBySecretRefs(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	workspaceID := "workspace-secret-ref"
	raw := []byte(`{"name":"delivery@example.test","credentials":{"email":"delivery@example.test","access_token":"opaque"}}`)
	if err := store.UpsertAuthorizedSub2Account(ctx, workspaceID, "delivery@example.test", raw, nowISO()); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(workspaceID, "delivery@example.test")})
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].WorkspaceID != workspaceID || loaded[0].Email != "delivery@example.test" || string(loaded[0].Account) != string(raw) {
		t.Fatalf("loaded secret = %#v", loaded)
	}
	wantFP := supplyCredentialFingerprint("opaque", "", "")
	if got := loaded[0].Fingerprint; got != wantFP {
		t.Fatalf("person-key fingerprint = %q, want %q (must track cipher on upsert)", got, wantFP)
	}
	// Dual-read: legacy workspace-only key still readable when person key missing.
	if err := store.client.Del(ctx, store.key("sub2:workspace:"+workspaceID+sub2PersonEmailMarker+"delivery@example.test")).Err(); err != nil {
		t.Fatal(err)
	}
	ciphertext, err := store.encrypt(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.client.HSet(ctx, store.key("sub2:workspace:"+workspaceID),
		"workspace_id", workspaceID,
		"email", "delivery@example.test",
		"account_cipher", ciphertext,
		"updated_at", nowISO(),
	).Err(); err != nil {
		t.Fatal(err)
	}
	legacyLoaded, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(workspaceID, "delivery@example.test")})
	if err != nil || len(legacyLoaded) != 1 {
		t.Fatalf("legacy dual-read failed: %#v err=%v", legacyLoaded, err)
	}
	// Person-scoped dual-read must not accept a legacy WS cipher tagged to another email.
	if err := store.client.HSet(ctx, store.key("sub2:workspace:"+workspaceID),
		"workspace_id", workspaceID,
		"email", "other@example.test",
		"account_cipher", ciphertext,
		"updated_at", nowISO(),
	).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(workspaceID, "delivery@example.test")}); err == nil {
		t.Fatal("legacy dual-read accepted cipher for a different email")
	}
	// Empty email on legacy WS key is also rejected for person-scoped refs.
	if err := store.client.HSet(ctx, store.key("sub2:workspace:"+workspaceID),
		"workspace_id", workspaceID,
		"email", "",
		"account_cipher", ciphertext,
		"updated_at", nowISO(),
	).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(workspaceID, "delivery@example.test")}); err == nil {
		t.Fatal("legacy dual-read accepted cipher without email tag")
	}
	for _, invalid := range []string{
		"sub2:workspace:" + workspaceID,
		"redis:sub2:workspace:",
		" redis:sub2:workspace:" + workspaceID,
		"redis:sub2:workspace:bad:workspace",
	} {
		if _, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{invalid}); err == nil {
			t.Fatalf("invalid secret_ref %q was accepted", invalid)
		}
	}
	if _, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef("workspace-missing", "x@y.z")}); err == nil {
		t.Fatal("missing sub2 credential was accepted")
	} else if strings.Contains(err.Error(), "workspace-missing") {
		t.Fatalf("missing credential error leaked workspace_id: %v", err)
	}
}

func TestAuthorizedSub2AccountResultsBySecretRefsIsolatesBrokenItems(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	goodOne := []byte(`{"credentials":{"email":"one@example.test","access_token":"one"}}`)
	goodTwo := []byte(`{"credentials":{"email":"two@example.test","access_token":"two"}}`)
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-one", "one@example.test", goodOne, nowISO()); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-two", "two@example.test", goodTwo, nowISO()); err != nil {
		t.Fatal(err)
	}
	if err := store.client.Set(ctx, store.key("sub2:workspace:workspace-missing"+sub2PersonEmailMarker+"missing@example.test"), "broken-type", 0).Err(); err != nil {
		t.Fatal(err)
	}
	results, err := store.AuthorizedSub2AccountResultsBySecretRefs(ctx, []string{
		sub2PersonSecretRef("workspace-one", "one@example.test"),
		sub2PersonSecretRef("workspace-missing", "missing@example.test"),
		sub2PersonSecretRef("workspace-two", "two@example.test"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("results = %d, want 3", len(results))
	}
	if results[0].Err != nil || string(results[0].Secret.Account) != string(goodOne) {
		t.Fatalf("first result = %#v", results[0])
	}
	if results[1].Err == nil {
		t.Fatalf("missing credential unexpectedly succeeded: %#v", results[1])
	}
	if results[2].Err != nil || string(results[2].Secret.Account) != string(goodTwo) {
		t.Fatalf("third result = %#v", results[2])
	}
}

func TestStoreDeduplicatesAccountsByWorkspace(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	firstID, err := store.UpsertAccount(ctx, "same@example.com", "workspace-1", "token-1")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := store.UpsertAccount(ctx, "same@example.com", "workspace-2", "token-2")
	if err != nil {
		t.Fatal(err)
	}
	if firstID == secondID {
		t.Fatalf("different workspaces shared account id %d", firstID)
	}
	updatedID, err := store.UpsertAccount(ctx, "renamed@example.com", "workspace-1", "token-1-refreshed")
	if err != nil {
		t.Fatal(err)
	}
	if updatedID != firstID {
		t.Fatalf("same workspace changed id: first=%d updated=%d", firstID, updatedID)
	}
	count, err := store.AccountCount(ctx)
	if err != nil || count != 2 {
		t.Fatalf("unexpected account count: count=%d err=%v", count, err)
	}
	accounts, err := store.AccountsByIDs(ctx, []int64{firstID, secondID})
	if err != nil {
		t.Fatal(err)
	}
	byWorkspace := map[string]Account{}
	for _, account := range accounts {
		byWorkspace[account.WorkspaceID] = account
	}
	if byWorkspace["workspace-1"].Email != "renamed@example.com" || byWorkspace["workspace-1"].Token != "token-1-refreshed" {
		t.Fatalf("workspace update was not persisted: %#v", byWorkspace["workspace-1"])
	}
	if byWorkspace["workspace-2"].Email != "same@example.com" || byWorkspace["workspace-2"].Token != "token-2" {
		t.Fatalf("second workspace was overwritten: %#v", byWorkspace["workspace-2"])
	}
}

func TestStoreMigratesLegacyEmailIndexToWorkspace(t *testing.T) {
	redisServer := miniredis.RunT(t)
	projectDir := t.TempDir()
	redisURL := "redis://" + redisServer.Addr() + "/0"
	store, err := OpenStoreWithRedis(projectDir, redisURL, "codexflow-migrate")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	token := testToken(t, "legacy@example.com", "workspace-legacy")
	ciphertext, err := store.encrypt(token)
	if err != nil {
		t.Fatal(err)
	}
	sub2Cipher, err := store.encrypt(`{"legacy":true}`)
	if err != nil {
		t.Fatal(err)
	}
	now := nowISO()
	pipe := store.client.Pipeline()
	pipe.HSet(ctx, store.key("account:1"), "id", "1", "email", "legacy@example.com", "token_cipher", ciphertext, "updated_at", now)
	pipe.HSet(ctx, store.key("account:email_ids"), "legacy@example.com", "1")
	pipe.ZAdd(ctx, store.key("account:index"), redis.Z{Score: 1, Member: "1"})
	pipe.Set(ctx, store.key("account:seq"), "1", 0)
	pipe.HSet(ctx, store.key("sub2:legacy@example.com"), "email", "legacy@example.com", "account_cipher", sub2Cipher, "updated_at", now)
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenStoreWithRedis(projectDir, redisURL, "codexflow-migrate")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	mapped, err := store.client.HGet(ctx, store.key("account:workspace_ids"), "workspace-legacy").Result()
	if err != nil || mapped != "1" {
		t.Fatalf("workspace index was not migrated: mapped=%q err=%v", mapped, err)
	}
	fields, err := store.client.HGetAll(ctx, store.key("account:1")).Result()
	if err != nil || fields["workspace_id"] != "workspace-legacy" {
		t.Fatalf("account workspace was not migrated: fields=%#v err=%v", fields, err)
	}
	if _, err := store.client.HGet(ctx, store.key("account:email_ids"), "legacy@example.com").Result(); err != redis.Nil {
		t.Fatalf("legacy email index still exists: %v", err)
	}
	if exists, err := store.client.Exists(ctx, store.key("sub2:workspace:workspace-legacy"+sub2PersonEmailMarker+"legacy@example.com")).Result(); err != nil || exists != 1 {
		t.Fatalf("legacy sub2 was not migrated: exists=%d err=%v", exists, err)
	}
	if exists, err := store.client.Exists(ctx, store.key("sub2:legacy@example.com")).Result(); err != nil || exists != 0 {
		t.Fatalf("legacy email-scoped sub2 key still exists: exists=%d err=%v", exists, err)
	}
}

func TestParentAccountsDeduplicateByWorkspace(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	firstID, err := store.UpsertParentSession(ctx, "same@example.com", "parent-1", "workspace-parent-1")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := store.UpsertParentSession(ctx, "same@example.com", "parent-2", "workspace-parent-2")
	if err != nil {
		t.Fatal(err)
	}
	updatedID, err := store.UpsertParentSession(ctx, "renamed@example.com", "parent-1-new", "workspace-parent-1")
	if err != nil {
		t.Fatal(err)
	}
	if firstID == secondID || updatedID != firstID {
		t.Fatalf("unexpected parent ids: first=%d second=%d updated=%d", firstID, secondID, updatedID)
	}
	parents, err := store.ListParentAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(parents) != 2 {
		t.Fatalf("expected two parent workspaces, got %#v", parents)
	}
}

func TestParentAccountRoundTripEncryptsToken(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	id, err := store.UpsertParentSession(context.Background(), "owner@example.com", "parent-secret-token", "workspace-owner")
	if err != nil {
		t.Fatal(err)
	}
	fields, err := store.client.HGetAll(context.Background(), store.key("parent:"+strconv.FormatInt(id, 10))).Result()
	if err != nil {
		t.Fatal(err)
	}
	if fields["token_cipher"] == "parent-secret-token" || strings.Contains(fields["token_cipher"], "parent-secret-token") {
		t.Fatal("parent token was stored in plaintext")
	}
	parents, err := store.ListParentAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(parents) != 1 || parents[0].Token != "" || parents[0].Email != "owner@example.com" {
		t.Fatalf("unexpected parent list: %#v", parents)
	}
	parent, err := store.ParentAccountByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if parent.Token != "parent-secret-token" {
		t.Fatal("parent token did not decrypt")
	}
}

func TestParentSessionPersistsWorkspaceBinding(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	id, err := store.UpsertParentSession(context.Background(), "bound@example.com", "bound-secret-token", "workspace-123")
	if err != nil {
		t.Fatal(err)
	}
	parent, err := store.ParentAccountByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if parent.WorkspaceID != "workspace-123" || parent.Token != "bound-secret-token" {
		t.Fatalf("unexpected parent: %#v", parent)
	}
	parents, err := store.ListParentAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(parents) != 1 || parents[0].WorkspaceID != "workspace-123" || parents[0].Token != "" {
		t.Fatalf("unexpected parent list: %#v", parents)
	}
}

func TestDeleteParentAccountRemovesRecordAndIndexes(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	id, err := store.UpsertParentSession(ctx, "delete@example.com", "delete-secret", "workspace-delete")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteParentAccount(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ParentAccountByID(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	if mapped, err := store.client.HGet(ctx, store.key("parent:email_ids"), "delete@example.com").Result(); err != redis.Nil || mapped != "" {
		t.Fatalf("email index still exists: value=%q err=%v", mapped, err)
	}
	if mapped, err := store.client.HGet(ctx, store.key("parent:workspace_ids"), "workspace-delete").Result(); err != redis.Nil || mapped != "" {
		t.Fatalf("workspace index still exists: value=%q err=%v", mapped, err)
	}
	if score, err := store.client.ZScore(ctx, store.key("parent:index"), strconv.FormatInt(id, 10)).Result(); err != redis.Nil || score != 0 {
		t.Fatalf("sorted index still exists: score=%v err=%v", score, err)
	}
}

func TestStorePersistsJobsAndLogs(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	job := Job{ID: "job-1", Kind: "join", Name: "test", OutputDir: "Redis", Status: "queued", CreatedAt: nowISO()}
	if err := store.CreateJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendLog(context.Background(), job.ID, "line one"); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.GetJob(context.Background(), job.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Logs) != 1 || loaded.Logs[0] != "line one" {
		t.Fatalf("unexpected logs: %#v", loaded.Logs)
	}
}

func TestFilterAccountsWithoutWorkspaceSuccess(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	firstID, err := store.UpsertAccount(ctx, "done@example.com", "workspace-done", "done-token")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := store.UpsertAccount(ctx, "retry@example.com", "workspace-retry", "retry-token")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddJoinResult(ctx, JoinResult{
		JobID: "old-job", AccountID: firstID, Email: "done@example.com",
		WorkspaceID: "workspace-123", Status: "requested", CreatedAt: nowISO(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddJoinResult(ctx, JoinResult{
		JobID: "old-job", AccountID: secondID, Email: "retry@example.com",
		WorkspaceID: "workspace-123", Status: "failed", Error: "temporary", CreatedAt: nowISO(),
	}); err != nil {
		t.Fatal(err)
	}
	accounts, err := store.AccountsByIDs(ctx, []int64{firstID, secondID})
	if err != nil {
		t.Fatal(err)
	}
	eligible, skipped, err := store.FilterAccountsWithoutWorkspaceSuccess(ctx, accounts, "workspace-123")
	if err != nil {
		t.Fatal(err)
	}
	if len(eligible) != 1 || eligible[0].ID != secondID || len(skipped) != 1 || skipped[0].ID != firstID {
		t.Fatalf("unexpected filter result: eligible=%#v skipped=%#v", eligible, skipped)
	}
}

func TestStoreReturnsAccountDetailsWithoutToken(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	accountID, err := store.UpsertAccount(context.Background(), "detail@example.com", "workspace-detail", "secret-at")
	if err != nil {
		t.Fatal(err)
	}
	job := Job{ID: "join-detail", Kind: "join", Name: "join", OutputDir: "Redis", Status: "succeeded", CreatedAt: nowISO()}
	if err := store.CreateJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if err := store.AddJoinResult(context.Background(), JoinResult{
		JobID: "join-detail", AccountID: accountID, Email: "detail@example.com",
		WorkspaceID: "workspace-1", Status: "requested", CreatedAt: nowISO(),
	}); err != nil {
		t.Fatal(err)
	}
	details, err := store.ListAccountDetails(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(details) != 1 || details[0].StatusLabel != "申请已提交" {
		t.Fatalf("unexpected details: %#v", details)
	}
	profile, err := store.GetAccountProfile(context.Background(), accountID)
	if err != nil {
		t.Fatal(err)
	}
	if len(profile.History) != 1 || profile.History[0].WorkspaceID != "workspace-1" {
		t.Fatalf("unexpected history: %#v", profile.History)
	}
}

func TestAuthorizedSub2AccountIsEncryptedAndSelectable(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	accountID, err := store.UpsertAccount(ctx, "authorized@example.com", "workspace-authorized", "account-at")
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"name":"authorized@example.com","credentials":{"email":"authorized@example.com","access_token":"sub2-secret"}}`)
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-authorized", "authorized@example.com", raw, nowISO()); err != nil {
		t.Fatal(err)
	}
	fields, err := store.client.HGetAll(ctx, store.key("sub2:workspace:workspace-authorized")).Result()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fields["account_cipher"], "sub2-secret") {
		t.Fatal("sub2 account was stored in plaintext")
	}
	details, err := store.ListAccountDetails(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(details) != 1 || !details[0].Authorized {
		t.Fatalf("authorization status missing: %#v", details)
	}
	selected, missing, err := store.AuthorizedSub2AccountsByIDs(ctx, []int64{accountID})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 1 || len(missing) != 0 || !strings.Contains(string(selected[0]), "sub2-secret") {
		t.Fatalf("unexpected selection: accounts=%s missing=%v", selected, missing)
	}
}

func TestAuthorizedSub2AccountsAreScopedByWorkspace(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	firstID, err := store.UpsertAccount(ctx, "shared@example.com", "workspace-sub2-1", "account-1")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := store.UpsertAccount(ctx, "shared@example.com", "workspace-sub2-2", "account-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMailCredential(ctx, MailCredential{Email: "shared@example.com", Password: "mail-secret"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-sub2-1", "shared@example.com", []byte(`{"workspace":"one","secret":"sub2-one"}`), nowISO()); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-sub2-2", "shared@example.com", []byte(`{"workspace":"two","secret":"sub2-two"}`), nowISO()); err != nil {
		t.Fatal(err)
	}
	selected, missing, err := store.AuthorizedSub2AccountsByIDs(ctx, []int64{firstID, secondID})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 2 || len(missing) != 0 || !strings.Contains(string(selected[0]), "sub2-one") || !strings.Contains(string(selected[1]), "sub2-two") {
		t.Fatalf("workspace sub2 data collided: accounts=%s missing=%v", selected, missing)
	}
	if err := store.DeleteAccount(ctx, firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetMailCredential(ctx, "shared@example.com"); err != nil {
		t.Fatalf("shared mail credential was deleted with one workspace: %v", err)
	}
	selected, missing, err = store.AuthorizedSub2AccountsByIDs(ctx, []int64{secondID})
	if err != nil || len(selected) != 1 || len(missing) != 0 || !strings.Contains(string(selected[0]), "sub2-two") {
		t.Fatalf("remaining workspace sub2 was lost: accounts=%s missing=%v err=%v", selected, missing, err)
	}
}

func TestDeleteAccountRemovesCredentialsAuthorizationAndHistory(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	accountID, err := store.UpsertAccount(ctx, "remove@example.com", "workspace-remove", "account-secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertMailCredential(ctx, MailCredential{
		Email: "remove@example.com", Password: "mail-password", ClientID: "mail-client", RefreshToken: "mail-refresh",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAuthorizedSub2Account(ctx, "workspace-remove", "remove@example.com", []byte(`{"name":"remove@example.com","credentials":{"email":"remove@example.com","access_token":"sub2-secret"}}`), nowISO()); err != nil {
		t.Fatal(err)
	}
	if err := store.AddJoinResult(ctx, JoinResult{
		JobID: "delete-job", AccountID: accountID, Email: "remove@example.com",
		WorkspaceID: "workspace-delete", Status: "requested", CreatedAt: nowISO(),
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.DeleteAccount(ctx, accountID); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteAccount(ctx, accountID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found after deletion, got %v", err)
	}
	count, err := store.AccountCount(ctx)
	if err != nil || count != 0 {
		t.Fatalf("account index was not cleared: count=%d err=%v", count, err)
	}
	idValue := strconv.FormatInt(accountID, 10)
	for _, key := range []string{
		store.key("account:" + idValue),
		store.key("account:results:" + idValue),
		store.key("mail:remove@example.com"),
		store.key("sub2:workspace:workspace-remove"),
		store.key("result:1"),
	} {
		if exists, err := store.client.Exists(ctx, key).Result(); err != nil || exists != 0 {
			t.Fatalf("redis key still exists: key=%s exists=%d err=%v", key, exists, err)
		}
	}
	if _, err := store.client.HGet(ctx, store.key("account:email_ids"), "remove@example.com").Result(); err != redis.Nil {
		t.Fatalf("email account index still exists: %v", err)
	}
	if _, err := store.client.HGet(ctx, store.key("account:workspace_ids"), "workspace-remove").Result(); err != redis.Nil {
		t.Fatalf("workspace account index still exists: %v", err)
	}
	if _, err := store.client.HGet(ctx, store.key("account:latest_result"), idValue).Result(); err != redis.Nil {
		t.Fatalf("latest result index still exists: %v", err)
	}
	if _, err := store.client.ZScore(ctx, store.key("mail:index"), "remove@example.com").Result(); err != redis.Nil {
		t.Fatalf("mail index still exists: %v", err)
	}
}

func TestStoreHandlesConcurrentWrites(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	job := Job{ID: "concurrent-job", Kind: "join", Name: "concurrent", OutputDir: "Redis", Status: "queued", CreatedAt: nowISO()}
	if err := store.CreateJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}

	const workers = 100
	var wait sync.WaitGroup
	errorsFound := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wait.Add(2)
		go func(index int) {
			defer wait.Done()
			_, err := store.UpsertAccount(context.Background(), "same@example.com", "workspace-shared", "token-"+strconv.Itoa(index))
			errorsFound <- err
		}(i)
		go func(index int) {
			defer wait.Done()
			errorsFound <- store.AppendLog(context.Background(), job.ID, "line-"+strconv.Itoa(index))
		}(i)
	}
	wait.Wait()
	close(errorsFound)
	for err := range errorsFound {
		if err != nil {
			t.Fatal(err)
		}
	}
	count, err := store.AccountCount(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected one deduplicated account, got %d", count)
	}
	loaded, err := store.GetJob(context.Background(), job.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Logs) != workers {
		t.Fatalf("expected %d concurrent log lines, got %d", workers, len(loaded.Logs))
	}
}
