package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var ErrNotFound = errors.New("not found")

const sub2WorkspaceSecretRefPrefix = "redis:sub2:workspace:"
const sub2PersonEmailMarker = ":email:"

type Store struct {
	client *redis.Client
	aead   cipher.AEAD
	prefix string
}

type AuthorizedSub2Secret struct {
	SecretRef   string
	WorkspaceID string
	Email       string
	Fingerprint string
	Account     json.RawMessage
}

type AuthorizedSub2SecretResult struct {
	Secret AuthorizedSub2Secret
	Err    error
}

func sub2PersonSecretRef(workspaceID, email string) string {
	workspaceID = strings.TrimSpace(workspaceID)
	email = strings.ToLower(strings.TrimSpace(email))
	return sub2WorkspaceSecretRefPrefix + workspaceID + sub2PersonEmailMarker + email
}

func sub2LegacyWorkspaceSecretRef(workspaceID string) string {
	return sub2WorkspaceSecretRefPrefix + strings.TrimSpace(workspaceID)
}

func parseSub2SecretRef(secretRef string) (workspaceID, email string, err error) {
	if strings.TrimSpace(secretRef) != secretRef || !strings.HasPrefix(secretRef, sub2WorkspaceSecretRefPrefix) {
		return "", "", errors.New("secret_ref must use redis:sub2:workspace:<workspace_id>[:email:<email>]")
	}
	rest := strings.TrimPrefix(secretRef, sub2WorkspaceSecretRefPrefix)
	if rest == "" {
		return "", "", errors.New("secret_ref workspace_id is invalid")
	}
	if marker := strings.Index(rest, sub2PersonEmailMarker); marker >= 0 {
		workspaceID = rest[:marker]
		email = strings.ToLower(strings.TrimSpace(rest[marker+len(sub2PersonEmailMarker):]))
		if email == "" {
			return "", "", errors.New("secret_ref email is invalid")
		}
	} else {
		workspaceID = rest
	}
	if err := validateSub2WorkspaceIDToken(workspaceID); err != nil {
		return "", "", err
	}
	return workspaceID, email, nil
}

func parseAnySub2SecretRef(secretRef string) (workspaceID, email string, err error) {
	if isSub2VersionedSecretRef(secretRef) {
		workspaceID, email, _, err = parseSub2VersionedSecretRef(secretRef)
		return workspaceID, email, err
	}
	return parseSub2SecretRef(secretRef)
}

func validateSub2WorkspaceIDToken(workspaceID string) error {
	if len(workspaceID) < 3 || len(workspaceID) > 128 {
		return errors.New("secret_ref workspace_id is invalid")
	}
	for _, character := range workspaceID {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9') || character == '_' || character == '-' {
			continue
		}
		return errors.New("secret_ref workspace_id is invalid")
	}
	return nil
}

type Account struct {
	ID          int64  `json:"id"`
	Email       string `json:"email"`
	WorkspaceID string `json:"workspace_id"`
	Token       string `json:"-"`
	UpdatedAt   string `json:"updated_at"`
}

type ParentAccount struct {
	ID          int64  `json:"id"`
	Email       string `json:"email"`
	Token       string `json:"-"`
	WorkspaceID string `json:"workspace_id"`
	UpdatedAt   string `json:"updated_at"`
}

type AccountDetail struct {
	ID              int64  `json:"id"`
	Email           string `json:"email"`
	WorkspaceID     string `json:"workspace_id"`
	UpdatedAt       string `json:"updated_at"`
	LatestWorkspace string `json:"latest_workspace"`
	LatestStatus    string `json:"latest_status"`
	StatusLabel     string `json:"status_label"`
	LatestError     string `json:"latest_error"`
	LatestAt        string `json:"latest_at"`
	MailMatched     bool   `json:"mail_matched"`
	MailUpdatedAt   string `json:"mail_updated_at"`
	Authorized      bool   `json:"authorized"`
}

type MailCredential struct {
	Email        string `json:"email"`
	Password     string `json:"-"`
	ClientID     string `json:"client_id,omitempty"`
	RefreshToken string `json:"-"`
	UpdatedAt    string `json:"updated_at"`
}

type AccountHistory struct {
	JobID       string `json:"job_id"`
	WorkspaceID string `json:"workspace_id"`
	Status      string `json:"status"`
	StatusLabel string `json:"status_label"`
	Error       string `json:"error"`
	CreatedAt   string `json:"created_at"`
}

type AccountProfile struct {
	Account AccountDetail    `json:"account"`
	History []AccountHistory `json:"history"`
}

type ProxyEntry struct {
	ID        int64  `json:"id"`
	URL       string `json:"-"`
	UpdatedAt string `json:"updated_at"`
}

type Job struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	OutputDir   string   `json:"output_dir"`
	Status      string   `json:"status"`
	StatusLabel string   `json:"status_label"`
	CreatedAt   string   `json:"created_at"`
	StartedAt   *string  `json:"started_at"`
	FinishedAt  *string  `json:"finished_at"`
	ExitCode    *int     `json:"exit_code"`
	Logs        []string `json:"logs,omitempty"`
}

