package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func supplyFixtureItem(orderID, itemID, identityID, email string, ordinal int, now time.Time) SupplyDeliveryItem {
	return SupplyDeliveryItem{
		ID:         itemID,
		OrderID:    orderID,
		Ordinal:    ordinal,
		IdentityID: identityID,
		Email:      email,
		State:      supplyItemAllocated,
		ExpiresAt:  now.Add(time.Hour),
		Sub2Account: json.RawMessage(`{
			"name":"` + email + `",
			"type":"oauth",
			"platform":"openai",
			"credentials":{"email":"` + email + `","access_token":"fixture-access"}
		}`),
		CPAAuthFile: json.RawMessage(`{
			"type":"codex",
			"email":"` + email + `",
			"account_id":"account-` + itemID + `",
			"access_token":"fixture-access",
			"disabled":false
		}`),
	}
}

func TestRenderSub2BundleOrdersItemsAndKeepsManifestSecretFree(t *testing.T) {
	now := time.Date(2026, time.July, 30, 4, 0, 0, 0, time.UTC)
	items := []SupplyDeliveryItem{
		supplyFixtureItem("order-1", "item-2", "identity-2", "second@example.com", 2, now),
		supplyFixtureItem("order-1", "item-1", "identity-1", "first@example.com", 1, now),
	}

	artifact, err := RenderSub2Bundle("order-1", items, now)
	if err != nil {
		t.Fatal(err)
	}
	if artifact.Format != supplyFormatSub2 || artifact.Filename != "sub2.json" {
		t.Fatalf("unexpected artifact metadata: %#v", artifact)
	}
	if artifact.Manifest.ItemCount != 2 || len(artifact.Manifest.Items) != 2 {
		t.Fatalf("unexpected manifest: %#v", artifact.Manifest)
	}
	manifestJSON, err := json.Marshal(artifact.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"first@example.com", "second@example.com", "fixture-access"} {
		if strings.Contains(string(manifestJSON), forbidden) {
			t.Fatalf("manifest leaked %q: %s", forbidden, manifestJSON)
		}
	}

	var document Sub2Document
	if err := json.Unmarshal(artifact.Payload, &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Accounts) != 2 || document.ExportedAt != now.Format(time.RFC3339) {
		t.Fatalf("unexpected Sub2 document: %#v", document)
	}
	var first struct {
		Credentials struct {
			Email string `json:"email"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(document.Accounts[0], &first); err != nil {
		t.Fatal(err)
	}
	if first.Credentials.Email != "first@example.com" {
		t.Fatalf("expected ordinal ordering, got %q", first.Credentials.Email)
	}
}

func TestRenderCPAArchiveSplitsFilesAndUsesOpaqueNames(t *testing.T) {
	now := time.Date(2026, time.July, 30, 4, 0, 0, 0, time.UTC)
	items := []SupplyDeliveryItem{
		supplyFixtureItem("order-2", "item-b", "identity-b", "second@example.com", 2, now),
		supplyFixtureItem("order-2", "item-a", "identity-a", "first@example.com", 1, now),
	}
	artifact, err := RenderCPAArchive("order-2", items, now)
	if err != nil {
		t.Fatal(err)
	}
	if artifact.Format != supplyFormatCPA || artifact.Manifest.ItemCount != 2 {
		t.Fatalf("unexpected CPA artifact: %#v", artifact)
	}

	reader, err := zip.NewReader(bytes.NewReader(artifact.Payload), int64(len(artifact.Payload)))
	if err != nil {
		t.Fatal(err)
	}
	if len(reader.File) != 3 {
		t.Fatalf("expected manifest plus two account files, got %d", len(reader.File))
	}
	names := make([]string, 0, len(reader.File))
	for _, file := range reader.File {
		names = append(names, file.Name)
		if strings.Contains(file.Name, "@") {
			t.Fatalf("account filename leaked email: %q", file.Name)
		}
	}
	want := []string{"manifest.json", "accounts/item-0001.json", "accounts/item-0002.json"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected archive files: %v", names)
	}

	manifestFile, err := reader.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	manifestPayload, err := io.ReadAll(manifestFile)
	if closeErr := manifestFile.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"first@example.com", "second@example.com", "fixture-access"} {
		if strings.Contains(string(manifestPayload), forbidden) {
			t.Fatalf("archive manifest leaked %q: %s", forbidden, manifestPayload)
		}
	}
}

func TestRendererRejectsDuplicateIdentityAndExpiredItem(t *testing.T) {
	now := time.Date(2026, time.July, 30, 4, 0, 0, 0, time.UTC)
	first := supplyFixtureItem("order-3", "item-1", "identity-1", "first@example.com", 1, now)
	duplicate := supplyFixtureItem("order-3", "item-2", "identity-1", "second@example.com", 2, now)
	if _, err := RenderSub2Bundle("order-3", []SupplyDeliveryItem{first, duplicate}, now); err == nil {
		t.Fatal("expected duplicate identity rejection")
	}
	first.ExpiresAt = now
	if _, err := RenderCPAArchive("order-3", []SupplyDeliveryItem{first}, now); err == nil {
		t.Fatal("expected expired item rejection")
	}
}

func TestRunSupplyImportBatchIsBoundedAndIdempotent(t *testing.T) {
	now := time.Date(2026, time.July, 30, 4, 0, 0, 0, time.UTC)
	items := []SupplyDeliveryItem{
		supplyFixtureItem("order-4", "item-2", "identity-2", "second@example.com", 2, now),
		supplyFixtureItem("order-4", "item-1", "identity-1", "first@example.com", 1, now),
	}
	adapter := NewMockSupplyAdapter()
	first, err := RunSupplyImportBatch(context.Background(), adapter, "order-4", items, 2, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || first[0].Ordinal != 1 || first[1].Ordinal != 2 {
		t.Fatalf("unexpected ordered results: %#v", first)
	}
	if adapter.ExternalOperationCount() != 2 {
		t.Fatalf("expected two external operations, got %d", adapter.ExternalOperationCount())
	}
	second, err := RunSupplyImportBatch(context.Background(), adapter, "order-4", items, 1, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if adapter.ExternalOperationCount() != 2 {
		t.Fatalf("repeat batch created duplicate operations: %d", adapter.ExternalOperationCount())
	}
	if first[0].Receipt.ExternalReference != second[0].Receipt.ExternalReference {
		t.Fatalf("repeat batch returned another receipt: %q != %q", first[0].Receipt.ExternalReference, second[0].Receipt.ExternalReference)
	}
}

func TestCPAAccountDiscriminatorAvoidsCrossIdentityCollision(t *testing.T) {
	now := time.Date(2026, time.July, 30, 4, 0, 0, 0, time.UTC)
	first := supplyFixtureItem("order-collision", "item-1", "identity-1", "first@example.com", 1, now)
	second := supplyFixtureItem("order-collision", "item-2", "identity-2", "second@example.com", 2, now)
	for _, item := range []*SupplyDeliveryItem{&first, &second} {
		item.WorkspaceID = "sameworkspace-1111-2222-3333-444444444444"
		item.ProductName = "同一套餐"
		item.EffectiveSeconds = 3600
	}
	adapter := &CustomerHubHTTPAdapter{config: CustomerHubAdapterConfig{HubType: "cpa"}}
	if err := adapter.ValidateSupplyImportBatch([]SupplyDeliveryItem{first, second}); err != nil {
		t.Fatalf("different identities must not collide: %v", err)
	}
	second.IdentityID = first.IdentityID
	err := adapter.ValidateSupplyImportBatch([]SupplyDeliveryItem{first, second})
	if err == nil || !strings.Contains(err.Error(), "name collision") {
		t.Fatalf("collision error=%v", err)
	}
}

func TestRunSupplyImportBatchKeepsUnknownOutcomeOutOfRetryable(t *testing.T) {
	now := time.Date(2026, time.July, 30, 4, 0, 0, 0, time.UTC)
	item := supplyFixtureItem("order-5", "item-1", "identity-1", "first@example.com", 1, now)
	adapter := NewMockSupplyAdapter()
	adapter.SetFailure(item.ID, ErrSupplyOperationUncertain)
	results, err := RunSupplyImportBatch(context.Background(), adapter, "order-5", []SupplyDeliveryItem{item}, 1, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].State != supplyOperationUncertain || !errors.Is(results[0].Err, ErrSupplyOperationUncertain) {
		t.Fatalf("unexpected unknown result: %#v", results)
	}
}
