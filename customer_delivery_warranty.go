package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	deliveryWarrantyPollInterval = time.Minute
	deliveryWarrantyLease        = 45 * time.Second
	deliveryWarrantyBatchLimit   = 500
	deliveryWarrantyMaxRepairs   = 3
)

type deliveryWarrantyRecord struct {
	ID                           string
	DeliveryItemID               string
	HubID                        string
	OrganizationID               string
	HubAccountID                 string
	Email                        string
	WorkspaceID                  string
	WarrantyExpiresAt            time.Time
	State                        string
	RepairCount                  int
	CurrentCredentialFingerprint string
	PublicOrderID                string
	Ordinal                      int
	IdentityID                   string
}

type deliveryWarrantyHubBatch struct {
	Config CustomerHubAdapterConfig
	Items  []deliveryWarrantyRecord
}

type credentialRepairResult struct {
	IdentityID        string
	SourceFingerprint string
	TargetFingerprint string
	TargetRevisionID  string
	Account           json.RawMessage
	ExpiresAt         *time.Time
}

func deliveryWarrantyCredentialNeedsRefresh(hubFingerprint, activeFingerprint string) bool {
	hubFingerprint = strings.ToLower(strings.TrimSpace(hubFingerprint))
	activeFingerprint = strings.ToLower(strings.TrimSpace(activeFingerprint))
	return validWarrantyFingerprint(hubFingerprint) && hubFingerprint == activeFingerprint
}

