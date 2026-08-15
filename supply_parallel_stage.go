package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/jackc/pgx/v5"
	"github.com/klauspost/compress/zstd"
)

type ParallelSupplyStreamInput struct {
	ProductCode      string
	SourceFilename   string
	ServiceExpiresAt time.Time
	IdempotencyKey   string
	DeclaredCount    int
	DeclaredBytes    int64
	ContentSHA256    string
	ContentLength    int64
	ContentEncoding  string
	Body             io.Reader
	DryRun           bool
}

type supplyStagingRecord struct {
	ID                    string
	BatchID               string
	ItemIndex             int
	ShardKey              int
	WorkspaceID           string
	Email                 string
	PlanType              string
	CredentialFingerprint string
	CredentialExpiresAt   *time.Time
	SecretRef             string
	ValidationCode        string
	RejectReason          string
	Status                string
	CreatedAt             time.Time
	accountJSON           []byte
}

func parseTeamSub2AccountRaw(index int, raw json.RawMessage) SupplyUploadAccountCandidate {
	item := SupplyUploadAccountCandidate{Index: index}
	var account struct {
		Credentials supplyUploadCredentials `json:"credentials"`
	}
	if err := json.Unmarshal(raw, &account); err != nil {
		item.RejectReason = "account must be a JSON object with credentials"
		return item
	}
	credentials := account.Credentials
	token := strings.TrimSpace(credentials.AccessToken)
	if len(token) >= 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	if token == "" {
		item.RejectReason = "credentials.access_token is required"
		return item
	}
	workspaceID, err := workspaceIDFromSupplyToken(token)
	if err != nil {
		item.RejectReason = err.Error()
		return item
	}
	item.WorkspaceID = workspaceID

	email := normalizedEmail(credentials.Email)
	tokenEmail, tokenEmailErr := EmailFromAccessToken(token)
	if email == "" && tokenEmailErr == nil {
		email = normalizedEmail(tokenEmail)
	}
	if email == "" {
		item.RejectReason = "credentials.email is required"
		return item
	}
	if normalized, err := normalizeCustomerEmail(email); err != nil {
		item.RejectReason = "credentials.email is invalid"
		return item
	} else {
		email = normalized
	}
	if tokenEmailErr == nil && normalizedEmail(tokenEmail) != email {
		item.RejectReason = "credentials.email does not match access_token"
		return item
	}

	canonical := make([]byte, 0, len(raw))
	canonical = append(canonical, raw...)
	if compacted := new(bytes.Buffer); json.Compact(compacted, raw) == nil {
		canonical = []byte(compacted.String())
	}
	item.Email = email
	item.PlanType = strings.TrimSpace(credentials.PlanType)
	if len(item.PlanType) > 120 {
		item.PlanType = item.PlanType[:120]
	}
	item.CredentialExpiresAt = parseSupplyCredentialExpiry(credentials.ExpiresAt)
	item.CredentialFingerprint = supplyCredentialFingerprint(token, credentials.RefreshToken, credentials.IDToken)
	item.accessToken = token
	item.accountJSON = canonical
	return item
}

func supplyIdentityShardKey(workspaceID, email string, shardCount int) int {
	if shardCount < 1 {
		shardCount = 1
	}
	sum := xxhash.Sum64String(strings.TrimSpace(workspaceID) + "|" + strings.ToLower(strings.TrimSpace(email)))
	return int(sum % uint64(shardCount))
}

func openSupplyUploadBody(encoding string, body io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity", "none":
		return body, nil
	case "zstd":
		decoder, err := zstd.NewReader(body)
		if err != nil {
			return nil, invalidSupplyUploadInput(fmt.Errorf("open zstd body: %w", err))
		}
		return decoder, nil
	default:
		return nil, invalidSupplyUploadInput(errors.New("unsupported Content-Encoding"))
	}
}

type countingHasher struct {
	reader io.Reader
	hash   hash.Hash
	n      int64
}

func (c *countingHasher) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	if n > 0 {
		c.n += int64(n)
		_, _ = c.hash.Write(p[:n])
	}
	return n, err
}

