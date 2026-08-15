package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

type expiredCPAWarrantyDeleteCandidate struct {
	WarrantyID     string
	OrganizationID string
	IdentityID     string
	Filename       string
	WorkspaceID    string
	WarrantyFP     string
	IdentityFP     string
	HubType        string
	BaseURL        string
	APIKeyCipher   []byte
	DeleteOnTTL    bool
	DeleteWSOn402  bool
	HubInternalID  string
	HubPublicID    string
	GroupIDsJSON   []byte
	Concurrency    int
}

// expireAndDeleteCPAAuthFiles selects due warranties, DELETEs recorded CPA
// filenames when the identity has no still-valid supply unit, and only then
// marks those warranties expired. Failed DELETEs stay unexpired so the next
// round retries. Skip-delete rows (non-CPA, flag off, still-valid unit) expire
// immediately without touching CPA.
func (repository *CustomerRepository) expireAndDeleteCPAAuthFiles(ctx context.Context, now time.Time, client *http.Client) (expired int, deleted int, err error) {
	if !cpaTTLDeleteBreaker.allow() {
		return 0, 0, nil
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, 0, fmt.Errorf("customer repository is not initialized")
	}
	now = now.UTC()
	rows, err := repository.database.pool.Query(ctx, `
		SELECT warranty.id::text,
		       warranty.organization_id::text,
		       COALESCE(unit.identity_id::text, ''),
		       COALESCE(NULLIF(warranty.hub_account_id, ''), NULLIF(operation.external_reference, ''), ''),
		       COALESCE(warranty.workspace_external_id, ''),
		       COALESCE(hub.id::text, ''), COALESCE(hub.public_id, ''), COALESCE(hub.hub_type, ''),
		       COALESCE(hub.base_url, ''), hub.api_key_cipher,
		       hub.group_ids_json, COALESCE(hub.account_concurrency, 0),
		       COALESCE(hub.live_push_enabled, FALSE),
		       COALESCE(settings.delete_cpa_on_ttl, TRUE),
		       COALESCE(settings.delete_cpa_ws_on_402, TRUE),
		       COALESCE(warranty.current_credential_fingerprint, ''),
		       COALESCE(ident.current_fingerprint, '')
		FROM customer_delivery_warranties warranty
		LEFT JOIN customer_hub_connections hub ON hub.id = warranty.hub_id
		LEFT JOIN supply_delivery_items item ON item.id = warranty.delivery_item_id
		LEFT JOIN supply_units unit ON unit.id = item.supply_unit_id
		LEFT JOIN supply_identities ident ON ident.id = unit.identity_id
		LEFT JOIN LATERAL (
			SELECT operation.external_reference
			FROM supply_adapter_operations operation
			WHERE operation.delivery_item_id = warranty.delivery_item_id
			  AND operation.hub_id = warranty.hub_id
			  AND operation.operation = 'import'
			  AND operation.state = 'succeeded'
			  AND COALESCE(NULLIF(operation.external_reference, ''), '') <> ''
			ORDER BY operation.updated_at DESC
			LIMIT 1
		) operation ON TRUE
		LEFT JOIN customer_auto_replenish_settings settings
		  ON settings.organization_id = warranty.organization_id
		WHERE warranty.warranty_expires_at <= $1 AND warranty.state <> 'expired'
		  AND (warranty.ttl_delete_next_attempt_at IS NULL OR warranty.ttl_delete_next_attempt_at <= $1)
		ORDER BY warranty.warranty_expires_at, warranty.id
		LIMIT 80`, now)
	if err != nil {
		return 0, 0, fmt.Errorf("load due delivery warranties: %w", err)
	}
	defer rows.Close()

	byHub := map[string][]expiredCPAWarrantyDeleteCandidate{}
	expireNow := make([]string, 0, 64)
	liveAllowed := customerHubLiveAllowed()
	for rows.Next() {
		var c expiredCPAWarrantyDeleteCandidate
		var livePush bool
		if err := rows.Scan(
			&c.WarrantyID, &c.OrganizationID, &c.IdentityID, &c.Filename, &c.WorkspaceID,
			&c.HubInternalID, &c.HubPublicID, &c.HubType, &c.BaseURL, &c.APIKeyCipher,
			&c.GroupIDsJSON, &c.Concurrency, &livePush, &c.DeleteOnTTL, &c.DeleteWSOn402,
			&c.WarrantyFP, &c.IdentityFP,
		); err != nil {
			return expired, deleted, err
		}
		if !liveAllowed || !livePush || !strings.EqualFold(strings.TrimSpace(c.HubType), "cpa") || !c.DeleteOnTTL {
			expireNow = append(expireNow, c.WarrantyID)
			continue
		}
		c.Filename = normalizeCPAAuthFileName(c.Filename)
		if c.Filename == "" || c.HubInternalID == "" {
			expireNow = append(expireNow, c.WarrantyID)
			continue
		}
		byHub[c.HubInternalID] = append(byHub[c.HubInternalID], c)
	}
	if err := rows.Err(); err != nil {
		return expired, deleted, err
	}
	rows.Close()
	if n, markErr := repository.markDeliveryWarrantiesExpired(ctx, expireNow, now); markErr != nil {
		return expired, deleted, markErr
	} else {
		expired += n
	}
	if client == nil {
		client = &http.Client{Timeout: credentialRepushHTTPClientTO}
	}
	const maxHubsPerRound = 10
	const maxFilesPerRound = 50
	hubsSeen := 0
	filesSeen := 0
	failed := 0
	skippedHubs := 0
	for _, candidates := range byHub {
		if !cpaTTLDeleteBreaker.allow() {
			skippedHubs++
			continue
		}
		if hubsSeen >= maxHubsPerRound || filesSeen >= maxFilesPerRound {
			break
		}
		hubsSeen++
		if len(candidates) == 0 {
			continue
		}
		first := candidates[0]
		apiKey, err := decryptCustomerSecret(first.APIKeyCipher)
		if err != nil {
			log.Printf("cpa ttl delete: decrypt hub key: %v", err)
			continue
		}
		groupIDs := []int{}
		_ = json.Unmarshal(first.GroupIDsJSON, &groupIDs)
		adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
			InternalID:         first.HubInternalID,
			HubID:              first.HubPublicID,
			HubType:            "cpa",
			BaseURL:            first.BaseURL,
			APIKey:             apiKey,
			GroupIDs:           groupIDs,
			AccountConcurrency: first.Concurrency,
			LivePushEnabled:    true,
		}, client)
		if err != nil {
			log.Printf("cpa ttl delete: adapter: %v", err)
			continue
		}
		type fileGroup struct {
			warranties  []string
			identities  []string
			warrantyFPs []string
		}
		groups := map[string]*fileGroup{}
		skipExpire := make([]string, 0, len(candidates))
		for _, c := range candidates {
			if c.IdentityID == "" {
				skipExpire = append(skipExpire, c.WarrantyID)
				continue
			}
			g := groups[c.Filename]
			if g == nil {
				g = &fileGroup{}
				groups[c.Filename] = g
			}
			g.warranties = append(g.warranties, c.WarrantyID)
			g.identities = append(g.identities, c.IdentityID)
			g.warrantyFPs = append(g.warrantyFPs, c.WarrantyFP)
		}
		if n, markErr := repository.markDeliveryWarrantiesExpired(ctx, skipExpire, now); markErr != nil {
			return expired, deleted, markErr
		} else {
			expired += n
		}
		names := make([]string, 0, len(groups))
		for name, g := range groups {
			blocked, checkErr := repository.ttlDeleteBlocked(ctx, g.identities, g.warrantyFPs, now)
			if checkErr != nil {
				log.Printf("cpa ttl delete: unit/fingerprint check %s: %v", name, checkErr)
				continue
			}
			if blocked {
				if n, markErr := repository.markDeliveryWarrantiesExpired(ctx, g.warranties, now); markErr != nil {
					return expired, deleted, markErr
				} else {
					expired += n
				}
				continue
			}
			names = append(names, name)
		}
		names = uniqueCPAAuthFileNames(names)
		if remain := maxFilesPerRound - filesSeen; remain < len(names) {
			names = names[:remain]
		}
		filesSeen += len(names)
		if len(names) == 0 {
			continue
		}
		// TOCTOU: 401 overwrite may mint a still-valid unit or newer fingerprint
		// after the first check.
		held := make([]string, 0, len(names))
		for _, name := range names {
			g := groups[name]
			if g == nil {
				continue
			}
			blocked, checkErr := repository.ttlDeleteBlocked(ctx, g.identities, g.warrantyFPs, now)
			if checkErr != nil || blocked {
				if blocked && checkErr == nil {
					if n, markErr := repository.markDeliveryWarrantiesExpired(ctx, g.warranties, now); markErr != nil {
						return expired, deleted, markErr
					} else {
						expired += n
					}
				}
				continue
			}
			held = append(held, name)
		}
		names = held
		if len(names) == 0 {
			continue
		}
		deleteCtx, cancel := context.WithTimeout(context.Background(), credentialRepushJobTimeout())
		deletedNames, delErr := adapter.DeleteCPAAuthFiles(deleteCtx, names)
		cancel()
		if len(deletedNames) > 0 {
			deleted += len(deletedNames)
			expireDeleted := make([]string, 0, len(deletedNames)*2)
			for _, name := range deletedNames {
				if g := groups[normalizeCPAAuthFileName(name)]; g != nil {
					expireDeleted = append(expireDeleted, g.warranties...)
				}
			}
			if n, markErr := repository.markDeliveryWarrantiesExpired(ctx, expireDeleted, now); markErr != nil {
				return expired, deleted, markErr
			} else {
				expired += n
			}
		}
		if delErr != nil {
			failed += len(names) - len(deletedNames)
			cpaTTLDeleteBreaker.failure()
			retryIDs := make([]string, 0, len(names))
			deletedSet := map[string]struct{}{}
			for _, name := range deletedNames {
				deletedSet[normalizeCPAAuthFileName(name)] = struct{}{}
			}
			for _, name := range names {
				if _, ok := deletedSet[normalizeCPAAuthFileName(name)]; ok {
					continue
				}
				if g := groups[normalizeCPAAuthFileName(name)]; g != nil {
					retryIDs = append(retryIDs, g.warranties...)
				}
			}
			_ = repository.scheduleCPATTLDeleteRetry(ctx, retryIDs, now)
		} else {
			cpaTTLDeleteBreaker.success()
		}
	}
	log.Printf("cpa ttl delete summary expired=%d deleted=%d failed=%d hubs=%d skipped_hubs=%d", expired, deleted, failed, hubsSeen, skippedHubs)
	return expired, deleted, nil
}

