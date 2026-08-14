package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrPickupArtifact        = errors.New("pickup artifact is unavailable")
	ErrPickupPushDisabled    = errors.New("customer hub live push is disabled")
	ErrPickupPushUnsupported = errors.New("pickup artifact cannot be pushed to this hub")
)

const (
	pickupDownloadSub2 = "sub2"
	pickupDownloadCPA  = "cpa"
)

type CustomerPickupPushResult struct {
	OrderID   string `json:"order_id"`
	HubID     string `json:"hub_id"`
	State     string `json:"state"`
	Total     int    `json:"total"`
	Succeeded int    `json:"succeeded"`
	Retryable int    `json:"retryable"`
	Uncertain int    `json:"uncertain"`
	Running   int    `json:"running"`
	Cancelled int    `json:"cancelled"`
	Skipped   int    `json:"skipped"`
	Message   string `json:"message"`
}

type pickupSub2Delivery struct {
	InternalOrderID string
	PublicOrderID   string
	BatchID         string
	State           string
	FulfillmentKind string
	ProductName     string
	TakenAt         time.Time
	Document        Sub2Document
	Payload         []byte
	Items           []SupplyDeliveryItem
}

func strictSub2Envelope(raw json.RawMessage) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return ErrPickupArtifact
	}
	seen := make(map[string]struct{}, 3)
	for decoder.More() {
		token, err = decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return ErrPickupArtifact
		}
		if _, exists := seen[key]; exists {
			return ErrPickupArtifact
		}
		seen[key] = struct{}{}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return ErrPickupArtifact
		}
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return ErrPickupArtifact
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return ErrPickupArtifact
	}
	if len(seen) != 3 {
		return ErrPickupArtifact
	}
	for _, key := range []string{"accounts", "exported_at", "proxies"} {
		if _, exists := seen[key]; !exists {
			return ErrPickupArtifact
		}
	}
	return nil
}

// rewriteSub2DocumentAccountType rewrites each account's top-level "type" for
// client Sub2 downloads. Factory/shelf artifacts may use "codex"; Sub2 import
// only accepts "oauth".
func rewriteSub2DocumentAccountType(payload []byte, accountType string) ([]byte, error) {
	accountType = strings.ToLower(strings.TrimSpace(accountType))
	if accountType == "" {
		accountType = "oauth"
	}
	var document Sub2Document
	if len(payload) == 0 || !json.Valid(payload) || json.Unmarshal(payload, &document) != nil {
		return nil, ErrPickupArtifact
	}
	rewritten := make([]json.RawMessage, 0, len(document.Accounts))
	for _, raw := range document.Accounts {
		var root map[string]any
		if !json.Valid(raw) || json.Unmarshal(raw, &root) != nil {
			return nil, ErrPickupArtifact
		}
		root["type"] = accountType
		encoded, err := json.Marshal(root)
		if err != nil {
			return nil, fmt.Errorf("rewrite Sub2 account type: %w", err)
		}
		rewritten = append(rewritten, encoded)
	}
	document.Accounts = rewritten
	if document.Proxies == nil {
		document.Proxies = []any{}
	}
	out, err := json.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("encode rewritten Sub2 document: %w", err)
	}
	return out, nil
}

func normalizePickupSub2Artifact(raw json.RawMessage, fallbackExportedAt time.Time) (Sub2Document, []byte, error) {
	var document Sub2Document
	if len(raw) == 0 || !json.Valid(raw) {
		return Sub2Document{}, nil, ErrPickupArtifact
	}
	if json.Unmarshal(raw, &document) != nil || len(document.Accounts) == 0 {
		return Sub2Document{}, nil, ErrPickupArtifact
	}
	for _, account := range document.Accounts {
		if !json.Valid(account) {
			return Sub2Document{}, nil, ErrPickupArtifact
		}
	}
	document.ExportedAt = strings.TrimSpace(document.ExportedAt)
	if document.ExportedAt == "" {
		document.ExportedAt = fallbackExportedAt.UTC().Format(time.RFC3339)
	}
	if document.Proxies == nil {
		document.Proxies = []any{}
	}
	payload, err := json.Marshal(document)
	if err != nil {
		return Sub2Document{}, nil, fmt.Errorf("encode normalized Sub2 artifact: %w", err)
	}
	return document, payload, nil
}

