package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	supplyUploadStatusInserted  = "inserted"
	supplyUploadStatusUpdated   = "updated"
	supplyUploadStatusDuplicate = "duplicate"
	supplyUploadStatusRejected  = "rejected"

	maxSupplyUploadPayloadBytes = 256 << 20
	maxSupplyUploadAccounts     = 10000

	supplyUploadBatchStateReceiving               = "receiving"
	supplyUploadBatchStateStaging                 = "staging"
	supplyUploadBatchStateProcessing              = "processing"
	supplyUploadBatchStateCompleted               = "completed"
	supplyUploadBatchStateCompletedWithRejections = "completed_with_rejections"
	supplyUploadBatchStateFailed                  = "failed"
)

var (
	ErrSupplyUploadInvalidInput        = errors.New("supply upload input is invalid")
	ErrSupplyUploadPayloadTooLarge     = errors.New("team-sub2 upload exceeds 256 MiB")
	ErrSupplyUploadTooManyAccounts     = errors.New("team-sub2 upload contains more than 10000 accounts")
	ErrSupplyUploadOperatorMismatch    = errors.New("supply upload operator does not own account")
	ErrSupplyUploadProtocolUpgrade     = errors.New("supply upload requires application/x-ndjson streaming protocol")
	ErrSupplyUploadAdmissionRejected   = errors.New("supply upload admission rejected")
	ErrSupplyUploadIdempotencyConflict = errors.New("supply upload idempotency key conflicts with a different payload")
	ErrSupplyUploadDisabled            = errors.New("parallel supply ingest is disabled")
)

type supplyUploadInputError struct {
	err error
}

func (err supplyUploadInputError) Error() string {
	return err.err.Error()
}

func (err supplyUploadInputError) Unwrap() error {
	return ErrSupplyUploadInvalidInput
}

func (err supplyUploadInputError) Is(target error) bool {
	return target == ErrSupplyUploadInvalidInput || errors.Is(err.err, target)
}

func invalidSupplyUploadInput(err error) error {
	if err == nil {
		err = ErrSupplyUploadInvalidInput
	}
	return supplyUploadInputError{err: err}
}

type SupplyUploadInput struct {
	ProductCode      string
	SourceFilename   string
	SourceSHA256     string
	ServiceExpiresAt time.Time
	Payload          []byte
	DryRun           bool
	parsedItems      []SupplyUploadAccountCandidate
}

type SupplyUploadBatch struct {
	ID               string             `json:"-"`
	PublicID         string             `json:"batch_id"`
	State            string             `json:"state,omitempty"`
	Operator         string             `json:"operator"`
	WorkspaceIDs     []string           `json:"workspace_ids"`
	ProductCode      string             `json:"product_code"`
	SourceFilename   string             `json:"source_filename"`
	SourceSHA256     string             `json:"source_sha256"`
	ServiceExpiresAt time.Time          `json:"service_expires_at"`
	Total            int                `json:"total"`
	Inserted         int                `json:"inserted"`
	Updated          int                `json:"updated"`
	Duplicates       int                `json:"duplicates"`
	Rejected         int                `json:"rejected"`
	DeclaredCount    int                `json:"declared_count,omitempty"`
	ReceivedCount    int                `json:"received_count,omitempty"`
	StagedCount      int                `json:"staged_count,omitempty"`
	ProcessedCount   int                `json:"processed_count,omitempty"`
	ReadyCount       int                `json:"ready_count,omitempty"`
	SourceBytes      int64              `json:"source_bytes,omitempty"`
	ErrorCode        string             `json:"error_code,omitempty"`
	ErrorMessage     string             `json:"error_message,omitempty"`
	CreatedAt        time.Time          `json:"created_at"`
	UpdatedAt        time.Time          `json:"updated_at"`
	PreviewItems     []SupplyUploadItem `json:"preview_items,omitempty"`
}