type JoinResult struct {
	JobID       string `json:"job_id"`
	AccountID   int64  `json:"account_id"`
	Email       string `json:"email"`
	WorkspaceID string `json:"workspace_id"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	CreatedAt   string `json:"created_at"`
}

func OpenStore(projectDir string) (*Store, error) {
	redisURL := strings.TrimSpace(os.Getenv("CODEXFLOW_REDIS_URL"))
	if redisURL == "" {
		redisURL = "redis://127.0.0.1:6379/0"
	}
	prefix := strings.TrimSpace(os.Getenv("CODEXFLOW_REDIS_PREFIX"))
	if prefix == "" {
		prefix = "codexflow"
	}
	return OpenStoreWithRedis(projectDir, redisURL, prefix)
}

func OpenStoreWithRedis(projectDir, redisURL, prefix string) (*Store, error) {
	dataDir := filepath.Join(projectDir, "runs", "go")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	key, err := loadEncryptionKey(filepath.Join(dataDir, ".master-key"))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse CODEXFLOW_REDIS_URL: %w", err)
	}
	poolSize := 64
	if value := strings.TrimSpace(os.Getenv("CODEXFLOW_REDIS_POOL_SIZE")); value != "" {
		parsed, parseErr := strconv.Atoi(value)
		if parseErr != nil || parsed < 1 {
			return nil, errors.New("CODEXFLOW_REDIS_POOL_SIZE must be a positive integer")
		}
		poolSize = parsed
	}
	options.PoolSize = poolSize
	options.MinIdleConns = min(16, poolSize)
	options.MaxIdleConns = poolSize
	options.ReadTimeout = 5 * time.Second
	options.WriteTimeout = 5 * time.Second
	options.PoolTimeout = 10 * time.Second
	client := redis.NewClient(options)
	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		client.Close()
		return nil, fmt.Errorf("connect redis: %w", err)
	}
	store := &Store{client: client, aead: aead, prefix: strings.TrimSuffix(prefix, ":")}
	migrationCtx, migrationCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer migrationCancel()
	if err := store.migrateWorkspaceIndexes(migrationCtx); err != nil {
		client.Close()
		return nil, fmt.Errorf("migrate workspace indexes: %w", err)
	}
	if err := store.interruptActiveJobs(context.Background()); err != nil {
		client.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) migrateWorkspaceIndexes(ctx context.Context) error {
	if err := s.migrateWorkspaceIndex(ctx, "account", true); err != nil {
		return err
	}
	return s.migrateWorkspaceIndex(ctx, "parent", false)
}

func (s *Store) migrateWorkspaceIndex(ctx context.Context, kind string, migrateSub2 bool) error {
	ids, err := s.client.ZRange(ctx, s.key(kind+":index"), 0, -1).Result()
	if err != nil {
		return err
	}
	for _, id := range ids {
		recordKey := s.key(kind + ":" + id)
		fields, err := s.client.HGetAll(ctx, recordKey).Result()
		if err != nil {
			return err
		}
		if len(fields) == 0 {
			continue
		}
		workspaceID := strings.TrimSpace(fields["workspace_id"])
		if workspaceID == "" && fields["token_cipher"] != "" {
			token, decryptErr := s.decrypt([]byte(fields["token_cipher"]))
			if decryptErr == nil {
				workspaceID = WorkspaceFromAccessToken(token)
			}
		}
		if workspaceID == "" {
			continue
		}
		if err := s.client.HSet(ctx, recordKey, "workspace_id", workspaceID).Err(); err != nil {
			return err
		}
		inserted, err := s.client.HSetNX(ctx, s.key(kind+":workspace_ids"), workspaceID, id).Result()
		if err != nil {
			return err
		}
		if !inserted {
			mappedID, err := s.client.HGet(ctx, s.key(kind+":workspace_ids"), workspaceID).Result()
			if err != nil {
				return err
			}
			if mappedID != id {
				continue
			}
		}
		lowerEmail := strings.ToLower(strings.TrimSpace(fields["email"]))
		if lowerEmail != "" {
			legacyID, err := s.client.HGet(ctx, s.key(kind+":email_ids"), lowerEmail).Result()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			if legacyID == id {
				if err := s.client.HDel(ctx, s.key(kind+":email_ids"), lowerEmail).Err(); err != nil {
					return err
				}
			}
			if migrateSub2 {
				if err := s.migrateLegacySub2ForWorkspace(ctx, lowerEmail, workspaceID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func loadEncryptionKey(path string) ([]byte, error) {
	if configured := strings.TrimSpace(os.Getenv("CODEXFLOW_MASTER_KEY")); configured != "" {
		key, err := decodeEncryptionKey(configured)
		if err != nil {
			return nil, fmt.Errorf("decode CODEXFLOW_MASTER_KEY: %w", err)
		}
		return key, nil
	}
	return loadOrCreateKey(path)
}

func decodeEncryptionKey(value string) ([]byte, error) {
	decoders := []func(string) ([]byte, error){hex.DecodeString, base64.StdEncoding.DecodeString, base64.RawStdEncoding.DecodeString}
	for _, decode := range decoders {
		if key, err := decode(value); err == nil && len(key) == 32 {
			return key, nil
		}
	}
	return nil, errors.New("key must be 32 bytes encoded as hex or base64")
}

func loadOrCreateKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		if len(data) != 32 {
			return nil, errors.New("database master key has invalid length")
		}
		return data, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	data = make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *Store) key(suffix string) string {
	return s.prefix + ":" + suffix
}

func (s *Store) encrypt(value string) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return s.aead.Seal(nonce, nonce, []byte(value), nil), nil
}

func (s *Store) decrypt(value []byte) (string, error) {
	nonceSize := s.aead.NonceSize()
	if len(value) < nonceSize {
		return "", errors.New("encrypted value is truncated")
	}
	plain, err := s.aead.Open(nil, value[:nonceSize], value[nonceSize:], nil)
	if err != nil {
		return "", errors.New("decrypt value failed")
	}
	return string(plain), nil
}

func (s *Store) customerRecoveryReplayPayloadKey(recoveryID string, credentialVersion int64, responseSHA string) (string, error) {
	trimmedRecoveryID := strings.TrimSpace(recoveryID)
	if trimmedRecoveryID != recoveryID || recoveryID == "" || len(recoveryID) > 128 {
		return "", errors.New("customer recovery id is invalid")
	}
	for _, character := range recoveryID {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '-' || character == '_' {
			continue
		}
		return "", errors.New("customer recovery id is invalid")
	}
	if credentialVersion < 1 {
		return "", errors.New("customer recovery credential version is invalid")
	}
	if strings.TrimSpace(responseSHA) != responseSHA {
		return "", errors.New("customer recovery response sha256 is invalid")
	}
	responseSHA = strings.ToLower(responseSHA)
	decodedSHA, err := hex.DecodeString(responseSHA)
	if err != nil || len(decodedSHA) != sha256.Size {
		return "", errors.New("customer recovery response sha256 is invalid")
	}
	return s.key("customer:credential_recovery:replay:" + recoveryID + ":v" + strconv.FormatInt(credentialVersion, 10) + ":" + responseSHA), nil
}

// PutCustomerRecoveryReplayPayload stores the immutable response artifact used
// for an idempotent customer recovery claim replay. The response digest is part
// of the key, so retrying the same write may replace only the same artifact and
// cannot overwrite another credential version or response.
func (s *Store) PutCustomerRecoveryReplayPayload(
	ctx context.Context,
	recoveryID string,
	credentialVersion int64,
	responseSHA string,
	payload []byte,
	replayUntil time.Time,
) error {
	if s == nil || s.client == nil || s.aead == nil {
		return errors.New("customer recovery replay store is unavailable")
	}
	key, err := s.customerRecoveryReplayPayloadKey(recoveryID, credentialVersion, responseSHA)
	if err != nil {
		return err
	}
	if len(payload) == 0 || !json.Valid(payload) {
		return errors.New("customer recovery replay payload is invalid json")
	}
	if !strings.EqualFold(sha256Hex(payload), responseSHA) {
		return errors.New("customer recovery replay payload sha256 does not match")
	}
	replayUntil = replayUntil.UTC()
	ttl := time.Until(replayUntil)
	if ttl <= 0 {
		return errors.New("customer recovery replay expiry must be in the future")
	}
	ciphertext, err := s.encrypt(string(payload))
	if err != nil {
		return fmt.Errorf("encrypt customer recovery replay payload: %w", err)
	}
	if err := s.client.Set(ctx, key, ciphertext, ttl).Err(); err != nil {
		return fmt.Errorf("store customer recovery replay payload: %w", err)
	}
	return nil
}

// CustomerRecoveryReplayPayload loads and authenticates a previously stored
// idempotent claim response. Callers receive their own copy of the plaintext.
func (s *Store) CustomerRecoveryReplayPayload(
	ctx context.Context,
	recoveryID string,
	credentialVersion int64,
	responseSHA string,
) ([]byte, error) {
	if s == nil || s.client == nil || s.aead == nil {
		return nil, errors.New("customer recovery replay store is unavailable")
	}
	key, err := s.customerRecoveryReplayPayloadKey(recoveryID, credentialVersion, responseSHA)
	if err != nil {
		return nil, err
	}
	ciphertext, err := s.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load customer recovery replay payload: %w", err)
	}
	plain, err := s.decrypt(ciphertext)
	if err != nil {
		return nil, fmt.Errorf("decrypt customer recovery replay payload: %w", err)
	}
	payload := append([]byte(nil), plain...)
	if len(payload) == 0 || !json.Valid(payload) {
		return nil, errors.New("customer recovery replay payload is invalid json")
	}
	if !strings.EqualFold(sha256Hex(payload), responseSHA) {
		return nil, errors.New("customer recovery replay payload sha256 does not match")
	}
	return payload, nil
}

var upsertAccountScript = redis.NewScript(`
local workspaceID = ARGV[1]
local email = ARGV[2]
local lowerEmail = string.lower(email)
local id = redis.call('HGET', KEYS[1], workspaceID)
local created = false
if not id then
  local legacyID = redis.call('HGET', KEYS[4], lowerEmail)
  if legacyID then
    local legacyWorkspaceID = redis.call('HGET', ARGV[7] .. legacyID, 'workspace_id')
    if not legacyWorkspaceID or legacyWorkspaceID == '' or legacyWorkspaceID == workspaceID then
      id = legacyID
    end
  end
end
if not id then
  id = redis.call('INCR', KEYS[2])
  created = true
end
redis.call('HSET', KEYS[1], workspaceID, id)
local accountKey = ARGV[7] .. id
if created or redis.call('EXISTS', accountKey) == 0 then
  redis.call('HSET', accountKey, 'created_at', ARGV[5])
end
redis.call('HSET', accountKey,
  'id', id, 'email', ARGV[2], 'token_hash', ARGV[3],
  'token_cipher', ARGV[4], 'workspace_id', workspaceID, 'updated_at', ARGV[5])
if redis.call('HGET', KEYS[4], lowerEmail) == id then
  redis.call('HDEL', KEYS[4], lowerEmail)
end
redis.call('ZADD', KEYS[3], ARGV[6], id)
return id
`)

func (s *Store) UpsertAccount(ctx context.Context, email, workspaceID, token string) (int64, error) {
	email = strings.TrimSpace(email)
	workspaceID = strings.TrimSpace(workspaceID)
	if email == "" || workspaceID == "" || strings.TrimSpace(token) == "" {
		return 0, errors.New("email, workspace_id, and access token are required")
	}
	ciphertext, err := s.encrypt(token)
	if err != nil {
		return 0, err
	}
	hash := sha256.Sum256([]byte(token))
	now := nowISO()
	result, err := upsertAccountScript.Run(ctx, s.client, []string{
		s.key("account:workspace_ids"), s.key("account:seq"), s.key("account:index"), s.key("account:email_ids"),
	}, workspaceID, email, hex.EncodeToString(hash[:]), ciphertext, now, time.Now().UnixMilli(), s.key("account:")).Int64()
	if err != nil {
		return 0, fmt.Errorf("save account workspace %s: %w", workspaceID, err)
	}
	if err := s.migrateLegacySub2ForWorkspace(ctx, email, workspaceID); err != nil {
		return 0, err
	}
	return result, nil
}

func (s *Store) migrateLegacySub2ForWorkspace(ctx context.Context, email, workspaceID string) error {
	lowerEmail := strings.ToLower(strings.TrimSpace(email))
	workspaceID = strings.TrimSpace(workspaceID)
	if lowerEmail == "" || workspaceID == "" {
		return nil
	}
	legacyKey := s.key("sub2:" + lowerEmail)
	legacyFields, err := s.client.HGetAll(ctx, legacyKey).Result()
	if err != nil {
		return err
	}
	if len(legacyFields) == 0 {
		return nil
	}
	workspaceKey := s.key("sub2:workspace:" + workspaceID + sub2PersonEmailMarker + lowerEmail)
	exists, err := s.client.Exists(ctx, workspaceKey).Result()
	if err != nil {
		return err
	}
	if exists == 0 {
		values := make(map[string]any, len(legacyFields)+2)
		for key, value := range legacyFields {
			values[key] = value
		}
		values["workspace_id"] = workspaceID
		values["email"] = lowerEmail
		if err := s.client.HSet(ctx, workspaceKey, values).Err(); err != nil {
			return err
		}
	}
	return s.client.Del(ctx, legacyKey).Err()
}

var deleteAccountScript = redis.NewScript(`
local email = redis.call('HGET', KEYS[1], 'email')
if not email then
  return 0
end
local lowerEmail = string.lower(email)
local workspaceID = redis.call('HGET', KEYS[1], 'workspace_id')
if workspaceID and workspaceID ~= '' and redis.call('HGET', KEYS[2], workspaceID) == ARGV[1] then
  redis.call('HDEL', KEYS[2], workspaceID)
end
if redis.call('HGET', KEYS[3], lowerEmail) == ARGV[1] then
  redis.call('HDEL', KEYS[3], lowerEmail)
end
local resultIDs = redis.call('LRANGE', KEYS[6], 0, -1)
for _, resultID in ipairs(resultIDs) do
  redis.call('DEL', ARGV[5] .. resultID)
end
redis.call('ZREM', KEYS[4], ARGV[1])
redis.call('HDEL', KEYS[5], ARGV[1])
if workspaceID and workspaceID ~= '' then
  redis.call('DEL', ARGV[3] .. workspaceID)
end
local hasOtherEmailAccount = false
local accountIDs = redis.call('ZRANGE', KEYS[4], 0, -1)
for _, otherID in ipairs(accountIDs) do
  local otherEmail = redis.call('HGET', ARGV[6] .. otherID, 'email')
  if otherEmail and string.lower(otherEmail) == lowerEmail then
    hasOtherEmailAccount = true
    break
  end
end
if not hasOtherEmailAccount then
  redis.call('ZREM', KEYS[7], lowerEmail)
  redis.call('DEL', ARGV[2] .. lowerEmail, ARGV[4] .. lowerEmail)
end
redis.call('DEL', KEYS[1], KEYS[6])
return 1
`)

func (s *Store) DeleteAccount(ctx context.Context, id int64) error {
	if id <= 0 {
		return ErrNotFound
	}
	idValue := strconv.FormatInt(id, 10)
	deleted, err := deleteAccountScript.Run(ctx, s.client, []string{
		s.key("account:" + idValue),
		s.key("account:workspace_ids"),
		s.key("account:email_ids"),
		s.key("account:index"),
		s.key("account:latest_result"),
		s.key("account:results:" + idValue),
		s.key("mail:index"),
	}, idValue, s.key("sub2:"), s.key("sub2:workspace:"), s.key("mail:"), s.key("result:"), s.key("account:")).Int()
	if err != nil {
		return err
	}
	if deleted == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteAccounts(ctx context.Context, ids []int64) (int, error) {
	deleted := 0
	for _, id := range normalizedIDs(ids) {
		err := s.DeleteAccount(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

func (s *Store) AccountsByIDs(ctx context.Context, ids []int64) ([]Account, error) {
	ids = normalizedIDs(ids)
	if len(ids) == 0 {
		return []Account{}, nil
	}
	pipe := s.client.Pipeline()
	commands := make([]*redis.MapStringStringCmd, len(ids))
	for i, id := range ids {
		commands[i] = pipe.HGetAll(ctx, s.key("account:"+strconv.FormatInt(id, 10)))
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	accounts := make([]Account, 0, len(ids))
	for _, command := range commands {
		fields := command.Val()
		if len(fields) == 0 {
			continue
		}
		id, err := strconv.ParseInt(fields["id"], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid account id in redis: %w", err)
		}
		token, err := s.decrypt([]byte(fields["token_cipher"]))
		if err != nil {
			return nil, fmt.Errorf("decrypt account %s: %w", fields["email"], err)
		}
		accounts = append(accounts, Account{
			ID:          id,
			Email:       fields["email"],
			WorkspaceID: fields["workspace_id"],
			Token:       token,
			UpdatedAt:   fields["updated_at"],
		})
	}
	return accounts, nil
}

func (s *Store) FilterAccountsWithoutWorkspaceSuccess(
	ctx context.Context,
	accounts []Account,
	workspaceID string,
) ([]Account, []Account, error) {
	if len(accounts) == 0 {
		return []Account{}, []Account{}, nil
	}
	pipe := s.client.Pipeline()
	historyCommands := make(map[int64]*redis.StringSliceCmd, len(accounts))
	for _, account := range accounts {
		historyCommands[account.ID] = pipe.LRange(ctx, s.key("account:results:"+strconv.FormatInt(account.ID, 10)), 0, 199)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, nil, err
	}
	resultIDs := map[string]bool{}
	for _, command := range historyCommands {
		for _, resultID := range command.Val() {
			resultIDs[resultID] = true
		}
	}
	resultPipe := s.client.Pipeline()
	resultCommands := make(map[string]*redis.MapStringStringCmd, len(resultIDs))
	for resultID := range resultIDs {
		resultCommands[resultID] = resultPipe.HGetAll(ctx, s.key("result:"+resultID))
	}
	if len(resultCommands) > 0 {
		if _, err := resultPipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return nil, nil, err
		}
	}
	succeededIDs := map[int64]bool{}
	for _, command := range resultCommands {
		fields := command.Val()
		if fields["workspace_id"] != workspaceID || !successfulJoinStatus(fields["status"]) {
			continue
		}
		accountID, err := strconv.ParseInt(fields["account_id"], 10, 64)
		if err == nil {
			succeededIDs[accountID] = true
		}
	}
	eligible := make([]Account, 0, len(accounts))
	skipped := make([]Account, 0)
	for _, account := range accounts {
		if succeededIDs[account.ID] {
			skipped = append(skipped, account)
		} else {
			eligible = append(eligible, account)
		}
	}
	return eligible, skipped, nil
}

func successfulJoinStatus(status string) bool {
	switch status {
	case "requested", "joined", "succeeded":
		return true
	default:
		return false
	}
}

var upsertParentAccountScript = redis.NewScript(`
local workspaceID = ARGV[1]
local email = ARGV[2]
local lowerEmail = string.lower(email)
local id = redis.call('HGET', KEYS[1], workspaceID)
local created = false
if not id then
  local legacyID = redis.call('HGET', KEYS[4], lowerEmail)
  if legacyID then
    local legacyWorkspaceID = redis.call('HGET', ARGV[7] .. legacyID, 'workspace_id')
    if not legacyWorkspaceID or legacyWorkspaceID == '' or legacyWorkspaceID == workspaceID then
      id = legacyID
    end
  end
end
if not id then
  id = redis.call('INCR', KEYS[2])
  created = true
end
redis.call('HSET', KEYS[1], workspaceID, id)
local accountKey = ARGV[7] .. id
if created or redis.call('EXISTS', accountKey) == 0 then
  redis.call('HSET', accountKey, 'created_at', ARGV[5])
end
redis.call('HSET', accountKey,
  'id', id, 'email', ARGV[2], 'token_hash', ARGV[3],
  'token_cipher', ARGV[4], 'updated_at', ARGV[5], 'workspace_id', workspaceID)
if redis.call('HGET', KEYS[4], lowerEmail) == id then
  redis.call('HDEL', KEYS[4], lowerEmail)
end
redis.call('ZADD', KEYS[3], ARGV[6], id)
return id
`)

func (s *Store) UpsertParentAccount(ctx context.Context, email, token string) (int64, error) {
	return s.UpsertParentSession(ctx, email, token, WorkspaceFromAccessToken(token))
}

func (s *Store) UpsertParentSession(ctx context.Context, email, token, workspaceID string) (int64, error) {
	email = strings.TrimSpace(email)
	workspaceID = strings.TrimSpace(workspaceID)
	if email == "" || workspaceID == "" || strings.TrimSpace(token) == "" {
		return 0, errors.New("email, workspace_id, and access token are required")
	}
	ciphertext, err := s.encrypt(token)
	if err != nil {
		return 0, err
	}
	hash := sha256.Sum256([]byte(token))
	now := nowISO()
	result, err := upsertParentAccountScript.Run(ctx, s.client, []string{
		s.key("parent:workspace_ids"), s.key("parent:seq"), s.key("parent:index"), s.key("parent:email_ids"),
	}, workspaceID, email, hex.EncodeToString(hash[:]), ciphertext, now, time.Now().UnixMilli(), s.key("parent:")).Int64()
	if err != nil {
		return 0, fmt.Errorf("save parent workspace %s: %w", workspaceID, err)
	}
	return result, nil
}

func (s *Store) ListParentAccounts(ctx context.Context) ([]ParentAccount, error) {
	ids, err := s.client.ZRevRange(ctx, s.key("parent:index"), 0, 1999).Result()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []ParentAccount{}, nil
	}
	pipe := s.client.Pipeline()
	commands := make([]*redis.MapStringStringCmd, len(ids))
	for i, id := range ids {
		commands[i] = pipe.HGetAll(ctx, s.key("parent:"+id))
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	parents := make([]ParentAccount, 0, len(ids))
	for _, command := range commands {
		fields := command.Val()
		if len(fields) == 0 {
			continue
		}
		id, err := strconv.ParseInt(fields["id"], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid parent account id in redis: %w", err)
		}
		workspaceID := fields["workspace_id"]
		if workspaceID == "" && fields["token_cipher"] != "" {
			token, decryptErr := s.decrypt([]byte(fields["token_cipher"]))
			if decryptErr != nil {
				return nil, fmt.Errorf("decrypt parent account %s: %w", fields["email"], decryptErr)
			}
			workspaceID = WorkspaceFromAccessToken(token)
			if workspaceID != "" {
				if err := s.client.HSet(ctx, s.key("parent:"+strconv.FormatInt(id, 10)), "workspace_id", workspaceID).Err(); err != nil {
					return nil, err
				}
			}
		}
		parents = append(parents, ParentAccount{ID: id, Email: fields["email"], WorkspaceID: workspaceID, UpdatedAt: fields["updated_at"]})
	}
	return parents, nil
}

func (s *Store) ParentAccountByID(ctx context.Context, id int64) (ParentAccount, error) {
	if id <= 0 {
		return ParentAccount{}, ErrNotFound
	}
	fields, err := s.client.HGetAll(ctx, s.key("parent:"+strconv.FormatInt(id, 10))).Result()
	if err != nil {
		return ParentAccount{}, err
	}
	if len(fields) == 0 {
		return ParentAccount{}, ErrNotFound
	}
	token, err := s.decrypt([]byte(fields["token_cipher"]))
	if err != nil {
		return ParentAccount{}, fmt.Errorf("decrypt parent account %s: %w", fields["email"], err)
	}
	return ParentAccount{ID: id, Email: fields["email"], Token: token, WorkspaceID: fields["workspace_id"], UpdatedAt: fields["updated_at"]}, nil
}

var deleteParentAccountScript = redis.NewScript(`
local email = redis.call('HGET', KEYS[1], 'email')
if not email then
  return 0
end
local workspaceID = redis.call('HGET', KEYS[1], 'workspace_id')
if workspaceID and workspaceID ~= '' and redis.call('HGET', KEYS[2], workspaceID) == ARGV[1] then
  redis.call('HDEL', KEYS[2], workspaceID)
end
if redis.call('HGET', KEYS[3], string.lower(email)) == ARGV[1] then
  redis.call('HDEL', KEYS[3], string.lower(email))
end
redis.call('ZREM', KEYS[4], ARGV[1])
redis.call('DEL', KEYS[1])
return 1
`)

func (s *Store) DeleteParentAccount(ctx context.Context, id int64) error {
	if id <= 0 {
		return ErrNotFound
	}
	deleted, err := deleteParentAccountScript.Run(ctx, s.client, []string{
		s.key("parent:" + strconv.FormatInt(id, 10)),
		s.key("parent:workspace_ids"),
		s.key("parent:email_ids"),
		s.key("parent:index"),
	}, id).Int()
	if err != nil {
		return err
	}
	if deleted == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpsertMailCredential(ctx context.Context, credential MailCredential) error {
	email := strings.TrimSpace(credential.Email)
	if email == "" {
		return errors.New("email is required")
	}
	passwordCipher, err := s.encrypt(credential.Password)
	if err != nil {
		return err
	}
	refreshCipher, err := s.encrypt(credential.RefreshToken)
	if err != nil {
		return err
	}
	now := nowISO()
	lowerEmail := strings.ToLower(email)
	hash := sha256.Sum256([]byte(lowerEmail))
	key := s.key("mail:" + lowerEmail)
	pipe := s.client.Pipeline()
	pipe.HSet(ctx, key,
		"email", email,
		"email_lower", lowerEmail,
		"password_cipher", passwordCipher,
		"client_id", strings.TrimSpace(credential.ClientID),
		"refresh_cipher", refreshCipher,
		"credential_hash", hex.EncodeToString(hash[:]),
		"updated_at", now,
	)
	pipe.ZAdd(ctx, s.key("mail:index"), redis.Z{Score: float64(time.Now().UnixMilli()), Member: lowerEmail})
	_, err = pipe.Exec(ctx)
	return err
}

func (s *Store) GetMailCredential(ctx context.Context, email string) (MailCredential, error) {
	lowerEmail := strings.ToLower(strings.TrimSpace(email))
	fields, err := s.client.HGetAll(ctx, s.key("mail:"+lowerEmail)).Result()
	if err != nil {
		return MailCredential{}, err
	}
	if len(fields) == 0 {
		return MailCredential{}, ErrNotFound
	}
	password, err := s.decrypt([]byte(fields["password_cipher"]))
	if err != nil {
		return MailCredential{}, fmt.Errorf("decrypt mail password %s: %w", fields["email"], err)
	}
	refreshToken, err := s.decrypt([]byte(fields["refresh_cipher"]))
	if err != nil {
		return MailCredential{}, fmt.Errorf("decrypt mail refresh token %s: %w", fields["email"], err)
	}
	return MailCredential{
		Email:        fields["email"],
		Password:     password,
		ClientID:     fields["client_id"],
		RefreshToken: refreshToken,
		UpdatedAt:    fields["updated_at"],
	}, nil
}

func (s *Store) UpsertAuthorizedSub2Account(ctx context.Context, workspaceID, email string, accountJSON []byte, updatedAt string) error {
	workspaceID = strings.TrimSpace(workspaceID)
	lowerEmail := strings.ToLower(strings.TrimSpace(email))
	if workspaceID == "" || lowerEmail == "" || !json.Valid(accountJSON) {
		return errors.New("sub2 账号数据无效")
	}
	ciphertext, err := s.encrypt(string(accountJSON))
	if err != nil {
		return err
	}
	if strings.TrimSpace(updatedAt) == "" {
		updatedAt = nowISO()
	}
	// Keep person-key fingerprint in lockstep with cipher. Aftercare PUT previously
	// rewrote account_cipher while leaving a stale fingerprint mirrored from an older
	// versioned secret; parallel delivery then treated that drift as identity poison
	// and quarantined whole reserved batches.
	fingerprint := ""
	if accessToken, accessErr := sub2AccountCredentialString(json.RawMessage(accountJSON), "access_token"); accessErr == nil {
		refreshToken, _ := sub2AccountCredentialString(json.RawMessage(accountJSON), "refresh_token")
		idToken, _ := sub2AccountCredentialString(json.RawMessage(accountJSON), "id_token")
		fingerprint = supplyCredentialFingerprint(accessToken, refreshToken, idToken)
	}
	personKey := s.key("sub2:workspace:" + workspaceID + sub2PersonEmailMarker + lowerEmail)
	pipe := s.client.Pipeline()
	fields := map[string]any{
		"workspace_id":   workspaceID,
		"email":          lowerEmail,
		"account_cipher": ciphertext,
		"updated_at":     updatedAt,
	}
	if fingerprint != "" {
		fields["fingerprint"] = fingerprint
	}
	pipe.HSet(ctx, personKey, fields)
	// Drop ultra-legacy email-only key; keep workspace-only key for dual-read until ops prune.
	pipe.Del(ctx, s.key("sub2:"+lowerEmail))
	_, err = pipe.Exec(ctx)
	return err
}

func pickAuthorizedSub2Fields(person, legacy map[string]string, wantEmail string) map[string]string {
	if person["account_cipher"] != "" {
		return person
	}
	if legacy["account_cipher"] == "" {
		return nil
	}
	wantEmail = strings.ToLower(strings.TrimSpace(wantEmail))
	if wantEmail == "" {
		// Pure workspace secret_ref: legacy workspace key is authoritative during dual-read.
		return legacy
	}
	stored := strings.ToLower(strings.TrimSpace(legacy["email"]))
	// Person-scoped refs must not inherit a shared WS cipher belonging to another (or unknown) email.
	if stored == "" || stored != wantEmail {
		return nil
	}
	return legacy
}

func (s *Store) AuthorizedSub2AccountsByIDs(ctx context.Context, ids []int64) ([]json.RawMessage, []string, error) {
	accounts, err := s.AccountsByIDs(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	pipe := s.client.Pipeline()
	personCommands := make([]*redis.MapStringStringCmd, len(accounts))
	legacyWorkspaceCommands := make([]*redis.MapStringStringCmd, len(accounts))
	legacyEmailCommands := make([]*redis.MapStringStringCmd, len(accounts))
	for index, account := range accounts {
		lowerEmail := strings.ToLower(strings.TrimSpace(account.Email))
		personCommands[index] = pipe.HGetAll(ctx, s.key("sub2:workspace:"+account.WorkspaceID+sub2PersonEmailMarker+lowerEmail))
		legacyWorkspaceCommands[index] = pipe.HGetAll(ctx, s.key("sub2:workspace:"+account.WorkspaceID))
		legacyEmailCommands[index] = pipe.HGetAll(ctx, s.key("sub2:"+lowerEmail))
	}
	if len(personCommands) > 0 {
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return nil, nil, err
		}
	}
	result := make([]json.RawMessage, 0, len(accounts))
	missing := make([]string, 0)
	for index := range accounts {
		lowerEmail := strings.ToLower(strings.TrimSpace(accounts[index].Email))
		fields := pickAuthorizedSub2Fields(personCommands[index].Val(), legacyWorkspaceCommands[index].Val(), lowerEmail)
		if fields == nil || fields["account_cipher"] == "" {
			fields = legacyEmailCommands[index].Val()
			if fields["account_cipher"] != "" {
				if stored := strings.ToLower(strings.TrimSpace(fields["email"])); stored != "" && stored != lowerEmail {
					fields = nil
				}
			}
		}
		if fields == nil || fields["account_cipher"] == "" {
			missing = append(missing, accounts[index].WorkspaceID)
			continue
		}
		plain, err := s.decrypt([]byte(fields["account_cipher"]))
		if err != nil {
			return nil, nil, fmt.Errorf("decrypt sub2 account %s: %w", accounts[index].Email, err)
		}
		if !json.Valid([]byte(plain)) {
			return nil, nil, fmt.Errorf("sub2 account %s is invalid JSON", accounts[index].Email)
		}
		result = append(result, json.RawMessage(plain))
	}
	return result, missing, nil
}

func (s *Store) AuthorizedSub2AccountsBySecretRefs(ctx context.Context, secretRefs []string) ([]AuthorizedSub2Secret, error) {
	results, err := s.AuthorizedSub2AccountResultsBySecretRefs(ctx, secretRefs)
	if err != nil {
		return nil, err
	}
	secrets := make([]AuthorizedSub2Secret, len(results))
	for index, result := range results {
		if result.Err != nil {
			return nil, result.Err
		}
		secrets[index] = result.Secret
	}
	return secrets, nil
}

func (s *Store) AuthorizedSub2AccountResultsBySecretRefs(ctx context.Context, secretRefs []string) ([]AuthorizedSub2SecretResult, error) {
	if s == nil || s.client == nil || s.aead == nil {
		return nil, errors.New("store is not initialized")
	}
	if len(secretRefs) == 0 {
		return []AuthorizedSub2SecretResult{}, nil
	}
	results := make([]AuthorizedSub2SecretResult, len(secretRefs))
	workspaces := make([]string, len(secretRefs))
	emails := make([]string, len(secretRefs))
	versioned := make([]bool, len(secretRefs))
	pipe := s.client.Pipeline()
	commands := make([]*redis.MapStringStringCmd, len(secretRefs))
	legacyCommands := make([]*redis.MapStringStringCmd, len(secretRefs))
	validCommands := 0
	for index, secretRef := range secretRefs {
		if isSub2VersionedSecretRef(secretRef) {
			workspaceID, email, fingerprint, err := parseSub2VersionedSecretRef(secretRef)
			if err != nil {
				results[index].Err = fmt.Errorf("secret_ref %d: %w", index+1, err)
				continue
			}
			workspaces[index] = workspaceID
			emails[index] = email
			versioned[index] = true
			validCommands++
			commands[index] = pipe.HGetAll(ctx, s.versionedSub2RedisKey(workspaceID, email, fingerprint))
			legacyCommands[index] = pipe.HGetAll(ctx, s.versionedSub2RedisKey(workspaceID, email, fingerprint))
			continue
		}
		workspaceID, email, err := parseSub2SecretRef(secretRef)
		if err != nil {
			results[index].Err = fmt.Errorf("secret_ref %d: %w", index+1, err)
			continue
		}
		workspaces[index] = workspaceID
		emails[index] = email
		validCommands++
		if email != "" {
			commands[index] = pipe.HGetAll(ctx, s.key("sub2:workspace:"+workspaceID+sub2PersonEmailMarker+email))
			legacyCommands[index] = pipe.HGetAll(ctx, s.key("sub2:workspace:"+workspaceID))
		} else {
			commands[index] = pipe.HGetAll(ctx, s.key("sub2:workspace:"+workspaceID))
			legacyCommands[index] = pipe.HGetAll(ctx, s.key("sub2:workspace:"+workspaceID))
		}
	}
	var pipelineErr error
	if validCommands > 0 {
		_, pipelineErr = pipe.Exec(ctx)
		if errors.Is(pipelineErr, redis.Nil) {
			pipelineErr = nil
		}
	}
	if pipelineErr != nil {
		anyCommandSucceeded := false
		for index, command := range commands {
			if command == nil {
				continue
			}
			if command.Err() == nil || legacyCommands[index].Err() == nil {
				anyCommandSucceeded = true
				break
			}
		}
		if !anyCommandSucceeded {
			return nil, fmt.Errorf("load sub2 credentials: %w", pipelineErr)
		}
	}
	for index, command := range commands {
		if results[index].Err != nil {
			continue
		}
		if err := command.Err(); err != nil && !errors.Is(err, redis.Nil) {
			results[index].Err = fmt.Errorf("load sub2 credential %d: %w", index+1, err)
			continue
		}
		if err := legacyCommands[index].Err(); err != nil && !errors.Is(err, redis.Nil) {
			results[index].Err = fmt.Errorf("load legacy sub2 credential %d: %w", index+1, err)
			continue
		}
		workspaceID := workspaces[index]
		email := emails[index]
		var fields map[string]string
		if versioned[index] {
			fields = command.Val()
		} else {
			fields = pickAuthorizedSub2Fields(command.Val(), legacyCommands[index].Val(), email)
		}
		if fields == nil || fields["account_cipher"] == "" {
			results[index].Err = fmt.Errorf("sub2 credential %d was not found", index+1)
			continue
		}
		if strings.TrimSpace(fields["workspace_id"]) != workspaceID {
			results[index].Err = fmt.Errorf("sub2 credential %d workspace mismatch", index+1)
			continue
		}
		if email != "" {
			if stored := strings.ToLower(strings.TrimSpace(fields["email"])); stored != "" && stored != email {
				results[index].Err = fmt.Errorf("sub2 credential %d email mismatch", index+1)
				continue
			}
		} else {
			email = strings.ToLower(strings.TrimSpace(fields["email"]))
		}
		plain, err := s.decrypt([]byte(fields["account_cipher"]))
		if err != nil {
			results[index].Err = fmt.Errorf("decrypt sub2 credential %d: %w", index+1, err)
			continue
		}
		if !json.Valid([]byte(plain)) {
			results[index].Err = fmt.Errorf("sub2 credential %d is invalid JSON", index+1)
			continue
		}
		results[index].Secret = AuthorizedSub2Secret{
			SecretRef:   secretRefs[index],
			WorkspaceID: workspaceID,
			Email:       email,
			Fingerprint: strings.ToLower(strings.TrimSpace(fields["fingerprint"])),
			Account:     json.RawMessage(plain),
		}
	}
	return results, nil
}

func parseSub2WorkspaceSecretRef(secretRef string) (string, error) {
	workspaceID, _, err := parseAnySub2SecretRef(secretRef)
	return workspaceID, err
}

func normalizedIDs(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	result := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			result = append(result, id)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}

func (s *Store) AllAccountIDs(ctx context.Context) ([]int64, error) {
	values, err := s.client.ZRange(ctx, s.key("account:index"), 0, -1).Result()
	if err != nil {
		return nil, err
	}
	return parseIDs(values)
}

func (s *Store) AccountCount(ctx context.Context) (int, error) {
	count, err := s.client.ZCard(ctx, s.key("account:index")).Result()
	return int(count), err
}

func (s *Store) ListAccountDetails(ctx context.Context) ([]AccountDetail, error) {
	ids, err := s.client.ZRevRange(ctx, s.key("account:index"), 0, 1999).Result()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []AccountDetail{}, nil
	}
	pipe := s.client.Pipeline()
	accountCommands := make([]*redis.MapStringStringCmd, len(ids))
	latestCommands := make([]*redis.StringCmd, len(ids))
	mailCommands := make([]*redis.MapStringStringCmd, len(ids))
	authCommands := make([]*redis.MapStringStringCmd, len(ids))
	legacyAuthCommands := make([]*redis.MapStringStringCmd, len(ids))
	for i, id := range ids {
		accountCommands[i] = pipe.HGetAll(ctx, s.key("account:"+id))
		latestCommands[i] = pipe.HGet(ctx, s.key("account:latest_result"), id)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	resultCommands := make(map[string]*redis.MapStringStringCmd)
	pipe = s.client.Pipeline()
	for _, command := range latestCommands {
		if resultID := command.Val(); resultID != "" {
			resultCommands[resultID] = pipe.HGetAll(ctx, s.key("result:"+resultID))
		}
	}
	for i, command := range accountCommands {
		if fields := command.Val(); len(fields) > 0 {
			mailCommands[i] = pipe.HGetAll(ctx, s.key("mail:"+strings.ToLower(fields["email"])))
			personEmail := strings.ToLower(strings.TrimSpace(fields["email"]))
			authCommands[i] = pipe.HGetAll(ctx, s.key("sub2:workspace:"+fields["workspace_id"]+sub2PersonEmailMarker+personEmail))
			legacyAuthCommands[i] = pipe.HGetAll(ctx, s.key("sub2:workspace:"+fields["workspace_id"]))
		}
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	details := make([]AccountDetail, 0, len(ids))
	for i, command := range accountCommands {
		fields := command.Val()
		if len(fields) == 0 {
			continue
		}
		id, err := strconv.ParseInt(fields["id"], 10, 64)
		if err != nil {
			return nil, err
		}
		detail := AccountDetail{ID: id, Email: fields["email"], WorkspaceID: fields["workspace_id"], UpdatedAt: fields["updated_at"]}
		if resultCommand := resultCommands[latestCommands[i].Val()]; resultCommand != nil {
			applyResultDetail(&detail, resultCommand.Val())
		}
		if mailCommands[i] != nil {
			if mailFields := mailCommands[i].Val(); len(mailFields) > 0 {
				detail.MailMatched = true
				detail.MailUpdatedAt = mailFields["updated_at"]
			}
		}
		if authCommands[i] != nil {
			personFields := authCommands[i].Val()
			var legacyFields map[string]string
			if legacyAuthCommands[i] != nil {
				legacyFields = legacyAuthCommands[i].Val()
			}
			if pickAuthorizedSub2Fields(personFields, legacyFields, strings.ToLower(strings.TrimSpace(fields["email"]))) != nil {
				detail.Authorized = true
			}
		}
		detail.StatusLabel = resultStatusLabel(detail.LatestStatus)
		details = append(details, detail)
	}
	return details, nil
}

func applyResultDetail(detail *AccountDetail, fields map[string]string) {
	detail.LatestWorkspace = fields["workspace_id"]
	detail.LatestStatus = fields["status"]
	detail.LatestError = fields["error"]
	detail.LatestAt = fields["created_at"]
}

func (s *Store) GetAccountProfile(ctx context.Context, accountID int64) (AccountProfile, error) {
	id := strconv.FormatInt(accountID, 10)
	fields, err := s.client.HGetAll(ctx, s.key("account:"+id)).Result()
	if err != nil {
		return AccountProfile{}, err
	}
	if len(fields) == 0 {
		return AccountProfile{}, ErrNotFound
	}
	profile := AccountProfile{History: make([]AccountHistory, 0)}
	profile.Account.ID = accountID
	profile.Account.Email = fields["email"]
	profile.Account.WorkspaceID = fields["workspace_id"]
	profile.Account.UpdatedAt = fields["updated_at"]
	mailFields, err := s.client.HGetAll(ctx, s.key("mail:"+strings.ToLower(fields["email"]))).Result()
	if err != nil {
		return AccountProfile{}, err
	}
	if len(mailFields) > 0 {
		profile.Account.MailMatched = true
		profile.Account.MailUpdatedAt = mailFields["updated_at"]
	}
	authFields, err := s.client.HGetAll(ctx, s.key("sub2:workspace:"+fields["workspace_id"]+sub2PersonEmailMarker+strings.ToLower(fields["email"]))).Result()
	if err != nil {
		return AccountProfile{}, err
	}
	legacyAuthFields, err := s.client.HGetAll(ctx, s.key("sub2:workspace:"+fields["workspace_id"])).Result()
	if err != nil {
		return AccountProfile{}, err
	}
	picked := pickAuthorizedSub2Fields(authFields, legacyAuthFields, strings.ToLower(strings.TrimSpace(fields["email"])))
	if picked == nil {
		picked, err = s.client.HGetAll(ctx, s.key("sub2:"+strings.ToLower(fields["email"]))).Result()
		if err != nil {
			return AccountProfile{}, err
		}
		if stored := strings.ToLower(strings.TrimSpace(picked["email"])); stored != "" && stored != strings.ToLower(strings.TrimSpace(fields["email"])) {
			picked = nil
		}
	}
	profile.Account.Authorized = picked != nil && picked["account_cipher"] != ""
	resultIDs, err := s.client.LRange(ctx, s.key("account:results:"+id), 0, 199).Result()
	if err != nil {
		return AccountProfile{}, err
	}
	if len(resultIDs) == 0 {
		profile.Account.StatusLabel = resultStatusLabel("")
		return profile, nil
	}
	pipe := s.client.Pipeline()
	commands := make([]*redis.MapStringStringCmd, len(resultIDs))
	for i, resultID := range resultIDs {
		commands[i] = pipe.HGetAll(ctx, s.key("result:"+resultID))
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return AccountProfile{}, err
	}
	for i, command := range commands {
		result := command.Val()
		if len(result) == 0 {
			continue
		}
		if i == 0 {
			applyResultDetail(&profile.Account, result)
		}
		profile.History = append(profile.History, AccountHistory{
			JobID:       result["job_id"],
			WorkspaceID: result["workspace_id"],
			Status:      result["status"],
			StatusLabel: resultStatusLabel(result["status"]),
			Error:       result["error"],
			CreatedAt:   result["created_at"],
		})
	}
	profile.Account.StatusLabel = resultStatusLabel(profile.Account.LatestStatus)
	return profile, nil
}

var upsertProxyScript = redis.NewScript(`
local id = redis.call('HGET', KEYS[1], ARGV[1])
local created = false
if not id then
  id = redis.call('INCR', KEYS[2])
  redis.call('HSET', KEYS[1], ARGV[1], id)
  created = true
end
local proxyKey = ARGV[6] .. id
if created then
  redis.call('HSET', proxyKey, 'created_at', ARGV[4])
end
redis.call('HSET', proxyKey, 'id', id, 'proxy_hash', ARGV[1], 'proxy_cipher', ARGV[2], 'updated_at', ARGV[4])
redis.call('ZADD', KEYS[3], ARGV[5], id)
return id
`)

func (s *Store) UpsertProxy(ctx context.Context, proxyURL string) (int64, error) {
	canonical, err := CanonicalProxySeedURL(proxyURL)
	if err != nil {
		// Backward compatibility: keep accepting plain normalized proxy URLs that cannot rotate.
		canonical, err = normalizeProxy(proxyURL)
		if err != nil {
			return 0, err
		}
	}
	ciphertext, err := s.encrypt(canonical)
	if err != nil {
		return 0, err
	}
	hash := sha256.Sum256([]byte(canonical))
	hashValue := hex.EncodeToString(hash[:])
	now := nowISO()
	result, err := upsertProxyScript.Run(ctx, s.client, []string{
		s.key("proxy:hash_ids"), s.key("proxy:seq"), s.key("proxy:index"),
	}, hashValue, ciphertext, "", now, time.Now().UnixMilli(), s.key("proxy:")).Int64()
	if err != nil {
		return 0, fmt.Errorf("save proxy seed: %w", err)
	}
	return result, nil
}

func (s *Store) DeleteProxy(ctx context.Context, id int64) error {
	if id <= 0 {
		return ErrNotFound
	}
	proxyKey := s.key("proxy:" + strconv.FormatInt(id, 10))
	fields, err := s.client.HGetAll(ctx, proxyKey).Result()
	if err != nil {
		return err
	}
	if len(fields) == 0 {
		return ErrNotFound
	}
	if _, err := s.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.HDel(ctx, s.key("proxy:hash_ids"), fields["proxy_hash"])
		pipe.ZRem(ctx, s.key("proxy:index"), strconv.FormatInt(id, 10))
		pipe.Del(ctx, proxyKey)
		return nil
	}); err != nil {
		return fmt.Errorf("delete proxy: %w", err)
	}
	return nil
}

func (s *Store) ProxiesByIDs(ctx context.Context, ids []int64) ([]ProxyEntry, error) {
	ids = normalizedIDs(ids)
	if len(ids) == 0 {
		return []ProxyEntry{}, nil
	}
	pipe := s.client.Pipeline()
	commands := make([]*redis.MapStringStringCmd, len(ids))
	for i, id := range ids {
		commands[i] = pipe.HGetAll(ctx, s.key("proxy:"+strconv.FormatInt(id, 10)))
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	proxies := make([]ProxyEntry, 0, len(ids))
	for _, command := range commands {
		fields := command.Val()
		if len(fields) == 0 {
			continue
		}
		id, err := strconv.ParseInt(fields["id"], 10, 64)
		if err != nil {
			return nil, err
		}
		proxyURL, err := s.decrypt([]byte(fields["proxy_cipher"]))
		if err != nil {
			return nil, fmt.Errorf("decrypt proxy %d: %w", id, err)
		}
		proxies = append(proxies, ProxyEntry{ID: id, URL: proxyURL, UpdatedAt: fields["updated_at"]})
	}
	return proxies, nil
}

func (s *Store) AllProxyIDs(ctx context.Context) ([]int64, error) {
	values, err := s.client.ZRange(ctx, s.key("proxy:index"), 0, -1).Result()
	if err != nil {
		return nil, err
	}
	return parseIDs(values)
}

func parseIDs(values []string) ([]int64, error) {
	ids := make([]int64, 0, len(values))
	for _, value := range values {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (s *Store) ProxyCount(ctx context.Context) (int, error) {
	count, err := s.client.ZCard(ctx, s.key("proxy:index")).Result()
	return int(count), err
}

var createJobScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
redis.call('HSET', KEYS[1],
  'id', ARGV[1], 'kind', ARGV[2], 'name', ARGV[3], 'output_dir', ARGV[4],
  'status', ARGV[5], 'created_at', ARGV[6], 'started_at', '', 'finished_at', '', 'exit_code', '')
redis.call('ZADD', KEYS[2], ARGV[7], ARGV[1])
redis.call('SADD', KEYS[3], ARGV[1])
return 1
`)

