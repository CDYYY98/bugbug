package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	sub2VersionSecretRefPrefix = "redis:sub2:v1:"
	sub2VersionKeyMarker       = ":fp:"
	sub2OrphanZSetSuffix       = "sub2:orphan:secrets"
)

func sub2VersionedSecretRef(workspaceID, email, fingerprint string) string {
	workspaceID = strings.TrimSpace(workspaceID)
	email = strings.ToLower(strings.TrimSpace(email))
	fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	return sub2VersionSecretRefPrefix + workspaceID + sub2PersonEmailMarker + email + sub2VersionKeyMarker + fingerprint
}

func parseSub2VersionedSecretRef(secretRef string) (workspaceID, email, fingerprint string, err error) {
	if strings.TrimSpace(secretRef) != secretRef || !strings.HasPrefix(secretRef, sub2VersionSecretRefPrefix) {
		return "", "", "", errors.New("secret_ref is not a versioned sub2 ref")
	}
	rest := strings.TrimPrefix(secretRef, sub2VersionSecretRefPrefix)
	marker := strings.Index(rest, sub2PersonEmailMarker)
	if marker < 0 {
		return "", "", "", errors.New("versioned secret_ref email marker missing")
	}
	workspaceID = rest[:marker]
	rest = rest[marker+len(sub2PersonEmailMarker):]
	fpMarker := strings.Index(rest, sub2VersionKeyMarker)
	if fpMarker < 0 {
		return "", "", "", errors.New("versioned secret_ref fingerprint marker missing")
	}
	email = strings.ToLower(strings.TrimSpace(rest[:fpMarker]))
	fingerprint = strings.ToLower(strings.TrimSpace(rest[fpMarker+len(sub2VersionKeyMarker):]))
	if email == "" || fingerprint == "" {
		return "", "", "", errors.New("versioned secret_ref email/fingerprint invalid")
	}
	if err := validateSub2WorkspaceIDToken(workspaceID); err != nil {
		return "", "", "", err
	}
	if len(fingerprint) != 64 {
		return "", "", "", errors.New("versioned secret_ref fingerprint invalid")
	}
	for _, character := range fingerprint {
		if (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') {
			continue
		}
		return "", "", "", errors.New("versioned secret_ref fingerprint invalid")
	}
	return workspaceID, email, fingerprint, nil
}

func isSub2VersionedSecretRef(secretRef string) bool {
	return strings.HasPrefix(strings.TrimSpace(secretRef), sub2VersionSecretRefPrefix)
}

func (s *Store) versionedSub2RedisKey(workspaceID, email, fingerprint string) string {
	return s.key("sub2:v1:" + strings.TrimSpace(workspaceID) + sub2PersonEmailMarker + strings.ToLower(strings.TrimSpace(email)) + sub2VersionKeyMarker + strings.ToLower(strings.TrimSpace(fingerprint)))
}

func (s *Store) orphanSub2ZSetKey() string {
	return s.key(sub2OrphanZSetSuffix)
}

type supplyStagingSecretWrite struct {
	WorkspaceID string
	Email       string
	Fingerprint string
	SecretRef   string
	AccountJSON []byte
	ByteSize    int
}

func (s *Store) WriteStagingSub2Secrets(ctx context.Context, writes []supplyStagingSecretWrite, ttl time.Duration) error {
	if s == nil || s.client == nil || s.aead == nil {
		return errors.New("store is not initialized")
	}
	if len(writes) == 0 {
		return nil
	}
	if ttl <= 0 {
		ttl = defaultSupplyStagingSecretTTL
	}
	now := time.Now().UTC()
	pipe := s.client.Pipeline()
	const writeStagingScript = `
local exists = redis.call('EXISTS', KEYS[1])
if exists == 1 and redis.call('HGET', KEYS[1], 'staging') ~= '1' then
	return 0
end
redis.call('HSET', KEYS[1],
	'workspace_id', ARGV[1],
	'email', ARGV[2],
	'fingerprint', ARGV[3],
	'account_cipher', ARGV[4],
	'updated_at', ARGV[5],
	'staging', '1')
redis.call('PEXPIRE', KEYS[1], ARGV[6])
redis.call('ZADD', KEYS[2], ARGV[7], ARGV[8])
return 1`
	for _, write := range writes {
		workspaceID := strings.TrimSpace(write.WorkspaceID)
		email := strings.ToLower(strings.TrimSpace(write.Email))
		fingerprint := strings.ToLower(strings.TrimSpace(write.Fingerprint))
		if workspaceID == "" || email == "" || fingerprint == "" || !json.Valid(write.AccountJSON) {
			return errors.New("staging sub2 secret write is invalid")
		}
		ciphertext, err := s.encrypt(string(write.AccountJSON))
		if err != nil {
			return err
		}
		redisKey := s.versionedSub2RedisKey(workspaceID, email, fingerprint)
		pipe.Eval(ctx, writeStagingScript,
			[]string{redisKey, s.orphanSub2ZSetKey()},
			workspaceID, email, fingerprint, ciphertext, now.Format(time.RFC3339Nano),
			ttl.Milliseconds(), now.Add(ttl).Unix(), write.SecretRef)
	}
	_, err := pipe.Exec(ctx)
	return err
}

