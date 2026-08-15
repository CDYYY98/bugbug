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
	PublicID                string     `json:"hub_id"`
	HubType                 string     `json:"hub_type"`
	Label                   string     `json:"label"`
	BaseURL                 string     `json:"base_url"`
	APIKeyConfigured        bool       `json:"api_key_configured"`
	AdminEmail              string     `json:"admin_email,omitempty"`
	AdminPasswordConfigured bool       `json:"admin_password_configured"`
	GroupIDs                []int      `json:"group_ids"`
	MonitorGroupID          int        `json:"monitor_group_id,omitempty"`
	MonitorGroupName        string     `json:"monitor_group_name,omitempty"`
	AccountConcurrency      int        `json:"account_concurrency"`
	AccountPriority         int        `json:"account_priority"`
	UpdateExisting          bool       `json:"update_existing"`
	LivePushEnabled         bool       `json:"live_push_enabled"`
	LivePushAllowed         bool       `json:"live_push_allowed"`
	LastValidatedAt         *time.Time `json:"last_validated_at,omitempty"`
	LastValidationStatus    string     `json:"last_validation_status,omitempty"`
	LastValidationNote      string     `json:"last_validation_note,omitempty"`
	UpdatedAt               time.Time  `json:"updated_at"`
	// write-only fields (never returned)
	APIKey        string `json:"api_key,omitempty"`
	AdminPassword string `json:"admin_password,omitempty"`
}

