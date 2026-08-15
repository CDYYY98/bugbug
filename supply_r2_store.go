package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	artifactEncryptionScheme = "aes-256-gcm-v1"
	artifactDownloadMaxAge   = time.Hour
)

type ArtifactEncryptionKey struct {
	ID       string
	Material []byte
}

type EncryptedSupplyArtifact struct {
	Format           string
	Filename         string
	Payload          []byte
	PlaintextSHA256  string
	CiphertextSHA256 string
	EncryptionScheme string
	EncryptionKeyID  string
	EncryptedAt      time.Time
}

type R2ArtifactStoreConfig struct {
	Endpoint        string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
}

type StoredSupplyArtifact struct {
	StorageRef       string
	ContentSHA256    string
	PlaintextSHA256  string
	EncryptionKeyID  string
	EncryptionScheme string
	Size             int64
}

type R2ArtifactStore struct {
	bucket    string
	client    *s3.Client
	presigner *s3.PresignClient
}

func EncryptSupplyArtifact(artifact RenderedSupplyArtifact, key ArtifactEncryptionKey, now time.Time) (EncryptedSupplyArtifact, error) {
	if len(key.Material) != 32 {
		return EncryptedSupplyArtifact{}, errors.New("artifact encryption key must be 32 bytes")
	}
	if strings.TrimSpace(key.ID) == "" {
		return EncryptedSupplyArtifact{}, errors.New("artifact encryption key ID is required")
	}
	if err := validateRenderedSupplyArtifact(artifact); err != nil {
		return EncryptedSupplyArtifact{}, err
	}
	block, err := aes.NewCipher(key.Material)
	if err != nil {
		return EncryptedSupplyArtifact{}, fmt.Errorf("initialize artifact cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return EncryptedSupplyArtifact{}, fmt.Errorf("initialize artifact encryption: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return EncryptedSupplyArtifact{}, fmt.Errorf("generate artifact nonce: %w", err)
	}
	plaintextHash := sha256Hex(artifact.Payload)
	payload := append(nonce, gcm.Seal(nil, nonce, artifact.Payload, artifactAAD(artifact.Format, artifact.Filename, plaintextHash))...)
	return EncryptedSupplyArtifact{
		Format:           artifact.Format,
		Filename:         artifact.Filename,
		Payload:          payload,
		PlaintextSHA256:  plaintextHash,
		CiphertextSHA256: sha256Hex(payload),
		EncryptionScheme: artifactEncryptionScheme,
		EncryptionKeyID:  key.ID,
		EncryptedAt:      now.UTC(),
	}, nil
}

func DecryptSupplyArtifact(artifact EncryptedSupplyArtifact, key ArtifactEncryptionKey) ([]byte, error) {
	if artifact.EncryptionScheme != artifactEncryptionScheme {
		return nil, fmt.Errorf("unsupported artifact encryption scheme %q", artifact.EncryptionScheme)
	}
	if key.ID != artifact.EncryptionKeyID || len(key.Material) != 32 {
		return nil, errors.New("artifact encryption key does not match")
	}
	if sha256Hex(artifact.Payload) != artifact.CiphertextSHA256 {
		return nil, errors.New("encrypted artifact digest does not match")
	}
	block, err := aes.NewCipher(key.Material)
	if err != nil {
		return nil, fmt.Errorf("initialize artifact cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize artifact decryption: %w", err)
	}
	if len(artifact.Payload) < gcm.NonceSize() {
		return nil, errors.New("encrypted artifact is truncated")
	}
	plaintext, err := gcm.Open(nil, artifact.Payload[:gcm.NonceSize()], artifact.Payload[gcm.NonceSize():], artifactAAD(artifact.Format, artifact.Filename, artifact.PlaintextSHA256))
	if err != nil {
		return nil, fmt.Errorf("decrypt artifact: %w", err)
	}
	if sha256Hex(plaintext) != artifact.PlaintextSHA256 {
		return nil, errors.New("decrypted artifact digest does not match")
	}
	return plaintext, nil
}

func NewR2ArtifactStore(ctx context.Context, settings R2ArtifactStoreConfig) (*R2ArtifactStore, error) {
	endpoint, err := url.Parse(strings.TrimSpace(settings.Endpoint))
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" {
		return nil, errors.New("R2 endpoint must be an HTTPS URL")
	}
	if strings.TrimSpace(settings.Bucket) == "" || strings.TrimSpace(settings.AccessKeyID) == "" || strings.TrimSpace(settings.SecretAccessKey) == "" {
		return nil, errors.New("R2 bucket and credentials are required")
	}
	httpClient := &http.Client{Timeout: 15 * time.Second}
	config, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion("auto"),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(settings.AccessKeyID, settings.SecretAccessKey, "")),
		awsconfig.WithHTTPClient(httpClient),
	)
	if err != nil {
		return nil, fmt.Errorf("load R2 configuration: %w", err)
	}
	client := s3.NewFromConfig(config, func(options *s3.Options) {
		options.BaseEndpoint = aws.String(endpoint.String())
		options.UsePathStyle = true
		options.HTTPClient = httpClient
	})
	return &R2ArtifactStore{
		bucket:    settings.Bucket,
		client:    client,
		presigner: s3.NewPresignClient(client),
	}, nil
}

func NewR2ArtifactStoreFromEnvironment(ctx context.Context) (*R2ArtifactStore, error) {
	return NewR2ArtifactStore(ctx, R2ArtifactStoreConfig{
		Endpoint:        os.Getenv("CODEXFLOW_R2_ENDPOINT"),
		Bucket:          os.Getenv("CODEXFLOW_R2_BUCKET"),
		AccessKeyID:     os.Getenv("CODEXFLOW_R2_ACCESS_KEY_ID"),
		SecretAccessKey: os.Getenv("CODEXFLOW_R2_SECRET_ACCESS_KEY"),
	})
}