type SupplyUploadItem struct {
	Index                 int       `json:"index"`
	WorkspaceID           string    `json:"workspace_id,omitempty"`
	Email                 string    `json:"email,omitempty"`
	IdentityID            string    `json:"identity_id,omitempty"`
	SupplyUnitID          string    `json:"supply_unit_id,omitempty"`
	Status                string    `json:"status"`
	RejectReason          string    `json:"reject_reason,omitempty"`
	CredentialFingerprint string    `json:"credential_fingerprint,omitempty"`
	TTLInherited          bool      `json:"ttl_inherited,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
}

type SupplyUploadBatchDetail struct {
	Batch SupplyUploadBatch  `json:"batch"`
	Items []SupplyUploadItem `json:"items"`
}

type SupplierUploadBatch struct {
	PublicID         string    `json:"batch_id"`
	State            string    `json:"state,omitempty"`
	OperatorUsername string    `json:"operator_username"`
	WorkspaceIDs     []string  `json:"workspace_ids"`
	ProductCode      string    `json:"product_code"`
	SourceFilename   string    `json:"source_filename"`
	SourceSHA256     string    `json:"source_sha256"`
	ServiceExpiresAt time.Time `json:"service_expires_at"`
	Total            int       `json:"total"`
	Inserted         int       `json:"inserted"`
	Updated          int       `json:"updated"`
	Duplicates       int       `json:"duplicates"`
	Rejected         int       `json:"rejected"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type SupplierUploadItem struct {
	Index        int       `json:"index"`
	WorkspaceID  string    `json:"workspace_id,omitempty"`
	Email        string    `json:"email,omitempty"`
	Status       string    `json:"status"`
	RejectReason string    `json:"reject_reason,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

type SupplierUploadBatchDetail struct {
	Batch SupplierUploadBatch  `json:"batch"`
	Items []SupplierUploadItem `json:"items"`
}

type SupplierUploadStat struct {
	OperatorUsername string     `json:"operator_username"`
	Batches          int        `json:"batches"`
	Total            int        `json:"total"`
	Inserted         int        `json:"inserted"`
	Updated          int        `json:"updated"`
	Duplicates       int        `json:"duplicates"`
	Rejected         int        `json:"rejected"`
	LastUpload       *time.Time `json:"last_upload_at,omitempty"`
}

type SupplyUploadOperatorStat struct {
	Operator   string    `json:"operator"`
	Batches    int       `json:"batches"`
	Total      int       `json:"total"`
	Inserted   int       `json:"inserted"`
	Updated    int       `json:"updated"`
	Duplicates int       `json:"duplicates"`
	Rejected   int       `json:"rejected"`
	LastUpload time.Time `json:"last_upload_at"`
}

// SupplyUploadAccountCandidate is one account from a team-sub2 export. Secret
// fields remain deliberately unexported so JSON responses cannot disclose them.
type SupplyUploadAccountCandidate struct {
	Index                 int
	WorkspaceID           string
	Email                 string
	PlanType              string
	CredentialExpiresAt   *time.Time
	CredentialFingerprint string
	RejectReason          string
	accessToken           string
	accountJSON           json.RawMessage
}

type supplyUploadCredentials struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	IDToken      string          `json:"id_token"`
	Email        string          `json:"email"`
	ExpiresAt    json.RawMessage `json:"expires_at"`
	PlanType     string          `json:"plan_type"`
}

func ParseTeamSub2Upload(payload []byte) ([]SupplyUploadAccountCandidate, error) {
	if len(payload) == 0 {
		return nil, errors.New("team-sub2 upload is empty")
	}
	if len(payload) > maxSupplyUploadPayloadBytes {
		return nil, ErrSupplyUploadPayloadTooLarge
	}
	var envelope struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return nil, fmt.Errorf("decode team-sub2 JSON: %w", err)
	}
	if len(envelope.Accounts) == 0 {
		return nil, errors.New("team-sub2 JSON must contain a non-empty accounts array")
	}
	if len(envelope.Accounts) > maxSupplyUploadAccounts {
		return nil, ErrSupplyUploadTooManyAccounts
	}

	items := make([]SupplyUploadAccountCandidate, 0, len(envelope.Accounts))
	for index, raw := range envelope.Accounts {
		item := SupplyUploadAccountCandidate{Index: index + 1}
		var account struct {
			Credentials supplyUploadCredentials `json:"credentials"`
		}
		if err := json.Unmarshal(raw, &account); err != nil {
			item.RejectReason = "account must be a JSON object with credentials"
			items = append(items, item)
			continue
		}
		credentials := account.Credentials
		token := strings.TrimSpace(credentials.AccessToken)
		if len(token) >= 7 && strings.EqualFold(token[:7], "bearer ") {
			token = strings.TrimSpace(token[7:])
		}
		if token == "" {
			item.RejectReason = "credentials.access_token is required"
			items = append(items, item)
			continue
		}
		workspaceID, err := workspaceIDFromSupplyToken(token)
		if err != nil {
			item.RejectReason = err.Error()
			items = append(items, item)
			continue
		}
		item.WorkspaceID = workspaceID

		email := normalizedEmail(credentials.Email)
		tokenEmail, tokenEmailErr := EmailFromAccessToken(token)
		if email == "" && tokenEmailErr == nil {
			email = normalizedEmail(tokenEmail)
		}
		if email == "" {
			item.RejectReason = "credentials.email is required"
			items = append(items, item)
			continue
		}
		if normalized, err := normalizeCustomerEmail(email); err != nil {
			item.RejectReason = "credentials.email is invalid"
			items = append(items, item)
			continue
		} else {
			email = normalized
		}
		if tokenEmailErr == nil && normalizedEmail(tokenEmail) != email {
			item.RejectReason = "credentials.email does not match access_token"
			items = append(items, item)
			continue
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
		items = append(items, item)
	}
	return items, nil
}

func workspaceIDFromSupplyToken(token string) (string, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return "", errors.New("credentials.access_token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("credentials.access_token JWT payload is invalid")
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", errors.New("credentials.access_token JWT payload is invalid")
	}
	auth, ok := claims["https://api.openai.com/auth"].(map[string]any)
	if !ok {
		return "", errors.New("credentials.access_token is missing workspace_id")
	}
	workspaceID, _ := auth["chatgpt_account_id"].(string)
	workspaceID = strings.TrimSpace(workspaceID)
	if !validSupplyWorkspaceID(workspaceID) {
		return "", errors.New("credentials.access_token is missing workspace_id")
	}
	return workspaceID, nil
}

func validSupplyWorkspaceID(value string) bool {
	if len(value) < 3 || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}

func supplyCredentialFingerprint(accessToken, refreshToken, idToken string) string {
	digest := sha256.New()
	for _, value := range []string{strings.TrimSpace(accessToken), strings.TrimSpace(refreshToken), strings.TrimSpace(idToken)} {
		_, _ = digest.Write([]byte(value))
		_, _ = digest.Write([]byte{0})
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func parseSupplyCredentialExpiry(raw json.RawMessage) *time.Time {
	value := strings.TrimSpace(string(raw))
	if value == "" || value == "null" {
		return nil
	}
	if strings.HasPrefix(value, "\"") {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return nil
		}
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(text)); err == nil {
			parsed = parsed.UTC()
			return &parsed
		}
		value = strings.TrimSpace(text)
	}
	epoch, err := strconv.ParseInt(value, 10, 64)
	if err != nil || epoch <= 0 {
		return nil
	}
	if epoch > 100000000000 {
		epoch /= 1000
	}
	parsed := time.Unix(epoch, 0).UTC()
	return &parsed
}

func (repository *CustomerRepository) ImportSupplyUpload(ctx context.Context, store *Store, actor AdminActor, input SupplyUploadInput, now time.Time) (SupplyUploadBatch, error) {
	if !actor.can(adminRoleOperator) {
		return SupplyUploadBatch{}, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return SupplyUploadBatch{}, errors.New("customer repository is not initialized")
	}
	if store == nil || store.client == nil || store.aead == nil {
		return SupplyUploadBatch{}, errors.New("credential store is not initialized")
	}
	now = now.UTC()
	productCode := strings.ToLower(strings.TrimSpace(input.ProductCode))
	if productCode == "" || len(productCode) > 80 {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("product_code is required"))
	}
	if !input.ServiceExpiresAt.After(now) {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("service_expires_at must be in the future"))
	}
	items := input.parsedItems
	if items == nil {
		var err error
		items, err = ParseTeamSub2Upload(input.Payload)
		if err != nil {
			return SupplyUploadBatch{}, invalidSupplyUploadInput(err)
		}
	}

	payloadDigest := sha256.Sum256(input.Payload)
	sourceSHA256 := hex.EncodeToString(payloadDigest[:])
	if supplied := strings.ToLower(strings.TrimSpace(input.SourceSHA256)); supplied != "" && supplied != sourceSHA256 {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("source_sha256 does not match uploaded file"))
	}
	filename := path.Base(strings.ReplaceAll(strings.TrimSpace(input.SourceFilename), "\\", "/"))
	if filename == "" || filename == "." || filename == "/" {
		filename = "team-sub2.json"
	}
	if len(filename) > 255 {
		filename = filename[:255]
	}
	operator := strings.ToLower(strings.TrimSpace(actor.Username))
	if operator == "" {
		return SupplyUploadBatch{}, ErrAdminForbidden
	}

	if input.DryRun {
		return repository.dryRunSupplyUpload(ctx, productCode, input.ServiceExpiresAt.UTC(), filename, sourceSHA256, operator, items, now)
	}

	ndjsonPayload, accountCount, err := teamSub2PayloadToNDJSON(input.Payload)
	if err != nil {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(err)
	}
	if accountCount != len(items) {
		return SupplyUploadBatch{}, invalidSupplyUploadInput(errors.New("team-sub2 account count mismatch"))
	}
	uniqueKey, err := newSupplyID()
	if err != nil {
		return SupplyUploadBatch{}, err
	}
	// Repository imports intentionally create a new batch each call; HTTP clients
	// must supply their own stable Idempotency-Key for retry safety.
	idempotencyKey := "import:" + operator + ":" + uniqueKey
	repository.bindStore(store)
	batch, err := repository.BeginParallelSupplyUpload(ctx, store, actor, ParallelSupplyStreamInput{
		ProductCode:      productCode,
		SourceFilename:   filename,
		ServiceExpiresAt: input.ServiceExpiresAt.UTC(),
		IdempotencyKey:   idempotencyKey,
		DeclaredCount:    accountCount,
		DeclaredBytes:    int64(len(ndjsonPayload)),
		ContentEncoding:  "identity",
		Body:             bytes.NewReader(ndjsonPayload),
	}, now)
	if err != nil {
		return SupplyUploadBatch{}, err
	}
	batch, err = repository.WaitSupplyUploadBatch(ctx, batch.PublicID, 2*time.Minute)
	if err != nil {
		return SupplyUploadBatch{}, err
	}
	if batch.State == supplyUploadBatchStateFailed {
		return SupplyUploadBatch{}, fmt.Errorf("supply upload failed: %s", batch.ErrorMessage)
	}
	_ = repository.WriteAdminAudit(ctx, batch.Operator, "supply.upload.import", "supply_upload_batch", batch.PublicID, map[string]any{
		"product_code":       batch.ProductCode,
		"source_filename":    batch.SourceFilename,
		"source_sha256":      batch.SourceSHA256,
		"service_expires_at": batch.ServiceExpiresAt,
		"total":              batch.Total,
		"inserted":           batch.Inserted,
		"updated":            batch.Updated,
		"duplicates":         batch.Duplicates,
		"rejected":           batch.Rejected,
		"state":              batch.State,
	}, now)
	return batch, nil
}

func teamSub2PayloadToNDJSON(payload []byte) ([]byte, int, error) {
	if len(payload) == 0 {
		return nil, 0, errors.New("team-sub2 upload is empty")
	}
	var envelope struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return nil, 0, fmt.Errorf("decode team-sub2 JSON: %w", err)
	}
	if len(envelope.Accounts) == 0 {
		return nil, 0, errors.New("team-sub2 JSON must contain a non-empty accounts array")
	}
	if len(envelope.Accounts) > maxSupplyUploadAccounts {
		return nil, 0, ErrSupplyUploadTooManyAccounts
	}
	var buffer bytes.Buffer
	for _, raw := range envelope.Accounts {
		canonical := raw
		if compacted := new(bytes.Buffer); json.Compact(compacted, raw) == nil {
			canonical = compacted.Bytes()
		}
		buffer.Write(canonical)
		buffer.WriteByte('\n')
	}
	return buffer.Bytes(), len(envelope.Accounts), nil
}

type supplyUploadImportResult struct {
	status       string
	identityID   string
	supplyUnitID string
	ttlInherited bool
}

func supplyIdentityLockKey(workspaceID, email string) string {
	return strings.TrimSpace(workspaceID) + "|" + strings.ToLower(strings.TrimSpace(email))
}

func supplyWorkspaceTTLLockKey(workspaceID string) string {
	return "ttl|" + strings.TrimSpace(workspaceID)
}

func supplyIdentityProviderSubject(workspaceID, email string) string {
	return strings.TrimSpace(workspaceID) + ":" + strings.ToLower(strings.TrimSpace(email))
}

func (repository *CustomerRepository) ensureSupplyUploadIdentityOwner(ctx context.Context, tx pgx.Tx, identityID, operator string) error {
	var owner string
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(owner_operator, '')
		FROM supply_identities
		WHERE id = $1::uuid`, identityID).Scan(&owner)
	if err != nil {
		return fmt.Errorf("load identity upload owner: %w", err)
	}
	if owner == "" {
		err = tx.QueryRow(ctx, `
			SELECT batch.operator_username
			FROM supply_upload_items item
			JOIN supply_upload_batches batch ON batch.id = item.batch_id
			WHERE item.identity_id = $1::uuid AND item.status = 'inserted'
			ORDER BY batch.created_at, item.created_at, item.item_index
			LIMIT 1`, identityID).Scan(&owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSupplyUploadOperatorMismatch
		}
		if err != nil {
			return fmt.Errorf("load identity upload owner: %w", err)
		}
	}
	if !supplyUploadOwnerMatches(owner, operator) {
		return ErrSupplyUploadOperatorMismatch
	}
	return nil
}