func (repository *CustomerRepository) loadPickupSub2Delivery(ctx context.Context, principal CustomerPrincipal, publicID string, includeItems, useLatestCredentials bool) (pickupSub2Delivery, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || strings.TrimSpace(publicID) == "" {
		return pickupSub2Delivery{}, ErrPickupNotFound
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("begin stable pickup delivery read: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var delivery pickupSub2Delivery
	var deliveredQuantity, orderedQuantity int
	err = tx.QueryRow(ctx, `
		SELECT pickup.id, pickup.public_id, COALESCE(pickup.delivery_batch_id::text, ''), pickup.state,
		       product.fulfillment_kind,
		       COALESCE(NULLIF(product.name, ''), product.code),
		       COALESCE(pickup.delivered_quantity, 0), pickup.quantity
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.public_id = $1 AND pickup.organization_id = $2`, publicID, principal.OrganizationID).Scan(
		&delivery.InternalOrderID, &delivery.PublicOrderID, &delivery.BatchID, &delivery.State,
		&delivery.FulfillmentKind, &delivery.ProductName, &deliveredQuantity, &orderedQuantity,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return pickupSub2Delivery{}, ErrPickupNotFound
	}
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("load pickup delivery: %w", err)
	}
	downloadable := delivery.State == "completed" || delivery.State == "partial" ||
		(delivery.State == "cancelled" && deliveredQuantity > 0)
	if !downloadable {
		return pickupSub2Delivery{}, ErrPickupNotReady
	}
	if delivery.FulfillmentKind != supplyFormatSub2 {
		return pickupSub2Delivery{}, ErrPickupPushUnsupported
	}

	rows, err := tx.Query(ctx, `
		SELECT take.taken_at, take.artifact_json, COALESCE(NULLIF(take.product_name_snapshot, ''), $2)
		FROM customer_pickup_takes take
		WHERE take.pickup_order_id = $1
		ORDER BY take.wave_ordinal ASC, take.taken_at ASC`, delivery.InternalOrderID, delivery.ProductName)
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("load pickup take waves: %w", err)
	}
	defer rows.Close()
	merged := Sub2Document{Proxies: []any{}}
	var latestTaken time.Time
	seenPeople := make(map[string]struct{}, deliveredQuantity)
	for rows.Next() {
		var raw json.RawMessage
		var takenAt time.Time
		var name string
		if err := rows.Scan(&takenAt, &raw, &name); err != nil {
			return pickupSub2Delivery{}, fmt.Errorf("scan pickup take wave: %w", err)
		}
		doc, _, err := normalizePickupSub2Artifact(raw, takenAt)
		if err != nil {
			return pickupSub2Delivery{}, err
		}
		if strings.TrimSpace(name) != "" {
			delivery.ProductName = name
		}
		for _, account := range doc.Accounts {
			workspace, workspaceErr := workspaceFromSub2Account(account)
			email, emailErr := emailFromSub2Account(account)
			if workspaceErr != nil || emailErr != nil || workspace == "" || email == "" {
				return pickupSub2Delivery{}, ErrPickupArtifact
			}
			person := workspace + "\x00" + email
			if _, exists := seenPeople[person]; exists {
				return pickupSub2Delivery{}, ErrPickupArtifact
			}
			seenPeople[person] = struct{}{}
			merged.Accounts = append(merged.Accounts, account)
		}
		latestTaken = takenAt
	}
	if err := rows.Err(); err != nil {
		return pickupSub2Delivery{}, err
	}
	if len(merged.Accounts) == 0 || len(merged.Accounts) != deliveredQuantity ||
		(delivery.State == "completed" && len(merged.Accounts) != orderedQuantity) {
		return pickupSub2Delivery{}, ErrPickupArtifact
	}
	delivery.TakenAt = latestTaken.UTC()
	merged.ExportedAt = delivery.TakenAt.Format(time.RFC3339)
	payload, err := json.Marshal(merged)
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("encode merged Sub2 artifact: %w", err)
	}
	delivery.Document = merged
	delivery.Payload = payload
	if !includeItems {
		if err := tx.Commit(ctx); err != nil {
			return pickupSub2Delivery{}, fmt.Errorf("commit stable pickup delivery read: %w", err)
		}
		return delivery, nil
	}

	itemRows, err := tx.Query(ctx, `
		SELECT item.id, row_number() OVER (
		           ORDER BY batch.wave_ordinal ASC NULLS LAST, batch.created_at, item.ordinal, item.id
		       ),
		       COALESCE(item.identity_id_snapshot, identity.id),
		       COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id),
		       COALESCE(NULLIF(item.email_snapshot, ''), identity.canonical_email_normalized, ''),
		       COALESCE(item.expires_at_snapshot, unit.expires_at),
		       item.effective_seconds, credential.secret_ref
		FROM supply_delivery_batches batch
		JOIN supply_delivery_items item ON item.batch_id = batch.id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = unit.identity_id
		JOIN LATERAL (
			SELECT revision.secret_ref
			FROM supply_credential_revisions revision
			WHERE revision.identity_id = COALESCE(item.identity_id_snapshot, identity.id)
			  AND revision.kind = 'session'
			  AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC, revision.created_at DESC, revision.id DESC
			LIMIT 1
		) credential ON TRUE
		WHERE batch.commerce_order_id = $1 AND item.state = 'delivered'
		ORDER BY batch.wave_ordinal ASC NULLS LAST, batch.created_at, item.ordinal, item.id`, delivery.InternalOrderID)
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("load pickup push items: %w", err)
	}
	defer itemRows.Close()
	secretRefs := make([]string, 0, len(delivery.Document.Accounts))
	seenItems := make(map[string]struct{}, deliveredQuantity)
	seenIdentities := make(map[string]struct{}, deliveredQuantity)
	seenItemPeople := make(map[string]struct{}, deliveredQuantity)
	itemCount := 0
	for itemRows.Next() {
		var item SupplyDeliveryItem
		var secretRef string
		if err := itemRows.Scan(&item.ID, &item.Ordinal, &item.IdentityID, &item.WorkspaceID, &item.Email, &item.ExpiresAt, &item.EffectiveSeconds, &secretRef); err != nil {
			return pickupSub2Delivery{}, fmt.Errorf("scan pickup push item: %w", err)
		}
		if item.Ordinal < 1 || item.Ordinal > len(delivery.Document.Accounts) {
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		person := strings.TrimSpace(item.WorkspaceID) + "\x00" + normalizedEmail(item.Email)
		if _, exists := seenItems[item.ID]; exists {
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		if _, exists := seenIdentities[item.IdentityID]; exists {
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		if _, exists := seenItemPeople[person]; exists || strings.TrimSpace(item.WorkspaceID) == "" || normalizedEmail(item.Email) == "" {
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		seenItems[item.ID] = struct{}{}
		seenIdentities[item.IdentityID] = struct{}{}
		seenItemPeople[person] = struct{}{}
		itemCount++
		accountWorkspace, workspaceErr := workspaceFromSub2Account(delivery.Document.Accounts[item.Ordinal-1])
		accountEmail, emailErr := emailFromSub2Account(delivery.Document.Accounts[item.Ordinal-1])
		if workspaceErr != nil || emailErr != nil || accountWorkspace != item.WorkspaceID || accountEmail != normalizedEmail(item.Email) {
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		item.OrderID = delivery.PublicOrderID
		item.ProductName = delivery.ProductName
		item.ReferenceAt = delivery.TakenAt
		item.State = supplyItemAllocated
		item.Sub2Account = append(json.RawMessage(nil), delivery.Document.Accounts[item.Ordinal-1]...)
		delivery.Items = append(delivery.Items, item)
		secretRefs = append(secretRefs, secretRef)
	}
	if err := itemRows.Err(); err != nil {
		return pickupSub2Delivery{}, err
	}
	if itemCount != len(delivery.Document.Accounts) || len(delivery.Items) != len(delivery.Document.Accounts) {
		return pickupSub2Delivery{}, ErrPickupArtifact
	}
	if err := tx.Commit(ctx); err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("commit stable pickup delivery read: %w", err)
	}
	if useLatestCredentials {
		if repository.store == nil {
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, secretRefs)
		if err != nil {
			return pickupSub2Delivery{}, fmt.Errorf("load current pickup credentials: %w", err)
		}
		if err := applyCurrentPickupCredentials(&delivery, secrets); err != nil {
			return pickupSub2Delivery{}, err
		}
	}
	return delivery, nil
}

func applyCurrentPickupCredentials(delivery *pickupSub2Delivery, secrets []AuthorizedSub2Secret) error {
	if delivery == nil || len(delivery.Items) == 0 || len(delivery.Items) != len(secrets) || len(delivery.Document.Accounts) != len(secrets) {
		return ErrPickupArtifact
	}
	for index, secret := range secrets {
		item := &delivery.Items[index]
		accountWorkspace, err := workspaceFromSub2Account(secret.Account)
		if err != nil {
			return fmt.Errorf("validate current pickup credential %d: %w", item.Ordinal, err)
		}
		accountEmail, err := emailFromSub2Account(secret.Account)
		if err != nil {
			return fmt.Errorf("validate current pickup credential %d email: %w", item.Ordinal, err)
		}
		if secret.WorkspaceID != item.WorkspaceID || accountWorkspace != item.WorkspaceID ||
			normalizedEmail(secret.Email) != normalizedEmail(item.Email) ||
			normalizedEmail(accountEmail) != normalizedEmail(item.Email) {
			return fmt.Errorf("current pickup credential %d does not match delivered identity", item.Ordinal)
		}
		account := append(json.RawMessage(nil), secret.Account...)
		item.Sub2Account = account
		delivery.Document.Accounts[index] = account
	}
	payload, err := json.Marshal(delivery.Document)
	if err != nil {
		return fmt.Errorf("encode current pickup credentials: %w", err)
	}
	delivery.Payload = payload
	return nil
}

func (repository *CustomerRepository) DownloadPickupSub2(ctx context.Context, principal CustomerPrincipal, publicID string) (string, []byte, error) {
	filename, _, payload, err := repository.DownloadPickupArtifact(ctx, principal, publicID, pickupDownloadSub2, time.Now())
	if err != nil {
		return "", nil, err
	}
	return filename, payload, nil
}

func normalizePickupDownloadFormat(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", pickupDownloadSub2:
		return pickupDownloadSub2, nil
	case pickupDownloadCPA:
		return pickupDownloadCPA, nil
	default:
		return "", errors.New("download format must be sub2 or cpa")
	}
}

func (repository *CustomerRepository) DownloadPickupArtifact(ctx context.Context, principal CustomerPrincipal, publicID, format string, now time.Time) (string, string, []byte, error) {
	format, err := normalizePickupDownloadFormat(format)
	if err != nil {
		return "", "", nil, err
	}
	if format == pickupDownloadSub2 {
		// Sub2 download only needs the canonical JSON payload. Use a lighter
		// ReadCommitted path that skips hub push-item materialization while
		// still binding the latest authorized credentials.
		delivery, err := repository.loadPickupSub2Download(ctx, principal, publicID)
		if err != nil {
			return "", "", nil, err
		}
		// Sub2 admin import rejects type=codex ("account type is invalid: codex").
		// Shelf/upload may store codex; customer Sub2 downloads must emit oauth.
		payload, err := rewriteSub2DocumentAccountType(delivery.Payload, "oauth")
		if err != nil {
			return "", "", nil, err
		}
		return "sub2-" + delivery.PublicOrderID + ".json", "application/json; charset=utf-8", payload, nil
	}
	delivery, err := repository.loadPickupSub2Delivery(ctx, principal, publicID, true, true)
	if err != nil {
		return "", "", nil, err
	}
	if err := preparePickupDeliveryForHub(&delivery, "cpa", delivery.TakenAt); err != nil {
		return "", "", nil, err
	}
	artifact, err := RenderCPAArchive(delivery.PublicOrderID, delivery.Items, delivery.TakenAt)
	if err != nil {
		return "", "", nil, fmt.Errorf("render CPA pickup archive: %w", err)
	}
	_ = now
	return "cpa-" + delivery.PublicOrderID + ".zip", "application/zip", artifact.Payload, nil
}

// loadPickupSub2Download builds a downloadable Sub2 payload for the customer
// download API. Unlike the hub push loader it uses ReadCommitted, skips
// push-item materialization, and only joins secret_refs needed to refresh
// rotated credentials into the JSON artifact.
func (repository *CustomerRepository) loadPickupSub2Download(ctx context.Context, principal CustomerPrincipal, publicID string) (pickupSub2Delivery, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || repository.store == nil ||
		principal.OrganizationID == "" || strings.TrimSpace(publicID) == "" {
		return pickupSub2Delivery{}, ErrPickupNotFound
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("begin pickup download read: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var delivery pickupSub2Delivery
	var deliveredQuantity, orderedQuantity int
	err = tx.QueryRow(ctx, `
		SELECT pickup.id, pickup.public_id, COALESCE(pickup.delivery_batch_id::text, ''), pickup.state,
		       product.fulfillment_kind,
		       COALESCE(NULLIF(product.name, ''), product.code),
		       COALESCE(pickup.delivered_quantity, 0), pickup.quantity
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.public_id = $1 AND pickup.organization_id = $2`, publicID, principal.OrganizationID).Scan(
		&delivery.InternalOrderID, &delivery.PublicOrderID, &delivery.BatchID, &delivery.State,
		&delivery.FulfillmentKind, &delivery.ProductName, &deliveredQuantity, &orderedQuantity,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return pickupSub2Delivery{}, ErrPickupNotFound
	}
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("load pickup download: %w", err)
	}
	downloadable := delivery.State == "completed" || delivery.State == "partial" ||
		(delivery.State == "cancelled" && deliveredQuantity > 0)
	if !downloadable {
		return pickupSub2Delivery{}, ErrPickupNotReady
	}
	if delivery.FulfillmentKind != supplyFormatSub2 {
		return pickupSub2Delivery{}, ErrPickupPushUnsupported
	}

	takeRows, err := tx.Query(ctx, `
		SELECT take.taken_at, take.artifact_json, COALESCE(NULLIF(take.product_name_snapshot, ''), $2)
		FROM customer_pickup_takes take
		WHERE take.pickup_order_id = $1
		ORDER BY take.wave_ordinal ASC, take.taken_at ASC`, delivery.InternalOrderID, delivery.ProductName)
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("load pickup download waves: %w", err)
	}
	merged := Sub2Document{Proxies: []any{}}
	var latestTaken time.Time
	seenPeople := make(map[string]struct{}, deliveredQuantity)
	for takeRows.Next() {
		var raw json.RawMessage
		var takenAt time.Time
		var name string
		if err := takeRows.Scan(&takenAt, &raw, &name); err != nil {
			takeRows.Close()
			return pickupSub2Delivery{}, fmt.Errorf("scan pickup download wave: %w", err)
		}
		doc, _, err := normalizePickupSub2Artifact(raw, takenAt)
		if err != nil {
			takeRows.Close()
			return pickupSub2Delivery{}, err
		}
		if strings.TrimSpace(name) != "" {
			delivery.ProductName = name
		}
		for _, account := range doc.Accounts {
			workspace, workspaceErr := workspaceFromSub2Account(account)
			email, emailErr := emailFromSub2Account(account)
			if workspaceErr != nil || emailErr != nil || workspace == "" || email == "" {
				takeRows.Close()
				return pickupSub2Delivery{}, ErrPickupArtifact
			}
			person := workspace + "\x00" + email
			if _, exists := seenPeople[person]; exists {
				takeRows.Close()
				return pickupSub2Delivery{}, ErrPickupArtifact
			}
			seenPeople[person] = struct{}{}
			merged.Accounts = append(merged.Accounts, account)
		}
		latestTaken = takenAt
	}
	if err := takeRows.Err(); err != nil {
		takeRows.Close()
		return pickupSub2Delivery{}, err
	}
	takeRows.Close()
	if len(merged.Accounts) == 0 || len(merged.Accounts) != deliveredQuantity ||
		(delivery.State == "completed" && len(merged.Accounts) != orderedQuantity) {
		return pickupSub2Delivery{}, ErrPickupArtifact
	}
	delivery.TakenAt = latestTaken.UTC()
	merged.ExportedAt = delivery.TakenAt.Format(time.RFC3339)
	delivery.Document = merged

	secretRows, err := tx.Query(ctx, `
		SELECT COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id),
		       COALESCE(NULLIF(item.email_snapshot, ''), identity.canonical_email_normalized, ''),
		       credential.secret_ref
		FROM supply_delivery_batches batch
		JOIN supply_delivery_items item ON item.batch_id = batch.id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = unit.identity_id
		JOIN LATERAL (
			SELECT revision.secret_ref
			FROM supply_credential_revisions revision
			WHERE revision.identity_id = COALESCE(item.identity_id_snapshot, identity.id)
			  AND revision.kind = 'session'
			  AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC, revision.created_at DESC, revision.id DESC
			LIMIT 1
		) credential ON TRUE
		WHERE batch.commerce_order_id = $1 AND item.state = 'delivered'
		ORDER BY batch.wave_ordinal ASC NULLS LAST, batch.created_at, item.ordinal, item.id`, delivery.InternalOrderID)
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("load pickup download credentials: %w", err)
	}
	type downloadSecret struct {
		workspace string
		email     string
		secretRef string
	}
	secretsMeta := make([]downloadSecret, 0, len(delivery.Document.Accounts))
	seenItemPeople := make(map[string]struct{}, len(delivery.Document.Accounts))
	for secretRows.Next() {
		var meta downloadSecret
		if err := secretRows.Scan(&meta.workspace, &meta.email, &meta.secretRef); err != nil {
			secretRows.Close()
			return pickupSub2Delivery{}, fmt.Errorf("scan pickup download credential: %w", err)
		}
		person := strings.TrimSpace(meta.workspace) + "\x00" + normalizedEmail(meta.email)
		if strings.TrimSpace(meta.workspace) == "" || normalizedEmail(meta.email) == "" || strings.TrimSpace(meta.secretRef) == "" {
			secretRows.Close()
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		if _, exists := seenItemPeople[person]; exists {
			secretRows.Close()
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		seenItemPeople[person] = struct{}{}
		secretsMeta = append(secretsMeta, meta)
	}
	if err := secretRows.Err(); err != nil {
		secretRows.Close()
		return pickupSub2Delivery{}, err
	}
	secretRows.Close()
	if err := tx.Commit(ctx); err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("commit pickup download read: %w", err)
	}
	if len(secretsMeta) != len(delivery.Document.Accounts) {
		return pickupSub2Delivery{}, ErrPickupArtifact
	}

	secretRefs := make([]string, len(secretsMeta))
	delivery.Items = make([]SupplyDeliveryItem, len(secretsMeta))
	for index, meta := range secretsMeta {
		accountWorkspace, workspaceErr := workspaceFromSub2Account(delivery.Document.Accounts[index])
		accountEmail, emailErr := emailFromSub2Account(delivery.Document.Accounts[index])
		if workspaceErr != nil || emailErr != nil ||
			accountWorkspace != strings.TrimSpace(meta.workspace) ||
			normalizedEmail(accountEmail) != normalizedEmail(meta.email) {
			return pickupSub2Delivery{}, ErrPickupArtifact
		}
		secretRefs[index] = meta.secretRef
		delivery.Items[index] = SupplyDeliveryItem{
			Ordinal:     index + 1,
			WorkspaceID: strings.TrimSpace(meta.workspace),
			Email:       normalizedEmail(meta.email),
			OrderID:     delivery.PublicOrderID,
			ProductName: delivery.ProductName,
			ReferenceAt: delivery.TakenAt,
			State:       supplyItemAllocated,
			Sub2Account: append(json.RawMessage(nil), delivery.Document.Accounts[index]...),
		}
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, secretRefs)
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("load current pickup credentials: %w", err)
	}
	if err := applyCurrentPickupCredentials(&delivery, secrets); err != nil {
		return pickupSub2Delivery{}, err
	}
	return delivery, nil
}

func (repository *CustomerRepository) PushPickupOrderToHub(ctx context.Context, principal CustomerPrincipal, publicID, hubPublicID string, now time.Time, client *http.Client) (CustomerPickupPushResult, error) {
	if !customerHubLiveAllowed() {
		return CustomerPickupPushResult{}, ErrPickupPushDisabled
	}
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hubPublicID)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	if !config.LivePushEnabled {
		return CustomerPickupPushResult{}, ErrPickupPushDisabled
	}
	if config.HubType != "sub2api" && config.HubType != "cpa" {
		return CustomerPickupPushResult{}, ErrPickupPushUnsupported
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	// Reclaim stranded running before this order's claim, even when AR worker is idle.
	// Sweep errors must not block a live push.
	_, _ = repository.sweepStaleHubImportOperations(ctx, now.UTC())
	peek, peekErr := repository.loadPickupSub2Delivery(ctx, principal, publicID, true, true)
	if peekErr != nil {
		return CustomerPickupPushResult{}, peekErr
	}
	workspaces := make([]string, 0, len(peek.Items))
	for _, item := range peek.Items {
		if ws := strings.TrimSpace(item.WorkspaceID); ws != "" {
			workspaces = append(workspaces, ws)
		}
	}
	var session *pickupPushSession
	err = repository.withHubWorkspaceThenOrderLock(ctx, config.HubID, workspaces, publicID, func(lockCtx context.Context) error {
		var prepErr error
		session, prepErr = repository.preparePickupPushSession(lockCtx, principal, publicID, config, adapter, now)
		return prepErr
	})
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	if session == nil {
		return CustomerPickupPushResult{}, nil
	}
	return repository.executePickupPushSession(ctx, principal, config, adapter, now, session)
}

func (repository *CustomerRepository) withPickupPushOrderLock(ctx context.Context, orderPublicID string, fn func(context.Context) error) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	if fn == nil {
		return errors.New("pickup push lock callback is required")
	}
	conn, err := repository.database.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire pickup push lock connection: %w", err)
	}
	lockKey := pickupPushLockName(orderPublicID)
	if err := recordHubLockAcquire(ctx, lockKey); err != nil {
		conn.Release()
		return err
	}
	unlocked := false
	defer func() {
		if !unlocked {
			// Do not return a session that still holds the advisory lock to the pool.
			_ = conn.Conn().Close(context.Background())
		}
		conn.Release()
	}()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, lockKey); err != nil {
		recordHubLockRelease(ctx, lockKey)
		return fmt.Errorf("pickup push advisory lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, unlockErr := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, lockKey); unlockErr == nil {
			unlocked = true
		}
		recordHubLockRelease(ctx, lockKey)
	}()
	return fn(ctx)
}