func (repository *CustomerRepository) syncDeliveryWarranties(ctx context.Context, now time.Time) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT item.id, operation.hub_id, pickup.organization_id,
		       hub.hub_type, COALESCE(operation.hub_sub2_account_id, 0),
		       COALESCE(operation.external_reference, ''),
		       identity.canonical_email_normalized, identity.workspace_external_id,
		       unit.expires_at,
		       COALESCE((
		           SELECT revision.fingerprint
		           FROM supply_credential_revisions revision
		           WHERE revision.identity_id = identity.id
		             AND revision.kind = 'session'
		             AND revision.revoked_at IS NULL
		           ORDER BY revision.observed_at DESC, revision.created_at DESC
		           LIMIT 1
		       ), '')
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id = item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = unit.identity_id
		JOIN supply_adapter_operations operation
		  ON operation.delivery_item_id = item.id
		 AND operation.operation = 'import'
		 AND operation.state = 'succeeded'
		JOIN customer_hub_connections hub
		  ON hub.id = operation.hub_id
		 AND hub.organization_id = pickup.organization_id
		WHERE item.state = 'delivered'
		  AND unit.status = 'delivered'
		  AND unit.expires_at > $1
		  AND hub.hub_type IN ('sub2api', 'cpa')
		  AND hub.live_push_enabled = TRUE
		  AND identity.canonical_email_normalized IS NOT NULL
		  AND identity.workspace_external_id IS NOT NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM customer_delivery_warranties warranty
		      WHERE warranty.hub_id = operation.hub_id
		        AND warranty.delivery_item_id = item.id
		  )
		ORDER BY item.created_at, item.id
		LIMIT $2`, now.UTC(), deliveryWarrantyBatchLimit)
	if err != nil {
		return 0, fmt.Errorf("load missing delivery warranties: %w", err)
	}
	type candidate struct {
		DeliveryItemID, HubID, OrganizationID string
		HubType, ExternalReference            string
		Sub2AccountID                         int64
		HubAccountID                          string
		Email, WorkspaceID, Fingerprint       string
		ExpiresAt                             time.Time
	}
	candidates := make([]candidate, 0)
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.DeliveryItemID, &item.HubID, &item.OrganizationID,
			&item.HubType, &item.Sub2AccountID, &item.ExternalReference,
			&item.Email, &item.WorkspaceID, &item.ExpiresAt, &item.Fingerprint); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan delivery warranty candidate: %w", err)
		}
		item.HubAccountID = deliveryWarrantyHubAccountReference(
			item.HubType, item.Sub2AccountID, item.ExternalReference,
		)
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	inserted := 0
	for _, item := range candidates {
		if !validWarrantyFingerprint(item.Fingerprint) {
			item.Fingerprint = ""
		}
		id, err := newSupplyID()
		if err != nil {
			return inserted, err
		}
		command, err := repository.database.pool.Exec(ctx, `
			INSERT INTO customer_delivery_warranties(
				id, delivery_item_id, hub_id, organization_id, hub_account_id,
				email_normalized, workspace_external_id, warranty_expires_at,
				state, current_credential_fingerprint, next_check_at,
				created_at, updated_at)
			VALUES ($1,$2,$3,$4,NULLIF($5,''),$6,$7,$8,'healthy',NULLIF($9,''),$10,$10,$10)
			ON CONFLICT (hub_id, delivery_item_id) DO NOTHING`,
			id, item.DeliveryItemID, item.HubID, item.OrganizationID, item.HubAccountID,
			item.Email, item.WorkspaceID, item.ExpiresAt.UTC(), item.Fingerprint, now.UTC())
		if err != nil {
			return inserted, fmt.Errorf("insert delivery warranty: %w", err)
		}
		inserted += int(command.RowsAffected())
	}
	return inserted, nil
}

func deliveryWarrantyHubAccountReference(hubType string, sub2AccountID int64, externalReference string) string {
	switch strings.ToLower(strings.TrimSpace(hubType)) {
	case "sub2api":
		if sub2AccountID > 0 {
			return strconv.FormatInt(sub2AccountID, 10)
		}
	case "cpa":
		return strings.TrimSpace(externalReference)
	}
	return ""
}

func (repository *CustomerRepository) loadDueDeliveryWarrantyBatches(ctx context.Context, now time.Time, limit int) ([]deliveryWarrantyHubBatch, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > deliveryWarrantyBatchLimit {
		limit = deliveryWarrantyBatchLimit
	}
	// Expiry + optional CPA TTL delete runs in expireAndDeleteCPAAuthFiles
	// (ProcessDeliveryWarrantyRound) before this loader.
	rows, err := repository.database.pool.Query(ctx, `
		SELECT warranty.id, warranty.delivery_item_id, warranty.hub_id,
		       warranty.organization_id, COALESCE(warranty.hub_account_id, ''),
		       warranty.email_normalized, warranty.workspace_external_id,
		       warranty.warranty_expires_at, warranty.state, warranty.repair_count,
		       COALESCE(warranty.current_credential_fingerprint, ''),
		       pickup.public_id, item.ordinal, identity.id,
		       hub.public_id, hub.hub_type, hub.base_url, hub.api_key_cipher,
		       hub.group_ids_json, COALESCE(hub.monitor_group_id, 0), COALESCE(hub.monitor_group_name, ''),
		       hub.account_concurrency, hub.account_priority
		FROM customer_delivery_warranties warranty
		JOIN customer_hub_connections hub ON hub.id = warranty.hub_id
		JOIN supply_delivery_items item ON item.id = warranty.delivery_item_id
		JOIN supply_delivery_batches batch ON batch.id = item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE warranty.next_check_at <= $1
		  AND warranty.warranty_expires_at > $1
		  AND warranty.state NOT IN ('manual_review', 'expired')
		  AND (warranty.lease_until IS NULL OR warranty.lease_until <= $1)
		  AND hub.hub_type = 'sub2api'
		  AND hub.live_push_enabled = TRUE
		  AND NOT EXISTS (
			SELECT 1 FROM chatgpt_workspace_kill killed
			WHERE killed.workspace_id = lower(warranty.workspace_external_id)
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM hub_workspace_kill killed
			WHERE killed.hub_connection_id = warranty.hub_id
			  AND killed.workspace_id = lower(warranty.workspace_external_id)
			  AND killed.state = 'killed'
		  )
		ORDER BY warranty.next_check_at, warranty.hub_id, warranty.id
		LIMIT $2`, now.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("load due delivery warranties: %w", err)
	}
	defer rows.Close()
	groups := make([]deliveryWarrantyHubBatch, 0)
	indexByHub := make(map[string]int)
	for rows.Next() {
		var item deliveryWarrantyRecord
		var hubPublicID, hubType, baseURL string
		var apiKeyCipher, groupRaw []byte
		var concurrency, priority int
		var monitorGroupID int
		var monitorGroupName string
		if err := rows.Scan(
			&item.ID, &item.DeliveryItemID, &item.HubID, &item.OrganizationID, &item.HubAccountID,
			&item.Email, &item.WorkspaceID, &item.WarrantyExpiresAt, &item.State, &item.RepairCount,
			&item.CurrentCredentialFingerprint, &item.PublicOrderID, &item.Ordinal, &item.IdentityID,
			&hubPublicID, &hubType, &baseURL, &apiKeyCipher, &groupRaw, &monitorGroupID, &monitorGroupName, &concurrency, &priority,
		); err != nil {
			return nil, fmt.Errorf("scan due delivery warranty: %w", err)
		}
		groupIndex, ok := indexByHub[item.HubID]
		if !ok {
			apiKey, err := decryptCustomerSecret(apiKeyCipher)
			if err != nil {
				return nil, fmt.Errorf("decrypt warranty hub key %s: %w", hubPublicID, err)
			}
			config := CustomerHubAdapterConfig{
				InternalID: item.HubID, HubID: hubPublicID, HubType: hubType,
				BaseURL: baseURL, APIKey: apiKey, AccountConcurrency: concurrency,
				MonitorGroupID: monitorGroupID, MonitorGroupName: monitorGroupName,
				AccountPriority: priority, UpdateExisting: true, LivePushEnabled: true,
			}
			if err := json.Unmarshal(groupRaw, &config.GroupIDs); err != nil {
				config.GroupIDs = []int{}
			}
			config.GroupIDs = stripHubGroupID(config.GroupIDs, config.MonitorGroupID)
			repository.bindHubMonitorGroupPersist(&config)
			groups = append(groups, deliveryWarrantyHubBatch{Config: config})
			groupIndex = len(groups) - 1
			indexByHub[item.HubID] = groupIndex
		}
		groups[groupIndex].Items = append(groups[groupIndex].Items, item)
	}
	return groups, rows.Err()
}

func (repository *CustomerRepository) claimDeliveryWarrantyRepair(ctx context.Context, warrantyID string, now time.Time) (string, error) {
	leaseToken, err := newSupplyID()
	if err != nil {
		return "", err
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_delivery_warranties
		SET state='refreshing', lease_until=$2, lease_token=$4::uuid,
		    last_error='', updated_at=$1, version=version+1
		WHERE id=$3
		  AND warranty_expires_at > $1
		  AND state NOT IN ('manual_review','expired')
		  AND (lease_until IS NULL OR lease_until <= $1)`,
		now.UTC(), now.UTC().Add(deliveryWarrantyLease), warrantyID, leaseToken)
	if err != nil {
		return "", fmt.Errorf("claim delivery warranty repair: %w", err)
	}
	if command.RowsAffected() != 1 {
		return "", nil
	}
	return leaseToken, nil
}