func supplyUploadOwnerMatches(owner, operator string) bool {
	owner = strings.ToLower(strings.TrimSpace(owner))
	operator = strings.ToLower(strings.TrimSpace(operator))
	return owner != "" && operator != "" && owner == operator
}

type supplyUploadDryRunIdentityState struct {
	exists      bool
	owner       string
	fingerprint string
}

func applySupplyUploadDryRunState(state *supplyUploadDryRunIdentityState, operator, fingerprint string) string {
	if !state.exists {
		state.exists = true
		state.owner = strings.ToLower(strings.TrimSpace(operator))
		state.fingerprint = fingerprint
		return supplyUploadStatusInserted
	}
	if !supplyUploadOwnerMatches(state.owner, operator) {
		return supplyUploadStatusRejected
	}
	if state.fingerprint == fingerprint {
		return supplyUploadStatusDuplicate
	}
	state.fingerprint = fingerprint
	return supplyUploadStatusUpdated
}

func (repository *CustomerRepository) importSupplyUploadAccount(ctx context.Context, tx pgx.Tx, store *Store, batch SupplyUploadBatch, item SupplyUploadAccountCandidate, now time.Time) (supplyUploadImportResult, error) {
	email := strings.ToLower(strings.TrimSpace(item.Email))
	if strings.TrimSpace(item.WorkspaceID) == "" || email == "" {
		return supplyUploadImportResult{}, invalidSupplyUploadInput(errors.New("workspace_id and email are required"))
	}
	lockKey := supplyAccountMutationLockKey(item.WorkspaceID, email)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
		return supplyUploadImportResult{}, fmt.Errorf("lock identity %s: %w", lockKey, err)
	}

	var identityID string
	err := tx.QueryRow(ctx, `
		SELECT id
		FROM supply_identities
		WHERE workspace_external_id = $1
		  AND canonical_email_normalized = $2
		  AND status <> 'retired'
		FOR UPDATE`, item.WorkspaceID, email).Scan(&identityID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return supplyUploadImportResult{}, fmt.Errorf("load identity %s/%s: %w", item.WorkspaceID, email, err)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.insertSupplyUploadAccount(ctx, tx, store, batch, item, now)
	}
	if err := repository.ensureSupplyUploadIdentityOwner(ctx, tx, identityID, batch.Operator); err != nil {
		return supplyUploadImportResult{}, err
	}

	var activeFingerprint string
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE((
			SELECT fingerprint
			FROM supply_credential_revisions
			WHERE identity_id = $1 AND kind = 'session' AND revoked_at IS NULL
			ORDER BY observed_at DESC, created_at DESC
			LIMIT 1
		), '')`, identityID).Scan(&activeFingerprint); err != nil {
		return supplyUploadImportResult{}, fmt.Errorf("load credential fingerprint for %s/%s: %w", item.WorkspaceID, email, err)
	}
	supplyUnitID, err := supplyUploadUnitID(ctx, tx, identityID)
	if err != nil {
		return supplyUploadImportResult{}, err
	}
	if activeFingerprint == item.CredentialFingerprint {
		if err := persistSupplyUploadSecret(ctx, store, item, now); err != nil {
			return supplyUploadImportResult{}, err
		}
		return supplyUploadImportResult{status: supplyUploadStatusDuplicate, identityID: identityID, supplyUnitID: supplyUnitID}, nil
	}

	var previousAccount json.RawMessage
	if secrets, loadErr := store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(item.WorkspaceID, email)}); loadErr == nil && len(secrets) == 1 {
		previousAccount = append(json.RawMessage(nil), secrets[0].Account...)
	}
	if err := persistSupplyUploadSecret(ctx, store, item, now); err != nil {
		return supplyUploadImportResult{}, err
	}
	rollbackRedis := len(previousAccount) > 0
	defer func() {
		if !rollbackRedis {
			return
		}
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = store.UpsertAuthorizedSub2Account(rollbackCtx, item.WorkspaceID, email, previousAccount, time.Now().UTC().Format(time.RFC3339Nano))
	}()
	if _, err := tx.Exec(ctx, `
		UPDATE supply_credential_revisions
		SET revoked_at = $2
		WHERE identity_id = $1 AND kind = 'session' AND revoked_at IS NULL`, identityID, now); err != nil {
		return supplyUploadImportResult{}, fmt.Errorf("revoke old credential for %s/%s: %w", item.WorkspaceID, email, err)
	}
	revisionID, err := newSupplyID()
	if err != nil {
		return supplyUploadImportResult{}, err
	}
	secretRef := sub2PersonSecretRef(item.WorkspaceID, email)
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_credential_revisions(
			id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, revoked_at, created_at)
		VALUES ($1, $2, 'session', $3, $4, $5, $6, NULL, $6)
		ON CONFLICT (identity_id, kind, fingerprint) DO UPDATE
		SET secret_ref = EXCLUDED.secret_ref, expires_at = EXCLUDED.expires_at,
			observed_at = EXCLUDED.observed_at, revoked_at = NULL`,
		revisionID, identityID, secretRef, item.CredentialFingerprint, item.CredentialExpiresAt, now); err != nil {
		return supplyUploadImportResult{}, fmt.Errorf("record credential revision for %s/%s: %w", item.WorkspaceID, email, err)
	}
	subject := supplyIdentityProviderSubject(item.WorkspaceID, email)
	if _, err := tx.Exec(ctx, `
		UPDATE supply_identities
		SET canonical_email_normalized = $2, plan_type = NULLIF($3, ''),
			provider_subject_id = $4, provider_account_id = $4, updated_at = $5, version = version + 1
		WHERE id = $1`, identityID, email, item.PlanType, subject, now); err != nil {
		return supplyUploadImportResult{}, fmt.Errorf("update identity for %s/%s: %w", item.WorkspaceID, email, err)
	}
	rollbackRedis = false
	// Pinned clock: never extend/shorten expires_at on credential refresh.
	return supplyUploadImportResult{status: supplyUploadStatusUpdated, identityID: identityID, supplyUnitID: supplyUnitID}, nil
}

