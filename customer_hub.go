package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrCustomerHub                 = errors.New("customer hub configuration is invalid")
	ErrCustomerHubLivePushDisabled = errors.New("customer hub live push is globally disabled")
	ErrCustomerHubLiveReadDisabled = errors.New("customer hub live read is globally disabled")
	ErrHubNotFound                 = errors.New("customer hub was not found")
	ErrCustomerHubInUse            = errors.New("customer hub is still referenced by business records")
)

type CustomerHubConnection struct {
	PublicID                        string     `json:"hub_id"`
	HubType                         string     `json:"hub_type"`
	Label                           string     `json:"label"`
	BaseURL                         string     `json:"base_url"`
	APIKeyConfigured                bool       `json:"api_key_configured"`
	GroupIDs                        []int      `json:"group_ids"`
	MonitorGroupID                  int        `json:"monitor_group_id,omitempty"`
	MonitorGroupName                string     `json:"monitor_group_name,omitempty"`
	AccountConcurrency              int        `json:"account_concurrency"`
	AccountPriority                 int        `json:"account_priority"`
	AccountLoadFactor               int        `json:"account_load_factor"`
	ImportModels                    []string   `json:"import_models"`
	OpenAIPassthrough               bool       `json:"openai_passthrough"`
	OpenAILongContextBillingEnabled bool       `json:"openai_long_context_billing_enabled"`
	MonitorIntervalSeconds          int        `json:"monitor_interval_seconds"`
	UpdateExisting                  bool       `json:"update_existing"`
	LivePushEnabled                 bool       `json:"live_push_enabled"`
	LivePushAllowed                 bool       `json:"live_push_allowed"`
	LastValidatedAt                 *time.Time `json:"last_validated_at,omitempty"`
	LastValidationStatus            string     `json:"last_validation_status,omitempty"`
	LastValidationNote              string     `json:"last_validation_note,omitempty"`
	UpdatedAt                       time.Time  `json:"updated_at"`
	// write-only fields (never returned)
	APIKey string `json:"api_key,omitempty"`
}

type CustomerHubUpsertInput struct {
	HubType            string `json:"hub_type"`
	Label              string `json:"label"`
	BaseURL            string `json:"base_url"`
	APIKey             string `json:"api_key"`
	GroupIDs           []int  `json:"group_ids"`
	AccountConcurrency int    `json:"account_concurrency"`
	AccountPriority    int    `json:"account_priority"`
	// Nil preserves an existing Hub value. This lets API clients update legacy
	// fields without silently resetting the per-Hub import configuration.
	AccountLoadFactor               *int     `json:"account_load_factor"`
	ImportModels                    []string `json:"import_models"`
	OpenAIPassthrough               *bool    `json:"openai_passthrough"`
	OpenAILongContextBillingEnabled *bool    `json:"openai_long_context_billing_enabled"`
	MonitorIntervalSeconds          *int     `json:"monitor_interval_seconds"`
	// Deprecated: retained so older clients can keep sending the field. The
	// server ignores it and always stores update_existing=false.
	UpdateExisting *bool `json:"update_existing"`
	// LivePushEnabled is a customer-level switch and still requires the global
	// CODEXFLOW_HUB_LIVE_PUSH gate before it can be enabled.
	LivePushEnabled *bool `json:"live_push_enabled"`
}

const (
	defaultCustomerHubAccountLoadFactor      = 10
	maxCustomerHubAccountLoadFactor          = 10000
	defaultCustomerHubMonitorIntervalSeconds = 5
	minCustomerHubMonitorIntervalSeconds     = 5
	maxCustomerHubMonitorIntervalSeconds     = 3600
	maxCustomerHubImportModels               = 64
	maxCustomerHubImportModelLength          = 128
	customerHubUpdateExisting                = false
)

func customerHubLiveAllowed() bool {
	return strings.TrimSpace(os.Getenv("CODEXFLOW_HUB_LIVE_PUSH")) == "1"
}