func (store *R2ArtifactStore) Check(ctx context.Context) error {
	if store == nil || store.client == nil {
		return errors.New("R2 artifact store is not initialized")
	}
	if _, err := store.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(store.bucket)}); err != nil {
		return fmt.Errorf("verify R2 bucket access: %w", err)
	}
	return nil
}

func (store *R2ArtifactStore) PutEncryptedArtifact(ctx context.Context, batchID, artifactID string, version int, artifact EncryptedSupplyArtifact) (StoredSupplyArtifact, error) {
	if store == nil || store.client == nil || store.presigner == nil {
		return StoredSupplyArtifact{}, errors.New("R2 artifact store is not initialized")
	}
	if err := validateEncryptedSupplyArtifact(artifact); err != nil {
		return StoredSupplyArtifact{}, err
	}
	key, err := supplyArtifactObjectKey(batchID, artifactID, version, artifact.Filename)
	if err != nil {
		return StoredSupplyArtifact{}, err
	}
	if _, err := store.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(store.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(artifact.Payload),
		ContentLength: aws.Int64(int64(len(artifact.Payload))),
		ContentType:   aws.String("application/octet-stream"),
		Metadata: map[string]string{
			"format":            artifact.Format,
			"plaintext-sha256":  artifact.PlaintextSHA256,
			"ciphertext-sha256": artifact.CiphertextSHA256,
			"encryption-scheme": artifact.EncryptionScheme,
			"encryption-key-id": artifact.EncryptionKeyID,
		},
	}); err != nil {
		return StoredSupplyArtifact{}, fmt.Errorf("upload encrypted artifact: %w", err)
	}
	return StoredSupplyArtifact{
		StorageRef:       "r2://" + store.bucket + "/" + key,
		ContentSHA256:    artifact.CiphertextSHA256,
		PlaintextSHA256:  artifact.PlaintextSHA256,
		EncryptionKeyID:  artifact.EncryptionKeyID,
		EncryptionScheme: artifact.EncryptionScheme,
		Size:             int64(len(artifact.Payload)),
	}, nil
}

func (store *R2ArtifactStore) PresignDownload(ctx context.Context, batchID, artifactID string, version int, filename string, expiresIn time.Duration) (string, error) {
	if store == nil || store.presigner == nil {
		return "", errors.New("R2 artifact store is not initialized")
	}
	if expiresIn <= 0 || expiresIn > artifactDownloadMaxAge {
		return "", fmt.Errorf("artifact download expiry must be between 1ns and %s", artifactDownloadMaxAge)
	}
	key, err := supplyArtifactObjectKey(batchID, artifactID, version, filename)
	if err != nil {
		return "", err
	}
	request, err := store.presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(store.bucket),
		Key:    aws.String(key),
	}, func(options *s3.PresignOptions) {
		options.Expires = expiresIn
	})
	if err != nil {
		return "", fmt.Errorf("presign artifact download: %w", err)
	}
	return request.URL, nil
}

func supplyArtifactObjectKey(batchID, artifactID string, version int, filename string) (string, error) {
	if !safeArtifactID(batchID) || !safeArtifactID(artifactID) || version < 1 {
		return "", errors.New("artifact object key requires safe IDs and positive version")
	}
	if filename != path.Base(filename) || filename == "." || filename == "" {
		return "", errors.New("artifact filename must be a base name")
	}
	return fmt.Sprintf("supply/%s/%s/v%06d/%s.enc", batchID, artifactID, version, filename), nil
}

func validateRenderedSupplyArtifact(artifact RenderedSupplyArtifact) error {
	if artifact.Format != supplyFormatCPA && artifact.Format != supplyFormatSub2 && artifact.Format != supplyFormatOrderMeta {
		return fmt.Errorf("unsupported supply artifact format %q", artifact.Format)
	}
	if len(artifact.Payload) == 0 || artifact.ContentSHA256 != sha256Hex(artifact.Payload) {
		return errors.New("rendered artifact digest does not match")
	}
	if artifact.Filename != path.Base(artifact.Filename) || artifact.Filename == "" {
		return errors.New("rendered artifact filename must be a base name")
	}
	return nil
}

func validateEncryptedSupplyArtifact(artifact EncryptedSupplyArtifact) error {
	if artifact.EncryptionScheme != artifactEncryptionScheme || strings.TrimSpace(artifact.EncryptionKeyID) == "" {
		return errors.New("encrypted artifact has invalid encryption metadata")
	}
	if len(artifact.Payload) == 0 || artifact.CiphertextSHA256 != sha256Hex(artifact.Payload) {
		return errors.New("encrypted artifact digest does not match")
	}
	if len(artifact.PlaintextSHA256) != sha256.Size*2 {
		return errors.New("encrypted artifact has invalid plaintext digest")
	}
	if _, err := hex.DecodeString(artifact.PlaintextSHA256); err != nil {
		return errors.New("encrypted artifact has malformed plaintext digest")
	}
	return validateRenderedSupplyArtifact(RenderedSupplyArtifact{
		Format:        artifact.Format,
		Filename:      artifact.Filename,
		Payload:       []byte{1},
		ContentSHA256: sha256Hex([]byte{1}),
	})
}

func artifactAAD(format, filename, plaintextSHA256 string) []byte {
	return []byte(format + "\x00" + filename + "\x00" + plaintextSHA256)
}

func safeArtifactID(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if !((character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '-') {
			return false
		}
	}
	return true
}