func (repository *CustomerRepository) dryRunSupplyUpload(ctx context.Context, productCode string, serviceExpiresAt time.Time, filename, sourceSHA256, operator string, items []SupplyUploadAccountCandidate, now time.Time) (SupplyUploadBatch, error) {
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
	batch := SupplyUploadBatch{
		PublicID:         "dry_run",
		Operator:         operator,
		ProductCode:      productCode,
		SourceFilename:   filename,
		SourceSHA256:     sourceSHA256,
		ServiceExpiresAt: serviceExpiresAt,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	seenWorkspaceIDs := make(map[string]struct{}, len(items))
	virtualIdentities := make(map[string]*supplyUploadDryRunIdentityState, len(items))
	for _, item := range items {
		batch.Total++
		if item.RejectReason != "" {
			batch.Rejected++
			batch.PreviewItems = append(batch.PreviewItems, SupplyUploadItem{
				Index: item.Index, WorkspaceID: item.WorkspaceID, Email: item.Email,
				Status: supplyUploadStatusRejected, RejectReason: safeSupplyUploadRejectReason(errors.New(item.RejectReason)), CreatedAt: now,
			})
			continue
		}
		workspaceID := strings.TrimSpace(item.WorkspaceID)
		email := strings.ToLower(strings.TrimSpace(item.Email))
		if workspaceID != "" {
			if _, exists := seenWorkspaceIDs[workspaceID]; !exists {
				seenWorkspaceIDs[workspaceID] = struct{}{}
				batch.WorkspaceIDs = append(batch.WorkspaceIDs, workspaceID)
			}
		}
		identityKey := supplyIdentityLockKey(workspaceID, email)
		state := virtualIdentities[identityKey]
		if state == nil {
			state = &supplyUploadDryRunIdentityState{}
			var identityID, owner string
			err := repository.database.pool.QueryRow(ctx, `
				SELECT identity.id, COALESCE(identity.owner_operator, '')
				FROM supply_identities identity
				WHERE identity.workspace_external_id = $1
				  AND identity.canonical_email_normalized = $2
				  AND identity.status <> 'retired'`, workspaceID, email).Scan(&identityID, &owner)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return SupplyUploadBatch{}, fmt.Errorf("dry-run load identity: %w", err)
			}
			if err == nil {
				state.exists = true
				state.owner = owner
				if supplyUploadOwnerMatches(owner, operator) {
					if err := repository.database.pool.QueryRow(ctx, `
						SELECT COALESCE((
							SELECT fingerprint
							FROM supply_credential_revisions
							WHERE identity_id = $1 AND kind = 'session' AND revoked_at IS NULL
							ORDER BY observed_at DESC, created_at DESC
							LIMIT 1
						), '')`, identityID).Scan(&state.fingerprint); err != nil {
						return SupplyUploadBatch{}, fmt.Errorf("dry-run load fingerprint: %w", err)
					}
				}
			}
			virtualIdentities[identityKey] = state
		}

		status := applySupplyUploadDryRunState(state, operator, item.CredentialFingerprint)
		preview := SupplyUploadItem{
			Index: item.Index, WorkspaceID: item.WorkspaceID, Email: item.Email,
			Status: status, CreatedAt: now,
		}
		switch status {
		case supplyUploadStatusInserted:
			batch.Inserted++
		case supplyUploadStatusUpdated:
			batch.Updated++
		case supplyUploadStatusDuplicate:
			batch.Duplicates++
		case supplyUploadStatusRejected:
			batch.Rejected++
			preview.RejectReason = safeSupplyUploadRejectReason(ErrSupplyUploadOperatorMismatch)
		}
		batch.PreviewItems = append(batch.PreviewItems, preview)
	}
	return batch, nil
}

