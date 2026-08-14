package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	supplyItemAllocated = "allocated"
	supplyFormatCPA     = "cpa_zip_v1"
	supplyFormatSub2    = "sub2_bundle_v1"
)

// SupplyDeliveryItem is the renderer's already-allocated, secret-bearing input.
// It is intentionally short-lived: callers must never persist these raw JSON fields
// in application logs, manifests, or ordinary database columns.
type SupplyDeliveryItem struct {
	ID               string
	OrderID          string
	Ordinal          int
	IdentityID       string
	WorkspaceID      string
	ProductName      string
	ReferenceAt      time.Time
	EffectiveSeconds int
	Email            string
	State            string
	ExpiresAt        time.Time
	Sub2Account      json.RawMessage
	CPAAuthFile      json.RawMessage
	// CPAFileNameOverride is an in-memory target used only when refreshing an
	// existing CPA auth-file. It keeps legacy deliveries on their recorded Hub
	// filename instead of creating a duplicate during credential repush.
	CPAFileNameOverride string
}

// CPAAuthFile is the flat Codex auth-file shape accepted by CLIProxyAPI's
// management import endpoint. It is derived in memory from an allocated Sub2
// account; callers must not persist or log the encoded value.
type CPAAuthFile struct {
	Type             string `json:"type"`
	AccountID        string `json:"account_id"`
	ChatGPTAccountID string `json:"chatgpt_account_id"`
	Email            string `json:"email"`
	Name             string `json:"name,omitempty"`
	PlanType         string `json:"plan_type,omitempty"`
	ChatGPTPlanType  string `json:"chatgpt_plan_type,omitempty"`
	IDToken          string `json:"id_token,omitempty"`
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	SessionToken     string `json:"session_token,omitempty"`
	LastRefresh      string `json:"last_refresh"`
	Expired          string `json:"expired,omitempty"`
	// Disabled is always serialized (no omitempty) so Hub updates clear sticky CPA disables.
	Disabled bool `json:"disabled"`
}