type CustomerHubUpsertInput struct {
	HubType            string `json:"hub_type"`
	Label              string `json:"label"`
	BaseURL            string `json:"base_url"`
	APIKey             string `json:"api_key"`
	AdminEmail         string `json:"admin_email"`
	AdminPassword      string `json:"admin_password"`
	GroupIDs           []int  `json:"group_ids"`
	AccountConcurrency int    `json:"account_concurrency"`
	AccountPriority    int    `json:"account_priority"`
	UpdateExisting     *bool  `json:"update_existing"`
	// LivePushEnabled is a customer-level switch and still requires the global
	// CODEXFLOW_HUB_LIVE_PUSH gate before it can be enabled.
	LivePushEnabled *bool `json:"live_push_enabled"`
}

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
			admin_email,
			admin_password_cipher IS NOT NULL AND length(admin_password_cipher) > 0,
			group_ids_json, COALESCE(monitor_group_id, 0), COALESCE(monitor_group_name, ''),
			account_concurrency, account_priority, update_existing, live_push_enabled,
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
		var groupRaw []byte
		if err := rows.Scan(
			&item.PublicID, &item.HubType, &item.Label, &item.BaseURL,
			&item.APIKeyConfigured, &item.AdminEmail, &item.AdminPasswordConfigured,
			&groupRaw, &item.MonitorGroupID, &item.MonitorGroupName, &item.AccountConcurrency, &item.AccountPriority, &item.UpdateExisting, &item.LivePushEnabled,
			&item.LastValidatedAt, &item.LastValidationStatus, &item.LastValidationNote, &item.UpdatedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(groupRaw, &item.GroupIDs)
		if item.GroupIDs == nil {
			item.GroupIDs = []int{}
		}
		item.GroupIDs = stripHubGroupID(item.GroupIDs, item.MonitorGroupID)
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
	updateExisting := true
	if input.UpdateExisting != nil {
		updateExisting = *input.UpdateExisting
	}
	groupIDs := input.GroupIDs
	if groupIDs == nil {
		groupIDs = []int{}
	}
	groupJSON, _ := json.Marshal(groupIDs)
	adminEmail := strings.TrimSpace(strings.ToLower(input.AdminEmail))

	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerHubConnection{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "customer-hub-selection:"+principal.OrganizationID); err != nil {
		return CustomerHubConnection{}, fmt.Errorf("lock Hub selection: %w", err)
	}

	var existingID string
	var existingKey, existingPass []byte
	var existingLivePush bool
	var existingMonitorGroupID int
	err = tx.QueryRow(ctx, `
		SELECT id, api_key_cipher, admin_password_cipher, live_push_enabled, COALESCE(monitor_group_id, 0)
		FROM customer_hub_connections
		WHERE organization_id = $1 AND hub_type = $2 AND label = $3
		FOR UPDATE`,
		principal.OrganizationID, hubType, label).Scan(&existingID, &existingKey, &existingPass, &existingLivePush, &existingMonitorGroupID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return CustomerHubConnection{}, fmt.Errorf("load hub connection: %w", err)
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
	passCipher := existingPass
	if strings.TrimSpace(input.AdminPassword) != "" {
		sealed, _, sealErr := sealCustomerSecret(strings.TrimSpace(input.AdminPassword))
		if sealErr != nil {
			return CustomerHubConnection{}, sealErr
		}
		passCipher = sealed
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
				api_key_cipher, api_key_fingerprint, admin_email, admin_password_cipher,
				group_ids_json, account_concurrency, account_priority, update_existing, live_push_enabled,
				last_validation_status, last_validation_note, created_at, updated_at
			) VALUES (
				$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb,$12,$13,$14,$15,'saved',$16,$17,$17
			)`, id, principal.OrganizationID, publicID, hubType, label, baseURL,
			apiKeyCipher, apiKeyFP, adminEmail, passCipher, groupJSON, concurrency, priority, updateExisting, livePush, liveNote, now.UTC()); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("insert hub connection: %w", err)
		}
	} else {
		if _, err := tx.Exec(ctx, `
			UPDATE customer_hub_connections SET
				base_url = $2,
				api_key_cipher = $3,
				api_key_fingerprint = $4,
				admin_email = $5,
				admin_password_cipher = $6,
				group_ids_json = $7::jsonb,
				account_concurrency = $8,
				account_priority = $9,
				update_existing = $10,
				live_push_enabled = $11,
				last_validation_status = 'saved',
				last_validation_note = $12,
				updated_at = $13
			WHERE id = $1`, existingID, baseURL, apiKeyCipher, apiKeyFP, adminEmail, passCipher, groupJSON, concurrency, priority, updateExisting, livePush, liveNote, now.UTC()); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("update hub connection: %w", err)
		}
	}
	// A configuration change invalidates a prior aggregate capacity sample. The
	// sampler will write a new one for the new endpoint/key/group configuration.
	if existingID != "" {
		if _, err := tx.Exec(ctx, `DELETE FROM customer_hub_status_latest WHERE hub_connection_id=$1::uuid`, existingID); err != nil {
			return CustomerHubConnection{}, fmt.Errorf("clear stale Hub status: %w", err)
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
	} else if !target.APIKeyConfigured && !(target.HubType == "sub2api" && target.AdminEmail != "" && target.AdminPasswordConfigured) {
		status = "invalid"
		note = "api_key or admin email/password is required"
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
	// Lab/canary: allow http:// and private Hub hosts (CPA often has no TLS yet).
	return strings.TrimSpace(os.Getenv("CODEXFLOW_HUB_ALLOW_INSECURE")) == "1" ||
		strings.TrimSpace(os.Getenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST")) == "1"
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
	switch scheme {
	case "https":
		// ok
	case "http":
		if !hubAllowInsecureBaseURL() {
			return "", ErrCustomerHub
		}
	default:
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
	if strings.TrimSpace(os.Getenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST")) == "1" {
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

// BuildSub2ImportPayload documents the Sub2 admin import shape.
// priority is independent of concurrency (lower number is scheduled first).
// schedulable is always true on import/create/re-add; it is not a Hub settings field.
func BuildSub2ImportPayload(contentJSON string, name string, groupIDs []int, concurrency, priority int, updateExisting bool) map[string]any {
	if concurrency < 1 {
		concurrency = 20
	}
	priority = normalizeHubAccountPriority(priority)
	if groupIDs == nil {
		groupIDs = []int{}
	}
	return map[string]any{
		"content":                    contentJSON,
		"name":                       name,
		"group_ids":                  groupIDs,
		"concurrency":                concurrency,
		"priority":                   priority,
		"schedulable":                true,
		"update_existing":            updateExisting,
		"confirm_mixed_channel_risk": true,
	}
}