func (repository *CustomerRepository) resolveWorkspaceTTLAnchor(ctx context.Context, tx pgx.Tx, batch SupplyUploadBatch, workspaceID string, now time.Time) (expiresAt time.Time, inherited bool, err error) {
	// Serialize first-pin across different emails in the same workspace.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, supplyWorkspaceTTLLockKey(workspaceID)); err != nil {
		return time.Time{}, false, fmt.Errorf("lock ttl anchor for %s: %w", workspaceID, err)
	}
	err = tx.QueryRow(ctx, `
		SELECT expires_at
		FROM supply_workspace_ttl_anchors
		WHERE workspace_external_id = $1
		FOR UPDATE`, workspaceID).Scan(&expiresAt)
	if err == nil {
		return expiresAt.UTC(), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, fmt.Errorf("load ttl anchor for %s: %w", workspaceID, err)
	}
	expiresAt = batch.ServiceExpiresAt.UTC()
	if !expiresAt.After(now) {
		return time.Time{}, false, invalidSupplyUploadInput(errors.New("service_expires_at must be in the future"))
	}
	// team_1h commercial shelf is first pin + 1h. Uploaders (teampro) historically
	// passed Team ActiveUntil (~subscription end); clamp so one bad service_expires_at
	// cannot pin a month-long workspace TTL for a 1-hour SKU.
	if strings.EqualFold(strings.TrimSpace(batch.ProductCode), "team_1h") {
		maxExp := now.UTC().Add(time.Hour)
		if expiresAt.After(maxExp) {
			expiresAt = maxExp
		}
	}
	var insertedExpires time.Time
	err = tx.QueryRow(ctx, `
		INSERT INTO supply_workspace_ttl_anchors(
			workspace_external_id, expires_at, source_batch_id, source_product_code, created_at, updated_at)
		VALUES ($1, $2, $3::uuid, $4, $5, $5)
		ON CONFLICT (workspace_external_id) DO NOTHING
		RETURNING expires_at`,
		workspaceID, expiresAt, batch.ID, batch.ProductCode, now).Scan(&insertedExpires)
	if err == nil {
		return insertedExpires.UTC(), false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, fmt.Errorf("create ttl anchor for %s: %w", workspaceID, err)
	}
	err = tx.QueryRow(ctx, `
		SELECT expires_at
		FROM supply_workspace_ttl_anchors
		WHERE workspace_external_id = $1
		FOR UPDATE`, workspaceID).Scan(&expiresAt)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("reload ttl anchor for %s: %w", workspaceID, err)
	}
	return expiresAt.UTC(), true, nil
}

func (repository *CustomerRepository) insertSupplyUploadAccount(ctx context.Context, tx pgx.Tx, store *Store, batch SupplyUploadBatch, item SupplyUploadAccountCandidate, now time.Time) (supplyUploadImportResult, error) {
	email := strings.ToLower(strings.TrimSpace(item.Email))
	identityID, err := newSupplyID()
	if err != nil {
		return supplyUploadImportResult{}, err
	}
	unitID, err := newSupplyID()
	if err != nil {
		return supplyUploadImportResult{}, err
	}
	revisionID, err := newSupplyID()
	if err != nil {
		return supplyUploadImportResult{}, err
	}
	subject := supplyIdentityProviderSubject(item.WorkspaceID, email)
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_identities(
			id, provider_code, provider_subject_id, provider_account_id, status,
			canonical_email_normalized, plan_type, workspace_external_id, first_seen_at, created_at, updated_at)
		VALUES ($1, 'openai', $2, $2, 'ready', $3, NULLIF($4, ''), $5, $6, $6, $6)`,
		identityID, subject, email, item.PlanType, item.WorkspaceID, now); err != nil {
		return supplyUploadImportResult{}, fmt.Errorf("create identity for %s/%s: %w", item.WorkspaceID, email, err)
	}
	secretRef := sub2PersonSecretRef(item.WorkspaceID, email)
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_credential_revisions(
			id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, created_at)
		VALUES ($1, $2, 'session', $3, $4, $5, $6, $6)`,
		revisionID, identityID, secretRef, item.CredentialFingerprint, item.CredentialExpiresAt, now); err != nil {
		return supplyUploadImportResult{}, fmt.Errorf("create credential revision for %s/%s: %w", item.WorkspaceID, email, err)
	}
	unitExpiresAt, ttlInherited, err := repository.resolveWorkspaceTTLAnchor(ctx, tx, batch, item.WorkspaceID, now)
	if err != nil {
		return supplyUploadImportResult{}, err
	}
	qualitySnapshot, _ := json.Marshal(map[string]any{
		"source":        "operator_upload",
		"upload_batch":  batch.PublicID,
		"workspace_id":  item.WorkspaceID,
		"email":         email,
		"clock_rule":    "workspace_ttl_anchor",
		"ttl_inherited": ttlInherited,
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_units(
			id, identity_id, capability_code, status, effective_from, expires_at,
			quality_snapshot, created_at, updated_at)
		VALUES ($1, $2, $3, 'ready', $4, $5, $6::jsonb, $4, $4)`,
		unitID, identityID, batch.ProductCode, now, unitExpiresAt, string(qualitySnapshot)); err != nil {
		return supplyUploadImportResult{}, fmt.Errorf("create supply unit for %s/%s: %w", item.WorkspaceID, email, err)
	}
	// Persist Redis after PG rows so savepoint rollback cannot orphan a secret for a failed insert.
	if err := persistSupplyUploadSecret(ctx, store, item, now); err != nil {
		return supplyUploadImportResult{}, err
	}
	return supplyUploadImportResult{
		status:       supplyUploadStatusInserted,
		identityID:   identityID,
		supplyUnitID: unitID,
		ttlInherited: ttlInherited,
	}, nil
}

func persistSupplyUploadSecret(ctx context.Context, store *Store, item SupplyUploadAccountCandidate, now time.Time) error {
	if err := store.UpsertAuthorizedSub2Account(ctx, item.WorkspaceID, item.Email, item.accountJSON, now.Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("store sub2 credential for workspace %s: %w", item.WorkspaceID, err)
	}
	return nil
}

func supplyUploadUnitID(ctx context.Context, tx pgx.Tx, identityID string) (string, error) {
	var unitID string
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE((
			SELECT id::text FROM supply_units
			WHERE identity_id = $1
			ORDER BY CASE status
				WHEN 'ready' THEN 1 WHEN 'reserved' THEN 2 WHEN 'delivered' THEN 3 ELSE 4 END,
				created_at DESC
			LIMIT 1
		), '')`, identityID).Scan(&unitID); err != nil {
		return "", fmt.Errorf("load supply unit for identity %s: %w", identityID, err)
	}
	return unitID, nil
}