func (s *Store) CreateJob(ctx context.Context, job Job) error {
	created, err := createJobScript.Run(ctx, s.client, []string{
		s.key("job:" + job.ID), s.key("job:index"), s.key("job:status:" + job.Status),
	}, job.ID, job.Kind, job.Name, job.OutputDir, job.Status, job.CreatedAt, time.Now().UnixMilli()).Int()
	if err != nil {
		return err
	}
	if created == 0 {
		return fmt.Errorf("job %s already exists", job.ID)
	}
	return nil
}

var updateJobScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
local oldStatus = redis.call('HGET', KEYS[1], 'status')
if oldStatus ~= ARGV[2] then
  redis.call('SREM', ARGV[6] .. oldStatus, ARGV[1])
  redis.call('SADD', ARGV[6] .. ARGV[2], ARGV[1])
end
redis.call('HSET', KEYS[1], 'status', ARGV[2], 'started_at', ARGV[3], 'finished_at', ARGV[4], 'exit_code', ARGV[5])
return 1
`)

func (s *Store) UpdateJob(ctx context.Context, job Job) error {
	updated, err := updateJobScript.Run(ctx, s.client, []string{s.key("job:" + job.ID)},
		job.ID, job.Status, stringValue(job.StartedAt), stringValue(job.FinishedAt), intValue(job.ExitCode), s.key("job:status:")).Int()
	if err != nil {
		return err
	}
	if updated == 0 {
		return ErrNotFound
	}
	return nil
}

var appendLogScript = redis.NewScript(`
redis.call('RPUSH', KEYS[1], ARGV[1])
redis.call('LTRIM', KEYS[1], -10000, -1)
return 1
`)

func (s *Store) AppendLog(ctx context.Context, jobID, line string) error {
	return appendLogScript.Run(ctx, s.client, []string{s.key("job:logs:" + jobID)}, line).Err()
}

var addJoinResultScript = redis.NewScript(`
local id = redis.call('INCR', KEYS[1])
local resultKey = ARGV[8] .. id
redis.call('HSET', resultKey,
  'id', id, 'job_id', ARGV[1], 'account_id', ARGV[2], 'email', ARGV[3],
  'workspace_id', ARGV[4], 'status', ARGV[5], 'error', ARGV[6], 'created_at', ARGV[7])
