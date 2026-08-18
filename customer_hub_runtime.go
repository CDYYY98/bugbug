package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (repository *CustomerRepository) LoadCustomerHubAdapterConfig(ctx context.Context, principal CustomerPrincipal, publicID string) (CustomerHubAdapterConfig, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" || publicID == "" {
		return CustomerHubAdapterConfig{}, ErrHubNotFound
	}
	var config CustomerHubAdapterConfig
	var keyCipher, groupRaw, modelsRaw []byte
	err := repository.database.pool.QueryRow(ctx, `
		SELECT id, public_id, hub_type, base_url, api_key_cipher, group_ids_json,
		       COALESCE(monitor_group_id, 0), COALESCE(monitor_group_name, ''),
		       account_concurrency, account_priority, account_load_factor, import_models_json,
		       openai_passthrough, openai_long_context_billing_enabled, monitor_interval_seconds,
		       update_existing, live_push_enabled
		FROM customer_hub_connections
		WHERE public_id = $1 AND organization_id = $2`, publicID, principal.OrganizationID).Scan(
		&config.InternalID, &config.HubID, &config.HubType, &config.BaseURL, &keyCipher, &groupRaw,
		&config.MonitorGroupID, &config.MonitorGroupName,
		&config.AccountConcurrency, &config.AccountPriority, &config.AccountLoadFactor, &modelsRaw,
		&config.OpenAIPassthrough, &config.OpenAILongContextBillingEnabled, &config.MonitorIntervalSeconds,
		&config.UpdateExisting, &config.LivePushEnabled,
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
	if err := json.Unmarshal(modelsRaw, &config.ImportModels); err != nil {
		return CustomerHubAdapterConfig{}, fmt.Errorf("decode Hub import models: %w", err)
	}
	if config.ImportModels == nil {
		config.ImportModels = []string{}
	}
	if config.ImportModels, err = normalizeCustomerHubImportModels(config.ImportModels); err != nil {
		return CustomerHubAdapterConfig{}, fmt.Errorf("validate Hub import models: %w", err)
	}
	config.GroupIDs = stripHubGroupID(config.GroupIDs, config.MonitorGroupID)
	config.AccountLoadFactor = normalizeCustomerHubAccountLoadFactor(config.AccountLoadFactor)
	config.MonitorIntervalSeconds = normalizeCustomerHubMonitorInterval(config.MonitorIntervalSeconds)
	apiKey, err := decryptCustomerSecret(keyCipher)
	if err != nil {
		return CustomerHubAdapterConfig{}, err
	}
	config.UpdateExisting = customerHubUpdateExisting
	config.APIKey = apiKey
	repository.bindHubMonitorGroupPersist(&config)
	return config, nil
}

func (repository *CustomerRepository) loadAutoReplenishHubAdapterConfigs(ctx context.Context, principal CustomerPrincipal) ([]CustomerHubAdapterConfig, error) {
	targets, err := repository.autoReplenishHubTargets(ctx, principal)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, ErrHubNotFound
	}
	settings, settingsErr := repository.AutoReplenishSettings(ctx, principal, time.Now())
	if settingsErr != nil {
		return nil, settingsErr
	}
	configs := make([]CustomerHubAdapterConfig, 0, len(targets))
	for _, target := range targets {
		config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, target.PublicID)
		if err != nil {
			return nil, err
		}
		if !config.LivePushEnabled {
			return nil, ErrPickupPushDisabled
		}
		if strings.EqualFold(strings.TrimSpace(config.HubID), strings.TrimSpace(settings.HubID)) &&
			settings.Sub2ProxyID != nil && *settings.Sub2ProxyID > 0 {
			proxyID := *settings.Sub2ProxyID
			config.Sub2ProxyID = &proxyID
		}
		configs = append(configs, config)
	}
	return configs, nil
}

func (repository *CustomerRepository) persistHubMonitorGroup(ctx context.Context, internalID string, groupID int, name string) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil || strings.TrimSpace(internalID) == "" || groupID <= 0 {
		return nil
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET monitor_group_id = $2, monitor_group_name = $3, updated_at = NOW()
		WHERE id = $1::uuid`, internalID, groupID, strings.TrimSpace(name))
	if err != nil {
		return fmt.Errorf("persist hub monitor group: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) bindHubMonitorGroupPersist(config *CustomerHubAdapterConfig) {
	if repository == nil || config == nil || strings.TrimSpace(config.InternalID) == "" {
		return
	}
	internalID := config.InternalID
	config.PersistMonitorGroup = func(ctx context.Context, groupID int, name string) error {
		return repository.persistHubMonitorGroup(ctx, internalID, groupID, name)
	}
}

func (repository *CustomerRepository) EnsureHubMonitorGroup(ctx context.Context, principal CustomerPrincipal, publicID string, client *http.Client) (CustomerHubConnection, error) {
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, publicID)
	if err != nil {
		return CustomerHubConnection{}, err
	}
	if strings.ToLower(strings.TrimSpace(config.HubType)) != "sub2api" || !config.LivePushEnabled {
		items, listErr := repository.ListHubConnections(ctx, principal)
		if listErr != nil {
			return CustomerHubConnection{}, listErr
		}
		for _, item := range items {
			if item.PublicID == publicID {
				return item, nil
			}
		}
		return CustomerHubConnection{}, ErrHubNotFound
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return CustomerHubConnection{}, err
	}
	if _, err := adapter.EnsureMonitorGroup(ctx); err != nil {
		note := "monitor group ensure failed: " + err.Error()
		_, _ = repository.database.pool.Exec(ctx, `
			UPDATE customer_hub_connections
			SET last_validation_note = $2, updated_at = NOW()
			WHERE public_id = $1 AND organization_id = $3`, publicID, note, principal.OrganizationID)
		items, listErr := repository.ListHubConnections(ctx, principal)
		if listErr != nil {
			return CustomerHubConnection{}, err
		}
		for _, item := range items {
			if item.PublicID == publicID {
				item.LastValidationNote = note
				return item, nil
			}
		}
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

func (repository *CustomerRepository) ValidateHubConnectionLive(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time, client *http.Client) (CustomerHubConnection, CustomerHubProbeResult, error) {
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, publicID)
	if err != nil {
		return CustomerHubConnection{}, CustomerHubProbeResult{}, err
	}
	if client == nil {
		client = hubGroupsHTTPClient()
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
	if !probe.OK && (probe.StatusCode == http.StatusUnauthorized || probe.StatusCode == http.StatusForbidden) {
		status = "invalid"
		probe.Note = "Hub 密钥或账密无效"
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
	if client == nil {
		client = hubGroupsHTTPClient()
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return CustomerHubProbeResult{}, err
	}
	probe, err := adapter.ListGroups(ctx)
	if err != nil {
		return probe, err
	}
	if !probe.OK && (probe.StatusCode == http.StatusUnauthorized || probe.StatusCode == http.StatusForbidden) {
		if _, persistErr := repository.database.pool.Exec(ctx, `
			UPDATE customer_hub_connections
			SET last_validated_at = $2, last_validation_status = 'invalid',
			    last_validation_note = $3, updated_at = $2
			WHERE public_id = $1 AND organization_id = $4`,
			publicID, time.Now().UTC(), "Hub 密钥或账密无效", principal.OrganizationID); persistErr != nil {
			return probe, persistErr
		}
		probe.Note = "Hub 密钥或账密无效"
	}
	return probe, nil
}
