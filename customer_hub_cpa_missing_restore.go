package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const cpaMissingFileReconcileInterval = 30 * time.Second

var (
	cpaMissingFileReconcileMu sync.Mutex
	cpaMissingFileReconcileAt time.Time
)

type missingCPAAuthFileRow struct {
	OrganizationID string
	HubID          string
	HubPublicID    string
	BaseURL        string
	APIKeyCipher   []byte
	GroupIDsJSON   []byte
	Concurrency    int
	Filename       string
	IdentityID     string
	Fingerprint    string
	WorkspaceID    string
}

func resetCPAMissingFileReconcileForTest() {
	cpaMissingFileReconcileMu.Lock()
	cpaMissingFileReconcileAt = time.Time{}
	cpaMissingFileReconcileMu.Unlock()
}

func (repository *CustomerRepository) reconcileMissingCPAAuthFiles(ctx context.Context, now time.Time, client *http.Client) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, nil
	}
	if !customerHubLiveAllowed() || credentialRepushEnvDisabled() {
		return 0, nil
	}
	now = now.UTC()
	cpaMissingFileReconcileMu.Lock()
	if !cpaMissingFileReconcileAt.IsZero() && now.Sub(cpaMissingFileReconcileAt) < cpaMissingFileReconcileInterval {
		cpaMissingFileReconcileMu.Unlock()
		return 0, nil
	}
	cpaMissingFileReconcileAt = now
	cpaMissingFileReconcileMu.Unlock()

	rows, err := repository.database.pool.Query(ctx, `
		SELECT DISTINCT
		       warranty.organization_id::text,
		       hub.id::text,
		       COALESCE(hub.public_id, ''),
		       COALESCE(hub.base_url, ''),
		       hub.api_key_cipher,
		       hub.group_ids_json,
		       COALESCE(hub.account_concurrency, 0),
		       filename,
		       identity.id::text,
		       COALESCE(identity.current_fingerprint, ''),
		       COALESCE(warranty.workspace_external_id, '')
		FROM (
			SELECT warranty.organization_id, warranty.hub_id, warranty.delivery_item_id,
			       warranty.workspace_external_id,
			       COALESCE(NULLIF(warranty.hub_account_id, ''), '') AS filename
			FROM customer_delivery_warranties warranty
			WHERE warranty.warranty_expires_at > $1
			  AND warranty.state <> 'expired'
			UNION
			SELECT warranty.organization_id, warranty.hub_id, warranty.delivery_item_id,
			       warranty.workspace_external_id,
			       COALESCE(NULLIF(operation.external_reference, ''), '') AS filename
			FROM customer_delivery_warranties warranty
			JOIN supply_adapter_operations operation
			  ON operation.delivery_item_id = warranty.delivery_item_id
			 AND operation.hub_id = warranty.hub_id
			 AND operation.operation = 'import'
			 AND operation.state = 'succeeded'
			WHERE warranty.warranty_expires_at > $1
			  AND warranty.state <> 'expired'
		) named
		JOIN customer_delivery_warranties warranty
		  ON warranty.hub_id = named.hub_id
		 AND warranty.delivery_item_id = named.delivery_item_id
		JOIN customer_hub_connections hub ON hub.id = named.hub_id
		JOIN supply_delivery_items item ON item.id = named.delivery_item_id
		JOIN supply_units unit ON unit.id = item.supply_unit_id
		JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE hub.hub_type = 'cpa'
		  AND hub.live_push_enabled = TRUE
		  AND named.filename <> ''
		  AND COALESCE(identity.current_fingerprint, '') <> ''
		LIMIT 2000`, now)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	byHub := map[string][]missingCPAAuthFileRow{}
	for rows.Next() {
		var row missingCPAAuthFileRow
		if err := rows.Scan(
			&row.OrganizationID, &row.HubID, &row.HubPublicID, &row.BaseURL, &row.APIKeyCipher,
			&row.GroupIDsJSON, &row.Concurrency, &row.Filename, &row.IdentityID, &row.Fingerprint, &row.WorkspaceID,
		); err != nil {
			return 0, err
		}
		row.Filename = normalizeCPAAuthFileName(row.Filename)
		row.Fingerprint = strings.ToLower(strings.TrimSpace(row.Fingerprint))
		if row.Filename == "" || row.IdentityID == "" || row.Fingerprint == "" {
			continue
		}
		if cpaWorkspaceIsKilled(row.WorkspaceID) {
			continue
		}
		byHub[row.HubID] = append(byHub[row.HubID], row)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	enqueued := 0
	for hubID, targets := range byHub {
		if len(targets) == 0 {
			continue
		}
		n, hubErr := repository.enqueueMissingCPAAuthFilesForHub(ctx, hubID, targets, now, client)
		enqueued += n
		if hubErr != nil {
			log.Printf("credential repush: missing cpa hub=%s err=%v", hubID, hubErr)
		}
	}
	return enqueued, nil
}

func (repository *CustomerRepository) enqueueMissingCPAAuthFilesForHub(
	ctx context.Context,
	hubID string,
	targets []missingCPAAuthFileRow,
	now time.Time,
	client *http.Client,
) (int, error) {
	first := targets[0]
	apiKey, err := decryptCustomerSecret(first.APIKeyCipher)
	if err != nil {
		return 0, err
	}
	groupIDs := []int{}
	_ = json.Unmarshal(first.GroupIDsJSON, &groupIDs)
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		InternalID:         first.HubID,
		HubID:              first.HubPublicID,
		HubType:            "cpa",
		BaseURL:            first.BaseURL,
		APIKey:             apiKey,
		GroupIDs:           groupIDs,
		AccountConcurrency: first.Concurrency,
		LivePushEnabled:    true,
	}, client)
	if err != nil {
		return 0, err
	}
	present, err := adapter.loadCPAAuthFileNameSet(ctx, true)
	if err != nil {
		return 0, err
	}

	identities := make([]credentialRepushIdentity, 0, len(targets))
	identityIDs := make([]string, 0, len(targets))
	fingerprints := make([]string, 0, len(targets))
	seen := map[string]struct{}{}
	for _, row := range targets {
		if cpaWorkspaceIsKilled(row.WorkspaceID) {
			continue
		}
		if _, ok := present[row.Filename]; ok {
			continue
		}
		key := row.IdentityID + "\x00" + row.Fingerprint
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		identities = append(identities, credentialRepushIdentity{IdentityID: row.IdentityID, Fingerprint: row.Fingerprint})
		identityIDs = append(identityIDs, row.IdentityID)
		fingerprints = append(fingerprints, row.Fingerprint)
	}
	if len(identities) == 0 {
		return 0, nil
	}

	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_credential_repush job
		SET state='queued',
		    verify_state='none',
		    manual_requested=TRUE,
		    attempt_count=0,
		    not_found_confirmations=0,
		    next_attempt_at=$1,
		    lease_until=NULL,
		    lease_token=NULL,
		    completed_at=NULL,
		    last_error='cpa auth-file missing; aftercare restore',
		    updated_at=$1
		WHERE job.hub_id=$2::uuid
		  AND job.state IN ('succeeded', 'skipped', 'failed', 'deferred')
		  AND EXISTS (
		        SELECT 1
		        FROM unnest($3::uuid[], $4::text[]) AS v(identity_id, fingerprint)
		        WHERE v.identity_id = job.identity_id
		          AND v.fingerprint = job.fingerprint
		  )`, now, hubID, identityIDs, fingerprints); err != nil {
		return 0, err
	}

	return repository.enqueueCredentialRepushForUpdatedIdentities(ctx, repository.database.pool, identities, "", now, true)
}