func (repository *CustomerRepository) scheduleCPATTLDeleteRetry(ctx context.Context, ids []string, now time.Time) error {
	if repository == nil || repository.workerPool() == nil || len(ids) == 0 {
		return nil
	}
	_, err := repository.workerPool().Exec(ctx, `
		UPDATE customer_delivery_warranties
		SET ttl_delete_attempts=ttl_delete_attempts+1,
		    ttl_delete_next_attempt_at=$2 + make_interval(mins => LEAST(64, POWER(2, LEAST(ttl_delete_attempts+1, 6))::int)),
		    updated_at=$2
		WHERE id = ANY($1::uuid[]) AND state <> 'expired'`, ids, now.UTC())
	return err
}

func (repository *CustomerRepository) markDeliveryWarrantiesExpired(ctx context.Context, ids []string, now time.Time) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || len(ids) == 0 {
		return 0, nil
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_delivery_warranties
		SET state='expired', lease_until=NULL, lease_token=NULL, updated_at=$2, version=version+1
		WHERE id = ANY($1::uuid[]) AND state <> 'expired'`, ids, now.UTC())
	if err != nil {
		return 0, fmt.Errorf("mark delivery warranties expired: %w", err)
	}
	return int(command.RowsAffected()), nil
}

func cpaTTLDeleteBlockedByNewerFingerprint(warrantyFP, identityFP string) bool {
	warrantyFP = strings.ToLower(strings.TrimSpace(warrantyFP))
	identityFP = strings.ToLower(strings.TrimSpace(identityFP))
	return warrantyFP != "" && identityFP != "" && warrantyFP != identityFP
}

func (repository *CustomerRepository) ttlDeleteBlocked(ctx context.Context, identityIDs, warrantyFPs []string, now time.Time) (bool, error) {
	blocked, err := repository.anyIdentityHasValidSupplyUnit(ctx, identityIDs, now)
	if err != nil || blocked {
		return blocked, err
	}
	return repository.anyIdentityHasNewerFingerprint(ctx, identityIDs, warrantyFPs)
}

func (repository *CustomerRepository) anyIdentityHasNewerFingerprint(ctx context.Context, identityIDs, warrantyFPs []string) (bool, error) {
	n := len(identityIDs)
	if len(warrantyFPs) < n {
		n = len(warrantyFPs)
	}
	seen := map[string]struct{}{}
	for i := 0; i < n; i++ {
		identityID := identityIDs[i]
		warrantyFP := warrantyFPs[i]
		if identityID == "" || strings.TrimSpace(warrantyFP) == "" {
			continue
		}
		key := identityID + "\x00" + warrantyFP
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		var current string
		err := repository.database.pool.QueryRow(ctx, `
			SELECT COALESCE(current_fingerprint, '')
			FROM supply_identities
			WHERE id=$1::uuid`, identityID).Scan(&current)
		if err != nil {
			return false, err
		}
		if cpaTTLDeleteBlockedByNewerFingerprint(warrantyFP, current) {
			return true, nil
		}
	}
	return false, nil
}

func (repository *CustomerRepository) anyIdentityHasValidSupplyUnit(ctx context.Context, identityIDs []string, now time.Time) (bool, error) {
	seen := map[string]struct{}{}
	for _, identityID := range identityIDs {
		if identityID == "" {
			continue
		}
		if _, ok := seen[identityID]; ok {
			continue
		}
		seen[identityID] = struct{}{}
		ok, err := repository.identityHasValidSupplyUnit(ctx, identityID, now)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func (repository *CustomerRepository) identityHasValidSupplyUnit(ctx context.Context, identityID string, now time.Time) (bool, error) {
	var exists bool
	err := repository.database.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM supply_units
			WHERE identity_id=$1::uuid
			  AND expires_at > $2
		)`, identityID, now.UTC()).Scan(&exists)
	return exists, err
}