func (s *Store) PersistSub2SecretRefs(ctx context.Context, secretRefs []string) error {
	if s == nil || s.client == nil {
		return errors.New("store is not initialized")
	}
	if len(secretRefs) == 0 {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	pipe := s.client.Pipeline()
	type mirrorJob struct {
		workspaceID string
		email       string
		redisKey    string
	}
	mirrors := make([]mirrorJob, 0, len(secretRefs))
	for _, secretRef := range secretRefs {
		workspaceID, email, fingerprint, err := parseSub2VersionedSecretRef(secretRef)
		if err != nil {
			return err
		}
		redisKey := s.versionedSub2RedisKey(workspaceID, email, fingerprint)
		pipe.HDel(ctx, redisKey, "staging")
		pipe.Persist(ctx, redisKey)
		pipe.ZRem(ctx, s.orphanSub2ZSetKey(), secretRef)
		mirrors = append(mirrors, mirrorJob{workspaceID: workspaceID, email: email, redisKey: redisKey})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	// Mirror accepted versioned ciphertext into the mutable person key so aftercare /
	// legacy person-scoped secret_ref readers keep working during cutover.
	for _, mirror := range mirrors {
		fields, err := s.client.HGetAll(ctx, mirror.redisKey).Result()
		if err != nil {
			return err
		}
		if fields["account_cipher"] == "" {
			return fmt.Errorf("persisted secret missing ciphertext for %s/%s", mirror.workspaceID, mirror.email)
		}
		personKey := s.key("sub2:workspace:" + mirror.workspaceID + sub2PersonEmailMarker + mirror.email)
		if err := s.client.HSet(ctx, personKey,
			"workspace_id", mirror.workspaceID,
			"email", mirror.email,
			"account_cipher", fields["account_cipher"],
			"updated_at", now,
			"fingerprint", fields["fingerprint"],
		).Err(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ReapOrphanSub2Secrets(ctx context.Context, now time.Time, limit int64) (int, error) {
	if s == nil || s.client == nil {
		return 0, errors.New("store is not initialized")
	}
	if limit <= 0 {
		limit = 256
	}
	now = now.UTC()
	members, err := s.client.ZRangeByScore(ctx, s.orphanSub2ZSetKey(), &redis.ZRangeBy{
		Min:   "-inf",
		Max:   strconv.FormatInt(now.Unix(), 10),
		Count: limit,
	}).Result()
	if err != nil {
		return 0, err
	}
	if len(members) == 0 {
		return 0, nil
	}
	pipe := s.client.Pipeline()
	const reapOrphanScript = `
if redis.call('ZSCORE', KEYS[2], ARGV[1]) == false then
	return 0
end
local staging = redis.call('HGET', KEYS[1], 'staging')
local ttl = redis.call('TTL', KEYS[1])
if staging == '1' or ttl >= 0 then
	redis.call('DEL', KEYS[1])
end
redis.call('ZREM', KEYS[2], ARGV[1])
return 1`
	for _, secretRef := range members {
		workspaceID, email, fingerprint, parseErr := parseSub2VersionedSecretRef(secretRef)
		if parseErr != nil {
			pipe.ZRem(ctx, s.orphanSub2ZSetKey(), secretRef)
			continue
		}
		pipe.Eval(ctx, reapOrphanScript,
			[]string{s.versionedSub2RedisKey(workspaceID, email, fingerprint), s.orphanSub2ZSetKey()},
			secretRef)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return len(members), nil
}

func (s *Store) RedisUsedMemoryBytes(ctx context.Context) (int64, error) {
	if s == nil || s.client == nil {
		return 0, errors.New("store is not initialized")
	}
	info, err := s.client.Info(ctx, "memory").Result()
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "used_memory:") {
			continue
		}
		value := strings.TrimPrefix(line, "used_memory:")
		parsed, parseErr := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if parseErr != nil {
			return 0, parseErr
		}
		return parsed, nil
	}
	return 0, errors.New("redis used_memory missing")
}

func (s *Store) loadVersionedSub2Fields(ctx context.Context, secretRef string) (map[string]string, error) {
	workspaceID, email, fingerprint, err := parseSub2VersionedSecretRef(secretRef)
	if err != nil {
		return nil, err
	}
	fields, err := s.client.HGetAll(ctx, s.versionedSub2RedisKey(workspaceID, email, fingerprint)).Result()
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 || fields["account_cipher"] == "" {
		return nil, fmt.Errorf("versioned sub2 secret missing for %s/%s", workspaceID, email)
	}
	return fields, nil
}

func contentHashHex(payload []byte) string {
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}