type pickupPushClaim struct {
	OperationID string
	Item        SupplyDeliveryItem
}

func (repository *CustomerRepository) applyCollapsedCPAPushSkip(
	ctx context.Context,
	organizationID string,
	adapter *CustomerHubHTTPAdapter,
	delivery *pickupSub2Delivery,
	config CustomerHubAdapterConfig,
	now time.Time,
) (skipClaim map[string]struct{}, err error) {
	skipClaim = map[string]struct{}{}
	if adapter == nil || delivery == nil || len(delivery.Items) == 0 {
		return skipClaim, nil
	}
	if strings.EqualFold(config.HubType, "cpa") {
		_ = adapter.refreshCPADeadWorkspaces(ctx)
	}
	collapsed := map[string]struct{}{}
	cancelReasons := map[string]string{}
	for _, item := range delivery.Items {
		reason := repository.hubWorkspacePushSkipReason(ctx, config.InternalID, config.HubType, item.WorkspaceID)
		if reason != "" {
			cancelReasons[item.ID] = reason
			if strings.EqualFold(config.HubType, "cpa") && cpaWorkspaceSkipShouldComplementDelete(reason) {
				if workspaceID := strings.TrimSpace(item.WorkspaceID); workspaceID != "" {
					collapsed[workspaceID] = struct{}{}
				}
			}
			continue
		}
		if strings.EqualFold(config.HubType, "cpa") {
			reason = repository.cpaWorkspacePushSkipReason(ctx, adapter, organizationID, item.WorkspaceID)
		}
		if reason == "" {
			continue
		}
		if cpaWorkspaceSkipShouldComplementDelete(reason) {
			workspaceID := strings.TrimSpace(item.WorkspaceID)
			if workspaceID != "" {
				collapsed[workspaceID] = struct{}{}
			}
			cancelReasons[item.ID] = reason
			continue
		}
		skipClaim[item.ID] = struct{}{}
	}
	for workspaceID := range collapsed {
		if n, delErr := repository.deleteCollapsedCPAWorkspaceFiles(ctx, adapter, organizationID, workspaceID, nil); delErr != nil {
			log.Printf("cpa collapsed ws complement delete org=%s ws=%s: %v", organizationID, workspaceID, delErr)
		} else if n > 0 {
			log.Printf("cpa collapsed ws complement delete org=%s ws=%s n=%d", organizationID, workspaceID, n)
		}
	}
	if err := repository.markCollapsedPickupPushCancelled(ctx, *delivery, config, cancelReasons, now); err != nil {
		return skipClaim, err
	}
	return skipClaim, nil
}