func (repository *CustomerRepository) markDeliveryWarranty(ctx context.Context, warrantyID, state, hubAccountID, message string, httpStatus int, next time.Time, now time.Time, resetUnauthorized bool) error {
	return repository.markDeliveryWarrantyWithLease(ctx, warrantyID, state, hubAccountID, message, httpStatus, next, now, resetUnauthorized, "")
}

func (repository *CustomerRepository) markDeliveryWarrantyWithLease(ctx context.Context, warrantyID, state, hubAccountID, message string, httpStatus int, next time.Time, now time.Time, resetUnauthorized bool, leaseToken string) error {
	message = safeWarrantyError(message)
	if next.IsZero() {
		next = now.Add(deliveryWarrantyPollInterval)
	}
	unauthorizedSQL := "consecutive_unauthorized"
	if resetUnauthorized {
		unauthorizedSQL = "0"
	}
	query := fmt.Sprintf(`
		UPDATE customer_delivery_warranties
		SET state=$2,
		    hub_account_id=COALESCE(NULLIF($3,''), hub_account_id),
		    last_error=$4,
		    last_http_status=NULLIF($5,0),
		    last_checked_at=$6,
		    next_check_at=$7,
		    lease_until=NULL,
		    lease_token=NULL,
		    consecutive_unauthorized=%s,
		    updated_at=$6,
		    version=version+1
		WHERE id=$1
		  AND (
		      (NULLIF($8,'') IS NULL AND (lease_token IS NULL OR lease_until <= $6))
		      OR lease_token=NULLIF($8,'')::uuid
		  )`, unauthorizedSQL)
	tag, err := repository.database.pool.Exec(ctx, query, warrantyID, state, hubAccountID, message, httpStatus, now.UTC(), next.UTC(), strings.TrimSpace(leaseToken))
	if err == nil && leaseToken != "" && tag.RowsAffected() != 1 {
		return fmt.Errorf("delivery warranty %s lease was superseded", warrantyID)
	}
	return err
}

