package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

func (repository *CustomerRepository) LoadCustomerHubAdapterConfig(ctx context.Context, principal CustomerPrincipal, publicID string) (CustomerHubAdapterConfig, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || publicID == "" {
		return CustomerHubAdapterConfig{}, ErrHubNotFound
	}
	var config CustomerHubAdapterConfig
	var keyCipher, groupRaw []byte
	err := repository.database.pool.QueryRow(ctx, `
		SELECT id, public_id, hub_type, base_url, api_key_cipher, group_ids_json,
		       account_concurrency, account_priority, update_existing, live_push_enabled
		FROM customer_hub_connections
		WHERE public_id = $1 AND organization_id = $2`, publicID, principal.OrganizationID).Scan(
		&config.InternalID, &config.HubID, &config.HubType, &config.BaseURL, &keyCipher, &groupRaw,
		&config.AccountConcurrency, &config.AccountPriority, &config.UpdateExisting, &config.LivePushEnabled,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerHubAdapterConfig{}, ErrHubNotFound
	}
	if err != nil {
		return CustomerHubAdapterConfig{}, fmt.Errorf("load hub adapter config: %w", err)
	}
	if err := json.Unmarshal(groupRaw, &config.GroupIDs); err != nil {
		config.GroupIDs = []int{}
	}
	apiKey, err := decryptCustomerSecret(keyCipher)
	if err != nil {
		return CustomerHubAdapterConfig{}, err
	}
	config.APIKey = apiKey
	return config, nil
}

func (repository *CustomerRepository) ValidateHubConnectionLive(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time, client *http.Client) (CustomerHubConnection, CustomerHubProbeResult, error) {
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, publicID)
	if err != nil {
		return CustomerHubConnection{}, CustomerHubProbeResult{}, err
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return CustomerHubConnection{}, CustomerHubProbeResult{}, err
	}
	probe, err := adapter.Probe(ctx)
	if err != nil {
		probe = CustomerHubProbeResult{OK: false, Status: "uncertain", Note: err.Error()}
	}
	status := probe.Status
	if status == "" {
		status = "invalid"
	}
	if probe.OK {
		status = "valid_live"
	}
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET last_validated_at = $2, last_validation_status = $3, last_validation_note = $4, updated_at = $2
		WHERE public_id = $1 AND organization_id = $5`, publicID, now.UTC(), status, probe.Note, principal.OrganizationID); err != nil {
		return CustomerHubConnection{}, probe, err
	}
	items, err := repository.ListHubConnections(ctx, principal)
	if err != nil {
		return CustomerHubConnection{}, probe, err
	}
	for _, item := range items {
		if item.PublicID == publicID {
			return item, probe, nil
		}
	}
	return CustomerHubConnection{}, probe, ErrHubNotFound
}

func (repository *CustomerRepository) ListHubGroupsLive(ctx context.Context, principal CustomerPrincipal, publicID string, client *http.Client) (CustomerHubProbeResult, error) {
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, publicID)
	if err != nil {
		return CustomerHubProbeResult{}, err
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return CustomerHubProbeResult{}, err
	}
	return adapter.ListGroups(ctx)
}