type collapsedCPADeleteName struct {
	Filename   string
	IdentityID string
}

// deleteCollapsedCPAWorkspaceFiles is extract-side complement when UI flag is on.
// Filenames whose identity still has a valid supply unit are left in place.
func (repository *CustomerRepository) deleteCollapsedCPAWorkspaceFiles(
	ctx context.Context,
	adapter *CustomerHubHTTPAdapter,
	organizationID, workspaceID string,
	client *http.Client,
) (int, error) {
	if repository == nil || adapter == nil || !customerHubLiveAllowed() {
		return 0, nil
	}
	var enabled bool
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT COALESCE(delete_cpa_ws_on_402, TRUE)
		FROM customer_auto_replenish_settings
		WHERE organization_id=$1::uuid`, organizationID).Scan(&enabled); err != nil || !enabled {
		return 0, nil
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT DISTINCT filename, identity_id FROM (
			SELECT COALESCE(NULLIF(warranty.hub_account_id, ''), '') AS filename,
			       COALESCE(unit.identity_id::text, '') AS identity_id
			FROM customer_delivery_warranties warranty
			LEFT JOIN supply_delivery_items item ON item.id = warranty.delivery_item_id
			LEFT JOIN supply_units unit ON unit.id = item.supply_unit_id
			WHERE warranty.organization_id=$1::uuid
			  AND warranty.workspace_external_id=$2
			UNION
			SELECT COALESCE(NULLIF(operation.external_reference, ''), '') AS filename,
			       COALESCE(identity.id::text, '') AS identity_id
			FROM supply_adapter_operations operation
			JOIN supply_delivery_items item ON item.id = operation.delivery_item_id
			JOIN supply_delivery_batches batch ON batch.id = item.batch_id
			JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id
			JOIN supply_units unit ON unit.id = item.supply_unit_id
			JOIN supply_identities identity ON identity.id = unit.identity_id
			WHERE pickup.organization_id=$1::uuid
			  AND identity.workspace_external_id=$2
			  AND operation.operation='import'
			  AND operation.state='succeeded'
		) names
		WHERE filename <> ''`,
		organizationID, strings.TrimSpace(workspaceID))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	candidates := make([]collapsedCPADeleteName, 0, 64)
	for rows.Next() {
		var row collapsedCPADeleteName
		if err := rows.Scan(&row.Filename, &row.IdentityID); err != nil {
			return 0, err
		}
		row.Filename = normalizeCPAAuthFileName(row.Filename)
		if row.Filename != "" {
			candidates = append(candidates, row)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	blocked := map[string]struct{}{}
	now := time.Now().UTC()
	for _, row := range candidates {
		if row.IdentityID == "" {
			blocked[row.Filename] = struct{}{}
			continue
		}
		ok, checkErr := repository.identityHasValidSupplyUnit(ctx, row.IdentityID, now)
		if checkErr != nil || ok {
			blocked[row.Filename] = struct{}{}
		}
	}
	names := make([]string, 0, len(candidates))
	for _, row := range candidates {
		if _, skip := blocked[row.Filename]; skip {
			continue
		}
		names = append(names, row.Filename)
	}
	names = uniqueCPAAuthFileNames(names)
	if len(names) == 0 {
		return 0, nil
	}
	_ = client
	deleteCtx, cancel := context.WithTimeout(context.Background(), credentialRepushJobTimeout())
	deletedNames, err := adapter.DeleteCPAAuthFiles(deleteCtx, names)
	cancel()
	return len(deletedNames), err
}

func uniqueCPAAuthFileNames(names []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = normalizeCPAAuthFileName(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}