func (repository *CustomerRepository) incrementDeliveryWarrantyUnauthorized(ctx context.Context, warrantyID, hubAccountID, message string, httpStatus int, now time.Time) error {
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin unauthorized warranty event: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var deliveryItemID, hubID, sourceFingerprint string
	err = tx.QueryRow(ctx, `
		UPDATE customer_delivery_warranties
		SET state='suspected_401',
		    hub_account_id=COALESCE(NULLIF($2,''), hub_account_id),
		    consecutive_unauthorized=consecutive_unauthorized+1,
		    last_error=$3,
		    last_http_status=NULLIF($4,0),
		    last_checked_at=$5,
		    next_check_at=$5,
		    updated_at=$5,
		    version=version+1
		WHERE id=$1
		RETURNING delivery_item_id::text, hub_id::text,
		          COALESCE(current_credential_fingerprint, '')`,
		warrantyID, hubAccountID, safeWarrantyError(message), httpStatus, now.UTC()).Scan(
		&deliveryItemID, &hubID, &sourceFingerprint,
	)
	if err != nil {
		return err
	}
	if err := upsertCredentialRecoveryForDeliveryItemTx(
		ctx, tx, deliveryItemID, sourceFingerprint, now,
	); err != nil && !errors.Is(err, ErrCustomerRecoverySuperseded) {
		return err
	}
	if err := recordOrderAftercareEvent(
		ctx, tx, deliveryItemID, hubID, "401_detected", "warranty:"+warrantyID, now,
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) refreshDeliveryWarrantyCredential(ctx context.Context, warranty deliveryWarrantyRecord, refresher *CodexRefreshClient, now time.Time) (result credentialRepairResult, err error) {
	identityID := strings.TrimSpace(warranty.IdentityID)
	if identityID == "" {
		if repository == nil || repository.database == nil || repository.database.pool == nil {
			return result, errors.New("delivery warranty credential stores are not initialized")
		}
		if err := repository.database.pool.QueryRow(ctx, `
			SELECT identity.id::text
			FROM supply_identities identity
			JOIN supply_units unit ON unit.identity_id = identity.id
			JOIN supply_delivery_items item ON item.supply_unit_id = unit.id
			WHERE item.id = $1
			LIMIT 1`, warranty.DeliveryItemID).Scan(&identityID); err != nil {
			return result, fmt.Errorf("load warranty credential revision: %w", err)
		}
	}
	if validWarrantyFingerprint(warranty.CurrentCredentialFingerprint) {
		var activeFingerprint string
		if err := repository.database.pool.QueryRow(ctx, `
			SELECT revision.fingerprint
			FROM supply_credential_revisions revision
			WHERE revision.identity_id=$1::uuid
			  AND revision.kind='session'
			  AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC, revision.created_at DESC
			LIMIT 1`, identityID).Scan(&activeFingerprint); err == nil {
			if !deliveryWarrantyCredentialNeedsRefresh(warranty.CurrentCredentialFingerprint, activeFingerprint) {
				secrets, loadErr := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{sub2PersonSecretRef(warranty.WorkspaceID, warranty.Email)})
				if loadErr == nil && len(secrets) == 1 {
					account, parsedFingerprint, expiresAt, parseErr := parseManualSub2Credential(secrets[0].Account, warranty.Email, warranty.WorkspaceID)
					if parseErr == nil && strings.EqualFold(parsedFingerprint, activeFingerprint) {
						result.IdentityID = identityID
						result.SourceFingerprint = strings.ToLower(strings.TrimSpace(warranty.CurrentCredentialFingerprint))
						if !validWarrantyFingerprint(result.SourceFingerprint) {
							result.SourceFingerprint = activeFingerprint
						}
						result.TargetFingerprint = activeFingerprint
						result.Account = account
						result.ExpiresAt = expiresAt
						return result, nil
					}
				}
			}
		}
	}
	result, err = repository.refreshIdentitySessionCredential(ctx, identityID, warranty.Email, warranty.WorkspaceID, refresher, now, warranty.CurrentCredentialFingerprint, warranty.DeliveryItemID)
	if err != nil {
		return result, err
	}
	return result, nil
}