func (repository *CustomerRepository) ensureSupplyIngestRuntime() *supplyIngestRuntime {
	if repository == nil {
		return nil
	}
	repository.ingestOnce.Do(func() {
		repository.ingest = newSupplyIngestRuntime(loadParallelSupplyConfig())
	})
	return repository.ingest
}

func (repository *CustomerRepository) BeginParallelSupplyUpload(ctx context.Context, store *Store, actor AdminActor, input ParallelSupplyStreamInput, now time.Time) (SupplyUploadBatch, error) {
	if !actor.can(adminRoleOperator) {
		return SupplyUploadBatch{}, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return SupplyUploadBatch{}, errors.New("customer repository is not initialized")
	}
	if store == nil || store.client == nil || store.aead == nil {
		return SupplyUploadBatch{}, errors.New("credential store is not initialized")
	}
	runtime := repository.ensureSupplyIngestRuntime()
	if runtime == nil || !runtime.cfg.Enabled {
		return SupplyUploadBatch{}, ErrSupplyUploadDisabled
	}
	now = now.UTC()
	input.ServiceExpiresAt = input.ServiceExpiresAt.UTC().Truncate(time.Microsecond)
	productCode := strings.ToLower(strings.TrimSpace(input.ProductCode))
	if productCode == "" || len(productCode) > 80 {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("product_code is required"))
	}
	if !input.ServiceExpiresAt.After(now) {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("service_expires_at must be in the future"))
	}
	idempotencyKey := strings.TrimSpace(input.IdempotencyKey)
	if idempotencyKey == "" || len(idempotencyKey) > 200 {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("Idempotency-Key is required"))
	}
	if input.DeclaredCount < 1 || input.DeclaredCount > maxSupplyUploadAccounts {
		return SupplyUploadBatch{}, ErrSupplyUploadTooManyAccounts
	}
	if input.DeclaredBytes < 1 || input.DeclaredBytes > maxSupplyUploadPayloadBytes {
		return SupplyUploadBatch{}, ErrSupplyUploadPayloadTooLarge
	}
	operator := strings.ToLower(strings.TrimSpace(actor.Username))
	if operator == "" {
		return SupplyUploadBatch{}, ErrAdminForbidden
	}
	filename := path.Base(strings.ReplaceAll(strings.TrimSpace(input.SourceFilename), "\\", "/"))
	if filename == "" || filename == "." || filename == "/" {
		filename = "team-sub2.ndjson"
	}
	if len(filename) > 255 {
		filename = filename[:255]
	}
	if existing, loadErr := repository.loadSupplyUploadBatchByPublicOrID(ctx, "", operator, idempotencyKey); loadErr == nil {
		checked, _, checkErr := checkExistingIdempotentUploadBatch(existing, productCode, idempotencyKey, input)
		return checked, checkErr
	} else if !errors.Is(loadErr, pgx.ErrNoRows) {
		return SupplyUploadBatch{}, fmt.Errorf("load idempotent upload batch: %w", loadErr)
	}

	admitBytes := input.DeclaredBytes
	switch strings.ToLower(strings.TrimSpace(input.ContentEncoding)) {
	case "", "identity", "none":
		if input.ContentLength > admitBytes {
			admitBytes = input.ContentLength
		}
	}
	weight := supplyAdmissionWeight(admitBytes, input.DeclaredCount)
	if used, err := store.RedisUsedMemoryBytes(ctx); err == nil && used >= runtime.cfg.RedisMemoryAdmit {
		return SupplyUploadBatch{}, ErrSupplyUploadAdmissionRejected
	}
	if !runtime.admission.TryAcquire(weight) {
		return SupplyUploadBatch{}, ErrSupplyUploadAdmissionRejected
	}
	releaseAdmission := true
	defer func() {
		if releaseAdmission {
			runtime.admission.Release(weight)
		}
	}()

	var fulfillmentKind string
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT fulfillment_kind
		FROM customer_products
		WHERE code = $1 AND enabled`, productCode).Scan(&fulfillmentKind); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("product is unavailable"))
		}
		return SupplyUploadBatch{}, fmt.Errorf("load upload product: %w", err)
	}
	if fulfillmentKind != "sub2_bundle_v1" {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("product does not accept team-sub2 accounts"))
	}

	requestSeed := fmt.Sprintf("%s|%s|%s|%d|%d|%s",
		operator, productCode, input.ServiceExpiresAt.UTC().Format(time.RFC3339Nano),
		input.DeclaredCount, input.DeclaredBytes, idempotencyKey)
	// Body hash is filled after stream; provisional hash uses declared metadata.
	provisionalHash := contentHashHex([]byte(requestSeed))

	batch, existed, err := repository.createOrLoadIdempotentUploadBatch(ctx, operator, productCode, filename, provisionalHash, idempotencyKey, input, now)
	if err != nil {
		return SupplyUploadBatch{}, err
	}
	if existed {
		return batch, nil
	}
	runtime.admissionHold(batch.ID, weight)
	releaseAdmission = false
	releaseBatchOnReturn := true
	defer func() {
		if releaseBatchOnReturn {
			runtime.admissionReleaseBatch(batch.ID)
		}
	}()

	stageLockKey := "supply-upload-stage:" + batch.ID
	var staged SupplyUploadBatch
	if leaseErr := repository.withMutationLease(ctx, stageLockKey, batch.ID, func(lockCtx context.Context) error {
		current, loadErr := repository.loadSupplyUploadBatchByID(lockCtx, batch.ID)
		if loadErr != nil {
			return loadErr
		}
		switch current.State {
		case supplyUploadBatchStateProcessing, supplyUploadBatchStateCompleted, supplyUploadBatchStateCompletedWithRejections, supplyUploadBatchStateFailed:
			if supplied := strings.ToLower(strings.TrimSpace(input.ContentSHA256)); supplied != "" &&
				current.SourceSHA256 != "" && !strings.EqualFold(current.SourceSHA256, supplied) {
				return ErrSupplyUploadIdempotencyConflict
			}
			staged = current
			return nil
		}
		if stageErr := repository.stageParallelSupplyStream(lockCtx, store, runtime, batch, input, now); stageErr != nil {
			if cause := context.Cause(lockCtx); errors.Is(cause, ErrRuntimeLeaseLost) {
				return cause
			}
			failCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = repository.failSupplyUploadBatch(failCtx, batch.ID, "stage_failed", stageErr.Error(), input.ContentSHA256, now)
			return stageErr
		}
		loaded, loadErr := repository.loadSupplyUploadBatchByID(lockCtx, batch.ID)
		if loadErr != nil {
			return loadErr
		}
		staged = loaded
		return nil
	}); leaseErr != nil {
		return SupplyUploadBatch{}, leaseErr
	}
	if staged.ID != "" && (staged.State == supplyUploadBatchStateProcessing || staged.State == supplyUploadBatchStateCompleted || staged.State == supplyUploadBatchStateCompletedWithRejections || staged.State == supplyUploadBatchStateFailed) {
		return staged, nil
	}
	releaseBatchOnReturn = false
	runtime.signal()
	if staged.ID != "" {
		return staged, nil
	}
	return repository.loadSupplyUploadBatchByID(ctx, batch.ID)
}

func (repository *CustomerRepository) createOrLoadIdempotentUploadBatch(ctx context.Context, operator, productCode, filename, requestHash, idempotencyKey string, input ParallelSupplyStreamInput, now time.Time) (SupplyUploadBatch, bool, error) {
	var existingID string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT id::text
		FROM supply_upload_batches
		WHERE operator_username = $1 AND idempotency_key = $2`, operator, idempotencyKey).Scan(&existingID)
	if err == nil {
		batch, loadErr := repository.loadSupplyUploadBatchByID(ctx, existingID)
		if loadErr != nil {
			return SupplyUploadBatch{}, false, loadErr
		}
		return checkExistingIdempotentUploadBatch(batch, productCode, idempotencyKey, input)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return SupplyUploadBatch{}, false, fmt.Errorf("load idempotent upload batch: %w", err)
	}

	batchID, err := newSupplyID()
	if err != nil {
		return SupplyUploadBatch{}, false, err
	}
	publicID := "upl_" + strings.ReplaceAll(batchID, "-", "")
	provisionalDigest := strings.ToLower(strings.TrimSpace(input.ContentSHA256))
	if provisionalDigest == "" {
		provisionalDigest = contentHashHex([]byte("pending|" + idempotencyKey + "|" + batchID))
	}
	_, err = repository.database.pool.Exec(ctx, `
		INSERT INTO supply_upload_batches(
			id, public_id, operator_username, product_code, source_filename, source_sha256,
			service_expires_at, total_count, inserted_count, updated_count, duplicate_count,
			rejected_count, created_at, updated_at, state, idempotency_key, request_hash,
			declared_count, received_count, staged_count, processed_count, ready_count,
			source_bytes, content_encoding, started_at, version)
		VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, 0, 0, 0, 0,
			0, $8, $8, $9, $10, $11,
			$12, 0, 0, 0, 0,
			$13, $14, $8, 1)`,
		batchID, publicID, operator, productCode, filename, provisionalDigest, input.ServiceExpiresAt.UTC(), now,
		supplyUploadBatchStateReceiving, idempotencyKey, requestHash,
		input.DeclaredCount, input.DeclaredBytes, strings.TrimSpace(input.ContentEncoding))
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "supply_upload_batches_operator_idempotency_uq") {
			batch, loadErr := repository.loadSupplyUploadBatchByPublicOrID(ctx, "", operator, idempotencyKey)
			if loadErr != nil {
				return SupplyUploadBatch{}, false, loadErr
			}
			return checkExistingIdempotentUploadBatch(batch, productCode, idempotencyKey, input)
		}
		return SupplyUploadBatch{}, false, fmt.Errorf("create supply upload batch: %w", err)
	}
	return SupplyUploadBatch{
		ID:               batchID,
		PublicID:         publicID,
		State:            supplyUploadBatchStateReceiving,
		Operator:         operator,
		ProductCode:      productCode,
		SourceFilename:   filename,
		SourceSHA256:     provisionalDigest,
		ServiceExpiresAt: input.ServiceExpiresAt.UTC(),
		DeclaredCount:    input.DeclaredCount,
		SourceBytes:      input.DeclaredBytes,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, false, nil
}