func insertRejectedSupplyUploadItem(ctx context.Context, tx pgx.Tx, batchID string, item SupplyUploadAccountCandidate, reason string, now time.Time) error {
	itemID, err := newSupplyID()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_upload_items(
			id, batch_id, item_index, workspace_id, email_normalized, status,
			reject_reason, credential_fingerprint, created_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), 'rejected', $6, NULLIF($7, ''), $8)`,
		itemID, batchID, item.Index, item.WorkspaceID, item.Email,
		safeSupplyUploadRejectReason(errors.New(reason)), item.CredentialFingerprint, now); err != nil {
		return fmt.Errorf("record rejected supply upload item %d: %w", item.Index, err)
	}
	return nil
}

func safeSupplyUploadRejectReason(err error) string {
	reason := "账号导入失败，服务端已隐藏内部错误；请联系管理员查看日志"
	if errors.Is(err, ErrSupplyUploadOperatorMismatch) {
		reason = "账号已绑定其他首次供货员；请使用原 operator 处理"
	} else {
		var inputError supplyUploadInputError
		if errors.As(err, &inputError) && inputError.err != nil {
			reason = strings.TrimSpace(inputError.err.Error())
		} else if err != nil {
			candidate := strings.TrimSpace(err.Error())
			if candidate == "账号已绑定其他首次供货员；请使用原 operator 处理" {
				reason = candidate
			}
			for _, safePrefix := range []string{
				"account must be a JSON object",
				"credentials.access_token ",
				"credentials.email ",
			} {
				if strings.HasPrefix(candidate, safePrefix) {
					reason = candidate
					break
				}
			}
		}
	}
	if len(reason) > 500 {
		reason = reason[:500]
	}
	return reason
}

// supplyUploadReadScope keeps the legacy read-only roles usable without
// granting them cross-operator visibility. Admin is the only global viewer;
// operator, finance, and viewer are restricted to their own historical rows.
func supplyUploadReadScope(actor AdminActor) (operator string, all bool, err error) {
	operator = strings.ToLower(strings.TrimSpace(actor.Username))
	role := strings.ToLower(strings.TrimSpace(actor.Role))
	if operator == "" {
		return "", false, ErrAdminForbidden
	}
	switch role {
	case adminRoleAdmin:
		return "", true, nil
	case adminRoleOperator, adminRoleFinance, adminRoleViewer:
		return operator, false, nil
	default:
		return "", false, ErrAdminForbidden
	}
}

func (repository *CustomerRepository) ListSupplyUploadBatches(ctx context.Context, actor AdminActor, limit int) ([]SupplyUploadBatch, error) {
	operator, all, err := supplyUploadReadScope(actor)
	if err != nil {
		return nil, err
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT batch.id, batch.public_id, COALESCE(batch.state, 'completed'), batch.operator_username, batch.product_code,
			batch.source_filename, batch.source_sha256, batch.service_expires_at,
			batch.total_count, batch.inserted_count, batch.updated_count, batch.duplicate_count,
			batch.rejected_count, COALESCE(batch.declared_count, batch.total_count), COALESCE(batch.received_count, batch.total_count),
			COALESCE(batch.staged_count, batch.total_count), COALESCE(batch.processed_count, batch.total_count),
			COALESCE(batch.ready_count, batch.inserted_count + batch.updated_count + batch.duplicate_count),
			COALESCE(batch.source_bytes, 0), COALESCE(batch.error_code, ''), COALESCE(batch.error_message, ''),
			batch.created_at, batch.updated_at,
			ARRAY(
				SELECT DISTINCT item.workspace_id
				FROM supply_upload_items AS item
				WHERE item.batch_id = batch.id AND NULLIF(BTRIM(item.workspace_id), '') IS NOT NULL
				ORDER BY item.workspace_id
			)
		FROM supply_upload_batches AS batch
		WHERE $1::boolean OR batch.operator_username = $2
		ORDER BY batch.created_at DESC, batch.id DESC
		LIMIT $3`, all, operator, limit)
	if err != nil {
		return nil, fmt.Errorf("list supply upload batches: %w", err)
	}
	defer rows.Close()
	result := make([]SupplyUploadBatch, 0)
	for rows.Next() {
		batch, err := scanSupplyUploadBatchExtended(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, batch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read supply upload batches: %w", err)
	}
	return result, nil
}