redis.call('LPUSH', KEYS[2], id)
redis.call('LTRIM', KEYS[2], 0, 199)
redis.call('HSET', KEYS[3], ARGV[2], id)
redis.call('LPUSH', KEYS[4], id)
redis.call('LTRIM', KEYS[4], 0, 4999)
return id
`)

func (s *Store) AddJoinResult(ctx context.Context, result JoinResult) error {
	return addJoinResultScript.Run(ctx, s.client, []string{
		s.key("result:seq"),
		s.key("account:results:" + strconv.FormatInt(result.AccountID, 10)),
		s.key("account:latest_result"),
		s.key("job:results:" + result.JobID),
	}, result.JobID, result.AccountID, result.Email, result.WorkspaceID, result.Status,
		result.Error, result.CreatedAt, s.key("result:")).Err()
}

type ProxyDetail struct {
	ID        int64  `json:"id"`
	Host      string `json:"host"`
	Scheme    string `json:"scheme"`
	HasAuth   bool   `json:"has_auth"`
	Style     string `json:"style"`
	Rotatable bool   `json:"rotatable"`
	UpdatedAt string `json:"updated_at"`
}

type RequestConfig struct {
	WorkspaceID      string `json:"workspace_id"`
	Concurrency      int    `json:"concurrency"`
	Mode             string `json:"mode"`
	ExportFormat     string `json:"export_format"`
	AutoExtract      bool   `json:"auto_extract"`
	UseStored        bool   `json:"use_stored"`
	UseProxies       bool   `json:"use_stored_proxies"`
	AssignmentOffset int    `json:"assignment_offset"`
	Country          string `json:"country"`
	MaxSIDAttempts   int    `json:"max_sid_attempts"`
	UpdatedAt        string `json:"updated_at"`
}

func (s *Store) ListProxyDetails(ctx context.Context) ([]ProxyDetail, error) {
	ids, err := s.AllProxyIDs(ctx)
	if err != nil {
		return nil, err
	}
	proxies, err := s.ProxiesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]ProxyDetail, 0, len(proxies))
	for _, proxy := range proxies {
		detail := ProxyDetail{ID: proxy.ID, UpdatedAt: proxy.UpdatedAt, Scheme: "direct", Host: "(invalid)", Style: proxyStylePlain}
		if seed, err := ParseProxySeedEntry(proxy); err == nil {
			detail.Scheme = seed.Protocol
			detail.Host = seed.Endpoint()
			detail.HasAuth = seed.Account != ""
			detail.Style = seed.Style
			detail.Rotatable = seed.Account != "" && seed.Style != proxyStylePlain
		} else if parsed, err := url.Parse(proxy.URL); err == nil && parsed.Host != "" {
			detail.Scheme = parsed.Scheme
			detail.Host = parsed.Host
			detail.HasAuth = parsed.User != nil
		} else if proxy.URL != "" {
			detail.Host = maskProxyHost(proxy.URL)
		}
		out = append(out, detail)
	}
	// newest first roughly by reverse ids order from ZRange is oldest-first; reverse
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func maskProxyHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	parts := strings.Split(raw, ":")
	if len(parts) >= 2 {
		return parts[0] + ":" + parts[1]
	}
	if len(raw) > 32 {
		return raw[:32] + "…"
	}
	return raw
}

func (s *Store) ListJoinResultsByJob(ctx context.Context, jobID string) ([]JoinResult, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, errors.New("job id required")
	}
	ids, err := s.client.LRange(ctx, s.key("job:results:"+jobID), 0, 4999).Result()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []JoinResult{}, nil
	}
	pipe := s.client.Pipeline()
	commands := make([]*redis.MapStringStringCmd, len(ids))
	for i, id := range ids {
		commands[i] = pipe.HGetAll(ctx, s.key("result:"+id))
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	results := make([]JoinResult, 0, len(ids))
	for _, command := range commands {
		fields := command.Val()
		if len(fields) == 0 {
			continue
		}
		accountID, _ := strconv.ParseInt(fields["account_id"], 10, 64)
		results = append(results, JoinResult{
			JobID:       fields["job_id"],
			AccountID:   accountID,
			Email:       fields["email"],
			WorkspaceID: fields["workspace_id"],
			Status:      fields["status"],
			Error:       fields["error"],
			CreatedAt:   fields["created_at"],
		})
	}
	return results, nil
}

func (s *Store) SaveRequestConfig(ctx context.Context, cfg RequestConfig) error {
	if cfg.UpdatedAt == "" {
		cfg.UpdatedAt = nowISO()
	}
	if cfg.Mode == "" {
		cfg.Mode = joinModeBarrier
	}
	if cfg.ExportFormat == "" {
		cfg.ExportFormat = "sub2"
	}
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.Country == "" {
		cfg.Country = "JP"
	}
	if cfg.MaxSIDAttempts < 1 {
		cfg.MaxSIDAttempts = 5
	}
	if cfg.MaxSIDAttempts > 20 {
		cfg.MaxSIDAttempts = 20
	}
	return s.client.HSet(ctx, s.key("ui:request_config"),
		"workspace_id", cfg.WorkspaceID,
		"concurrency", strconv.Itoa(cfg.Concurrency),
		"mode", cfg.Mode,
		"export_format", cfg.ExportFormat,
		"auto_extract", strconv.FormatBool(cfg.AutoExtract),
		"use_stored", strconv.FormatBool(cfg.UseStored),
		"use_stored_proxies", strconv.FormatBool(cfg.UseProxies),
		"assignment_offset", strconv.Itoa(cfg.AssignmentOffset),
		"country", cfg.Country,
		"max_sid_attempts", strconv.Itoa(cfg.MaxSIDAttempts),
		"updated_at", cfg.UpdatedAt,
	).Err()
}

func (s *Store) GetRequestConfig(ctx context.Context) (RequestConfig, error) {
	fields, err := s.client.HGetAll(ctx, s.key("ui:request_config")).Result()
	if err != nil {
		return RequestConfig{}, err
	}
	cfg := RequestConfig{
		Mode:           joinModeBarrier,
		ExportFormat:   "sub2",
		Concurrency:    100,
		UseStored:      true,
		UseProxies:     true,
		Country:        "JP",
		MaxSIDAttempts: 5,
	}
	if len(fields) == 0 {
		return cfg, nil
	}
	cfg.WorkspaceID = fields["workspace_id"]
	cfg.Mode = defaultString(fields["mode"], joinModeBarrier)
	cfg.ExportFormat = defaultString(fields["export_format"], "sub2")
	cfg.UpdatedAt = fields["updated_at"]
	if n, err := strconv.Atoi(fields["concurrency"]); err == nil && n > 0 {
		cfg.Concurrency = n
	}
	if n, err := strconv.Atoi(fields["assignment_offset"]); err == nil && n > 0 {
		cfg.AssignmentOffset = n
	}
	cfg.Country = defaultString(fields["country"], "JP")
	if n, err := strconv.Atoi(fields["max_sid_attempts"]); err == nil && n > 0 {
		cfg.MaxSIDAttempts = n
	}
	cfg.AutoExtract = fields["auto_extract"] == "true" || fields["auto_extract"] == "1"
	if v, ok := fields["use_stored"]; ok {
		cfg.UseStored = v == "true" || v == "1"
	}
	if v, ok := fields["use_stored_proxies"]; ok {
		cfg.UseProxies = v == "true" || v == "1"
	}
	return cfg, nil
}

func defaultString(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func (s *Store) ListJobs(ctx context.Context) ([]Job, error) {
	ids, err := s.client.ZRevRange(ctx, s.key("job:index"), 0, 199).Result()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []Job{}, nil
	}
	pipe := s.client.Pipeline()
	commands := make([]*redis.MapStringStringCmd, len(ids))
	for i, id := range ids {
		commands[i] = pipe.HGetAll(ctx, s.key("job:"+id))
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	jobs := make([]Job, 0, len(ids))
	for _, command := range commands {
		if fields := command.Val(); len(fields) > 0 {
			jobs = append(jobs, jobFromFields(fields))
		}
	}
	return jobs, nil
}

func jobFromFields(fields map[string]string) Job {
	job := Job{
		ID: fields["id"], Kind: fields["kind"], Name: fields["name"], OutputDir: fields["output_dir"],
		Status: fields["status"], StatusLabel: statusLabel(fields["status"]), CreatedAt: fields["created_at"],
	}
	if value := fields["started_at"]; value != "" {
		job.StartedAt = &value
	}
	if value := fields["finished_at"]; value != "" {
		job.FinishedAt = &value
	}
	if value := fields["exit_code"]; value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			job.ExitCode = &parsed
		}
	}
	return job
}

func (s *Store) GetJob(ctx context.Context, id string, includeLogs bool) (Job, error) {
	fields, err := s.client.HGetAll(ctx, s.key("job:"+id)).Result()
	if err != nil {
		return Job{}, err
	}
	if len(fields) == 0 {
		return Job{}, ErrNotFound
	}
	job := jobFromFields(fields)
	if includeLogs {
		logs, err := s.client.LRange(ctx, s.key("job:logs:"+id), -2000, -1).Result()
		if err != nil {
			return Job{}, err
		}
		job.Logs = logs
		if job.Logs == nil {
			job.Logs = []string{}
		}
	}
	return job, nil
}

func (s *Store) Summary(ctx context.Context) (map[string]int, error) {
	pipe := s.client.Pipeline()
	accounts := pipe.ZCard(ctx, s.key("account:index"))
	proxies := pipe.ZCard(ctx, s.key("proxy:index"))
	queued := pipe.SCard(ctx, s.key("job:status:queued"))
	running := pipe.SCard(ctx, s.key("job:status:running"))
	succeeded := pipe.SCard(ctx, s.key("job:status:succeeded"))
	failed := pipe.SCard(ctx, s.key("job:status:failed"))
	interrupted := pipe.SCard(ctx, s.key("job:status:interrupted"))
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	return map[string]int{
		"accounts":  int(accounts.Val()),
		"proxies":   int(proxies.Val()),
		"active":    int(queued.Val() + running.Val()),
		"succeeded": int(succeeded.Val()),
		"failed":    int(failed.Val() + interrupted.Val()),
	}, nil
}

func (s *Store) interruptActiveJobs(ctx context.Context) error {
	for _, status := range []string{"queued", "running"} {
		ids, err := s.client.SMembers(ctx, s.key("job:status:"+status)).Result()
		if err != nil {
			return fmt.Errorf("load active redis jobs: %w", err)
		}
		for _, id := range ids {
			job, err := s.GetJob(ctx, id, false)
			if errors.Is(err, ErrNotFound) {
				_ = s.client.SRem(ctx, s.key("job:status:"+status), id).Err()
				continue
			}
			if err != nil {
				return err
			}
			finished := nowISO()
			job.Status = "interrupted"
			job.FinishedAt = &finished
			if err := s.UpdateJob(ctx, job); err != nil {
				return err
			}
		}
	}
	return nil
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func intValue(value *int) string {
	if value == nil {
		return ""
	}
	return strconv.Itoa(*value)
}

func (s *Store) Close() error { return s.client.Close() }

func nowISO() string { return time.Now().Format(time.RFC3339) }

func statusLabel(status string) string {
	labels := map[string]string{
		"queued": "等待中", "running": "运行中", "succeeded": "已完成",
		"failed": "失败", "cancelled": "已取消", "interrupted": "已中断",
	}
	if label := labels[status]; label != "" {
		return label
	}
	return status
}

func resultStatusLabel(status string) string {
	labels := map[string]string{
		"requested": "申请已提交",
		"joined":    "已加入空间",
		"succeeded": "已完成",
		"failed":    "失败",
	}
	if status == "" {
		return "尚未申请"
	}
	if label := labels[status]; label != "" {
		return label
	}
	return status
}