func checkExistingIdempotentUploadBatch(batch SupplyUploadBatch, productCode, idempotencyKey string, input ParallelSupplyStreamInput) (SupplyUploadBatch, bool, error) {
	if batch.DeclaredCount != input.DeclaredCount ||
		batch.SourceBytes != input.DeclaredBytes ||
		batch.ProductCode != productCode ||
		!batch.ServiceExpiresAt.Equal(input.ServiceExpiresAt.UTC()) {
		return SupplyUploadBatch{}, false, ErrSupplyUploadIdempotencyConflict
	}
	suppliedHash := strings.ToLower(strings.TrimSpace(input.ContentSHA256))
	knownSourceHash := strings.ToLower(strings.TrimSpace(batch.SourceSHA256))
	pendingHash := contentHashHex([]byte("pending|" + idempotencyKey + "|" + batch.ID))
	if strings.EqualFold(knownSourceHash, pendingHash) {
		knownSourceHash = ""
	}
	if suppliedHash != "" && knownSourceHash != "" && !strings.EqualFold(knownSourceHash, suppliedHash) {
		return SupplyUploadBatch{}, false, ErrSupplyUploadIdempotencyConflict
	}
	return batch, true, nil
}

func (repository *CustomerRepository) stageParallelSupplyStream(ctx context.Context, store *Store, runtime *supplyIngestRuntime, batch SupplyUploadBatch, input ParallelSupplyStreamInput, now time.Time) error {
	if _, err := repository.database.pool.Exec(ctx, `
		DELETE FROM supply_upload_shards WHERE batch_id = $1::uuid`, batch.ID); err != nil {
		return fmt.Errorf("reset upload shards: %w", err)
	}
	if _, err := repository.database.pool.Exec(ctx, `
		DELETE FROM supply_upload_staging WHERE batch_id = $1::uuid`, batch.ID); err != nil {
		return fmt.Errorf("reset upload staging: %w", err)
	}
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE supply_upload_batches
		SET state = $2, updated_at = $3, error_code = NULL, error_message = NULL
		WHERE id = $1::uuid AND state IN ($4, $2)`, batch.ID, supplyUploadBatchStateStaging, now, supplyUploadBatchStateReceiving); err != nil {
		return fmt.Errorf("mark batch staging: %w", err)
	}

	body, err := openSupplyUploadBody(input.ContentEncoding, input.Body)
	if err != nil {
		return err
	}
	if closer, ok := body.(*zstd.Decoder); ok {
		defer closer.Close()
	}
	hasher := &countingHasher{reader: body, hash: sha256.New()}
	limited := io.LimitReader(hasher, maxSupplyUploadPayloadBytes+1)

	type parseJob struct {
		index int
		raw   json.RawMessage
	}
	parseJobs := make(chan parseJob, runtime.cfg.ParseWorkers*2)
	staged := make(chan supplyStagingRecord, runtime.cfg.CopyChunkRows*2)
	secretJobs := make(chan supplyStagingRecord, runtime.cfg.RedisPipelineItems*2)

	var parseErr atomic.Value
	setErr := func(err error) {
		if err == nil {
			return
		}
		parseErr.CompareAndSwap(nil, err)
	}

	var parseWG sync.WaitGroup
	for worker := 0; worker < runtime.cfg.ParseWorkers; worker++ {
		parseWG.Add(1)
		go func() {
			defer parseWG.Done()
			for job := range parseJobs {
				if parseErr.Load() != nil {
					continue
				}
				candidate := parseTeamSub2AccountRaw(job.index, job.raw)
				recordID, idErr := newSupplyID()
				if idErr != nil {
					setErr(idErr)
					continue
				}
				record := supplyStagingRecord{
					ID:        recordID,
					BatchID:   batch.ID,
					ItemIndex: job.index,
					Status:    "staged",
					CreatedAt: now,
				}
				if candidate.RejectReason != "" {
					record.Status = "rejected"
					record.ValidationCode = "invalid_account"
					record.RejectReason = safeSupplyUploadRejectReason(errors.New(candidate.RejectReason))
					record.WorkspaceID = candidate.WorkspaceID
					record.Email = candidate.Email
					record.CredentialFingerprint = candidate.CredentialFingerprint
					staged <- record
					continue
				}
				record.WorkspaceID = candidate.WorkspaceID
				record.Email = candidate.Email
				record.PlanType = candidate.PlanType
				record.CredentialFingerprint = candidate.CredentialFingerprint
				record.CredentialExpiresAt = candidate.CredentialExpiresAt
				record.SecretRef = sub2VersionedSecretRef(candidate.WorkspaceID, candidate.Email, candidate.CredentialFingerprint)
				record.ShardKey = supplyIdentityShardKey(candidate.WorkspaceID, candidate.Email, runtime.cfg.ShardCount)
				record.accountJSON = candidate.accountJSON
				secretJobs <- record
			}
		}()
	}

	var redisWG sync.WaitGroup
	for worker := 0; worker < runtime.cfg.RedisWorkers; worker++ {
		redisWG.Add(1)
		go func() {
			defer redisWG.Done()
			buffer := make([]supplyStagingRecord, 0, runtime.cfg.RedisPipelineItems)
			bufferBytes := 0
			flush := func() {
				if len(buffer) == 0 {
					return
				}
				writes := make([]supplyStagingSecretWrite, 0, len(buffer))
				for _, record := range buffer {
					writes = append(writes, supplyStagingSecretWrite{
						WorkspaceID: record.WorkspaceID,
						Email:       record.Email,
						Fingerprint: record.CredentialFingerprint,
						SecretRef:   record.SecretRef,
						AccountJSON: record.accountJSON,
						ByteSize:    len(record.accountJSON),
					})
				}
				if err := store.WriteStagingSub2Secrets(ctx, writes, runtime.cfg.StagingSecretTTL); err != nil {
					setErr(fmt.Errorf("write staging secrets: %w", err))
				} else {
					for _, record := range buffer {
						record.accountJSON = nil
						staged <- record
					}
				}
				buffer = buffer[:0]
				bufferBytes = 0
			}
			for record := range secretJobs {
				if parseErr.Load() != nil {
					continue
				}
				buffer = append(buffer, record)
				bufferBytes += len(record.accountJSON)
				if len(buffer) >= runtime.cfg.RedisPipelineItems || bufferBytes >= runtime.cfg.RedisPipelineBytes {
					flush()
				}
			}
			flush()
		}()
	}

	var copyErr atomic.Value
	var copyWG sync.WaitGroup
	var stagedCount atomic.Int64
	copyRecords := make(chan []supplyStagingRecord, runtime.cfg.CopyWriters)
	for worker := 0; worker < runtime.cfg.CopyWriters; worker++ {
		copyWG.Add(1)
		go func() {
			defer copyWG.Done()
			for chunk := range copyRecords {
				if err := repository.copySupplyStagingChunk(ctx, chunk); err != nil {
					copyErr.Store(err)
					continue
				}
				stagedCount.Add(int64(len(chunk)))
			}
		}()
	}

	var gatherWG sync.WaitGroup
	gatherWG.Add(1)
	go func() {
		defer gatherWG.Done()
		chunk := make([]supplyStagingRecord, 0, runtime.cfg.CopyChunkRows)
		for record := range staged {
			chunk = append(chunk, record)
			if len(chunk) >= runtime.cfg.CopyChunkRows {
				copyRecords <- chunk
				chunk = make([]supplyStagingRecord, 0, runtime.cfg.CopyChunkRows)
			}
		}
		if len(chunk) > 0 {
			copyRecords <- chunk
		}
		close(copyRecords)
	}()

	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	index := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		index++
		if index > maxSupplyUploadAccounts {
			setErr(ErrSupplyUploadTooManyAccounts)
			break
		}
		raw := append(json.RawMessage(nil), line...)
		parseJobs <- parseJob{index: index, raw: raw}
	}
	if err := scanner.Err(); err != nil {
		setErr(invalidSupplyUploadInput(err))
	}
	close(parseJobs)
	parseWG.Wait()
	close(secretJobs)
	redisWG.Wait()
	close(staged)
	gatherWG.Wait()
	copyWG.Wait()

	if errValue := parseErr.Load(); errValue != nil {
		return errValue.(error)
	}
	if errValue := copyErr.Load(); errValue != nil {
		return errValue.(error)
	}
	if hasher.n > maxSupplyUploadPayloadBytes {
		return ErrSupplyUploadPayloadTooLarge
	}
	if index != input.DeclaredCount {
		return invalidSupplyUploadInput(fmt.Errorf("declared account count %d does not match received %d", input.DeclaredCount, index))
	}
	if input.DeclaredBytes > 0 && hasher.n != input.DeclaredBytes {
		return invalidSupplyUploadInput(fmt.Errorf("declared byte count %d does not match received %d", input.DeclaredBytes, hasher.n))
	}

	bodyDigest := hex.EncodeToString(hasher.hash.Sum(nil))
	if supplied := strings.ToLower(strings.TrimSpace(input.ContentSHA256)); supplied != "" && supplied != bodyDigest {
		return invalidSupplyUploadInput(errors.New("X-Content-SHA256 does not match uploaded body"))
	}
	requestHash := contentHashHex([]byte(fmt.Sprintf("%s|%s|%s|%d|%d|%s",
		batch.Operator, batch.ProductCode, batch.ServiceExpiresAt.UTC().Format(time.RFC3339Nano),
		input.DeclaredCount, hasher.n, bodyDigest)))

	if err := repository.finalizeStagingBatch(ctx, store, runtime, batch, index, hasher.n, bodyDigest, requestHash, now); err != nil {
		return err
	}
	return nil
}

func (repository *CustomerRepository) copySupplyStagingChunk(ctx context.Context, chunk []supplyStagingRecord) error {
	if len(chunk) == 0 {
		return nil
	}
	rows := make([][]any, 0, len(chunk))
	for _, record := range chunk {
		rows = append(rows, []any{
			record.ID, record.BatchID, record.ItemIndex, record.ShardKey,
			nullIfEmpty(record.WorkspaceID), nullIfEmpty(record.Email), nullIfEmpty(record.PlanType),
			nullIfEmpty(record.CredentialFingerprint), record.CredentialExpiresAt, nullIfEmpty(record.SecretRef),
			nullIfEmpty(record.ValidationCode), nullIfEmpty(record.RejectReason), record.Status, record.CreatedAt,
		})
	}
	_, err := repository.database.pool.CopyFrom(ctx,
		pgx.Identifier{"supply_upload_staging"},
		[]string{
			"id", "batch_id", "item_index", "shard_key", "workspace_id", "email_normalized", "plan_type",
			"credential_fingerprint", "credential_expires_at", "secret_ref", "validation_code",
			"reject_reason", "status", "created_at",
		},
		pgx.CopyFromRows(rows),
	)
	if err != nil {
		return fmt.Errorf("copy supply staging rows: %w", err)
	}
	return nil
}

func nullIfEmpty(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func (repository *CustomerRepository) finalizeStagingBatch(ctx context.Context, store *Store, runtime *supplyIngestRuntime, batch SupplyUploadBatch, received int, sourceBytes int64, bodyDigest, requestHash string, now time.Time) error {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existingHash string
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(request_hash, '')
		FROM supply_upload_batches
		WHERE id = $1::uuid`, batch.ID).Scan(&existingHash); err != nil {
		return err
	}

	shardRows, err := tx.Query(ctx, `
		SELECT shard_key, COUNT(*)::integer
		FROM supply_upload_staging
		WHERE batch_id = $1::uuid
		GROUP BY shard_key
		ORDER BY shard_key`, batch.ID)
	if err != nil {
		return fmt.Errorf("list staging shards: %w", err)
	}
	type shardCount struct {
		key   int
		count int
	}
	shards := make([]shardCount, 0, runtime.cfg.ShardCount)
	for shardRows.Next() {
		var row shardCount
		if err := shardRows.Scan(&row.key, &row.count); err != nil {
			shardRows.Close()
			return err
		}
		shards = append(shards, row)
	}
	shardRows.Close()
	if err := shardRows.Err(); err != nil {
		return err
	}
	for _, shard := range shards {
		shardID, idErr := newSupplyID()
		if idErr != nil {
			return idErr
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_upload_shards(
				id, batch_id, shard_key, state, attempt_count, item_count,
				inserted_count, updated_count, duplicate_count, rejected_count,
				version, created_at, updated_at)
			VALUES ($1, $2::uuid, $3, 'queued', 0, $4, 0, 0, 0, 0, 1, $5, $5)
			ON CONFLICT (batch_id, shard_key) DO NOTHING`,
			shardID, batch.ID, shard.key, shard.count, now); err != nil {
			return fmt.Errorf("create upload shard: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_upload_batches
		SET state = $2,
			source_sha256 = $3,
			request_hash = $4,
			received_count = $5,
			staged_count = $5,
			source_bytes = $6,
			last_byte_at = $7,
			staged_at = $7,
			updated_at = $7,
			version = version + 1
		WHERE id = $1::uuid`,
		batch.ID, supplyUploadBatchStateProcessing, bodyDigest, requestHash, received, sourceBytes, now); err != nil {
		return fmt.Errorf("mark batch processing: %w", err)
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) failSupplyUploadBatch(ctx context.Context, batchID, code, message, sourceSHA256 string, now time.Time) error {
	if len(message) > 500 {
		message = message[:500]
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE supply_upload_batches
		SET state = $2,
			error_code = $3,
			error_message = $4,
			source_sha256 = COALESCE(NULLIF($6, ''), source_sha256),
			updated_at = $5,
			completed_at = $5,
			version = version + 1
		WHERE id = $1::uuid`, batchID, supplyUploadBatchStateFailed, code, message, now.UTC(), strings.ToLower(strings.TrimSpace(sourceSHA256)))
	if runtime := repository.ensureSupplyIngestRuntime(); runtime != nil {
		runtime.admissionReleaseBatch(batchID)
	}
	return err
}
