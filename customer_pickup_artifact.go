package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	supplyFormatOrderMeta = "order_meta_v1"
	pickupArtifactFile    = "order.json"
	pickupSub2File        = "sub2.json"
	pickupDownloadTTL     = time.Hour
)

type pickupArtifactUploadPayload struct {
	OrderID      string `json:"order_id"`
	TakeID       string `json:"take_id"`
	BatchID      string `json:"batch_id"`
	PublicOrder  string `json:"public_order_id"`
	ArtifactJSON string `json:"-"`
}

func (repository *CustomerRepository) processPickupArtifactUpload(ctx context.Context, event CommerceOutboxEvent, now time.Time) error {
	if repository.artifacts == nil || repository.artifactKey.ID == "" {
		return errors.New("R2 artifact store is not configured")
	}
	var payload pickupArtifactUploadPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return fmt.Errorf("decode artifact upload payload: %w", err)
	}
	if payload.OrderID == "" || payload.TakeID == "" || payload.BatchID == "" {
		return errors.New("artifact upload payload is incomplete")
	}

	var artifactJSON []byte
	var storageState, storageRef, keyRef, filename, fulfillmentKind string
	var supplyArtifactID *string
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT take.artifact_json, take.storage_state, take.storage_ref, take.encryption_key_ref,
		       take.download_filename, take.supply_artifact_id, product.fulfillment_kind
		FROM customer_pickup_takes take
		JOIN customer_pickup_orders pickup ON pickup.id = take.pickup_order_id
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE take.id = $1`, payload.TakeID).Scan(
		&artifactJSON, &storageState, &storageRef, &keyRef, &filename, &supplyArtifactID, &fulfillmentKind,
	); err != nil {
		return fmt.Errorf("load pickup take for upload: %w", err)
	}
	if storageState == "ready" && storageRef != "" && supplyArtifactID != nil && *supplyArtifactID != "" {
		return nil
	}
	if len(artifactJSON) == 0 {
		return errors.New("pickup take artifact_json is empty")
	}

	if strings.TrimSpace(filename) == "" {
		filename = pickupArtifactFilename(fulfillmentKind)
	}
	artifactFormat := pickupArtifactFormat(fulfillmentKind)
	rendered := RenderedSupplyArtifact{
		Format:        artifactFormat,
		Filename:      filename,
		Payload:       artifactJSON,
		ContentSHA256: sha256Hex(artifactJSON),
	}
	encrypted, err := EncryptSupplyArtifact(rendered, repository.artifactKey, now)
	if err != nil {
		return err
	}
	var artifactID string
	err = repository.database.pool.QueryRow(ctx, `
		SELECT id FROM supply_artifacts
		WHERE batch_id = $1 AND target_kind = 'customer_download' AND format = $2 AND version = 1`, payload.BatchID, artifactFormat).Scan(&artifactID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("load existing supply artifact: %w", err)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		artifactID, err = newSupplyID()
		if err != nil {
			return err
		}
	}
	stored, err := repository.artifacts.PutEncryptedArtifact(ctx, payload.BatchID, artifactID, 1, encrypted)
	if err != nil {
		return err
	}
	expiresAt := now.UTC().Add(pickupDownloadTTL)
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO supply_artifacts(id, batch_id, target_kind, format, version, storage_ref, content_sha256, encryption_key_ref, state, created_at, expires_at)
		VALUES ($1,$2,'customer_download',$3,1,$4,$5,$6,'ready',$7,$8)
		ON CONFLICT (batch_id, target_kind, format, version) DO UPDATE
		SET storage_ref = EXCLUDED.storage_ref,
		    content_sha256 = EXCLUDED.content_sha256,
		    encryption_key_ref = EXCLUDED.encryption_key_ref,
		    state = 'ready',
		    expires_at = EXCLUDED.expires_at`,
		artifactID, payload.BatchID, artifactFormat, stored.StorageRef, stored.PlaintextSHA256, stored.EncryptionKeyID, now.UTC(), expiresAt,
	); err != nil {
		return fmt.Errorf("insert supply artifact row: %w", err)
	}
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_pickup_takes
		SET storage_ref = $2,
		    encryption_key_ref = $3,
		    supply_artifact_id = $4,
		    download_filename = $5,
		    storage_state = 'ready'
		WHERE id = $1`, payload.TakeID, stored.StorageRef, stored.EncryptionKeyID, artifactID, filename); err != nil {
		return fmt.Errorf("update pickup take storage: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) attachPickupDownload(ctx context.Context, result *CustomerPickupTakeResult, orderID string, now time.Time) error {
	if result == nil || orderID == "" {
		return nil
	}
	var storageState, publicID string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT take.storage_state, pickup.public_id
		FROM customer_pickup_takes take
		JOIN customer_pickup_orders pickup ON pickup.id = take.pickup_order_id
		WHERE take.pickup_order_id = $1
		ORDER BY take.wave_ordinal DESC, take.taken_at DESC
		LIMIT 1`, orderID).Scan(&storageState, &publicID)
	if err != nil {
		return err
	}
	if storageState == "" {
		storageState = "inline"
	}
	result.StorageState = storageState
	result.DownloadURL = "/api/customer/pickup/orders/" + url.PathEscape(publicID) + "/download"
	result.DownloadExpiresAt = ""
	_ = now
	return nil
}

func (repository *CustomerRepository) HasArtifactStore() bool {
	return repository != nil && repository.artifacts != nil && strings.TrimSpace(repository.artifactKey.ID) != "" && len(repository.artifactKey.Material) == 32
}

func pickupArtifactFilename(fulfillmentKind string) string {
	if strings.TrimSpace(fulfillmentKind) == "sub2_bundle_v1" {
		return pickupSub2File
	}
	return pickupArtifactFile
}

func pickupArtifactFormat(fulfillmentKind string) string {
	if strings.TrimSpace(fulfillmentKind) == "sub2_bundle_v1" {
		return "sub2_bundle_v1"
	}
	return supplyFormatOrderMeta
}