func (repository *CustomerRepository) markCollapsedPickupPushCancelled(
	ctx context.Context,
	delivery pickupSub2Delivery,
	config CustomerHubAdapterConfig,
	itemReasons map[string]string,
	now time.Time,
) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil || len(itemReasons) == 0 {
		return nil
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAutoReplenishRunForPush(ctx, tx, delivery.PublicOrderID); err != nil {
		return err
	}
	newlyCancelled := make([]string, 0, len(itemReasons))
	for _, item := range delivery.Items {
		reason, ok := itemReasons[item.ID]
		if !ok {
			continue
		}
		key := pickupPushIdempotencyKey(config, delivery.PublicOrderID, item.ID)
		digest := pickupPushRequestDigest(config, item)
		redacted, _ := json.Marshal(map[string]string{"reason": reason})
		var operationID, state string
		err := tx.QueryRow(ctx, `
			SELECT id, state
			FROM supply_adapter_operations
			WHERE hub_id = $1 AND operation = 'import' AND idempotency_key = $2
			FOR UPDATE`, config.InternalID, key).Scan(&operationID, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			operationID, err = newSupplyID()
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO supply_adapter_operations(
					id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
					state, attempt, result_redacted, created_at, updated_at
				) VALUES ($1,$2,$3,'import',$4,$5,'cancelled',0,$6,$7,$7)`,
				operationID, config.InternalID, item.ID, key, digest, redacted, now.UTC()); err != nil {
				return fmt.Errorf("insert collapsed pickup skip: %w", err)
			}
			newlyCancelled = append(newlyCancelled, item.ID)
			continue
		}
		if err != nil {
			return fmt.Errorf("load collapsed pickup skip: %w", err)
		}
		switch state {
		case string(supplyOperationSucceeded), "running", "cancelled":
			continue
		}
		command, err := tx.Exec(ctx, `
			UPDATE supply_adapter_operations
			SET state='cancelled', request_digest=$2, result_redacted=$3, updated_at=$4
			WHERE id=$1 AND state NOT IN ('succeeded','running','cancelled')`,
			operationID, digest, redacted, now.UTC())
		if err != nil {
			return fmt.Errorf("cancel collapsed pickup skip: %w", err)
		}
		if command.RowsAffected() == 1 {
			newlyCancelled = append(newlyCancelled, item.ID)
		}
	}
	if err := restoreScheduleDeficitForCancelledItems(
		ctx, tx, newlyCancelled, "collapsed_push_cancelled",
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func lockAutoReplenishRunForPush(ctx context.Context, tx pgx.Tx, orderPublicID string) error {
	if strings.TrimSpace(orderPublicID) == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		SELECT id
		FROM customer_auto_replenish_runs
		WHERE pickup_order_public_id=$1
		FOR UPDATE`, orderPublicID); err != nil {
		return fmt.Errorf("lock auto replenish run for push: %w", err)
	}
	return nil
}

func restoreScheduleDeficitForCancelledItems(
	ctx context.Context,
	tx pgx.Tx,
	itemIDs []string,
	reason string,
) error {
	if len(itemIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		WITH deficit AS (
		  SELECT pickup.organization_id,
		         count(DISTINCT item.id)::int AS quantity,
		         min(run.schedule_cycle_started_at) AS cycle_started_at
		  FROM supply_delivery_items item
		  JOIN supply_delivery_batches batch ON batch.id=item.batch_id
		  JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		  JOIN customer_auto_replenish_runs run
		    ON run.pickup_order_public_id=pickup.public_id
		  WHERE item.id::text=ANY($1::text[])
		    AND run.schedule_cycle_started_at IS NOT NULL
		    AND run.procurement_completed_at IS NOT NULL
		  GROUP BY pickup.organization_id
		)
		UPDATE customer_auto_replenish_settings settings
		SET schedule_remaining_quantity=LEAST(
		      3000,
		      settings.schedule_remaining_quantity+deficit.quantity
		    ),
		    schedule_cycle_started_at=COALESCE(
		      settings.schedule_cycle_started_at,
		      deficit.cycle_started_at
		    ),
		    policy_state='monitoring',
		    last_trigger_reason='cancelled_push_schedule_deficit',
		    last_error=$2,
		    next_evaluation_at=clock_timestamp(),
		    updated_at=clock_timestamp(),
		    version=version+1
		FROM deficit
		WHERE settings.organization_id=deficit.organization_id
		  AND settings.replenish_on_schedule`,
		itemIDs, reason,
	); err != nil {
		return fmt.Errorf("restore cancelled push schedule deficit: %w", err)
	}
	return nil
}

type pickupPushSession struct {
	delivery         pickupSub2Delivery
	claims           []pickupPushClaim
	skipped          int
	claimedIDs       []string
	operationIDs     map[string]string
	concurrency      int
	accountConc      int
	releaseAdmission func()
}

func (repository *CustomerRepository) pushPickupOrderWithAdapter(ctx context.Context, principal CustomerPrincipal, publicID string, config CustomerHubAdapterConfig, adapter SupplyImportAdapter, now time.Time) (CustomerPickupPushResult, error) {
	session, err := repository.preparePickupPushSession(ctx, principal, publicID, config, adapter, now)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	return repository.executePickupPushSession(ctx, principal, config, adapter, now, session)
}

func (repository *CustomerRepository) preparePickupPushSession(ctx context.Context, principal CustomerPrincipal, publicID string, config CustomerHubAdapterConfig, adapter SupplyImportAdapter, now time.Time) (*pickupPushSession, error) {
	if strings.TrimSpace(config.InternalID) == "" || strings.TrimSpace(config.HubID) == "" || adapter == nil {
		return nil, ErrCustomerHub
	}
	delivery, err := repository.loadPickupSub2Delivery(ctx, principal, publicID, true, true)
	if err != nil {
		return nil, err
	}
	// Conversion must be deterministic across retries. Using the immutable take
	// timestamp keeps CPA last_refresh and the persisted request digest stable.
	if err := preparePickupDeliveryForHub(&delivery, config.HubType, delivery.TakenAt); err != nil {
		return nil, err
	}
	// Shelf TTL gates selling, not post-purchase hub import. Already-taken seats
	// must still push to CPA after the commercial 1h pin elapses.
	for index := range delivery.Items {
		if !delivery.Items[index].ExpiresAt.After(now.UTC()) {
			delivery.Items[index].ExpiresAt = now.UTC().Add(time.Minute)
		}
	}
	// Validate all batch-level invariants before persisting running operations.
	// RunSupplyImportBatch repeats this check, but doing it here prevents an
	// expired or malformed allocation set from being stranded in running state.
	if _, err := validateSupplyDeliveryItems(delivery.PublicOrderID, delivery.Items, now.UTC()); err != nil {
		return nil, err
	}
	var skipClaim map[string]struct{}
	if httpAdapter, ok := adapter.(*CustomerHubHTTPAdapter); ok {
		var skipErr error
		skipClaim, skipErr = repository.applyCollapsedCPAPushSkip(ctx, principal.OrganizationID, httpAdapter, &delivery, config, now)
		if skipErr != nil {
			return nil, skipErr
		}
	}
	// Admit by in-flight concurrency (not order size) so one 300-item push
	// cannot monopolize the process-wide Hub gate for other tenants/hubs.
	// Acquire before claim so an admission wait never leaves running operations.
	accountConc := config.AccountConcurrency
	if accountConc < 1 {
		accountConc = 20
	}
	concurrency := hubPushInFlightSlots(min(accountConc, len(delivery.Items)))
	releaseAdmission, err := acquireHubDelivery(ctx, config.InternalID, concurrency)
	if err != nil {
		return nil, fmt.Errorf("hub delivery admission: %w", err)
	}
	if err := repository.reconcileUncertainPickupPushOperations(ctx, delivery, config, adapter, now); err != nil {
		releaseAdmission()
		return nil, err
	}
	claims, skipped, err := repository.claimPickupPushOperations(ctx, delivery, config, now, skipClaim)
	if err != nil {
		releaseAdmission()
		return nil, err
	}
	claimedIDs := make([]string, 0, len(claims))
	operationIDs := make(map[string]string, len(claims))
	for _, claim := range claims {
		claimedIDs = append(claimedIDs, claim.OperationID)
		operationIDs[claim.Item.ID] = claim.OperationID
	}
	return &pickupPushSession{
		delivery: delivery, claims: claims, skipped: skipped,
		claimedIDs: claimedIDs, operationIDs: operationIDs,
		concurrency: concurrency, accountConc: accountConc,
		releaseAdmission: releaseAdmission,
	}, nil
}

func (repository *CustomerRepository) executePickupPushSession(ctx context.Context, principal CustomerPrincipal, config CustomerHubAdapterConfig, adapter SupplyImportAdapter, now time.Time, session *pickupPushSession) (CustomerPickupPushResult, error) {
	if session == nil {
		return CustomerPickupPushResult{}, nil
	}
	if session.releaseAdmission != nil {
		defer session.releaseAdmission()
	}
	delivery := session.delivery
	claims := session.claims
	skipped := session.skipped
	claimedIDs := session.claimedIDs
	operationIDs := session.operationIDs
	settled := make(map[string]bool, len(claimedIDs))
	knownResults := make(map[string]SupplyAdapterOperationResult, len(claimedIDs))
	var settleOnce sync.Once
	settleClaimed := func(reason string) {
		settleOnce.Do(func() {
			repository.settleUnfinishedPickupPushClaims(claimedIDs, settled, knownResults, reason)
		})
	}
	defer settleClaimed("push_path_aborted")
	if len(claims) > 0 {
		items := make([]SupplyDeliveryItem, 0, len(claims))
		for _, claim := range claims {
			items = append(items, claim.Item)
		}
		workers := hubPushInFlightSlots(min(session.accountConc, len(items)))
		if workers > session.concurrency {
			workers = session.concurrency
		}
		stopHeartbeat := repository.startPickupPushRunningHeartbeat(claimedIDs)
		defer stopHeartbeat()
		results, err := RunSupplyImportBatch(ctx, adapter, delivery.PublicOrderID, items, workers, func() time.Time { return now.UTC() }, func(orderID, itemID string) string {
			return pickupPushIdempotencyKey(config, orderID, itemID)
		})
		if err != nil {
			settleClaimed("push_path_aborted")
			return CustomerPickupPushResult{}, err
		}
		finishReason := "finish_partial_failure"
		if ctx.Err() != nil {
			finishReason = "ctx_done"
		}
		for _, result := range results {
			operationID := operationIDs[result.DeliveryItemID]
			if operationID == "" {
				continue
			}
			knownResults[operationID] = result
			if errors.Is(result.Err, errCPAAuthFileStillDisabled) {
				for _, claim := range claims {
					if claim.Item.ID == result.DeliveryItemID {
						markCPAWorkspaceCooldown(claim.Item.WorkspaceID)
						break
					}
				}
			}
			if errors.Is(result.Err, errCPAWorkspacePaymentRequired) {
				for _, claim := range claims {
					if claim.Item.ID == result.DeliveryItemID {
						_ = repository.persistWorkspaceDead(ctx, KillHubWorkspaceInput{
							HubID: config.InternalID, HubPublicID: config.HubID, HubType: config.HubType,
							WorkspaceID: claim.Item.WorkspaceID, Class: probeClassWorkspaceDead,
							Reason: hubWorkspaceKilledReason(config.HubType), Now: now,
						})
						if httpAdapter, ok := adapter.(*CustomerHubHTTPAdapter); ok {
							if n, delErr := repository.deleteCollapsedCPAWorkspaceFiles(ctx, httpAdapter, principal.OrganizationID, claim.Item.WorkspaceID, nil); delErr != nil {
								log.Printf("cpa 402 ws complement delete org=%s ws=%s: %v", principal.OrganizationID, claim.Item.WorkspaceID, delErr)
							} else if n > 0 {
								log.Printf("cpa 402 ws complement delete org=%s ws=%s n=%d", principal.OrganizationID, claim.Item.WorkspaceID, n)
							}
						}
						break
					}
				}
			}
			if hook := finishPickupPushOperationTestHook; hook != nil {
				if hookErr := hook(operationID); hookErr != nil {
					continue
				}
			}
			// Never bind finish durability to a cancelled request/worker ctx.
			finishCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			finishErr := repository.finishPickupPushOperation(finishCtx, operationID, result, now)
			cancel()
			if finishErr != nil {
				continue
			}
			settled[operationID] = true
		}
		settleClaimed(finishReason)
	} else {
		settleClaimed("push_path_aborted")
	}
	resultCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return repository.pickupPushResult(resultCtx, delivery, config, skipped, now)
}

// finishPickupPushOperationTestHook lets tests force a finish failure while keeping
// production paths free of injected errors. Nil in normal operation.
var finishPickupPushOperationTestHook func(operationID string) error

func (repository *CustomerRepository) startPickupPushRunningHeartbeat(operationIDs []string) func() {
	if repository == nil || repository.database == nil || repository.database.pool == nil || len(operationIDs) == 0 {
		return func() {}
	}
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _ = repository.database.pool.Exec(bg, `
					UPDATE supply_adapter_operations
					SET updated_at = clock_timestamp()
					WHERE id = ANY($1::text[])
					  AND state = 'running'`, operationIDs)
				cancel()
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

func (repository *CustomerRepository) settleUnfinishedPickupPushClaims(
	claimedIDs []string,
	settled map[string]bool,
	knownResults map[string]SupplyAdapterOperationResult,
	reason string,
) {
	if repository == nil || len(claimedIDs) == 0 {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "push_path_aborted"
	}
	bg, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	now := time.Now().UTC()
	for _, operationID := range claimedIDs {
		if operationID == "" || settled[operationID] {
			continue
		}
		result := retryablePickupPushAbortResult(reason)
		if known, ok := knownResults[operationID]; ok {
			// Preserve adapter outcomes (including succeeded) when only finish I/O failed.
			result = known
		}
		if err := repository.finishPickupPushOperation(bg, operationID, result, now); err != nil {
			// Leave unsettled for sweeper/lease reclaim; do not pretend durability.
			continue
		}
		settled[operationID] = true
	}
}

func retryablePickupPushAbortResult(reason string) SupplyAdapterOperationResult {
	return SupplyAdapterOperationResult{
		State: supplyOperationRetryable,
		Err:   fmt.Errorf("%s", strings.TrimSpace(reason)),
	}
}

func pickupPushRequestDigest(config CustomerHubAdapterConfig, item SupplyDeliveryItem) string {
	hubType := strings.ToLower(strings.TrimSpace(config.HubType))
	baseURL, err := normalizeHubBaseURL(config.BaseURL)
	if err != nil {
		baseURL = strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	}
	apiKeyFingerprint := sha256Hex([]byte(strings.TrimSpace(config.APIKey)))
	if hubType == "cpa" {
		payload, _ := json.Marshal(struct {
			HubType           string          `json:"hub_type"`
			BaseURL           string          `json:"base_url"`
			APIKeyFingerprint string          `json:"api_key_fingerprint"`
			Account           json.RawMessage `json:"account"`
			Filename          string          `json:"filename"`
		}{hubType, baseURL, apiKeyFingerprint, item.CPAAuthFile, cpaFilename(item.CPAAuthFile, item)})
		return sha256Hex(payload)
	}
	groups := append([]int(nil), config.GroupIDs...)
	sort.Ints(groups)
	accountConcurrency := config.AccountConcurrency
	if accountConcurrency < 1 {
		accountConcurrency = 20
	}
	content, err := flattenSub2AccountForImport(item.Sub2Account, item)
	if err != nil {
		content = string(item.Sub2Account)
	}
	payload, _ := json.Marshal(struct {
		HubType            string `json:"hub_type"`
		BaseURL            string `json:"base_url"`
		APIKeyFingerprint  string `json:"api_key_fingerprint"`
		Contract           string `json:"contract"`
		Content            string `json:"content"`
		Name               string `json:"name"`
		Groups             []int  `json:"groups,omitempty"`
		AccountConcurrency int    `json:"account_concurrency,omitempty"`
		UpdateExisting     bool   `json:"update_existing,omitempty"`
	}{hubType, baseURL, apiKeyFingerprint, sub2ImportContractVersion, content, sub2ImportName(item.Sub2Account, item), groups, accountConcurrency, config.UpdateExisting})
	return sha256Hex(payload)
}

// pickupPushLegacyRequestDigest recognizes operations created before destination
// identity was added to the digest. A successful compatibility claim rewrites
// the row to the current digest before any external retry.
func pickupPushLegacyRequestDigest(config CustomerHubAdapterConfig, item SupplyDeliveryItem) string {
	hubType := strings.ToLower(strings.TrimSpace(config.HubType))
	if hubType == "cpa" {
		payload, _ := json.Marshal(struct {
			HubType string          `json:"hub_type"`
			Account json.RawMessage `json:"account"`
		}{hubType, item.CPAAuthFile})
		return sha256Hex(payload)
	}
	groups := append([]int(nil), config.GroupIDs...)
	sort.Ints(groups)
	content, err := flattenSub2AccountForImport(item.Sub2Account, item)
	if err != nil {
		content = string(item.Sub2Account)
	}
	payload, _ := json.Marshal(struct {
		HubType            string `json:"hub_type"`
		Contract           string `json:"contract"`
		Content            string `json:"content"`
		Name               string `json:"name"`
		Groups             []int  `json:"groups,omitempty"`
		AccountConcurrency int    `json:"account_concurrency,omitempty"`
		UpdateExisting     bool   `json:"update_existing,omitempty"`
	}{
		hubType, sub2ImportContractVersion, content,
		sub2ImportName(item.Sub2Account, item), groups,
		config.AccountConcurrency, config.UpdateExisting,
	})
	return sha256Hex(payload)
}

func pickupPushIdempotencyKey(config CustomerHubAdapterConfig, orderID, itemID string) string {
	if strings.EqualFold(strings.TrimSpace(config.HubType), "sub2api") {
		return VersionedSupplyImportIdempotencyKey(sub2ImportContractVersion, orderID, itemID)
	}
	return SupplyImportIdempotencyKey(orderID, itemID)
}

type pickupPushGenerationAction uint8

const (
	pickupPushGenerationCompatible pickupPushGenerationAction = iota
	pickupPushGenerationPreserveSucceeded
	pickupPushGenerationFailClosed
)

func pickupPushGenerationCompatibility(state, existingDigest, requestDigest, legacyDigest string) pickupPushGenerationAction {
	if existingDigest == requestDigest || existingDigest == legacyDigest {
		return pickupPushGenerationCompatible
	}
	if state == string(supplyOperationSucceeded) || state == "cancelled" {
		return pickupPushGenerationPreserveSucceeded
	}
	return pickupPushGenerationFailClosed
}

func preparePickupDeliveryForHub(delivery *pickupSub2Delivery, hubType string, now time.Time) error {
	if delivery == nil {
		return ErrPickupArtifact
	}
	switch strings.ToLower(strings.TrimSpace(hubType)) {
	case "sub2api":
		for index := range delivery.Items {
			raw, err := validateSub2Account(delivery.Items[index])
			if err != nil {
				return fmt.Errorf("validate pickup item %d for Sub2API: %w", delivery.Items[index].Ordinal, err)
			}
			if _, err := flattenSub2AccountForImport(raw, delivery.Items[index]); err != nil {
				return fmt.Errorf("convert pickup item %d for Sub2API: %w", delivery.Items[index].Ordinal, err)
			}
		}
		return nil
	case "cpa":
		for index := range delivery.Items {
			converted, err := ConvertSub2AccountToCPAAuthFile(delivery.Items[index].Sub2Account, delivery.Items[index].Email, now)
			if err != nil {
				return fmt.Errorf("convert pickup item %d to CPA auth-file: %w", delivery.Items[index].Ordinal, err)
			}
			delivery.Items[index].CPAAuthFile = converted
		}
		return nil
	default:
		return ErrPickupPushUnsupported
	}
}

func hubPushClaimLimit() int {
	// Cap seats claimed per PushPickupOrderToHub call so AR can wave-push
	// asynchronously instead of leasing hundreds under one import batch.
	// 0 disables the cap (claim every reclaimable seat).
	return clampInt(supplyEnvIntDefault("CODEXFLOW_HUB_PUSH_CLAIM_LIMIT", 40), 0, 512)
}

func pickupPushRunningTimeout() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_HUB_RUNNING_TIMEOUT", 2*time.Minute),
		30*time.Second,
		30*time.Minute,
	)
}

func (repository *CustomerRepository) claimPickupPushOperations(ctx context.Context, delivery pickupSub2Delivery, config CustomerHubAdapterConfig, now time.Time, skipItemIDs map[string]struct{}) ([]pickupPushClaim, int, error) {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAutoReplenishRunForPush(ctx, tx, delivery.PublicOrderID); err != nil {
		return nil, 0, err
	}
	claimLimit := hubPushClaimLimit()
	claims := make([]pickupPushClaim, 0, len(delivery.Items))
	newlyCancelled := make([]string, 0, len(delivery.Items))
	skipped := 0
	for _, item := range delivery.Items {
		if _, skip := skipItemIDs[item.ID]; skip {
			skipped++
			continue
		}
		if reason := hubWorkspacePushSkipReasonQuery(ctx, tx, config.InternalID, config.HubType, item.WorkspaceID); reason != "" {
			key := pickupPushIdempotencyKey(config, delivery.PublicOrderID, item.ID)
			digest := pickupPushRequestDigest(config, item)
			redacted, _ := json.Marshal(map[string]string{"reason": reason})
			operationID, idErr := newSupplyID()
			if idErr != nil {
				return nil, 0, idErr
			}
			command, err := tx.Exec(ctx, `
				INSERT INTO supply_adapter_operations(
					id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
					state, attempt, result_redacted, created_at, updated_at
				) VALUES ($1,$2,$3,'import',$4,$5,'cancelled',0,$6,$7,$7)
				ON CONFLICT (hub_id, operation, idempotency_key) DO UPDATE SET
					state='cancelled',
					result_redacted=EXCLUDED.result_redacted,
					updated_at=EXCLUDED.updated_at
				WHERE supply_adapter_operations.state NOT IN ('succeeded', 'cancelled')`,
				operationID, config.InternalID, item.ID, key, digest, redacted, now.UTC())
			if err != nil {
				return nil, 0, fmt.Errorf("cancel killed pickup claim: %w", err)
			}
			if command.RowsAffected() == 1 {
				newlyCancelled = append(newlyCancelled, item.ID)
			}
			skipped++
			continue
		}
		if claimLimit > 0 && len(claims) >= claimLimit {
			break
		}
		key := pickupPushIdempotencyKey(config, delivery.PublicOrderID, item.ID)
		digest := pickupPushRequestDigest(config, item)
		var operationID, state, existingDigest string
		var attempt int
		var operationUpdatedAt time.Time
		err := tx.QueryRow(ctx, `
			SELECT id, state, request_digest, attempt, updated_at
			FROM supply_adapter_operations
			WHERE hub_id = $1 AND operation = 'import' AND idempotency_key = $2
			FOR UPDATE`, config.InternalID, key).Scan(&operationID, &state, &existingDigest, &attempt, &operationUpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			operationID, err = newSupplyID()
			if err != nil {
				return nil, 0, err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO supply_adapter_operations(
					id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
					state, attempt, result_redacted, created_at, updated_at
				) VALUES ($1,$2,$3,'import',$4,$5,'running',1,'{}'::jsonb,$6,$6)`,
				operationID, config.InternalID, item.ID, key, digest, now.UTC()); err != nil {
				return nil, 0, fmt.Errorf("insert pickup push operation: %w", err)
			}
			claims = append(claims, pickupPushClaim{OperationID: operationID, Item: item})
			continue
		}
		if err != nil {
			return nil, 0, fmt.Errorf("load pickup push operation: %w", err)
		}
		generation := pickupPushGenerationCompatibility(
			state, existingDigest, digest, pickupPushLegacyRequestDigest(config, item),
		)
		switch generation {
		case pickupPushGenerationPreserveSucceeded:
			skipped++
			continue
		case pickupPushGenerationFailClosed:
			// Destination/payload generation changed. Succeeded stays preserved
			// above. For reclaimable states, rewrite the digest and retry instead
			// of fail-closing into permanent uncertain (CPA converter / credential
			// refresh otherwise strands seats in request_digest_changed).
			switch state {
			case string(supplyOperationRetryable), string(supplyOperationUncertain), "queued":
				// fall through to reclaim with the new digest
			default:
				redacted, _ := json.Marshal(map[string]string{"reason": "request_digest_changed"})
				if _, err := tx.Exec(ctx, `UPDATE supply_adapter_operations SET state='uncertain', result_redacted=$2, updated_at=$3 WHERE id=$1`, operationID, redacted, now.UTC()); err != nil {
					return nil, 0, err
				}
				skipped++
				continue
			}
		}
		reclaim := false
		switch state {
		case "running":
			runningTimeout := pickupPushRunningTimeout()
			if operationUpdatedAt.Add(runningTimeout).After(now.UTC()) {
				skipped++
				continue
			}
			// Expired lease: reclaim as retryable work (not terminal uncertain).
			redacted, _ := json.Marshal(map[string]string{"reason": "running_lease_expired"})
			if _, err := tx.Exec(ctx, `
				UPDATE supply_adapter_operations
				SET state='retryable',result_redacted=$2,updated_at=$3
				WHERE id=$1 AND state='running'`,
				operationID, redacted, now.UTC()); err != nil {
				return nil, 0, err
			}
			reclaim = true
		case string(supplyOperationSucceeded), "cancelled":
			skipped++
			continue
		case string(supplyOperationUncertain):
			// Uncertain must remain reclaimable. Skipping forever left seats stuck
			// when reconcile could not list CPA (or filename was empty); AR then
			// retried the order indefinitely with the same residual uncertain set.
			reclaim = true
		case string(supplyOperationRetryable), "queued":
			reclaim = true
		default:
			skipped++
		}
		if reclaim {
			if _, err := tx.Exec(ctx, `
				UPDATE supply_adapter_operations
				SET state='running',attempt=$2,request_digest=$3,
				    result_redacted='{}'::jsonb,updated_at=$4
				WHERE id=$1`, operationID, attempt+1, digest, now.UTC()); err != nil {
				return nil, 0, err
			}
			claims = append(claims, pickupPushClaim{OperationID: operationID, Item: item})
		}
	}
	if err := restoreScheduleDeficitForCancelledItems(
		ctx, tx, newlyCancelled, "killed_push_claim_cancelled",
	); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, err
	}
	return claims, skipped, nil
}

