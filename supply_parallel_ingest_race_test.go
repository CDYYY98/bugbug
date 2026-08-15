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
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestParallelSupplyIngestRaceMatrix(t *testing.T) {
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
	resetSupplyUploadIntegrationData(t, database)
	defer resetSupplyUploadIntegrationData(t, database)

	productID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	const productCode = "test-parallel-ingest"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, enabled, created_at, updated_at)
		VALUES ($1, $2, 'Parallel ingest', 'sub2_bundle_v1', 500, true, $3, $3)
		ON CONFLICT (code) DO UPDATE SET fulfillment_kind = EXCLUDED.fulfillment_kind,
			enabled = true, updated_at = EXCLUDED.updated_at`, productID, productCode, now); err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database)
	repository.store = store
	alice := AdminActor{Username: "alice", Role: adminRoleOperator}
	bob := AdminActor{Username: "bob", Role: adminRoleOperator}

	t.Run("R-INGEST-01_same_key_same_payload", func(t *testing.T) {
		payload := supplyUploadIntegrationPayload(t, "ws-idem-same", "same@example.com", "v1")
		ndjson, count, err := teamSub2PayloadToNDJSON(payload)
		if err != nil {
			t.Fatal(err)
		}
		key := "race-01-" + strconv.FormatInt(now.UnixNano(), 10)
		var wg sync.WaitGroup
		results := make([]SupplyUploadBatch, 2)
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				results[index], errs[index] = repository.BeginParallelSupplyUpload(ctx, store, alice, ParallelSupplyStreamInput{
					ProductCode: productCode, SourceFilename: "same.ndjson", ServiceExpiresAt: now.Add(time.Hour),
					IdempotencyKey: key, DeclaredCount: count, DeclaredBytes: int64(len(ndjson)),
					ContentSHA256: contentHashHex(ndjson), ContentLength: int64(len(ndjson)),
					Body: bytes.NewReader(ndjson),
				}, now)
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("upload %d: %v", i, err)
			}
		}
		if results[0].PublicID == "" || results[0].PublicID != results[1].PublicID {
			t.Fatalf("expected one batch, got %q and %q", results[0].PublicID, results[1].PublicID)
		}
		batch, err := repository.WaitSupplyUploadBatch(ctx, results[0].PublicID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if batch.Inserted+batch.Updated+batch.Duplicates+batch.Rejected != batch.Total {
			t.Fatalf("count invariant broken: %#v", batch)
		}
	})

	t.Run("R-INGEST-02_same_key_different_payload", func(t *testing.T) {
		payloadA := supplyUploadIntegrationPayload(t, "ws-idem-diff-a", "a@example.com", "v1")
		payloadB := supplyUploadIntegrationPayload(t, "ws-idem-diff-b", "b@example.com", "v1")
		ndjsonA, countA, err := teamSub2PayloadToNDJSON(payloadA)
		if err != nil {
			t.Fatal(err)
		}
		ndjsonB, countB, err := teamSub2PayloadToNDJSON(payloadB)
		if err != nil {
			t.Fatal(err)
		}
		if countA != countB || len(ndjsonA) != len(ndjsonB) {
			t.Fatalf("test payload metadata differs: count %d/%d bytes %d/%d", countA, countB, len(ndjsonA), len(ndjsonB))
		}
		key := "race-02-" + strconv.FormatInt(now.UnixNano(), 10)
		first, err := repository.BeginParallelSupplyUpload(ctx, store, alice, ParallelSupplyStreamInput{
			ProductCode: productCode, SourceFilename: "a.ndjson", ServiceExpiresAt: now.Add(time.Hour),
			IdempotencyKey: key, DeclaredCount: countA, DeclaredBytes: int64(len(ndjsonA)),
			ContentSHA256: contentHashHex(ndjsonA), ContentLength: int64(len(ndjsonA)),
			Body: bytes.NewReader(ndjsonA),
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repository.WaitSupplyUploadBatch(ctx, first.PublicID, time.Minute); err != nil {
			t.Fatal(err)
		}
		_, err = repository.BeginParallelSupplyUpload(ctx, store, alice, ParallelSupplyStreamInput{
			ProductCode: productCode, SourceFilename: "b.ndjson", ServiceExpiresAt: now.Add(time.Hour),
			IdempotencyKey: key, DeclaredCount: countB, DeclaredBytes: int64(len(ndjsonB)),
			ContentSHA256: contentHashHex(ndjsonB), ContentLength: int64(len(ndjsonB)),
			Body: bytes.NewReader(ndjsonB),
		}, now)
		if !errors.Is(err, ErrSupplyUploadIdempotencyConflict) {
			t.Fatalf("error = %v, want idempotency conflict", err)
		}
	})

	t.Run("staging_batch_replays_existing", func(t *testing.T) {
		key := "race-stage-resume-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		input := ParallelSupplyStreamInput{
			ProductCode: productCode, SourceFilename: "resume.ndjson", ServiceExpiresAt: now.Add(time.Hour),
			IdempotencyKey: key, DeclaredCount: 1, DeclaredBytes: 100,
		}
		requestHash := contentHashHex([]byte("resume-request"))
		first, existed, err := repository.createOrLoadIdempotentUploadBatch(
			ctx, "alice", productCode, input.SourceFilename, requestHash, key, input, now)
		if err != nil {
			t.Fatal(err)
		}
		if existed {
			t.Fatal("new batch unexpectedly existed")
		}
		if _, err := database.pool.Exec(ctx, `
			UPDATE supply_upload_batches SET state = 'staging' WHERE id = $1::uuid`, first.ID); err != nil {
			t.Fatal(err)
		}
		resumed, existed, err := repository.createOrLoadIdempotentUploadBatch(
			ctx, "alice", productCode, input.SourceFilename, requestHash, key, input, now)
		if err != nil {
			t.Fatal(err)
		}
		if !existed || resumed.ID != first.ID {
			t.Fatalf("staging replay = %#v existed=%t, want existing batch", resumed, existed)
		}
	})

	t.Run("inflight_batch_rejects_known_hash_conflict", func(t *testing.T) {
		key := "race-inflight-hash-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		input := ParallelSupplyStreamInput{
			ProductCode: productCode, SourceFilename: "inflight.ndjson", ServiceExpiresAt: now.Add(time.Hour),
			IdempotencyKey: key, DeclaredCount: 1, DeclaredBytes: 100,
			ContentSHA256: contentHashHex([]byte("first payload")),
		}
		first, existed, err := repository.createOrLoadIdempotentUploadBatch(
			ctx, "alice", productCode, input.SourceFilename, contentHashHex([]byte(key)), key, input, now)
		if err != nil || existed {
			t.Fatalf("create in-flight batch = %#v existed=%t err=%v", first, existed, err)
		}
		input.ContentSHA256 = contentHashHex([]byte("different payload"))
		_, _, err = repository.createOrLoadIdempotentUploadBatch(
			ctx, "alice", productCode, input.SourceFilename, contentHashHex([]byte(key)), key, input, now)
		if !errors.Is(err, ErrSupplyUploadIdempotencyConflict) {
			t.Fatalf("in-flight hash conflict = %v, want ErrSupplyUploadIdempotencyConflict", err)
		}
	})

	t.Run("inflight_replay_bypasses_full_admission", func(t *testing.T) {
		key := "race-inflight-admission-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		input := ParallelSupplyStreamInput{
			ProductCode: productCode, SourceFilename: "admission.ndjson", ServiceExpiresAt: now.Add(time.Hour),
			IdempotencyKey: key, DeclaredCount: 1, DeclaredBytes: 100,
			ContentSHA256: contentHashHex([]byte("admission payload")),
		}
		first, existed, err := repository.createOrLoadIdempotentUploadBatch(
			ctx, "alice", productCode, input.SourceFilename, contentHashHex([]byte(key)), key, input, now)
		if err != nil || existed {
			t.Fatalf("create admission batch = %#v existed=%t err=%v", first, existed, err)
		}
		runtime := repository.ensureSupplyIngestRuntime()
		if runtime == nil || !runtime.admission.TryAcquire(runtime.cfg.AdmissionMaxWeight) {
			t.Fatal("could not saturate supply admission gate")
		}
		defer runtime.admission.Release(runtime.cfg.AdmissionMaxWeight)
		replayed, err := repository.BeginParallelSupplyUpload(ctx, store, alice, input, now)
		if err != nil || replayed.ID != first.ID {
			t.Fatalf("admission-saturated replay = %#v err=%v, want existing batch", replayed, err)
		}
	})

	t.Run("dead_shard_fails_batch", func(t *testing.T) {
		key := "race-dead-shard-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		input := ParallelSupplyStreamInput{
			ProductCode: productCode, SourceFilename: "dead.ndjson", ServiceExpiresAt: now.Add(time.Hour),
			IdempotencyKey: key, DeclaredCount: 1, DeclaredBytes: 100,
		}
		batch, _, err := repository.createOrLoadIdempotentUploadBatch(
			ctx, "alice", productCode, input.SourceFilename, contentHashHex([]byte(key)), key, input, now)
		if err != nil {
			t.Fatal(err)
		}
		shardID, err := newSupplyID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			UPDATE supply_upload_batches SET state = 'processing' WHERE id = $1::uuid`, batch.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO supply_upload_shards(
				id, batch_id, shard_key, state, attempt_count, item_count,
				inserted_count, updated_count, duplicate_count, rejected_count,
				version, created_at, updated_at)
			VALUES ($2, $1::uuid, 0, 'processing', 20, 1, 0, 0, 0, 0, 1, $3, $3)`,
			batch.ID, shardID, now); err != nil {
			t.Fatal(err)
		}
		if err := repository.requeueSupplyUploadShard(ctx, shardID, 1, errors.New("permanent finalise failure"), now); err != nil {
			t.Fatal(err)
		}
		failed, err := repository.loadSupplyUploadBatchByID(ctx, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if failed.State != supplyUploadBatchStateFailed || failed.ErrorCode != "shard_dead" {
			t.Fatalf("dead shard batch = %#v", failed)
		}
	})

	t.Run("R-INGEST-03_same_identity_two_batches", func(t *testing.T) {
		payload := supplyUploadIntegrationPayload(t, "ws-race-identity", "race@example.com", "v1")
		var wg sync.WaitGroup
		results := make([]SupplyUploadBatch, 2)
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				results[index], errs[index] = repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
					ProductCode: productCode, SourceFilename: fmt.Sprintf("race-%d.json", index),
					ServiceExpiresAt: now.Add(time.Hour), Payload: payload,
				}, now)
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("import %d: %v", i, err)
			}
		}
		var units int
		if err := database.pool.QueryRow(ctx, `
			SELECT COUNT(*)::integer FROM supply_units unit
			JOIN supply_identities identity ON identity.id = unit.identity_id
			WHERE identity.workspace_external_id = 'ws-race-identity'
			  AND identity.canonical_email_normalized = 'race@example.com'
			  AND unit.status <> 'retired'`).Scan(&units); err != nil {
			t.Fatal(err)
		}
		if units != 1 {
			t.Fatalf("expected one sellable unit, got %d", units)
		}
	})

	t.Run("R-INGEST-06_staging_not_sellable_until_ready", func(t *testing.T) {
		payload := supplyUploadIntegrationPayload(t, "ws-stage-ready", "stage@example.com", "v1")
		batch, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
			ProductCode: productCode, SourceFilename: "stage.json",
			ServiceExpiresAt: now.Add(time.Hour), Payload: payload,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if batch.State != supplyUploadBatchStateCompleted && batch.State != supplyUploadBatchStateCompletedWithRejections {
			t.Fatalf("batch state = %q", batch.State)
		}
		var ready int
		if err := database.pool.QueryRow(ctx, `
			SELECT COUNT(*)::integer FROM supply_units unit
			JOIN supply_identities identity ON identity.id = unit.identity_id
			WHERE identity.workspace_external_id = 'ws-stage-ready'
			  AND unit.status = 'ready'`).Scan(&ready); err != nil {
			t.Fatal(err)
		}
		if ready != 1 {
			t.Fatalf("ready units = %d", ready)
		}
		secrets, err := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef("ws-stage-ready", "stage@example.com")})
		if err != nil || len(secrets) != 1 {
			t.Fatalf("ready secret missing: %v %#v", err, secrets)
		}
	})

	t.Run("R-INGEST-12_operator_conflict", func(t *testing.T) {
		payload := supplyUploadIntegrationPayload(t, "ws-owner", "owner@example.com", "v1")
		if _, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
			ProductCode: productCode, SourceFilename: "owner-alice.json",
			ServiceExpiresAt: now.Add(time.Hour), Payload: payload,
		}, now); err != nil {
			t.Fatal(err)
		}
		foreign, err := repository.ImportSupplyUpload(ctx, store, bob, SupplyUploadInput{
			ProductCode: productCode, SourceFilename: "owner-bob.json",
			ServiceExpiresAt: now.Add(time.Hour), Payload: payload,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if foreign.Rejected != 1 || foreign.Inserted != 0 {
			t.Fatalf("foreign batch = %#v", foreign)
		}
	})

	t.Run("owner_empty_rejects", func(t *testing.T) {
		payload := supplyUploadIntegrationPayload(t, "ws-owner-empty", "owner-empty@example.com", "v1")
		if _, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
			ProductCode: productCode, SourceFilename: "owner-empty-seed.json",
			ServiceExpiresAt: now.Add(time.Hour), Payload: payload,
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			UPDATE supply_identities
			SET owner_operator = NULL
			WHERE workspace_external_id = 'ws-owner-empty'
			  AND canonical_email_normalized = 'owner-empty@example.com'`); err != nil {
			t.Fatal(err)
		}
		ndjson, count, err := teamSub2PayloadToNDJSON(payload)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.BeginParallelSupplyUpload(ctx, store, alice, ParallelSupplyStreamInput{
			ProductCode: productCode, SourceFilename: "owner-empty.ndjson", ServiceExpiresAt: now.Add(time.Hour),
			IdempotencyKey: "owner-empty-" + strconv.FormatInt(time.Now().UnixNano(), 10),
			DeclaredCount:  count, DeclaredBytes: int64(len(ndjson)), ContentLength: int64(len(ndjson)),
			ContentSHA256: contentHashHex(ndjson), Body: bytes.NewReader(ndjson),
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := repository.WaitSupplyUploadBatch(ctx, created.PublicID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if batch.Rejected != 1 || batch.Inserted != 0 || batch.Updated != 0 {
			t.Fatalf("empty-owner batch = %#v", batch)
		}
	})

	t.Run("in_file_duplicate_classification", func(t *testing.T) {
		payload := supplyUploadIntegrationPayload(t, "ws-in-file-duplicate", "in-file-duplicate@example.com", "v1")
		var envelope struct {
			Accounts []json.RawMessage `json:"accounts"`
		}
		if err := json.Unmarshal(payload, &envelope); err != nil {
			t.Fatal(err)
		}
		envelope.Accounts = append(envelope.Accounts, append(json.RawMessage(nil), envelope.Accounts[0]...))
		payload, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		ndjson, count, err := teamSub2PayloadToNDJSON(payload)
		if err != nil {
			t.Fatal(err)
		}
		created, err := repository.BeginParallelSupplyUpload(ctx, store, alice, ParallelSupplyStreamInput{
			ProductCode: productCode, SourceFilename: "in-file-duplicate.ndjson", ServiceExpiresAt: now.Add(time.Hour),
			IdempotencyKey: "in-file-duplicate-" + strconv.FormatInt(time.Now().UnixNano(), 10),
			DeclaredCount:  count, DeclaredBytes: int64(len(ndjson)), ContentLength: int64(len(ndjson)),
			ContentSHA256: contentHashHex(ndjson), Body: bytes.NewReader(ndjson),
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := repository.WaitSupplyUploadBatch(ctx, created.PublicID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if batch.Inserted != 1 || batch.Duplicates != 1 || batch.Updated != 0 || batch.Rejected != 0 {
			t.Fatalf("in-file duplicate batch = %#v", batch)
		}
	})

	t.Run("R-INGEST-17_rejects_stale_credential_replay", func(t *testing.T) {
		const workspaceID = "ws-stale-credential"
		const email = "stale@example.com"
		withExpiry := func(version string, expiresAt time.Time) []byte {
			t.Helper()
			var envelope struct {
				Accounts []map[string]any `json:"accounts"`
			}
			if err := json.Unmarshal(supplyUploadIntegrationPayload(t, workspaceID, email, version), &envelope); err != nil {
				t.Fatal(err)
			}
			envelope.Accounts[0]["credentials"].(map[string]any)["expires_at"] = expiresAt.Unix()
			payload, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			return payload
		}
		upload := func(version string, expiresAt time.Time) SupplyUploadBatch {
			t.Helper()
			ndjson, count, err := teamSub2PayloadToNDJSON(withExpiry(version, expiresAt))
			if err != nil {
				t.Fatal(err)
			}
			created, err := repository.BeginParallelSupplyUpload(ctx, store, alice, ParallelSupplyStreamInput{
				ProductCode: productCode, SourceFilename: "stale-" + version + ".ndjson",
				ServiceExpiresAt: now.Add(time.Hour),
				IdempotencyKey:   "stale-" + version + "-" + strconv.FormatInt(time.Now().UnixNano(), 10),
				DeclaredCount:    count, DeclaredBytes: int64(len(ndjson)), ContentLength: int64(len(ndjson)),
				ContentSHA256: contentHashHex(ndjson), Body: bytes.NewReader(ndjson),
			}, now)
			if err != nil {
				t.Fatal(err)
			}
			batch, err := repository.WaitSupplyUploadBatch(ctx, created.PublicID, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			return batch
		}

		olderExpiry := now.Add(12 * time.Hour).Truncate(time.Second)
		newerExpiry := now.Add(24 * time.Hour).Truncate(time.Second)
		if batch := upload("v1", olderExpiry); batch.Inserted != 1 {
			t.Fatalf("initial batch = %#v", batch)
		}
		if batch := upload("v2", newerExpiry); batch.Updated != 1 {
			t.Fatalf("refresh batch = %#v", batch)
		}
		if batch := upload("v1", olderExpiry); batch.Rejected != 1 || batch.Updated != 0 {
			t.Fatalf("stale replay batch = %#v", batch)
		}

		var activeExpiry time.Time
		if err := database.pool.QueryRow(ctx, `
			SELECT revision.expires_at
			FROM supply_credential_revisions revision
			JOIN supply_identities identity ON identity.id = revision.identity_id
			WHERE identity.workspace_external_id = $1
			  AND identity.canonical_email_normalized = $2
			  AND revision.revoked_at IS NULL`, workspaceID, email).Scan(&activeExpiry); err != nil {
			t.Fatal(err)
		}
		if !activeExpiry.Equal(newerExpiry) {
			t.Fatalf("active credential expiry = %s want %s", activeExpiry, newerExpiry)
		}
	})

	t.Run("R-INGEST-18_partial_rejects_rest_ready", func(t *testing.T) {
		good := supplyUploadIntegrationPayload(t, "ws-partial-good", "good@example.com", "v1")
		var envelope struct {
			Accounts []json.RawMessage `json:"accounts"`
		}
		if err := json.Unmarshal(good, &envelope); err != nil {
			t.Fatal(err)
		}
		envelope.Accounts = append(envelope.Accounts, json.RawMessage(`{"credentials":{"access_token":"","email":"bad@example.com"}}`))
		payload, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := repository.ImportSupplyUpload(ctx, store, alice, SupplyUploadInput{
			ProductCode: productCode, SourceFilename: "partial.json",
			ServiceExpiresAt: now.Add(time.Hour), Payload: payload,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if batch.Total != 2 || batch.Rejected != 1 || batch.Inserted != 1 {
			t.Fatalf("partial batch = %#v", batch)
		}
		if batch.Total != batch.Inserted+batch.Updated+batch.Duplicates+batch.Rejected {
			t.Fatalf("count equality failed: %#v", batch)
		}
	})

	t.Run("protocol_upgrade_and_admission_codes", func(t *testing.T) {
		response := httptest.NewRecorder()
		writeSupplyUploadClientError(response, ErrSupplyUploadProtocolUpgrade)
		if response.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("status = %d", response.Code)
		}
		response = httptest.NewRecorder()
		writeSupplyUploadClientError(response, ErrSupplyUploadAdmissionRejected)
		if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") == "" {
			t.Fatalf("admission response = %d retry=%q", response.Code, response.Header().Get("Retry-After"))
		}
	})
}

func TestParallelSupplyIngestConfigAndShardKey(t *testing.T) {
	cfg := loadParallelSupplyConfig()
	if cfg.ParseWorkers < 1 || cfg.FinaliserWorkers < 1 || cfg.ShardCount < 1 {
		t.Fatalf("invalid defaults: %#v", cfg)
	}
	a := supplyIdentityShardKey("ws-a", "a@example.com", 8)
	b := supplyIdentityShardKey("ws-a", "a@example.com", 8)
	if a != b || a < 0 || a >= 8 {
		t.Fatalf("shard key unstable: %d %d", a, b)
	}
	if supplyAdmissionWeight(256<<20, 10000) < 4 {
		t.Fatalf("large batch must consume full admission weight")
	}
}
