package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func ArtifactEncryptionKeyFromEnvironment() (ArtifactEncryptionKey, error) {
	keyID := strings.TrimSpace(os.Getenv("CODEXFLOW_ARTIFACT_KEY_ID"))
	encoded := strings.TrimSpace(os.Getenv("CODEXFLOW_ARTIFACT_KEY"))
	if keyID == "" || encoded == "" {
		return ArtifactEncryptionKey{}, errors.New("artifact encryption key ID and material are required")
	}
	material, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return ArtifactEncryptionKey{}, fmt.Errorf("decode artifact encryption key: %w", err)
	}
	if len(material) != 32 {
		return ArtifactEncryptionKey{}, errors.New("artifact encryption key must decode to 32 bytes")
	}
	return ArtifactEncryptionKey{ID: keyID, Material: material}, nil
}

func SmokeTestR2ArtifactStore(ctx context.Context, store *R2ArtifactStore, key ArtifactEncryptionKey) (resultErr error) {
	if store == nil || store.client == nil || store.presigner == nil {
		return errors.New("R2 artifact store is not initialized")
	}
	identifier, err := r2SmokeIdentifier()
	if err != nil {
		return err
	}
	batchID := "r2-smoke-" + identifier
	artifactID := "artifact-" + identifier
	artifact, err := EncryptSupplyArtifact(RenderedSupplyArtifact{
		Format:        supplyFormatSub2,
		Filename:      "probe.json",
		Payload:       []byte(`{"probe":"codexflow-r2","secret":"never-persisted"}`),
		ContentSHA256: sha256Hex([]byte(`{"probe":"codexflow-r2","secret":"never-persisted"}`)),
	}, key, time.Now())
	if err != nil {
		return fmt.Errorf("encrypt R2 smoke artifact: %w", err)
	}
	stored, err := store.PutEncryptedArtifact(ctx, batchID, artifactID, 1, artifact)
	if err != nil {
		return err
	}
	objectKey, err := supplyArtifactObjectKey(batchID, artifactID, 1, artifact.Filename)
	if err != nil {
		return err
	}
	defer func() {
		_, deleteErr := store.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(store.bucket), Key: aws.String(objectKey)})
		if deleteErr != nil && resultErr == nil {
			resultErr = fmt.Errorf("delete R2 smoke artifact: %w", deleteErr)
		}
	}()
	if stored.ContentSHA256 != artifact.CiphertextSHA256 || stored.Size != int64(len(artifact.Payload)) {
		return errors.New("stored R2 artifact metadata is inconsistent")
	}
	head, err := store.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(store.bucket), Key: aws.String(objectKey)})
	if err != nil {
		return fmt.Errorf("head R2 smoke artifact: %w", err)
	}
	if head.ContentLength == nil || *head.ContentLength != int64(len(artifact.Payload)) || head.Metadata["ciphertext-sha256"] != artifact.CiphertextSHA256 {
		return errors.New("R2 smoke artifact head metadata does not match")
	}
	downloadURL, err := store.PresignDownload(ctx, batchID, artifactID, 1, artifact.Filename, time.Hour)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("create R2 smoke download request: %w", err)
	}
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		return fmt.Errorf("download R2 smoke artifact: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download R2 smoke artifact: unexpected HTTP %d", response.StatusCode)
	}
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return fmt.Errorf("read R2 smoke artifact: %w", err)
	}
	if !bytes.Equal(payload, artifact.Payload) {
		return errors.New("R2 smoke artifact payload does not match encrypted upload")
	}
	return nil
}

func r2SmokeIdentifier() (string, error) {
	bytes := make([]byte, 10)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate R2 smoke identifier: %w", err)
	}
	return hex.EncodeToString(bytes), nil
}