func (repository *CustomerRepository) finishPickupPushOperation(ctx context.Context, operationID string, result SupplyAdapterOperationResult, now time.Time) error {
	if operationID == "" {
		return errors.New("pickup push operation ID is missing")
	}
	redacted := map[string]any{"state": result.State}
	if result.Err != nil {
		message := strings.TrimSpace(result.Err.Error())
		if len(message) > 240 {
			message = message[:240]
		}
		redacted["message"] = message
	}
	encoded, _ := json.Marshal(redacted)
	externalReference := strings.TrimSpace(result.Receipt.ExternalReference)
	if len(externalReference) > 240 {
		externalReference = externalReference[:240]
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE supply_adapter_operations
		SET state=$2, external_reference=NULLIF($3,''), result_redacted=$4, updated_at=$5
		WHERE id=$1 AND state='running'`, operationID, string(result.State), externalReference, encoded, now.UTC())
	if err != nil {
		return fmt.Errorf("finish pickup push operation: %w", err)
	}
	if command.RowsAffected() != 1 {
		return errors.New("pickup push operation was no longer running")
	}
	return nil
}

// uncertainPickupReconcileOutcome maps CPA presence to the next op state/reason
// used when clearing stranded uncertain import rows before a push wave.
func uncertainPickupReconcileOutcome(present bool) (nextState, reason string) {
	if present {
		return string(supplyOperationSucceeded), "reconcile_present"
	}
	return string(supplyOperationRetryable), "reconcile_absent"
}

func (repository *CustomerRepository) reconcileUncertainPickupPushOperations(ctx context.Context, delivery pickupSub2Delivery, config CustomerHubAdapterConfig, adapter SupplyImportAdapter, now time.Time) error {
	checker, ok := adapter.(SupplyAuthPresenceChecker)
	if !ok || checker == nil || len(delivery.Items) == 0 {
		return nil
	}
	// Prefer one list snapshot for the whole order. Per-name AuthFilePresent used
	// to GET /auth-files hundreds of times and cancel the AR worker context.
	var nameSet map[string]struct{}
	if setChecker, ok := adapter.(interface {
		CPAAuthFileNameSet(context.Context) (map[string]struct{}, error)
	}); ok {
		names, err := setChecker.CPAAuthFileNameSet(ctx)
		if err != nil {
			// Keep uncertain seats when the hub cannot be listed; do not fail the push.
			return nil
		}
		nameSet = names
	}
	for _, item := range delivery.Items {
		key := pickupPushIdempotencyKey(config, delivery.PublicOrderID, item.ID)
		var operationID, state, externalReference string
		err := repository.database.pool.QueryRow(ctx, `
			SELECT id, state, COALESCE(external_reference, '')
			FROM supply_adapter_operations
			WHERE hub_id = $1 AND operation = 'import' AND idempotency_key = $2`,
			config.InternalID, key).Scan(&operationID, &state, &externalReference)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("load uncertain pickup push operation: %w", err)
		}
		if state != string(supplyOperationUncertain) {
			continue
		}
		filename := strings.TrimSpace(externalReference)
		if filename == "" {
			filename = cpaFilename(item.CPAAuthFile, item)
		}
		if filename == "" {
			continue
		}
		var present bool
		if nameSet != nil {
			_, present = nameSet[normalizeCPAAuthFileName(filename)]
		} else {
			var verifyErr error
			present, verifyErr = checker.AuthFilePresent(ctx, filename)
			if verifyErr != nil {
				// Keep uncertain only when the hub cannot be verified.
				continue
			}
		}
		nextState, reason := uncertainPickupReconcileOutcome(present)
		redacted := map[string]string{"reason": reason}
		encoded, _ := json.Marshal(redacted)
		if _, err := repository.database.pool.Exec(ctx, `
			UPDATE supply_adapter_operations
			SET state=$2, external_reference=COALESCE(NULLIF(external_reference,''), NULLIF($3,'')),
			    result_redacted=$4, updated_at=$5
			WHERE id=$1 AND state='uncertain'`,
			operationID, nextState, filename, encoded, now.UTC()); err != nil {
			return fmt.Errorf("reconcile uncertain pickup push operation: %w", err)
		}
	}
	return nil
}

func (repository *CustomerRepository) pickupPushResult(ctx context.Context, delivery pickupSub2Delivery, config CustomerHubAdapterConfig, skipped int, now time.Time) (CustomerPickupPushResult, error) {
	result := CustomerPickupPushResult{OrderID: delivery.PublicOrderID, HubID: config.HubID, Total: len(delivery.Items), Skipped: skipped}
	currentKeys := make([]string, len(delivery.Items))
	for index := range delivery.Items {
		currentKeys[index] = pickupPushIdempotencyKey(config, delivery.PublicOrderID, delivery.Items[index].ID)
	}
	err := repository.database.pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE operation.state = 'succeeded'),
			count(*) FILTER (WHERE operation.state = 'retryable'),
			count(*) FILTER (WHERE operation.state = 'uncertain'),
			count(*) FILTER (WHERE operation.state IN ('running','queued')),
			count(*) FILTER (WHERE operation.state = 'cancelled')
		FROM supply_adapter_operations operation
		JOIN supply_delivery_items item ON item.id = operation.delivery_item_id
		JOIN supply_delivery_batches batch ON batch.id = item.batch_id
		WHERE operation.hub_id = $1
		  AND operation.operation = 'import'
		  AND batch.commerce_order_id = $2
		  AND operation.idempotency_key = ANY($3::text[])`,
		config.InternalID, delivery.InternalOrderID, currentKeys).Scan(
		&result.Succeeded, &result.Retryable, &result.Uncertain, &result.Running, &result.Cancelled,
	)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	result.State, result.Message = classifyPickupPushState(result)
	_ = now
	return result, nil
}

func classifyPickupPushState(result CustomerPickupPushResult) (state, message string) {
	done := result.Succeeded + result.Cancelled
	pending := result.Total - done - result.Retryable - result.Uncertain - result.Running
	if pending < 0 {
		pending = 0
	}
	switch {
	case done == result.Total && result.Total > 0:
		return "succeeded", "账号已全部推送入池"
	case result.Retryable > 0 || result.Running > 0:
		if result.Running > 0 && result.Retryable == 0 {
			// Running is in-flight, not a terminal unknown outcome.
			return "retryable", "部分账号推送进行中，将自动继续"
		}
		return "retryable", "部分账号待推送或可重试"
	case pending > 0 && result.Uncertain > 0:
		// Historical uncertain must not block later waves / unpushed seats.
		return "retryable", "部分账号待推送或可重试"
	case pending > 0:
		// Claim-limit leftover is not a failed import. Treat the finished wave
		// as succeeded so AR continues on the 2s cadence instead of exponential
		// retry backoff (which otherwise stalls hundreds of unpushed seats).
		return "succeeded", "本波已推送，仍有待推送账号"
	case result.Uncertain > 0:
		return "uncertain", "部分账号结果待核实，将自动重试验证"
	default:
		return "not_started", "尚未推送"
	}
}
