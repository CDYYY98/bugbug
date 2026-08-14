package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"
)

const sub2AccountBindingBackfillLimit = 200

func (repository *CustomerRepository) backfillSub2AccountBindings(
	ctx context.Context,
	now time.Time,
	client *http.Client,
) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if !customerHubLiveAllowed() {
		return 0, nil
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT warranty.id, warranty.delivery_item_id, warranty.hub_id,
		       warranty.organization_id, COALESCE(warranty.hub_account_id, ''),
		       warranty.email_normalized, warranty.workspace_external_id,
		       warranty.warranty_expires_at,
		       hub.public_id, hub.hub_type, hub.base_url, hub.api_key_cipher,
		       hub.group_ids_json, COALESCE(hub.monitor_group_id, 0),
		       COALESCE(hub.monitor_group_name, ''),
		       hub.account_concurrency, hub.account_priority
		FROM customer_delivery_warranties warranty
		JOIN customer_hub_connections hub ON hub.id=warranty.hub_id
		LEFT JOIN LATERAL (
		    SELECT operation.hub_sub2_account_id
		    FROM supply_adapter_operations operation
		    WHERE operation.hub_id=warranty.hub_id
		      AND operation.delivery_item_id=warranty.delivery_item_id
		      AND operation.operation='import'
		      AND operation.state='succeeded'
		    ORDER BY operation.updated_at DESC, operation.id DESC
		    LIMIT 1
		) binding ON TRUE
		WHERE warranty.warranty_expires_at>$1
		  AND warranty.next_check_at<=$1
		  AND warranty.state NOT IN ('manual_review','expired')
		  AND hub.hub_type='sub2api'
		  AND hub.live_push_enabled=TRUE
		  AND (
		        COALESCE(binding.hub_sub2_account_id, 0)<=0
		        OR COALESCE(warranty.hub_account_id, '') !~ '^[1-9][0-9]*$'
		      )
		  AND EXISTS (
		        SELECT 1
		        FROM supply_adapter_operations operation
		        WHERE operation.hub_id=warranty.hub_id
		          AND operation.delivery_item_id=warranty.delivery_item_id
		          AND operation.operation='import'
		          AND operation.state='succeeded'
		      )
		ORDER BY warranty.updated_at, warranty.id
		LIMIT $2`, now.UTC(), sub2AccountBindingBackfillLimit)
	if err != nil {
		return 0, fmt.Errorf("load unresolved Sub2 account bindings: %w", err)
	}
	type batch struct {
		config CustomerHubAdapterConfig
		items  []deliveryWarrantyRecord
	}
	batches := make([]batch, 0)
	indexByHub := make(map[string]int)
	for rows.Next() {
		var item deliveryWarrantyRecord
		var publicID, hubType, baseURL, monitorGroupName string
		var apiKeyCipher, groupRaw []byte
		var monitorGroupID, concurrency, priority int
		if err := rows.Scan(
			&item.ID, &item.DeliveryItemID, &item.HubID, &item.OrganizationID,
			&item.HubAccountID, &item.Email, &item.WorkspaceID, &item.WarrantyExpiresAt,
			&publicID, &hubType, &baseURL, &apiKeyCipher, &groupRaw,
			&monitorGroupID, &monitorGroupName, &concurrency, &priority,
		); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan unresolved Sub2 account binding: %w", err)
		}
		index, ok := indexByHub[item.HubID]
		if !ok {
			apiKey, err := decryptCustomerSecret(apiKeyCipher)
			if err != nil {
				rows.Close()
				return 0, fmt.Errorf("decrypt Sub2 binding backfill Hub %s: %w", publicID, err)
			}
			config := CustomerHubAdapterConfig{
				InternalID: item.HubID, HubID: publicID, HubType: hubType,
				BaseURL: baseURL, APIKey: apiKey, MonitorGroupID: monitorGroupID,
				MonitorGroupName: monitorGroupName, AccountConcurrency: concurrency,
				AccountPriority: priority, UpdateExisting: true, LivePushEnabled: true,
			}
			if err := json.Unmarshal(groupRaw, &config.GroupIDs); err != nil {
				config.GroupIDs = []int{}
			}
			config.GroupIDs = stripHubGroupID(config.GroupIDs, monitorGroupID)
			repository.bindHubMonitorGroupPersist(&config)
			batches = append(batches, batch{config: config})
			index = len(batches) - 1
			indexByHub[item.HubID] = index
		}
		batches[index].items = append(batches[index].items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if client == nil {
		client = &http.Client{Timeout: credentialRepushHTTPClientTO}
	}

	backfilled := 0
	var backfillErrors []error
	for _, batch := range batches {
		adapter, err := NewCustomerHubHTTPAdapter(batch.config, client)
		if err != nil {
			backfillErrors = append(backfillErrors, err)
			continue
		}
		accounts, err := adapter.ListSub2Accounts(ctx)
		if err != nil {
			backfillErrors = append(backfillErrors, fmt.Errorf("list Sub2 binding backfill Hub %s: %w", batch.config.HubID, err))
			continue
		}
		for _, warranty := range batch.items {
			account, matchErr := matchDeliveryWarrantyAccount(ctx, adapter, accounts, warranty)
			if matchErr != nil {
				switch {
				case errors.Is(matchErr, ErrCustomerHubAccountAmbiguous):
					message := "historical Sub2 account binding is ambiguous"
					if err := repository.markDeliveryWarranty(ctx, warranty.ID, "manual_review", warranty.HubAccountID, message, 0, warranty.WarrantyExpiresAt, now, false); err != nil {
						backfillErrors = append(backfillErrors, fmt.Errorf("mark ambiguous Sub2 binding warranty %s: %w", warranty.ID, err))
					}
					log.Printf("Sub2 account binding backfill requires manual review hub=%s warranty=%s", batch.config.HubID, warranty.ID)
				case errors.Is(matchErr, ErrCustomerHubAccountNotFound):
					if err := repository.markDeliveryWarranty(ctx, warranty.ID, "retry_wait", warranty.HubAccountID, matchErr.Error(), 0, now.Add(deliveryWarrantyPollInterval), now, false); err != nil {
						backfillErrors = append(backfillErrors, fmt.Errorf("mark unresolved Sub2 binding warranty %s: %w", warranty.ID, err))
					}
				default:
					backfillErrors = append(backfillErrors, fmt.Errorf("resolve Sub2 binding warranty %s: %w", warranty.ID, matchErr))
				}
				continue
			}
			if err := repository.persistSub2AccountBinding(ctx, warranty.HubID, warranty.DeliveryItemID, account.ID); err != nil {
				backfillErrors = append(backfillErrors, fmt.Errorf("persist Sub2 binding warranty %s: %w", warranty.ID, err))
				continue
			}
			backfilled++
		}
	}
	return backfilled, errors.Join(backfillErrors...)
}