func (repository *CustomerRepository) ListHubConnections(ctx context.Context, principal CustomerPrincipal) ([]CustomerHubConnection, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return nil, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT public_id, hub_type, label, base_url,
			api_key_cipher IS NOT NULL AND length(api_key_cipher) > 0,
			group_ids_json, COALESCE(monitor_group_id, 0), COALESCE(monitor_group_name, ''),
			account_concurrency, account_priority, account_load_factor, import_models_json,
			openai_passthrough, openai_long_context_billing_enabled, monitor_interval_seconds,
			update_existing, live_push_enabled,
			last_validated_at, last_validation_status, last_validation_note, updated_at
		FROM customer_hub_connections
		WHERE organization_id = $1
		ORDER BY updated_at DESC`, principal.OrganizationID)
	if err != nil {
		return nil, fmt.Errorf("list hub connections: %w", err)
	}
	defer rows.Close()
	out := make([]CustomerHubConnection, 0)
	liveAllowed := customerHubLiveAllowed()
	for rows.Next() {
		var item CustomerHubConnection
		var groupRaw, modelsRaw []byte
		if err := rows.Scan(
			&item.PublicID, &item.HubType, &item.Label, &item.BaseURL,
			&item.APIKeyConfigured,
			&groupRaw, &item.MonitorGroupID, &item.MonitorGroupName,
			&item.AccountConcurrency, &item.AccountPriority, &item.AccountLoadFactor, &modelsRaw,
			&item.OpenAIPassthrough, &item.OpenAILongContextBillingEnabled, &item.MonitorIntervalSeconds,
			&item.UpdateExisting, &item.LivePushEnabled,
			&item.LastValidatedAt, &item.LastValidationStatus, &item.LastValidationNote, &item.UpdatedAt,
		); err != nil {
			return nil, err
		}
		item.UpdateExisting = customerHubUpdateExisting
		_ = json.Unmarshal(groupRaw, &item.GroupIDs)
		if item.GroupIDs == nil {
			item.GroupIDs = []int{}
		}
		item.GroupIDs = stripHubGroupID(item.GroupIDs, item.MonitorGroupID)
		if err := json.Unmarshal(modelsRaw, &item.ImportModels); err != nil {
			item.ImportModels = []string{}
		}
		if item.ImportModels == nil {
			item.ImportModels = []string{}
		}
		if models, err := normalizeCustomerHubImportModels(item.ImportModels); err == nil {
			item.ImportModels = models
		} else {
			// A manually-corrupted row must not be reflected into the customer UI.
			// The adapter path fails closed with an error before importing.
			item.ImportModels = []string{}
		}
		item.AccountLoadFactor = normalizeCustomerHubAccountLoadFactor(item.AccountLoadFactor)
		item.MonitorIntervalSeconds = normalizeCustomerHubMonitorInterval(item.MonitorIntervalSeconds)
		item.LivePushAllowed = liveAllowed
		out = append(out, item)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) UpsertHubConnection(ctx context.Context, principal CustomerPrincipal, input CustomerHubUpsertInput, now time.Time) (CustomerHubConnection, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerHubConnection{}, errors.New("customer repository is not initialized")
	}
	hubType := strings.ToLower(strings.TrimSpace(input.HubType))
	if hubType != "sub2api" && hubType != "cpa" {
		return CustomerHubConnection{}, ErrCustomerHub
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		label = "default"
	}
	if len(label) > 64 {
		return CustomerHubConnection{}, ErrCustomerHub
	}
	baseURL, err := normalizeHubBaseURL(input.BaseURL)
	if err != nil {
		return CustomerHubConnection{}, err
	}
	concurrency := input.AccountConcurrency
	if concurrency == 0 {
		concurrency = 20
	}
	if concurrency < 1 || concurrency > 500 {
		return CustomerHubConnection{}, ErrCustomerHub
	}
	priority := 0
	if hubType == "sub2api" {
		if input.AccountPriority < 0 || input.AccountPriority > 1000 {
			return CustomerHubConnection{}, ErrCustomerHub
		}
		priority = input.AccountPriority
	}
	updateExisting := customerHubUpdateExisting
	groupIDs := input.GroupIDs
	if groupIDs == nil {
		groupIDs = []int{}
	}
	groupJSON, _ := json.Marshal(groupIDs)
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerHubConnection{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "customer-hub-selection:"+principal.OrganizationID); err != nil {
		return CustomerHubConnection{}, fmt.Errorf("lock Hub selection: %w", err)
	}
	var existingID string
	var existingKey []byte
	var existingLivePush bool
	var existingMonitorGroupID int
	existingLoadFactor := defaultCustomerHubAccountLoadFactor
	existingImportModels := []string{}
	var existingImportModelsRaw []byte
	var existingOpenAIPassthrough bool
	var existingOpenAILongContextBilling bool
	existingMonitorInterval := defaultCustomerHubMonitorIntervalSeconds
	err = tx.QueryRow(ctx, `
		SELECT id, api_key_cipher, live_push_enabled, COALESCE(monitor_group_id, 0),
		       account_load_factor, import_models_json, openai_passthrough,
		       openai_long_context_billing_enabled, monitor_interval_seconds
		FROM customer_hub_connections
		WHERE organization_id = $1 AND hub_type = $2 AND label = $3
		FOR UPDATE`,
		principal.OrganizationID, hubType, label).Scan(
		&existingID, &existingKey, &existingLivePush, &existingMonitorGroupID,
		&existingLoadFactor, &existingImportModelsRaw, &existingOpenAIPassthrough,
		&existingOpenAILongContextBilling, &existingMonitorInterval,
	)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return CustomerHubConnection{}, fmt.Errorf("load hub connection: %w", err)
	}
	if existingID != "" {
		if err := json.Unmarshal(existingImportModelsRaw, &existingImportModels); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("decode stored Hub import models: %w", err)
		}
		if existingImportModels, err = normalizeCustomerHubImportModels(existingImportModels); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("validate stored Hub import models: %w", err)
		}
	}
	loadFactor, err := resolveCustomerHubAccountLoadFactor(existingLoadFactor, input.AccountLoadFactor)
	if err != nil {
		return CustomerHubConnection{}, err
	}
	importModels := existingImportModels
	if input.ImportModels != nil {
		importModels, err = normalizeCustomerHubImportModels(input.ImportModels)
		if err != nil {
			return CustomerHubConnection{}, err
		}
	}
	if importModels == nil {
		importModels = []string{}
	}
	importModelsJSON, err := json.Marshal(importModels)
	if err != nil {
		return CustomerHubConnection{}, fmt.Errorf("encode Hub import models: %w", err)
	}
	openAIPassthrough := existingOpenAIPassthrough
	if input.OpenAIPassthrough != nil {
		openAIPassthrough = *input.OpenAIPassthrough
	}
	openAILongContextBilling := existingOpenAILongContextBilling
	if input.OpenAILongContextBillingEnabled != nil {
		openAILongContextBilling = *input.OpenAILongContextBillingEnabled
	}
	monitorInterval, err := resolveCustomerHubMonitorInterval(existingMonitorInterval, input.MonitorIntervalSeconds)
	if err != nil {
		return CustomerHubConnection{}, err
	}
	groupIDs = stripHubGroupID(groupIDs, existingMonitorGroupID)
	groupJSON, _ = json.Marshal(groupIDs)
	livePush, err := resolveCustomerHubLivePush(existingLivePush, input.LivePushEnabled, customerHubLiveAllowed())
	if err != nil {
		return CustomerHubConnection{}, err
	}
	liveNote := "configuration stored; live push disabled by customer"
	if livePush {
		liveNote = "configuration stored; live push enabled"
	}

	apiKeyCipher := existingKey
	apiKeyFP := ""
	if strings.TrimSpace(input.APIKey) != "" {
		sealed, fp, sealErr := sealCustomerSecret(strings.TrimSpace(input.APIKey))
		if sealErr != nil {
			return CustomerHubConnection{}, sealErr
		}
		apiKeyCipher = sealed
		apiKeyFP = fp
	} else if len(existingKey) > 0 {
		apiKeyFP = fingerprintSecretBytes(existingKey)
	}
	if len(apiKeyCipher) == 0 {
		return CustomerHubConnection{}, fmt.Errorf("%w: admin api key is required", ErrCustomerHub)
	}
	selectionChanged := (existingID == "" && livePush) || (existingID != "" && existingLivePush != livePush)

	if existingID == "" {
		id, idErr := newSupplyID()
		if idErr != nil {
			return CustomerHubConnection{}, idErr
		}
		publicID, idErr := newCustomerPublicID()
		if idErr != nil {
			return CustomerHubConnection{}, idErr
		}
		publicID = "hub_" + strings.TrimPrefix(publicID, "cus_")
		if _, err := tx.Exec(ctx, `
			INSERT INTO customer_hub_connections(
				id, organization_id, public_id, hub_type, label, base_url,
				api_key_cipher, api_key_fingerprint,
				group_ids_json, account_concurrency, account_priority, account_load_factor,
				import_models_json, openai_passthrough, openai_long_context_billing_enabled,
				monitor_interval_seconds, update_existing, live_push_enabled,
				last_validation_status, last_validation_note, created_at, updated_at
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11,$12,$13::jsonb,$14,$15,$16,$17,$18,'saved',$19,$20,$20
			)`, id, principal.OrganizationID, publicID, hubType, label, baseURL,
			apiKeyCipher, apiKeyFP, groupJSON, concurrency, priority, loadFactor, importModelsJSON,
			openAIPassthrough, openAILongContextBilling, monitorInterval, updateExisting, livePush, liveNote, now.UTC()); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("insert hub connection: %w", err)
		}
	} else {
		if _, err := tx.Exec(ctx, `
			UPDATE customer_hub_connections SET
				base_url = $2,
				api_key_cipher = $3,
				api_key_fingerprint = $4,
				group_ids_json = $5::jsonb,
				account_concurrency = $6,
				account_priority = $7,
				account_load_factor = $8,
				import_models_json = $9::jsonb,
				openai_passthrough = $10,
				openai_long_context_billing_enabled = $11,
				monitor_interval_seconds = $12,
				update_existing = $13,
				live_push_enabled = $14,
				last_validation_status = 'saved',
				last_validation_note = $15,
				updated_at = $16
			WHERE id = $1`, existingID, baseURL, apiKeyCipher, apiKeyFP, groupJSON, concurrency, priority,
			loadFactor, importModelsJSON, openAIPassthrough, openAILongContextBilling, monitorInterval, updateExisting, livePush, liveNote, now.UTC()); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("update hub connection: %w", err)
		}
	}
	// A configuration change invalidates a prior aggregate capacity sample. The
	// sampler will write a new one for the new endpoint/key/group configuration.
	if existingID != "" {
		if _, err := tx.Exec(ctx, `DELETE FROM customer_hub_status_latest WHERE hub_connection_id=$1::uuid`, existingID); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("clear stale Hub status: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE customer_pickup_push_jobs
			SET last_auth_status=NULL,
			    attempt_count=CASE
			      WHEN state='failed' AND last_auth_status=401 THEN 0
			      ELSE attempt_count
			    END,
			    state=CASE
			      WHEN state='failed' AND last_auth_status=401 THEN 'queued'
			      ELSE state
			    END,
			    next_attempt_at=CASE
			      WHEN state='failed' AND last_auth_status=401 THEN $2
			      ELSE next_attempt_at
			    END,
			    last_error=CASE
			      WHEN state='failed' AND last_auth_status=401 THEN ''
			      ELSE last_error
			    END,
			    completed_at=CASE
			      WHEN state='failed' AND last_auth_status=401 THEN NULL
			      ELSE completed_at
			    END,
			    updated_at=$2
			WHERE hub_id=$1::uuid`, existingID, now.UTC()); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("clear pickup push auth latch: %w", err)
		}
	}
	if selectionChanged {
		if err := syncAutoReplenishHubSelection(ctx, tx, principal.OrganizationID, now); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("sync auto-replenish Hub targets: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerHubConnection{}, err
	}

	items, err := repository.ListHubConnections(ctx, principal)
	if err != nil {
		return CustomerHubConnection{}, err
	}
	for _, item := range items {
		if item.HubType == hubType && item.Label == label {
			return item, nil
		}
	}
	return CustomerHubConnection{}, errors.New("hub connection saved but not readable")
}