func ConvertSub2AccountToCPAAuthFile(raw json.RawMessage, fallbackEmail string, now time.Time) (json.RawMessage, error) {
	if !json.Valid(raw) {
		return nil, errors.New("Sub2 account JSON is invalid")
	}
	var account struct {
		Name        string `json:"name"`
		Credentials struct {
			AccessToken  string          `json:"access_token"`
			RefreshToken string          `json:"refresh_token"`
			IDToken      string          `json:"id_token"`
			SessionToken string          `json:"session_token"`
			Email        string          `json:"email"`
			PlanType     string          `json:"plan_type"`
			ExpiresAt    json.RawMessage `json:"expires_at"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(raw, &account); err != nil {
		return nil, fmt.Errorf("decode Sub2 account: %w", err)
	}
	accessToken := strings.TrimSpace(account.Credentials.AccessToken)
	if len(accessToken) >= 7 && strings.EqualFold(accessToken[:7], "bearer ") {
		accessToken = strings.TrimSpace(accessToken[7:])
	}
	if accessToken == "" {
		return nil, errors.New("Sub2 account has no access_token")
	}
	workspaceID, err := workspaceIDFromSupplyToken(accessToken)
	if err != nil {
		return nil, fmt.Errorf("derive CPA account_id: %w", err)
	}

	email := normalizedEmail(account.Credentials.Email)
	expectedEmail := normalizedEmail(fallbackEmail)
	if email == "" {
		email = expectedEmail
	}
	if email == "" {
		if tokenEmail, tokenErr := EmailFromAccessToken(accessToken); tokenErr == nil {
			email = normalizedEmail(tokenEmail)
		}
	}
	if email == "" {
		return nil, errors.New("Sub2 account has no email")
	}
	if expectedEmail != "" && email != expectedEmail {
		return nil, errors.New("Sub2 account email does not match allocated identity")
	}

	planType := strings.TrimSpace(account.Credentials.PlanType)
	file := CPAAuthFile{
		Type:             "codex",
		AccountID:        workspaceID,
		ChatGPTAccountID: workspaceID,
		Email:            email,
		Name:             strings.TrimSpace(account.Name),
		PlanType:         planType,
		ChatGPTPlanType:  planType,
		IDToken:          strings.TrimSpace(account.Credentials.IDToken),
		AccessToken:      accessToken,
		RefreshToken:     strings.TrimSpace(account.Credentials.RefreshToken),
		SessionToken:     strings.TrimSpace(account.Credentials.SessionToken),
		LastRefresh:      now.UTC().Format(time.RFC3339),
		// Hub push always delivers a usable seat; never copy Sub2 disabled into CPA.
		Disabled: false,
	}
	if file.Name == "" {
		file.Name = email
	}
	if file.RefreshToken == "" {
		if expiresAt := parseSupplyCredentialExpiry(account.Credentials.ExpiresAt); expiresAt != nil {
			file.Expired = expiresAt.UTC().Format(time.RFC3339)
		}
	}
	encoded, err := json.Marshal(file)
	if err != nil {
		return nil, fmt.Errorf("encode CPA auth-file: %w", err)
	}
	return encoded, nil
}

type SupplyArtifactManifest struct {
	SchemaVersion int                          `json:"schema_version"`
	OrderID       string                       `json:"order_id"`
	Format        string                       `json:"format"`
	GeneratedAt   string                       `json:"generated_at"`
	ItemCount     int                          `json:"item_count"`
	Items         []SupplyArtifactManifestItem `json:"items"`
}

type SupplyArtifactManifestItem struct {
	DeliveryItemID string `json:"delivery_item_id"`
	Ordinal        int    `json:"ordinal"`
	LogicalName    string `json:"logical_name"`
	ContentSHA256  string `json:"content_sha256"`
	ExpiresAt      string `json:"expires_at"`
}

type RenderedSupplyArtifact struct {
	Format        string
	Filename      string
	Payload       []byte
	ContentSHA256 string
	Manifest      SupplyArtifactManifest
}

func RenderSub2Bundle(orderID string, items []SupplyDeliveryItem, now time.Time) (RenderedSupplyArtifact, error) {
	sorted, err := validateSupplyDeliveryItems(orderID, items, now)
	if err != nil {
		return RenderedSupplyArtifact{}, err
	}

	accounts := make([]json.RawMessage, 0, len(sorted))
	manifest := newSupplyArtifactManifest(orderID, supplyFormatSub2, now, len(sorted))
	for _, item := range sorted {
		raw, err := validateSub2Account(item)
		if err != nil {
			return RenderedSupplyArtifact{}, err
		}
		accounts = append(accounts, raw)
		manifest.Items = append(manifest.Items, SupplyArtifactManifestItem{
			DeliveryItemID: item.ID,
			Ordinal:        item.Ordinal,
			LogicalName:    fmt.Sprintf("accounts[%d]", len(accounts)-1),
			ContentSHA256:  sha256Hex(raw),
			ExpiresAt:      item.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}

	payload, err := json.Marshal(Sub2Document{
		Accounts:   accounts,
		ExportedAt: now.UTC().Format(time.RFC3339),
		Proxies:    []any{},
	})
	if err != nil {
		return RenderedSupplyArtifact{}, fmt.Errorf("encode Sub2 artifact: %w", err)
	}
	return RenderedSupplyArtifact{
		Format:        supplyFormatSub2,
		Filename:      "sub2.json",
		Payload:       payload,
		ContentSHA256: sha256Hex(payload),
		Manifest:      manifest,
	}, nil
}

func RenderCPAArchive(orderID string, items []SupplyDeliveryItem, now time.Time) (RenderedSupplyArtifact, error) {
	sorted, err := validateSupplyDeliveryItems(orderID, items, now)
	if err != nil {
		return RenderedSupplyArtifact{}, err
	}

	contents := make([][]byte, len(sorted))
	manifest := newSupplyArtifactManifest(orderID, supplyFormatCPA, now, len(sorted))
	for index, item := range sorted {
		raw, err := validateCPAAuthFile(item)
		if err != nil {
			return RenderedSupplyArtifact{}, err
		}
		contents[index] = raw
		manifest.Items = append(manifest.Items, SupplyArtifactManifestItem{
			DeliveryItemID: item.ID,
			Ordinal:        item.Ordinal,
			LogicalName:    cpaLogicalName(item.Ordinal),
			ContentSHA256:  sha256Hex(raw),
			ExpiresAt:      item.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	manifestPayload, err := json.Marshal(manifest)
	if err != nil {
		return RenderedSupplyArtifact{}, fmt.Errorf("encode CPA manifest: %w", err)
	}

	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	if err := writeDeterministicZipEntry(writer, "manifest.json", manifestPayload, now); err != nil {
		return RenderedSupplyArtifact{}, err
	}
	for index, item := range sorted {
		if err := writeDeterministicZipEntry(writer, cpaLogicalName(item.Ordinal), contents[index], now); err != nil {
			return RenderedSupplyArtifact{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return RenderedSupplyArtifact{}, fmt.Errorf("finalize CPA archive: %w", err)
	}
	payload := buffer.Bytes()
	return RenderedSupplyArtifact{
		Format:        supplyFormatCPA,
		Filename:      "cpa.zip",
		Payload:       payload,
		ContentSHA256: sha256Hex(payload),
		Manifest:      manifest,
	}, nil
}

func newSupplyArtifactManifest(orderID, format string, now time.Time, count int) SupplyArtifactManifest {
	return SupplyArtifactManifest{
		SchemaVersion: 1,
		OrderID:       orderID,
		Format:        format,
		GeneratedAt:   now.UTC().Format(time.RFC3339),
		ItemCount:     count,
		Items:         make([]SupplyArtifactManifestItem, 0, count),
	}
}

func validateSupplyDeliveryItems(orderID string, items []SupplyDeliveryItem, now time.Time) ([]SupplyDeliveryItem, error) {
	if strings.TrimSpace(orderID) == "" {
		return nil, errors.New("supply artifact requires order ID")
	}
	if len(items) == 0 {
		return nil, errors.New("supply artifact requires at least one delivery item")
	}

	sorted := append([]SupplyDeliveryItem(nil), items...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Ordinal < sorted[j].Ordinal })
	itemIDs := make(map[string]struct{}, len(sorted))
	ordinals := make(map[int]struct{}, len(sorted))
	identities := make(map[string]struct{}, len(sorted))
	for _, item := range sorted {
		if item.OrderID != orderID {
			return nil, fmt.Errorf("delivery item %q belongs to another order", item.ID)
		}
		if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.IdentityID) == "" {
			return nil, errors.New("delivery item requires stable item and identity IDs")
		}
		if item.Ordinal < 1 {
			return nil, fmt.Errorf("delivery item %q has invalid ordinal", item.ID)
		}
		if item.State != supplyItemAllocated {
			return nil, fmt.Errorf("delivery item %q is not allocated", item.ID)
		}
		if !item.ExpiresAt.After(now) {
			return nil, fmt.Errorf("delivery item %q is expired", item.ID)
		}
		if _, exists := itemIDs[item.ID]; exists {
			return nil, fmt.Errorf("duplicate delivery item %q", item.ID)
		}
		if _, exists := ordinals[item.Ordinal]; exists {
			return nil, fmt.Errorf("duplicate delivery ordinal %d", item.Ordinal)
		}
		if _, exists := identities[item.IdentityID]; exists {
			return nil, fmt.Errorf("identity %q is allocated more than once", item.IdentityID)
		}
		itemIDs[item.ID] = struct{}{}
		ordinals[item.Ordinal] = struct{}{}
		identities[item.IdentityID] = struct{}{}
	}
	return sorted, nil
}

func validateSub2Account(item SupplyDeliveryItem) (json.RawMessage, error) {
	if !json.Valid(item.Sub2Account) {
		return nil, fmt.Errorf("delivery item %q has invalid Sub2 account JSON", item.ID)
	}
	var envelope struct {
		Credentials struct {
			Email string `json:"email"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(item.Sub2Account, &envelope); err != nil {
		return nil, fmt.Errorf("decode Sub2 account for delivery item %q: %w", item.ID, err)
	}
	if normalizedEmail(envelope.Credentials.Email) == "" {
		return nil, fmt.Errorf("delivery item %q has no Sub2 credential email", item.ID)
	}
	if expected := normalizedEmail(item.Email); expected != "" && normalizedEmail(envelope.Credentials.Email) != expected {
		return nil, fmt.Errorf("delivery item %q Sub2 email does not match canonical email", item.ID)
	}
	return append(json.RawMessage(nil), item.Sub2Account...), nil
}

func validateCPAAuthFile(item SupplyDeliveryItem) ([]byte, error) {
	if !json.Valid(item.CPAAuthFile) {
		return nil, fmt.Errorf("delivery item %q has invalid CPA auth-file JSON", item.ID)
	}
	var file struct {
		AccountID   string `json:"account_id"`
		AccessToken string `json:"access_token"`
		Email       string `json:"email"`
	}
	if err := json.Unmarshal(item.CPAAuthFile, &file); err != nil {
		return nil, fmt.Errorf("decode CPA auth-file for delivery item %q: %w", item.ID, err)
	}
	if strings.TrimSpace(file.AccountID) == "" || strings.TrimSpace(file.AccessToken) == "" {
		return nil, fmt.Errorf("delivery item %q CPA auth-file is missing required fields", item.ID)
	}
	if normalizedEmail(file.Email) == "" {
		return nil, fmt.Errorf("delivery item %q CPA auth-file has no email", item.ID)
	}
	if expected := normalizedEmail(item.Email); expected != "" && normalizedEmail(file.Email) != expected {
		return nil, fmt.Errorf("delivery item %q CPA email does not match canonical email", item.ID)
	}
	return append([]byte(nil), item.CPAAuthFile...), nil
}

func writeDeterministicZipEntry(writer *zip.Writer, name string, payload []byte, now time.Time) error {
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	header.SetModTime(now.UTC())
	header.SetMode(0o600)
	entry, err := writer.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("create archive entry %q: %w", name, err)
	}
	if _, err := entry.Write(payload); err != nil {
		return fmt.Errorf("write archive entry %q: %w", name, err)
	}
	return nil
}

func cpaLogicalName(ordinal int) string {
	return fmt.Sprintf("accounts/item-%04d.json", ordinal)
}

func normalizedEmail(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func sha256Hex(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}