func (repository *CustomerRepository) refreshIdentitySessionCredential(ctx context.Context, identityID, expectedEmail, expectedWorkspace string, refresher *CodexRefreshClient, now time.Time, knownFingerprint, deliveryItemID string) (result credentialRepairResult, err error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || repository.store == nil {
		return result, errors.New("delivery warranty credential stores are not initialized")
	}
	identityID = strings.TrimSpace(identityID)
	expectedEmail = normalizedEmail(expectedEmail)
	expectedWorkspace = strings.TrimSpace(expectedWorkspace)
	if identityID == "" || expectedEmail == "" || expectedWorkspace == "" {
		return result, errors.New("identity refresh target is incomplete")
	}
	if refresher == nil {
		refresher = NewCodexRefreshClient(nil)
	}
	connection, err := repository.database.pool.Acquire(ctx)
	if err != nil {
		return result, fmt.Errorf("acquire workspace repair connection: %w", err)
	}
	unlocked := false
	defer func() {
		if !unlocked {
			_ = connection.Conn().Close(context.Background())
		}
		connection.Release()
	}()
	mutationKey := supplyAccountMutationLockKey(expectedWorkspace, expectedEmail)
	if _, err := connection.Exec(ctx, `SELECT set_config('lock_timeout', '8s', false)`); err != nil {
		return result, fmt.Errorf("set warranty lock timeout: %w", err)
	}
	if _, err := connection.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, mutationKey); err != nil {
		return result, fmt.Errorf("lock warranty workspace: %w", err)
	}
	if _, err := connection.Exec(ctx, `SELECT set_config('lock_timeout', '0', false)`); err != nil {
		return result, fmt.Errorf("clear warranty lock timeout: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, unlockErr := connection.Exec(unlockCtx, `SELECT pg_advisory_unlock_all()`); unlockErr == nil {
			unlocked = true
		}
	}()

	var email, workspaceID, secretRef, activeFingerprint string
	err = connection.QueryRow(ctx, `
		SELECT identity.id::text, identity.canonical_email_normalized,
		       identity.workspace_external_id, revision.secret_ref, revision.fingerprint
		FROM supply_identities identity
		JOIN LATERAL (
			SELECT credential.secret_ref, credential.fingerprint
			FROM supply_credential_revisions credential
			WHERE credential.identity_id = identity.id
			  AND credential.kind = 'session'
			  AND credential.revoked_at IS NULL
			ORDER BY credential.observed_at DESC, credential.created_at DESC
			LIMIT 1
		) revision ON TRUE
		WHERE identity.id = $1::uuid`, identityID).Scan(&result.IdentityID, &email, &workspaceID, &secretRef, &activeFingerprint)
	if err != nil {
		return result, fmt.Errorf("load warranty credential revision: %w", err)
	}
	result.SourceFingerprint = activeFingerprint
	if normalizedEmail(email) != expectedEmail || workspaceID != expectedWorkspace {
		return result, errors.New("stored identity does not match warranty email and workspace")
	}
	knownFingerprint = strings.ToLower(strings.TrimSpace(knownFingerprint))
	if validWarrantyFingerprint(knownFingerprint) && !strings.EqualFold(knownFingerprint, activeFingerprint) {
		secrets, loadErr := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{secretRef})
		if loadErr == nil && len(secrets) == 1 {
			account, parsedFingerprint, expiresAt, parseErr := parseManualSub2Credential(secrets[0].Account, expectedEmail, expectedWorkspace)
			if parseErr == nil && strings.EqualFold(parsedFingerprint, activeFingerprint) {
				result.SourceFingerprint = knownFingerprint
				result.TargetFingerprint = activeFingerprint
				result.Account = account
				result.ExpiresAt = expiresAt
				return result, nil
			}
		}
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{secretRef})
	if err != nil || len(secrets) != 1 {
		if err == nil {
			err = errors.New("warranty credential was not found")
		}
		return result, err
	}
	oldAccount := append(json.RawMessage(nil), secrets[0].Account...)
	refreshToken, err := sub2AccountCredentialString(oldAccount, "refresh_token")
	if err != nil {
		return result, err
	}
	if strings.TrimSpace(refreshToken) == "" {
		return result, errors.New("account has no refresh_token")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	tokens, err := refresher.Refresh(ctx, refreshToken)
	if err != nil {
		return result, err
	}
	// Refresh_token is consumed. Parent timeouts must not cancel the commit
	// or the store becomes invalid_grant on the next attempt.
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultCodexRefreshTimeout)
	defer cancel()
	if strings.TrimSpace(tokens.IDToken) == "" {
		if previousIDToken, readErr := sub2AccountCredentialString(oldAccount, "id_token"); readErr == nil {
			tokens.IDToken = previousIDToken
		}
	}
	newAccount, expiresAt, err := replaceSub2AccountTokens(oldAccount, expectedEmail, expectedWorkspace, tokens, now)
	if err != nil {
		return result, err
	}
	result.TargetFingerprint = supplyCredentialFingerprint(tokens.AccessToken, tokens.RefreshToken, tokens.IDToken)
	result.Account = newAccount
	result.ExpiresAt = expiresAt

	tx, err := connection.Begin(commitCtx)
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var currentFingerprint string
	if err := tx.QueryRow(commitCtx, `
		SELECT fingerprint FROM supply_credential_revisions
		WHERE identity_id=$1 AND kind='session' AND revoked_at IS NULL
		ORDER BY observed_at DESC, created_at DESC LIMIT 1
		FOR UPDATE`, result.IdentityID).Scan(&currentFingerprint); err != nil {
		return result, err
	}
	if currentFingerprint != activeFingerprint {
		return result, errors.New("credential changed while repair was running")
	}
	if itemID := strings.TrimSpace(deliveryItemID); itemID != "" {
		if err := upsertCredentialRecoveryForDeliveryItemTx(commitCtx, tx, itemID, activeFingerprint, now); err != nil && !errors.Is(err, ErrCustomerRecoverySuperseded) {
			return result, err
		}
	}
	nextSecretRef := sub2PersonSecretRef(expectedWorkspace, expectedEmail)
	if err := repository.store.UpsertAuthorizedSub2Account(commitCtx, expectedWorkspace, expectedEmail, newAccount, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return result, fmt.Errorf("store repaired credential: %w", err)
	}
	rollbackRedis := true
	defer func() {
		if rollbackRedis {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = repository.store.UpsertAuthorizedSub2Account(rollbackCtx, expectedWorkspace, expectedEmail, oldAccount, time.Now().UTC().Format(time.RFC3339Nano))
		}
	}()
	if _, err := tx.Exec(commitCtx, `
		UPDATE supply_credential_revisions
		SET revoked_at=$2
		WHERE identity_id=$1 AND kind='session' AND revoked_at IS NULL`, result.IdentityID, now.UTC()); err != nil {
		return result, err
	}
	revisionID, err := newSupplyID()
	if err != nil {
		return result, err
	}
	if err := tx.QueryRow(commitCtx, `
		INSERT INTO supply_credential_revisions(
			id, identity_id, kind, secret_ref, fingerprint, expires_at,
			observed_at, revoked_at, created_at)
		VALUES ($1,$2,'session',$3,$4,$5,$6,NULL,$6)
		ON CONFLICT (identity_id, kind, fingerprint) DO UPDATE
		SET secret_ref=EXCLUDED.secret_ref, expires_at=EXCLUDED.expires_at,
		    observed_at=EXCLUDED.observed_at, revoked_at=NULL
		RETURNING id::text`,
		revisionID, result.IdentityID, nextSecretRef, result.TargetFingerprint, result.ExpiresAt, now.UTC()).Scan(&result.TargetRevisionID); err != nil {
		return result, err
	}
	if _, err := tx.Exec(commitCtx, `
		UPDATE supply_identities
		SET current_fingerprint=$2,
		    current_secret_ref=$3,
		    updated_at=$4,
		    version=version+1
		WHERE id=$1`,
		result.IdentityID, result.TargetFingerprint, nextSecretRef, now.UTC()); err != nil {
		return result, err
	}
	if itemID := strings.TrimSpace(deliveryItemID); itemID != "" && result.TargetRevisionID != "" && !strings.EqualFold(activeFingerprint, result.TargetFingerprint) {
		_ = attachCredentialRecoveryTargetForDeliveryItemTx(
			commitCtx, tx, itemID, activeFingerprint,
			result.TargetRevisionID, result.TargetFingerprint, now,
		)
		_ = verifyCredentialRecoveryForDeliveryItemTx(commitCtx, tx, itemID, result.TargetFingerprint, now)
	}
	if err := tx.Commit(commitCtx); err != nil {
		return result, err
	}
	rollbackRedis = false
	return result, nil
}