func (repository *CustomerRepository) SetHubLivePushEnabled(ctx context.Context, principal CustomerPrincipal, publicID string, enabled bool, now time.Time) (CustomerHubConnection, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerHubConnection{}, errors.New("customer repository is not initialized")
	}
	publicID = strings.TrimSpace(publicID)
	if publicID == "" {
		return CustomerHubConnection{}, ErrHubNotFound
	}
	if enabled && !customerHubLiveAllowed() {
		return CustomerHubConnection{}, ErrCustomerHubLivePushDisabled
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerHubConnection{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "customer-hub-selection:"+principal.OrganizationID); err != nil {
		return CustomerHubConnection{}, fmt.Errorf("lock Hub selection: %w", err)
	}
	var internalID string
	var current bool
	if err := tx.QueryRow(ctx, `
		SELECT id::text, live_push_enabled
		FROM customer_hub_connections
		WHERE organization_id=$1 AND public_id=$2
		FOR UPDATE`, principal.OrganizationID, publicID).Scan(&internalID, &current); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerHubConnection{}, ErrHubNotFound
		}
		return CustomerHubConnection{}, fmt.Errorf("load Hub selection: %w", err)
	}
	if current != enabled {
		if _, err := tx.Exec(ctx, `
			UPDATE customer_hub_connections
			SET live_push_enabled=$3, updated_at=$4
			WHERE id=$1::uuid AND organization_id=$2`, internalID, principal.OrganizationID, enabled, now.UTC()); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("update Hub selection: %w", err)
		}
		if err := syncAutoReplenishHubSelection(ctx, tx, principal.OrganizationID, now); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("sync auto-replenish Hub targets: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerHubConnection{}, err
	}
	items, err := repository.ListHubConnections(ctx, principal)
	if err != nil {
		return CustomerHubConnection{}, err
	}
	for _, item := range items {
		if item.PublicID == publicID {
			return item, nil
		}
	}
	return CustomerHubConnection{}, ErrHubNotFound
}

