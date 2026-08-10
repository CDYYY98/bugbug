package main

import (
	"bytes"
	"testing"
	"time"
)

func TestSupplyArtifactEncryptionRoundTrip(t *testing.T) {
	artifact := RenderedSupplyArtifact{
		Format:        supplyFormatSub2,
		Filename:      "sub2.json",
		Payload:       []byte(`{"accounts":[]}`),
		ContentSHA256: sha256Hex([]byte(`{"accounts":[]}`)),
	}
	key := ArtifactEncryptionKey{ID: "test-key-v1", Material: bytes.Repeat([]byte{7}, 32)}
	encrypted, err := EncryptSupplyArtifact(artifact, key, time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(encrypted.Payload, artifact.Payload) {
		t.Fatal("artifact ciphertext must not equal plaintext")
	}
	decrypted, err := DecryptSupplyArtifact(encrypted, key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decrypted, artifact.Payload) {
		t.Fatalf("decrypted payload = %q, want %q", decrypted, artifact.Payload)
	}
	encrypted.Payload[0] ^= 1
	if _, err := DecryptSupplyArtifact(encrypted, key); err == nil {
		t.Fatal("tampered encrypted artifact decrypted successfully")
	}
}

func TestSupplyArtifactObjectKey(t *testing.T) {
	key, err := supplyArtifactObjectKey("d6c184b2-2be4-4f4d-9c9d-9c9000a0b0c0", "a6c184b2-2be4-4f4d-9c9d-9c9000a0b0c0", 3, "cpa.zip")
	if err != nil {
		t.Fatal(err)
	}
	const want = "supply/d6c184b2-2be4-4f4d-9c9d-9c9000a0b0c0/a6c184b2-2be4-4f4d-9c9d-9c9000a0b0c0/v000003/cpa.zip.enc"
	if key != want {
		t.Fatalf("key = %q, want %q", key, want)
	}
	if _, err := supplyArtifactObjectKey("good", "also-good", 1, "../secret"); err == nil {
		t.Fatal("path traversal filename was accepted")
	}
}

func TestR2ArtifactStoreConfigAndExpiry(t *testing.T) {
	if _, err := NewR2ArtifactStore(t.Context(), R2ArtifactStoreConfig{
		Endpoint:        "http://example.test",
		Bucket:          "supply",
		AccessKeyID:     "access",
		SecretAccessKey: "secret",
	}); err == nil {
		t.Fatal("HTTP endpoint was accepted")
	}
	store, err := NewR2ArtifactStore(t.Context(), R2ArtifactStoreConfig{
		Endpoint:        "https://example.test",
		Bucket:          "supply",
		AccessKeyID:     "access",
		SecretAccessKey: "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PresignDownload(t.Context(), "batch", "artifact", 1, "sub2.json", artifactDownloadMaxAge+time.Nanosecond); err == nil {
		t.Fatal("overlong download expiry was accepted")
	}
}

func TestNewR2ArtifactStoreFromEnvironment(t *testing.T) {
	t.Setenv("CODEXFLOW_R2_ENDPOINT", "https://example.test")
	t.Setenv("CODEXFLOW_R2_BUCKET", "supply")
	t.Setenv("CODEXFLOW_R2_ACCESS_KEY_ID", "access")
	t.Setenv("CODEXFLOW_R2_SECRET_ACCESS_KEY", "secret")
	if _, err := NewR2ArtifactStoreFromEnvironment(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestArtifactEncryptionKeyFromEnvironment(t *testing.T) {
	t.Setenv("CODEXFLOW_ARTIFACT_KEY_ID", "test-key-v1")
	t.Setenv("CODEXFLOW_ARTIFACT_KEY", "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc")
	key, err := ArtifactEncryptionKeyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if key.ID != "test-key-v1" || len(key.Material) != 32 {
		t.Fatalf("unexpected key metadata: ID=%q size=%d", key.ID, len(key.Material))
	}
	if _, err := ArtifactEncryptionKeyFromEnvironment(); err != nil {
		t.Fatal(err)
	}
}