func sub2AccountCredentialString(raw json.RawMessage, key string) (string, error) {
	var account map[string]json.RawMessage
	if err := json.Unmarshal(raw, &account); err != nil {
		return "", fmt.Errorf("decode Sub2 account: %w", err)
	}
	var credentials map[string]json.RawMessage
	if err := json.Unmarshal(account["credentials"], &credentials); err != nil {
		return "", errors.New("Sub2 account credentials are missing")
	}
	var value string
	if encoded := credentials[key]; len(encoded) > 0 {
		_ = json.Unmarshal(encoded, &value)
	}
	return strings.TrimSpace(value), nil
}

func replaceSub2AccountTokens(raw json.RawMessage, expectedEmail, expectedWorkspace string, tokens CodexRefreshTokenResponse, now time.Time) (json.RawMessage, *time.Time, error) {
	accessToken := strings.TrimSpace(tokens.AccessToken)
	workspaceID, err := workspaceIDFromSupplyToken(accessToken)
	if err != nil || workspaceID != expectedWorkspace {
		return nil, nil, errors.New("refreshed access_token workspace does not match delivered account")
	}
	email, err := EmailFromAccessToken(accessToken)
	if err != nil || normalizedEmail(email) != normalizedEmail(expectedEmail) {
		return nil, nil, errors.New("refreshed access_token email does not match delivered account")
	}
	var account map[string]json.RawMessage
	if err := json.Unmarshal(raw, &account); err != nil {
		return nil, nil, fmt.Errorf("decode Sub2 account: %w", err)
	}
	var credentials map[string]json.RawMessage
	if err := json.Unmarshal(account["credentials"], &credentials); err != nil {
		return nil, nil, errors.New("Sub2 account credentials are missing")
	}
	setString := func(key, value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		encoded, _ := json.Marshal(strings.TrimSpace(value))
		credentials[key] = encoded
	}
	setString("access_token", accessToken)
	setString("refresh_token", tokens.RefreshToken)
	setString("id_token", tokens.IDToken)
	setString("email", normalizedEmail(expectedEmail))
	expiresAt := jwtExpiry(accessToken)
	if expiresAt == nil && tokens.ExpiresIn > 0 {
		value := now.UTC().Add(time.Duration(tokens.ExpiresIn) * time.Second)
		expiresAt = &value
	}
	if expiresAt != nil {
		encoded, _ := json.Marshal(expiresAt.UTC().Unix())
		credentials["expires_at"] = encoded
	}
	encodedCredentials, err := json.Marshal(credentials)
	if err != nil {
		return nil, nil, err
	}
	account["credentials"] = encodedCredentials
	encodedAccount, err := json.Marshal(account)
	if err != nil {
		return nil, nil, err
	}
	return json.RawMessage(encodedAccount), expiresAt, nil
}

func jwtExpiry(token string) *time.Time {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	var epoch int64
	switch value := claims["exp"].(type) {
	case float64:
		epoch = int64(value)
	case json.Number:
		epoch, _ = value.Int64()
	case string:
		epoch, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	}
	if epoch <= 0 {
		return nil
	}
	value := time.Unix(epoch, 0).UTC()
	return &value
}

func safeWarrantyError(message string) string {
	message = strings.TrimSpace(message)
	if len(message) > 500 {
		message = message[:500]
	}
	return message
}

func validWarrantyFingerprint(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') {
			continue
		}
		return false
	}
	return true
}
