package main

import (
	"testing"
	"time"
)

func TestOutboxBackoff(t *testing.T) {
	if got := outboxBackoff(1); got != time.Second {
		t.Fatalf("attempt 1 backoff = %s", got)
	}
	if got := outboxBackoff(3); got != 9*time.Second {
		t.Fatalf("attempt 3 backoff = %s", got)
	}
	if got := outboxBackoff(100); got != 5*time.Minute {
		t.Fatalf("attempt 100 backoff = %s, want cap", got)
	}
}

func TestAdminRoleRank(t *testing.T) {
	if !((AdminActor{Username: "a", Role: adminRoleAdmin}).can(adminRoleFinance)) {
		t.Fatal("admin should satisfy finance")
	}
	if (AdminActor{Username: "a", Role: adminRoleOperator}).can(adminRoleFinance) {
		t.Fatal("operator must not satisfy finance")
	}
	if !(AdminActor{Username: "a", Role: adminRoleOperator}).can(adminRoleOperator) {
		t.Fatal("operator should satisfy operator")
	}
}

func TestOrderMetaArtifactValidation(t *testing.T) {
	payload := []byte(`{"order_id":"cus_x"}`)
	artifact := RenderedSupplyArtifact{
		Format:        supplyFormatOrderMeta,
		Filename:      pickupArtifactFile,
		Payload:       payload,
		ContentSHA256: sha256Hex(payload),
	}
	if err := validateRenderedSupplyArtifact(artifact); err != nil {
		t.Fatal(err)
	}
	key := ArtifactEncryptionKey{ID: "v1", Material: make([]byte, 32)}
	encrypted, err := EncryptSupplyArtifact(artifact, key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	plain, err := DecryptSupplyArtifact(encrypted, key)
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != string(payload) {
		t.Fatalf("round-trip mismatch")
	}
}
