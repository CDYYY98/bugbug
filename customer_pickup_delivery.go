package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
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

func normalizePickupSub2Artifact(raw json.RawMessage, fallbackExportedAt time.Time) (Sub2Document, []byte, error) {
	var document Sub2Document
	if len(raw) == 0 || !json.Valid(raw) || json.Unmarshal(raw, &document) != nil || len(document.Accounts) == 0 {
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
	var delivery pickupSub2Delivery
	var deliveredQuantity int
	err := repository.database.pool.QueryRow(ctx, `
		SELECT pickup.id, pickup.public_id, COALESCE(pickup.delivery_batch_id::text, ''), pickup.state,
		       product.fulfillment_kind,
		       COALESCE(NULLIF(product.name, ''), product.code),
		       COALESCE(pickup.delivered_quantity, 0)
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.public_id = $1 AND pickup.organization_id = $2`, publicID, principal.OrganizationID).Scan(
		&delivery.InternalOrderID, &delivery.PublicOrderID, &delivery.BatchID, &delivery.State,
		&delivery.FulfillmentKind, &delivery.ProductName, &deliveredQuantity,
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

	rows, err := repository.database.pool.Query(ctx, `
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
		merged.Accounts = append(merged.Accounts, doc.Accounts...)
		latestTaken = takenAt
	}
	if err := rows.Err(); err != nil {
		return pickupSub2Delivery{}, err
	}
	if len(merged.Accounts) == 0 {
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
		return delivery, nil
	}

	itemRows, err := repository.database.pool.Query(ctx, `
		SELECT item.id, row_number() OVER (ORDER BY batch.created_at, item.ordinal, item.id),
		       identity.id, identity.workspace_external_id,
		       COALESCE(identity.canonical_email_normalized, ''), unit.expires_at,
		       item.effective_seconds, credential.secret_ref
		FROM supply_delivery_batches batch
		JOIN supply_delivery_items item ON item.batch_id = batch.id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = unit.identity_id
		JOIN LATERAL (
			SELECT revision.secret_ref
			FROM supply_credential_revisions revision
			WHERE revision.identity_id = identity.id
			  AND revision.kind = 'session'
			  AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC, revision.created_at DESC, revision.id DESC
			LIMIT 1
		) credential ON TRUE
		WHERE batch.commerce_order_id = $1 AND item.state = 'delivered'
		ORDER BY batch.created_at, item.ordinal, item.id`, delivery.InternalOrderID)
	if err != nil {
		return pickupSub2Delivery{}, fmt.Errorf("load pickup push items: %w", err)
	}
	defer itemRows.Close()
	secretRefs := make([]string, 0, len(delivery.Document.Accounts))
	for itemRows.Next() {
		var item SupplyDeliveryItem
		var secretRef string
		if err := itemRows.Scan(&item.ID, &item.Ordinal, &item.IdentityID, &item.WorkspaceID, &item.Email, &item.ExpiresAt, &item.EffectiveSeconds, &secretRef); err != nil {
			return pickupSub2Delivery{}, fmt.Errorf("scan pickup push item: %w", err)
		}
		if item.Ordinal < 1 || item.Ordinal > len(delivery.Document.Accounts) {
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
	if len(delivery.Items) != len(delivery.Document.Accounts) {
		return pickupSub2Delivery{}, ErrPickupArtifact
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
	delivery, err := repository.loadPickupSub2Delivery(ctx, principal, publicID, true, true)
	if err != nil {
		return "", "", nil, err
	}
	if format == pickupDownloadSub2 {
		return "sub2-" + delivery.PublicOrderID + ".json", "application/json; charset=utf-8", delivery.Payload, nil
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
	return repository.pushPickupOrderWithAdapter(ctx, principal, publicID, config, adapter, now)
}

type pickupPushClaim struct {
	OperationID string
	Item        SupplyDeliveryItem
}

func (repository *CustomerRepository) pushPickupOrderWithAdapter(ctx context.Context, principal CustomerPrincipal, publicID string, config CustomerHubAdapterConfig, adapter SupplyImportAdapter, now time.Time) (CustomerPickupPushResult, error) {
	if strings.TrimSpace(config.InternalID) == "" || strings.TrimSpace(config.HubID) == "" || adapter == nil {
		return CustomerPickupPushResult{}, ErrCustomerHub
	}
	delivery, err := repository.loadPickupSub2Delivery(ctx, principal, publicID, true, true)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	// Conversion must be deterministic across retries. Using the immutable take
	// timestamp keeps CPA last_refresh and the persisted request digest stable.
	if err := preparePickupDeliveryForHub(&delivery, config.HubType, delivery.TakenAt); err != nil {
		return CustomerPickupPushResult{}, err
	}
	// Validate all batch-level invariants before persisting running operations.
	// RunSupplyImportBatch repeats this check, but doing it here prevents an
	// expired or malformed allocation set from being stranded in running state.
	if _, err := validateSupplyDeliveryItems(delivery.PublicOrderID, delivery.Items, now.UTC()); err != nil {
		return CustomerPickupPushResult{}, err
	}
	claims, skipped, err := repository.claimPickupPushOperations(ctx, delivery, config, now)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	if len(claims) > 0 {
		items := make([]SupplyDeliveryItem, 0, len(claims))
		for _, claim := range claims {
			items = append(items, claim.Item)
		}
		results, err := RunSupplyImportBatch(ctx, adapter, delivery.PublicOrderID, items, min(config.AccountConcurrency, len(items)), func() time.Time { return now.UTC() }, func(orderID, itemID string) string {
			return pickupPushIdempotencyKey(config, orderID, itemID)
		})
		if err != nil {
			return CustomerPickupPushResult{}, err
		}
		operationIDs := make(map[string]string, len(claims))
		for _, claim := range claims {
			operationIDs[claim.Item.ID] = claim.OperationID
		}
		for _, result := range results {
			if err := repository.finishPickupPushOperation(ctx, operationIDs[result.DeliveryItemID], result, now); err != nil {
				return CustomerPickupPushResult{}, err
			}
		}
	}
	return repository.pickupPushResult(ctx, delivery, config, skipped, now)
}

func pickupPushRequestDigest(config CustomerHubAdapterConfig, item SupplyDeliveryItem) string {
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
	}{hubType, sub2ImportContractVersion, content, sub2ImportName(item.Sub2Account, item), groups, config.AccountConcurrency, config.UpdateExisting})
	return sha256Hex(payload)
}

func pickupPushIdempotencyKey(config CustomerHubAdapterConfig, orderID, itemID string) string {
	if strings.EqualFold(strings.TrimSpace(config.HubType), "sub2api") {
		return VersionedSupplyImportIdempotencyKey(sub2ImportContractVersion, orderID, itemID)
	}
	return SupplyImportIdempotencyKey(orderID, itemID)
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

func (repository *CustomerRepository) claimPickupPushOperations(ctx context.Context, delivery pickupSub2Delivery, config CustomerHubAdapterConfig, now time.Time) ([]pickupPushClaim, int, error) {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	claims := make([]pickupPushClaim, 0, len(delivery.Items))
	skipped := 0
	for _, item := range delivery.Items {
		key := pickupPushIdempotencyKey(config, delivery.PublicOrderID, item.ID)
		digest := pickupPushRequestDigest(config, item)
		var operationID, state, existingDigest string
		var attempt int
		err := tx.QueryRow(ctx, `
			SELECT id, state, request_digest, attempt
			FROM supply_adapter_operations
			WHERE hub_id = $1 AND operation = 'import' AND idempotency_key = $2
			FOR UPDATE`, config.InternalID, key).Scan(&operationID, &state, &existingDigest, &attempt)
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
		if existingDigest != digest {
			redacted, _ := json.Marshal(map[string]string{"reason": "request_digest_changed"})
			if _, err := tx.Exec(ctx, `UPDATE supply_adapter_operations SET state='uncertain', result_redacted=$2, updated_at=$3 WHERE id=$1`, operationID, redacted, now.UTC()); err != nil {
				return nil, 0, err
			}
			skipped++
			continue
		}
		switch state {
		case string(supplyOperationSucceeded), string(supplyOperationUncertain), "running":
			skipped++
			continue
		case string(supplyOperationRetryable), "queued", "cancelled":
			if _, err := tx.Exec(ctx, `UPDATE supply_adapter_operations SET state='running', attempt=$2, result_redacted='{}'::jsonb, updated_at=$3 WHERE id=$1`, operationID, attempt+1, now.UTC()); err != nil {
				return nil, 0, err
			}
			claims = append(claims, pickupPushClaim{OperationID: operationID, Item: item})
		default:
			skipped++
		}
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

func (repository *CustomerRepository) pickupPushResult(ctx context.Context, delivery pickupSub2Delivery, config CustomerHubAdapterConfig, skipped int, now time.Time) (CustomerPickupPushResult, error) {
	result := CustomerPickupPushResult{OrderID: delivery.PublicOrderID, HubID: config.HubID, Total: len(delivery.Items), Skipped: skipped}
	err := repository.database.pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE operation.state = 'succeeded'),
			count(*) FILTER (WHERE operation.state = 'retryable'),
			count(*) FILTER (WHERE operation.state = 'uncertain'),
			count(*) FILTER (WHERE operation.state IN ('running','queued'))
		FROM supply_adapter_operations operation
		JOIN supply_delivery_items item ON item.id = operation.delivery_item_id
		JOIN supply_delivery_batches batch ON batch.id = item.batch_id
		WHERE operation.hub_id = $1
		  AND operation.operation = 'import'
		  AND batch.commerce_order_id = $2`, config.InternalID, delivery.InternalOrderID).Scan(
		&result.Succeeded, &result.Retryable, &result.Uncertain, &result.Running,
	)
	if err != nil {
		return CustomerPickupPushResult{}, err
	}
	switch {
	case result.Succeeded == result.Total && result.Total > 0:
		result.State = "succeeded"
		result.Message = "账号已全部推送入池"
	case result.Uncertain > 0 || result.Running > 0:
		result.State = "uncertain"
		result.Message = "部分账号结果未知，已停止自动重试以避免重复导入"
	case result.Retryable > 0:
		result.State = "retryable"
		result.Message = "部分账号推送失败，可再次点击重试"
	default:
		result.State = "not_started"
		result.Message = "尚未推送"
	}
	_ = now
	return result, nil
}