func (repository *CustomerRepository) GetSupplyUploadBatch(ctx context.Context, actor AdminActor, publicID string) (SupplyUploadBatchDetail, error) {
	operator, all, err := supplyUploadReadScope(actor)
	if err != nil {
		return SupplyUploadBatchDetail{}, err
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return SupplyUploadBatchDetail{}, errors.New("customer repository is not initialized")
	}
	publicID = strings.TrimSpace(publicID)
	if publicID == "" {
		return SupplyUploadBatchDetail{}, errors.New("upload batch id is required")
	}
	row := repository.database.pool.QueryRow(ctx, `
		SELECT batch.id, batch.public_id, COALESCE(batch.state, 'completed'), batch.operator_username, batch.product_code,
			batch.source_filename, batch.source_sha256, batch.service_expires_at,
			batch.total_count, batch.inserted_count, batch.updated_count, batch.duplicate_count,
			batch.rejected_count, COALESCE(batch.declared_count, batch.total_count), COALESCE(batch.received_count, batch.total_count),
			COALESCE(batch.staged_count, batch.total_count), COALESCE(batch.processed_count, batch.total_count),
			COALESCE(batch.ready_count, batch.inserted_count + batch.updated_count + batch.duplicate_count),
			COALESCE(batch.source_bytes, 0), COALESCE(batch.error_code, ''), COALESCE(batch.error_message, ''),
			batch.created_at, batch.updated_at,
			ARRAY(
				SELECT DISTINCT item.workspace_id
				FROM supply_upload_items AS item
				WHERE item.batch_id = batch.id AND NULLIF(BTRIM(item.workspace_id), '') IS NOT NULL
				ORDER BY item.workspace_id
			)
		FROM supply_upload_batches AS batch
		WHERE batch.public_id = $1 AND ($2::boolean OR batch.operator_username = $3)`, publicID, all, operator)
	batch, err := scanSupplyUploadBatchExtended(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SupplyUploadBatchDetail{}, ErrNotFound
		}
		return SupplyUploadBatchDetail{}, err
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT item_index, COALESCE(workspace_id, ''), COALESCE(email_normalized, ''),
			COALESCE(identity_id::text, ''), COALESCE(supply_unit_id::text, ''), status,
			COALESCE(reject_reason, ''), COALESCE(credential_fingerprint, ''), ttl_inherited, created_at
		FROM supply_upload_items
		WHERE batch_id = $1
		ORDER BY item_index`, batch.ID)
	if err != nil {
		return SupplyUploadBatchDetail{}, fmt.Errorf("list supply upload items: %w", err)
	}
	defer rows.Close()
	items := make([]SupplyUploadItem, 0, batch.Total)
	for rows.Next() {
		var item SupplyUploadItem
		if err := rows.Scan(&item.Index, &item.WorkspaceID, &item.Email, &item.IdentityID,
			&item.SupplyUnitID, &item.Status, &item.RejectReason,
			&item.CredentialFingerprint, &item.TTLInherited, &item.CreatedAt); err != nil {
			return SupplyUploadBatchDetail{}, fmt.Errorf("scan supply upload item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return SupplyUploadBatchDetail{}, fmt.Errorf("read supply upload items: %w", err)
	}
	return SupplyUploadBatchDetail{Batch: batch, Items: items}, nil
}

func (repository *CustomerRepository) ListSupplyUploadOperatorStats(ctx context.Context, actor AdminActor) ([]SupplyUploadOperatorStat, error) {
	operator, all, err := supplyUploadReadScope(actor)
	if err != nil {
		return nil, err
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT operator_username, COUNT(*)::integer, COALESCE(SUM(total_count), 0)::integer,
			COALESCE(SUM(inserted_count), 0)::integer, COALESCE(SUM(updated_count), 0)::integer,
			COALESCE(SUM(duplicate_count), 0)::integer, COALESCE(SUM(rejected_count), 0)::integer,
			MAX(created_at)
		FROM supply_upload_batches
		WHERE $1::boolean OR operator_username = $2
		GROUP BY operator_username
		ORDER BY MAX(created_at) DESC, operator_username`, all, operator)
	if err != nil {
		return nil, fmt.Errorf("list supply upload operator stats: %w", err)
	}
	defer rows.Close()
	result := make([]SupplyUploadOperatorStat, 0)
	for rows.Next() {
		var stat SupplyUploadOperatorStat
		if err := rows.Scan(&stat.Operator, &stat.Batches, &stat.Total, &stat.Inserted,
			&stat.Updated, &stat.Duplicates, &stat.Rejected, &stat.LastUpload); err != nil {
			return nil, fmt.Errorf("scan supply upload operator stats: %w", err)
		}
		result = append(result, stat)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read supply upload operator stats: %w", err)
	}
	return result, nil
}