// DeleteHubConnection removes only an unused connection. Historical delivery,
// replenishment, and propagation records retain the Hub identity needed for
// audit and retry decisions, so those references intentionally block deletion.
func (repository *CustomerRepository) DeleteHubConnection(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return errors.New("customer repository is not initialized")
	}
	publicID = strings.TrimSpace(publicID)
	if publicID == "" {
		return ErrHubNotFound
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "customer-hub-selection:"+principal.OrganizationID); err != nil {
		return fmt.Errorf("lock Hub selection: %w", err)
	}

	var internalID string
	if err := tx.QueryRow(ctx, `
		SELECT id::text
		FROM customer_hub_connections
		WHERE organization_id=$1 AND public_id=$2
		FOR UPDATE`, principal.OrganizationID, publicID).Scan(&internalID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrHubNotFound
		}
		return fmt.Errorf("load Hub for deletion: %w", err)
	}

	var hasRuns, hasRepush, hasWarranties, hasPropagations, hasAdapterOperations bool
	if err := tx.QueryRow(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM customer_auto_replenish_runs run
				WHERE run.hub_connection_id=hub.id AND run.organization_id=hub.organization_id),
			EXISTS (SELECT 1 FROM customer_hub_credential_repush repush
				WHERE repush.hub_id=hub.id AND repush.organization_id=hub.organization_id),
			EXISTS (SELECT 1 FROM customer_delivery_warranties warranty
				WHERE warranty.hub_id=hub.id AND warranty.organization_id=hub.organization_id),
			EXISTS (SELECT 1 FROM supply_account_propagations propagation
				WHERE propagation.hub_id=hub.id AND propagation.organization_id=hub.organization_id),
			EXISTS (SELECT 1 FROM supply_adapter_operations operation
				WHERE operation.hub_id=hub.id)
		FROM customer_hub_connections hub
		WHERE hub.id=$1::uuid AND hub.organization_id=$2`, internalID, principal.OrganizationID).
		Scan(&hasRuns, &hasRepush, &hasWarranties, &hasPropagations, &hasAdapterOperations); err != nil {
		return fmt.Errorf("check Hub references: %w", err)
	}
	if hasRuns || hasRepush || hasWarranties || hasPropagations || hasAdapterOperations {
		return ErrCustomerHubInUse
	}

	// Detach settings before deleting the row. The sync chooses another
	// selected Hub when available, otherwise it leaves an enabled policy blocked.
	if _, err := tx.Exec(ctx, `
		UPDATE customer_hub_connections
		SET live_push_enabled=FALSE, updated_at=$3
		WHERE id=$1::uuid AND organization_id=$2`, internalID, principal.OrganizationID, now.UTC()); err != nil {
		return fmt.Errorf("disable Hub selection before deletion: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET hub_connection_id=NULL
		WHERE organization_id=$1 AND hub_connection_id=$2::uuid`, principal.OrganizationID, internalID); err != nil {
		return fmt.Errorf("detach auto-replenish Hub: %w", err)
	}
	if err := syncAutoReplenishHubSelection(ctx, tx, principal.OrganizationID, now); err != nil {
		return fmt.Errorf("sync auto-replenish Hub targets: %w", err)
	}
	result, err := tx.Exec(ctx, `
		DELETE FROM customer_hub_connections
		WHERE id=$1::uuid AND organization_id=$2`, internalID, principal.OrganizationID)
	if err != nil {
		if isCustomerHubForeignKeyViolation(err) {
			return ErrCustomerHubInUse
		}
		return fmt.Errorf("delete Hub connection: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrHubNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return nil
}

func isCustomerHubForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

func syncAutoReplenishHubSelection(ctx context.Context, tx pgx.Tx, organizationID string, now time.Time) error {
	_, err := tx.Exec(ctx, `
		WITH target AS (
			SELECT COALESCE(
				(
					SELECT current_hub.id
					FROM customer_auto_replenish_settings current_settings
					JOIN customer_hub_connections current_hub
					  ON current_hub.id=current_settings.hub_connection_id
					WHERE current_settings.organization_id=$1
					  AND current_hub.live_push_enabled=TRUE
				),
				(
					SELECT selected.id
					FROM customer_hub_connections selected
					WHERE selected.organization_id=$1
					  AND selected.live_push_enabled=TRUE
					ORDER BY selected.created_at, selected.id
					LIMIT 1
				)
			) AS id
		)
		UPDATE customer_auto_replenish_settings settings
		SET hub_connection_id=target.id,
		    policy_state=CASE
		      WHEN NOT settings.enabled THEN 'disabled'
		      WHEN target.id IS NULL THEN 'blocked_hub'
		      ELSE 'monitoring'
		    END,
		    last_trigger_reason=CASE WHEN target.id IS NULL THEN 'hub_targets_empty' ELSE 'hub_targets_changed' END,
		    last_error=CASE WHEN target.id IS NULL AND settings.enabled THEN '未选择 Hub 推送目标' ELSE '' END,
		    next_evaluation_at=$2,
		    updated_at=$2,
		    version=settings.version+1
		FROM target
		WHERE settings.organization_id=$1`, organizationID, now.UTC())
	return err
}

func resolveCustomerHubLivePush(existing bool, requested *bool, globallyAllowed bool) (bool, error) {
	if requested == nil {
		return existing, nil
	}
	if *requested && !globallyAllowed {
		return false, ErrCustomerHubLivePushDisabled
	}
	return *requested, nil
}

func (repository *CustomerRepository) ValidateHubConnection(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) (CustomerHubConnection, error) {
	items, err := repository.ListHubConnections(ctx, principal)
	if err != nil {
		return CustomerHubConnection{}, err
	}
	var target *CustomerHubConnection
	for i := range items {
		if items[i].PublicID == publicID {
			target = &items[i]
			break
		}
	}
	if target == nil {
		return CustomerHubConnection{}, ErrHubNotFound
	}
	status := "valid_local"
	note := "local schema validation only; no outbound Hub call (live_delivery=false)"
	if target.BaseURL == "" {
		status = "invalid"
		note = "base_url is required"
	} else if !target.APIKeyConfigured {
		status = "invalid"
		note = "admin api key is required"
	}
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET last_validated_at = $2, last_validation_status = $3, last_validation_note = $4, updated_at = $2
		WHERE public_id = $1 AND organization_id = $5`,
		publicID, now.UTC(), status, note, principal.OrganizationID); err != nil {
		return CustomerHubConnection{}, err
	}
	target.LastValidatedAt = &now
	target.LastValidationStatus = status
	target.LastValidationNote = note
	target.UpdatedAt = now.UTC()
	return *target, nil
}

func hubAllowInsecureBaseURL() bool {
	// Lab/canary: allow private/loopback Hub hosts (CPA often has no TLS yet).
	return envTruthy(os.Getenv("CODEXFLOW_HUB_ALLOW_INSECURE")) ||
		envTruthy(os.Getenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST"))
}

func normalizeHubBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ErrCustomerHub
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "", ErrCustomerHub
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", ErrCustomerHub
	}
	if isUnsafeHubHost(parsed.Host) && !hubAllowInsecureBaseURL() {
		return "", ErrCustomerHub
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

func isUnsafeHubHost(hostport string) bool {
	if hubAllowInsecureBaseURL() {
		return false
	}
	host := strings.TrimSpace(hostport)
	if splitHost, _, err := net.SplitHostPort(host); err == nil {
		host = splitHost
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified()
}

func sealCustomerSecret(plaintext string) ([]byte, string, error) {
	key, err := loadEncryptionKey(filepath.Join("runs", "go", ".master-key"))
	if err != nil {
		// fall back to process cwd absolute attempt already handled by loadEncryptionKey env path
		return nil, "", fmt.Errorf("load master key for hub secret: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), []byte("customer-hub-v1"))
	sum := sha256.Sum256([]byte(plaintext))
	return sealed, hex.EncodeToString(sum[:8]), nil
}
func decryptCustomerSecret(ciphertext []byte) (string, error) {
	if len(ciphertext) == 0 {
		return "", nil
	}
	key, err := loadEncryptionKey(filepath.Join("runs", "go", ".master-key"))
	if err != nil {
		return "", fmt.Errorf("load master key for hub secret: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return "", errors.New("hub secret ciphertext is too short")
	}
	plain, err := gcm.Open(nil, ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():], []byte("customer-hub-v1"))
	if err != nil {
		return "", errors.New("decrypt hub secret failed")
	}
	return string(plain), nil
}

func fingerprintSecretBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:8])
}

func normalizeHubAccountPriority(priority int) int {
	if priority < 0 {
		return 0
	}
	if priority > 1000 {
		return 1000
	}
	return priority
}

func normalizeCustomerHubAccountLoadFactor(value int) int {
	if value <= 0 {
		return defaultCustomerHubAccountLoadFactor
	}
	if value > maxCustomerHubAccountLoadFactor {
		return maxCustomerHubAccountLoadFactor
	}
	return value
}

func resolveCustomerHubAccountLoadFactor(existing int, requested *int) (int, error) {
	if requested == nil {
		return normalizeCustomerHubAccountLoadFactor(existing), nil
	}
	if *requested < 1 || *requested > maxCustomerHubAccountLoadFactor {
		return 0, ErrCustomerHub
	}
	return *requested, nil
}

// normalizeCustomerHubMonitorInterval is used both for safe reads of legacy
// rows and by the Hub status worker. The upsert path rejects an explicitly
// invalid interval instead of silently changing an operator's requested value.
func normalizeCustomerHubMonitorInterval(value int) int {
	if value <= 0 {
		return defaultCustomerHubMonitorIntervalSeconds
	}
	if value < minCustomerHubMonitorIntervalSeconds {
		return minCustomerHubMonitorIntervalSeconds
	}
	if value > maxCustomerHubMonitorIntervalSeconds {
		return maxCustomerHubMonitorIntervalSeconds
	}
	return value
}

func resolveCustomerHubMonitorInterval(existing int, requested *int) (int, error) {
	if requested == nil {
		return normalizeCustomerHubMonitorInterval(existing), nil
	}
	if *requested < minCustomerHubMonitorIntervalSeconds || *requested > maxCustomerHubMonitorIntervalSeconds {
		return 0, ErrCustomerHub
	}
	return *requested, nil
}

func normalizeCustomerHubImportModels(models []string) ([]string, error) {
	if len(models) > maxCustomerHubImportModels {
		return nil, ErrCustomerHub
	}
	seen := make(map[string]struct{}, len(models))
	normalized := make([]string, 0, len(models))
	for _, raw := range models {
		model := strings.TrimSpace(raw)
		if model == "" {
			continue
		}
		if len(model) > maxCustomerHubImportModelLength || strings.ContainsAny(model, "\x00\r\n\t") {
			return nil, ErrCustomerHub
		}
		key := strings.ToLower(model)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, model)
	}
	if len(normalized) > maxCustomerHubImportModels {
		return nil, ErrCustomerHub
	}
	return normalized, nil
}

// BuildSub2ImportPayload returns the default Sub2 import shape. New callers
// should use BuildSub2ImportPayloadWithHubSettings so the persisted Hub import
// settings are passed through to the target account.
func BuildSub2ImportPayload(contentJSON string, name string, groupIDs []int, concurrency, priority int, updateExisting bool, proxyIDs ...*int64) map[string]any {
	return BuildSub2ImportPayloadWithHubSettings(
		contentJSON, name, groupIDs, concurrency, priority, updateExisting,
		defaultCustomerHubAccountLoadFactor, nil, false, false, proxyIDs...,
	)
}

// BuildSub2ImportPayloadWithHubSettings documents the Sub2 admin import
// shape. Priority is independent of concurrency (lower is scheduled first).
// Official Sub2 import does not bind schedulable; enable via POST /schedulable.
//
// The current Sub2 Codex-session import contract accepts load_factor at the
// top level, model_mapping inside credential_extras, and openai_passthrough
// plus openai_long_context_billing_enabled inside extra. Sending these
// documented fields makes the customer-facing Hub controls affect each
// imported account rather than only living in our database.
func BuildSub2ImportPayloadWithHubSettings(contentJSON string, name string, groupIDs []int, concurrency, priority int, updateExisting bool, loadFactor int, importModels []string, openAIPassthrough bool, openAILongContextBilling bool, proxyIDs ...*int64) map[string]any {
	if concurrency < 1 {
		concurrency = 20
	}
	priority = normalizeHubAccountPriority(priority)
	loadFactor = normalizeCustomerHubAccountLoadFactor(loadFactor)
	if groupIDs == nil {
		groupIDs = []int{}
	}
	_ = updateExisting
	modelMapping := make(map[string]string)
	if normalized, err := normalizeCustomerHubImportModels(importModels); err == nil {
		for _, model := range normalized {
			modelMapping[model] = model
		}
	}
	payload := map[string]any{
		"content":     contentJSON,
		"name":        name,
		"group_ids":   groupIDs,
		"concurrency": concurrency,
		"priority":    priority,
		"load_factor": loadFactor,
		"credential_extras": map[string]any{
			"model_mapping": modelMapping,
		},
		"extra": map[string]any{
			"openai_passthrough":                  openAIPassthrough,
			"openai_long_context_billing_enabled": openAILongContextBilling,
		},
		// Forced false: Sub2 matches existing Hub rows by email when this is
		// true, so a later seat with the same email and a different workspace
		// would overwrite the old account (name, credentials, leftover quota).
		"update_existing":            false,
		"confirm_mixed_channel_risk": true,
	}
	if len(proxyIDs) > 0 && proxyIDs[0] != nil && *proxyIDs[0] > 0 {
		payload["proxy_id"] = *proxyIDs[0]
	}
	return payload
}