// ListSupplierUploadBatches is intentionally actor-scoped. Supplier-facing
// APIs must never call the admin-wide ListSupplyUploadBatches method.
func (repository *CustomerRepository) ListSupplierUploadBatches(ctx context.Context, actor AdminActor, limit int) ([]SupplierUploadBatch, error) {
	if !actor.can(adminRoleViewer) {
		return nil, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	operator := strings.ToLower(strings.TrimSpace(actor.Username))
	if operator == "" {
		return nil, ErrAdminForbidden
	}
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT batch.id, batch.public_id, COALESCE(batch.state, 'completed'), batch.operator_username, batch.product_code,
			batch.source_filename, batch.source_sha256, batch.service_expires_at,
			batch.total_count, batch.inserted_count, batch.updated_count, batch.duplicate_count,
			batch.rejected_count, COALESCE(batch.declared_count, batch.total_count), COALESCE(batch.received_count, batch.total_count),
			COALESCE(batch.staged_count, batch.total_count), COALESCE(batch.processed_count, batch.total_count),
			COALESCE(batch.ready_count, batch.inserted_count + batch.updated_count + batch.duplicate_count),
			COALESCE(batch.source_bytes, 0), COALESCE(batch.error_code, ''), COALESCE(batch.error_message, ''),
			batch.created_at, batch.updated_at,
			ARRAY(
				SELECT DISTINCT item.workspace_id
				FROM supply_upload_items AS item
				WHERE item.batch_id = batch.id AND NULLIF(BTRIM(item.workspace_id), '') IS NOT NULL
				ORDER BY item.workspace_id
			)
		FROM supply_upload_batches AS batch
		WHERE batch.operator_username = $1
		ORDER BY batch.created_at DESC, batch.id DESC
		LIMIT $2`, operator, limit)
	if err != nil {
		return nil, fmt.Errorf("list supplier upload batches: %w", err)
	}
	defer rows.Close()
	result := make([]SupplierUploadBatch, 0)
	for rows.Next() {
		batch, err := scanSupplyUploadBatchExtended(rows)
		if err != nil {
			return nil, fmt.Errorf("scan supplier upload batch: %w", err)
		}
		result = append(result, supplierUploadBatchProjection(batch))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read supplier upload batches: %w", err)
	}
	return result, nil
}

func (repository *CustomerRepository) GetSupplierUploadBatch(ctx context.Context, actor AdminActor, publicID string) (SupplierUploadBatchDetail, error) {
	if !actor.can(adminRoleViewer) {
		return SupplierUploadBatchDetail{}, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return SupplierUploadBatchDetail{}, errors.New("customer repository is not initialized")
	}
	operator := strings.ToLower(strings.TrimSpace(actor.Username))
	publicID = strings.TrimSpace(publicID)
	if operator == "" || publicID == "" {
		return SupplierUploadBatchDetail{}, ErrNotFound
	}
	row := repository.database.pool.QueryRow(ctx, `
		SELECT batch.id, batch.public_id, COALESCE(batch.state, 'completed'), batch.operator_username, batch.product_code,
			batch.source_filename, batch.source_sha256, batch.service_expires_at,
			batch.total_count, batch.inserted_count, batch.updated_count, batch.duplicate_count,
			batch.rejected_count, COALESCE(batch.declared_count, batch.total_count), COALESCE(batch.received_count, batch.total_count),
			COALESCE(batch.staged_count, batch.total_count), COALESCE(batch.processed_count, batch.total_count),
			COALESCE(batch.ready_count, batch.inserted_count + batch.updated_count + batch.duplicate_count),
			COALESCE(batch.source_bytes, 0), COALESCE(batch.error_code, ''), COALESCE(batch.error_message, ''),
			batch.created_at, batch.updated_at,
			ARRAY(
				SELECT DISTINCT item.workspace_id
				FROM supply_upload_items AS item
				WHERE item.batch_id = batch.id AND NULLIF(BTRIM(item.workspace_id), '') IS NOT NULL
				ORDER BY item.workspace_id
			)
		FROM supply_upload_batches AS batch
		WHERE batch.public_id = $1 AND batch.operator_username = $2`, publicID, operator)
	batch, err := scanSupplyUploadBatchExtended(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SupplierUploadBatchDetail{}, ErrNotFound
		}
		return SupplierUploadBatchDetail{}, fmt.Errorf("load supplier upload batch: %w", err)
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT item.item_index, COALESCE(item.workspace_id, ''), COALESCE(item.email_normalized, ''),
			item.status, COALESCE(item.reject_reason, ''), item.created_at
		FROM supply_upload_items AS item
		JOIN supply_upload_batches AS batch ON batch.id = item.batch_id
		WHERE item.batch_id = $1 AND batch.operator_username = $2
		ORDER BY item.item_index`, batch.ID, operator)
	if err != nil {
		return SupplierUploadBatchDetail{}, fmt.Errorf("list supplier upload items: %w", err)
	}
	defer rows.Close()
	items := make([]SupplierUploadItem, 0, batch.Total)
	for rows.Next() {
		var item SupplierUploadItem
		if err := rows.Scan(&item.Index, &item.WorkspaceID, &item.Email,
			&item.Status, &item.RejectReason, &item.CreatedAt); err != nil {
			return SupplierUploadBatchDetail{}, fmt.Errorf("scan supplier upload item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return SupplierUploadBatchDetail{}, fmt.Errorf("read supplier upload items: %w", err)
	}
	return SupplierUploadBatchDetail{Batch: supplierUploadBatchProjection(batch), Items: items}, nil
}

func (repository *CustomerRepository) SupplierUploadStats(ctx context.Context, actor AdminActor) (SupplierUploadStat, error) {
	if !actor.can(adminRoleViewer) {
		return SupplierUploadStat{}, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return SupplierUploadStat{}, errors.New("customer repository is not initialized")
	}
	operator := strings.ToLower(strings.TrimSpace(actor.Username))
	if operator == "" {
		return SupplierUploadStat{}, ErrAdminForbidden
	}
	stat := SupplierUploadStat{OperatorUsername: operator}
	var lastUpload *time.Time
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT COUNT(*)::integer, COALESCE(SUM(total_count), 0)::integer,
			COALESCE(SUM(inserted_count), 0)::integer, COALESCE(SUM(updated_count), 0)::integer,
			COALESCE(SUM(duplicate_count), 0)::integer, COALESCE(SUM(rejected_count), 0)::integer,
			MAX(created_at)
		FROM supply_upload_batches
		WHERE operator_username = $1`, operator).Scan(
		&stat.Batches, &stat.Total, &stat.Inserted, &stat.Updated,
		&stat.Duplicates, &stat.Rejected, &lastUpload,
	); err != nil {
		return SupplierUploadStat{}, fmt.Errorf("load supplier upload stats: %w", err)
	}
	if lastUpload != nil {
		lastUploadUTC := lastUpload.UTC()
		stat.LastUpload = &lastUploadUTC
	}
	return stat, nil
}

func supplierUploadBatchProjection(batch SupplyUploadBatch) SupplierUploadBatch {
	return SupplierUploadBatch{
		PublicID:         batch.PublicID,
		State:            batch.State,
		OperatorUsername: batch.Operator,
		WorkspaceIDs:     append([]string(nil), batch.WorkspaceIDs...),
		ProductCode:      batch.ProductCode,
		SourceFilename:   batch.SourceFilename,
		SourceSHA256:     batch.SourceSHA256,
		ServiceExpiresAt: batch.ServiceExpiresAt,
		Total:            batch.Total,
		Inserted:         batch.Inserted,
		Updated:          batch.Updated,
		Duplicates:       batch.Duplicates,
		Rejected:         batch.Rejected,
		CreatedAt:        batch.CreatedAt,
		UpdatedAt:        batch.UpdatedAt,
	}
}

type supplyUploadBatchScanner interface {
	Scan(dest ...any) error
}

func scanSupplyUploadBatch(row supplyUploadBatchScanner) (SupplyUploadBatch, error) {
	var batch SupplyUploadBatch
	if err := row.Scan(
		&batch.ID, &batch.PublicID, &batch.Operator, &batch.ProductCode,
		&batch.SourceFilename, &batch.SourceSHA256, &batch.ServiceExpiresAt,
		&batch.Total, &batch.Inserted, &batch.Updated, &batch.Duplicates,
		&batch.Rejected, &batch.CreatedAt, &batch.UpdatedAt, &batch.WorkspaceIDs,
	); err != nil {
		return SupplyUploadBatch{}, err
	}
	return batch, nil
}
