package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// LocalHubPreviewSnapshot is intentionally a small, sanitized export. It can
// be copied from the environment that owns the encrypted Hub secret to a
// local browser preview without transferring a Hub key, ciphertext, endpoint,
// or any individual Hub account record.
const localHubPreviewVersion = 2

type LocalHubPreviewSnapshot struct {
	Version     int                         `json:"version"`
	GeneratedAt time.Time                   `json:"generated_at"`
	Notice      string                      `json:"notice,omitempty"`
	Hub         LocalHubPreviewHub          `json:"hub,omitempty"`
	Dashboard   LocalHubPreviewDashboard    `json:"dashboard,omitempty"`
	Hubs        []localHubPreviewHubSummary `json:"hubs,omitempty"`
	HubStatus   LocalHubPreviewStatus       `json:"hub_status,omitempty"`
}

type LocalHubPreviewHub struct {
	HubID              string                     `json:"hub_id,omitempty"`
	Label              string                     `json:"label,omitempty"`
	HubType            string                     `json:"hub_type"`
	AccountConcurrency int                        `json:"account_concurrency"`
	Available          int                        `json:"available"`
	ObservedAt         time.Time                  `json:"observed_at"`
	Status             string                     `json:"status"`
	Note               string                     `json:"note"`
	Approximate        bool                       `json:"approximate"`
	LivePushEnabled    bool                       `json:"live_push_enabled,omitempty"`
	Usage              *CustomerHubTokenTrend     `json:"usage,omitempty"`
	Supply             *CustomerHubSupplyForecast `json:"supply,omitempty"`
}

type LocalHubPreviewDashboard struct {
	Wallet        LocalHubPreviewWallet        `json:"wallet,omitempty"`
	Products      []json.RawMessage            `json:"products,omitempty"`
	AutoReplenish LocalHubPreviewAutoReplenish `json:"auto_replenish,omitempty"`
	Orders        []json.RawMessage            `json:"orders,omitempty"`
	Ledger        []json.RawMessage            `json:"ledger,omitempty"`
}

type LocalHubPreviewWallet struct {
	Currency     string `json:"currency,omitempty"`
	BalanceFen   int64  `json:"balance_fen,omitempty"`
	HeldFen      int64  `json:"held_fen,omitempty"`
	AvailableFen int64  `json:"available_fen,omitempty"`
}

type LocalHubPreviewAutoReplenish struct {
	Enabled                      bool     `json:"enabled"`
	ExecutionMode                string   `json:"execution_mode"`
	HubID                        string   `json:"hub_id,omitempty"`
	TargetHubIDs                 []string `json:"target_hub_ids,omitempty"`
	ProductCode                  string   `json:"product_code,omitempty"`
	LowWatermark                 int      `json:"low_watermark"`
	TargetWatermark              int      `json:"target_watermark"`
	ReplenishLimit               int      `json:"replenish_limit"`
	ReplenishMinimum             int      `json:"replenish_minimum"`
	ReplenishOnETA               bool     `json:"replenish_on_eta"`
	ForecastLeadMinutes          int      `json:"forecast_lead_minutes"`
	ProjectedInterruptionEnabled bool     `json:"projected_interruption_enabled"`
	InterruptionLeadMinutes      int      `json:"interruption_lead_minutes"`
	UtilizationTriggerEnabled    bool     `json:"utilization_trigger_enabled"`
	UtilizationThresholdPercent  int      `json:"utilization_threshold_percent"`
	ReplenishOnSchedule          bool     `json:"replenish_on_schedule"`
	ScheduleIntervalMinutes      int      `json:"schedule_interval_minutes"`
	ScheduleQuantity             int      `json:"schedule_quantity"`
	LivePush                     bool     `json:"live_push"`
}

type LocalHubPreviewStatus struct {
	Hubs                  []CustomerHubStatus `json:"hubs"`
	SelectedHubID         string              `json:"selected_hub_id,omitempty"`
	LiveReadEnabled       bool                `json:"live_read_enabled"`
	SampleIntervalSeconds int                 `json:"sample_interval_seconds,omitempty"`
	StaleAfterSeconds     int                 `json:"stale_after_seconds,omitempty"`
}

// BuildLocalHubPreviewSnapshot performs only SELECTs against PostgreSQL and a
// GET against the configured Hub. It never writes a session, order, wallet,
// Hub setting, or validation record.
func (repository *CustomerRepository) BuildLocalHubPreviewSnapshot(ctx context.Context, customerAccount, hubID string, now time.Time, client *http.Client) (LocalHubPreviewSnapshot, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return LocalHubPreviewSnapshot{}, errors.New("customer repository is not initialized")
	}
	principal, err := repository.localHubPreviewPrincipal(ctx, customerAccount)
	if err != nil {
		return LocalHubPreviewSnapshot{}, err
	}
	hubs, err := repository.ListHubConnections(ctx, principal)
	if err != nil {
		return LocalHubPreviewSnapshot{}, err
	}
	selected, err := selectLocalHubPreviewConnection(hubs, hubID)
	if err != nil {
		return LocalHubPreviewSnapshot{}, err
	}
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, selected.PublicID)
	if err != nil {
		return LocalHubPreviewSnapshot{}, err
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return LocalHubPreviewSnapshot{}, err
	}
	settings, settingsErr := repository.AutoReplenishSettings(ctx, principal, now)
	if settingsErr != nil {
		settings = defaultCustomerAutoReplenishSettings(now)
	}
	policySettings := customerHubSupplyPolicySettingsForTarget(settings, selected.PublicID)
	forecastLead := customerHubForecastLead(policySettings)
	if forecastLead <= 0 {
		forecastLead = customerHubForecastDefaultLead
	}
	snapshot, err := snapshotLocalHubPreviewCapacityAtLead(ctx, adapter, now, forecastLead)
	if err != nil {
		return LocalHubPreviewSnapshot{}, fmt.Errorf("read hub capacity: %w", err)
	}
	concurrency := config.AccountConcurrency
	if concurrency < 1 {
		concurrency = 20
	}
	note := "Hub capacity snapshot completed"
	if snapshot.Approximate {
		note += " (approximate)"
	}
	if snapshot.SupplyForecast != nil {
		capacityReady := !customerHubCapacityRequiredForPolicy(policySettings) || !customerHubCapacityDataIncomplete(snapshot)
		utilizationPercent := snapshotCustomerHubPolicyUtilization(ctx, adapter, policySettings, capacityReady, now)
		_, _, _ = applyCustomerHubSupplyPolicy(snapshot.SupplyForecast, policySettings, 0, utilizationPercent, now)
	}
	selectedHubID := selected.PublicID
	status := "healthy"
	if snapshot.Approximate {
		status = "degraded"
	}
	statusItem := CustomerHubStatus{
		HubID: selected.PublicID, HubType: config.HubType, Label: selected.Label,
		LivePushEnabled: selected.LivePushEnabled, State: status,
		ObservedAt:          timePtr(snapshot.ObservedAt),
		SchedulableAccounts: int64Ptr(int64(snapshot.NormalAvailable)),
		AccountConcurrency:  concurrency,
		ConfiguredCapacity:  customerHubConfiguredCapacity(snapshot.NormalAvailable, concurrency),
		ExpiredAccounts:     int64(snapshot.ExpiredAccounts), ExpiryOverrideAccounts: int64(snapshot.ExpiryOverrideAccounts),
		NonNormalAccounts: int64(snapshot.NonNormalAccounts), TemporarilyUnavailable: int64(snapshot.TemporarilyUnavailable),
		UnknownExpiryAccounts: int64(snapshot.UnknownExpiryAccounts), ExpiringWithin24Hours: int64(snapshot.ExpiringWithin24Hours),
		Approximate: snapshot.Approximate, MonitorGroupConfigured: config.HubType != "sub2api" || config.MonitorGroupID > 0,
		Usage: snapshot.UsageTrend, Supply: snapshot.SupplyForecast,
	}
	if settingsErr == nil && len(settings.TargetHubIDs) > 0 {
		selectedHubID = settings.TargetHubIDs[0]
	}
	return LocalHubPreviewSnapshot{
		Version:     localHubPreviewVersion,
		GeneratedAt: now.UTC(),
		Notice:      "本机只读预览：使用脱敏 Hub 状态数据，不连接生产 PostgreSQL、Redis 或线上 Hub。",
		Dashboard: LocalHubPreviewDashboard{
			Wallet:        LocalHubPreviewWallet{Currency: "CNY"},
			AutoReplenish: localHubPreviewAutoSettings(settings, hubID),
			Products:      []json.RawMessage{}, Orders: []json.RawMessage{}, Ledger: []json.RawMessage{},
		},
		Hubs: []localHubPreviewHubSummary{{
			HubID: selected.PublicID, HubType: config.HubType, Label: selected.Label,
			APIKeyConfigured: true, AccountConcurrency: concurrency,
			LivePushEnabled: selected.LivePushEnabled, LivePushAllowed: false,
			LastValidationStatus: selected.LastValidationStatus, UpdatedAt: now.UTC(),
		}},
		HubStatus: LocalHubPreviewStatus{Hubs: []CustomerHubStatus{statusItem}, SelectedHubID: selectedHubID, LiveReadEnabled: true,
			SampleIntervalSeconds: int(customerHubStatusWorkerTick.Seconds()), StaleAfterSeconds: int(customerHubStatusStaleAfter(5).Seconds())},
		Hub: LocalHubPreviewHub{
			HubID: selected.PublicID, Label: selected.Label, HubType: config.HubType, AccountConcurrency: concurrency, Available: snapshot.Available,
			ObservedAt: snapshot.ObservedAt, Status: snapshot.Status, Note: note, Approximate: snapshot.Approximate,
			LivePushEnabled: selected.LivePushEnabled, Usage: snapshot.UsageTrend, Supply: snapshot.SupplyForecast,
		},
	}, nil
}

// snapshotLocalHubPreviewCapacity avoids the normal Sub2 monitor-group
// bootstrap path. A preview must never create a group or write the resulting
// ID back to the customer configuration just to observe capacity.
func snapshotLocalHubPreviewCapacity(ctx context.Context, adapter *CustomerHubHTTPAdapter, now time.Time) (CustomerHubCapacitySnapshot, error) {
	return snapshotLocalHubPreviewCapacityAtLead(ctx, adapter, now, 0)
}

func snapshotLocalHubPreviewCapacityAtLead(ctx context.Context, adapter *CustomerHubHTTPAdapter, now time.Time, forecastLead time.Duration) (CustomerHubCapacitySnapshot, error) {
	if adapter == nil {
		return CustomerHubCapacitySnapshot{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType == "sub2api" {
		if adapter.config.MonitorGroupID <= 0 {
			return CustomerHubCapacitySnapshot{}, errors.New("local Hub preview requires an existing Sub2 monitor group; refusing to create one")
		}
		return adapter.snapshotSub2CapacityForStatus(ctx, now, forecastLead, false)
	}
	return adapter.SnapshotCapacity(ctx, now, forecastLead)
}

func timePtr(value time.Time) *time.Time {
	value = value.UTC()
	return &value
}

func int64Ptr(value int64) *int64 {
	return &value
}

func localHubPreviewAutoSettings(settings CustomerAutoReplenishSettings, hubID string) LocalHubPreviewAutoReplenish {
	return LocalHubPreviewAutoReplenish{
		Enabled: settings.Enabled, ExecutionMode: "preview", HubID: hubID,
		TargetHubIDs: append([]string(nil), settings.TargetHubIDs...), ProductCode: settings.ProductCode,
		LowWatermark: settings.LowWatermark, TargetWatermark: settings.TargetWatermark,
		ReplenishLimit: settings.ReplenishLimit, ReplenishMinimum: settings.ReplenishMinimum,
		ReplenishOnETA: settings.ReplenishOnETA, ForecastLeadMinutes: settings.ForecastLeadMinutes,
		ProjectedInterruptionEnabled: settings.ProjectedInterruptionEnabled,
		InterruptionLeadMinutes:      settings.InterruptionLeadMinutes,
		UtilizationTriggerEnabled:    settings.UtilizationTriggerEnabled,
		UtilizationThresholdPercent:  settings.UtilizationThresholdPercent,
		ReplenishOnSchedule:          settings.ReplenishOnSchedule,
		ScheduleIntervalMinutes:      settings.ScheduleIntervalMinutes, ScheduleQuantity: settings.ScheduleQuantity,
		LivePush: false,
	}
}

func (repository *CustomerRepository) localHubPreviewPrincipal(ctx context.Context, customerAccount string) (CustomerPrincipal, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerPrincipal{}, errors.New("customer repository is not initialized")
	}
	normalized, err := normalizeCustomerLoginOrEmail(customerAccount)
	if err != nil {
		return CustomerPrincipal{}, errors.New("local Hub preview customer is invalid")
	}
	var principal CustomerPrincipal
	err = repository.database.pool.QueryRow(ctx, `
		SELECT user_account.id, organization.id, organization.public_id, organization.display_name,
			user_account.login_normalized, user_account.email_normalized, user_account.display_name, user_account.role_code
		FROM customer_users AS user_account
		JOIN customer_organizations AS organization ON organization.id = user_account.organization_id
		WHERE (user_account.login_normalized = $1 OR user_account.email_normalized = $1)
			AND user_account.status = 'active' AND organization.status = 'active'
		LIMIT 1`, normalized).Scan(
		&principal.UserID, &principal.OrganizationID, &principal.OrganizationPublic, &principal.OrganizationName,
		&principal.Account, &principal.Email, &principal.DisplayName, &principal.Role,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPrincipal{}, errors.New("local Hub preview customer was not found")
	}
	if err != nil {
		return CustomerPrincipal{}, fmt.Errorf("load local Hub preview customer: %w", err)
	}
	return principal, nil
}

func selectLocalHubPreviewConnection(hubs []CustomerHubConnection, requestedID string) (CustomerHubConnection, error) {
	requestedID = strings.TrimSpace(requestedID)
	configured := make([]CustomerHubConnection, 0, len(hubs))
	for _, hub := range hubs {
		if hub.APIKeyConfigured {
			configured = append(configured, hub)
		}
	}
	if requestedID != "" {
		for _, hub := range configured {
			if hub.PublicID == requestedID {
				return hub, nil
			}
		}
		return CustomerHubConnection{}, ErrHubNotFound
	}
	if len(configured) == 0 {
		return CustomerHubConnection{}, errors.New("local Hub preview customer has no configured Hub")
	}
	if len(configured) != 1 {
		return CustomerHubConnection{}, errors.New("multiple Hubs are configured; pass -local-hub-preview-hub")
	}
	return configured[0], nil
}

func writeLocalHubPreviewSnapshot(snapshot LocalHubPreviewSnapshot, destination string) error {
	destination = strings.TrimSpace(destination)
	if destination == "" {
		return errors.New("local Hub preview snapshot destination is required")
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(snapshot); err != nil {
		return err
	}
	if destination == "-" {
		_, err := os.Stdout.Write(buffer.Bytes())
		return err
	}
	directory := filepath.Dir(destination)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, "."+filepath.Base(destination)+".tmp-*")
	if err != nil {
		return err
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(buffer.Bytes()); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryName, destination); err != nil {
		return err
	}
	return os.Chmod(destination, 0o600)
}

func loadLocalHubPreviewSnapshot(destination string) (*LocalHubPreviewSnapshot, error) {
	destination = strings.TrimSpace(destination)
	if destination == "" {
		return nil, nil
	}
	payload, err := os.ReadFile(destination)
	if err != nil {
		return nil, fmt.Errorf("read local Hub preview snapshot: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var snapshot LocalHubPreviewSnapshot
	if err := decoder.Decode(&snapshot); err != nil {
		return nil, fmt.Errorf("decode local Hub preview snapshot: %w", err)
	}
	if err := ensureSingleJSONValue(decoder); err != nil {
		return nil, err
	}
	if err := validateLocalHubPreviewSnapshot(snapshot); err != nil {
		return nil, err
	}
	normalized, err := normalizeLocalHubPreviewSnapshot(snapshot)
	if err != nil {
		return nil, err
	}
	return &normalized, nil
}

func ensureSingleJSONValue(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("local Hub preview snapshot has trailing JSON data")
		}
		return fmt.Errorf("decode local Hub preview snapshot: %w", err)
	}
	return nil
}

func validateLocalHubPreviewSnapshot(snapshot LocalHubPreviewSnapshot) error {
	if snapshot.Version != 1 && snapshot.Version != localHubPreviewVersion {
		return fmt.Errorf("unsupported local Hub preview snapshot version %d", snapshot.Version)
	}
	if snapshot.GeneratedAt.IsZero() {
		return errors.New("local Hub preview snapshot generation time is missing")
	}
	if len(snapshot.HubStatus.Hubs) == 0 && (snapshot.Hub.HubType == "" || snapshot.Hub.Status == "" || snapshot.Hub.ObservedAt.IsZero() || snapshot.Hub.Available < 0 || snapshot.Hub.AccountConcurrency < 1) {
		return errors.New("local Hub preview snapshot Hub data is incomplete")
	}
	for _, item := range snapshot.HubStatus.Hubs {
		if item.HubID == "" || item.HubType == "" || item.State == "" {
			return errors.New("local Hub preview snapshot Hub status is incomplete")
		}
	}
	return nil
}

func normalizeLocalHubPreviewSnapshot(snapshot LocalHubPreviewSnapshot) (LocalHubPreviewSnapshot, error) {
	if err := validateLocalHubPreviewSnapshot(snapshot); err != nil {
		return LocalHubPreviewSnapshot{}, err
	}
	snapshot.Version = localHubPreviewVersion
	if strings.TrimSpace(snapshot.Notice) == "" {
		snapshot.Notice = "本机只读预览：使用脱敏 Hub 状态数据，不连接生产数据库或线上 Hub。"
	}
	if len(snapshot.HubStatus.Hubs) > 0 {
		selectedID := strings.TrimSpace(snapshot.HubStatus.SelectedHubID)
		selected := snapshot.HubStatus.Hubs[0]
		if selectedID != "" {
			for _, item := range snapshot.HubStatus.Hubs {
				if item.HubID == selectedID {
					selected = item
					break
				}
			}
		} else {
			selectedID = selected.HubID
		}
		snapshot.HubStatus.SelectedHubID = selectedID
		for index := range snapshot.HubStatus.Hubs {
			snapshot.HubStatus.Hubs[index].LivePushEnabled = snapshot.HubStatus.Hubs[index].HubID == selectedID
		}
		if snapshot.Hub.HubType == "" {
			available := 0
			if selected.SchedulableAccounts != nil {
				available = int(maxInt64(*selected.SchedulableAccounts))
			}
			snapshot.Hub = LocalHubPreviewHub{
				HubID: selected.HubID, Label: selected.Label, HubType: selected.HubType,
				AccountConcurrency: selected.AccountConcurrency, Available: available,
				ObservedAt: derefTime(selected.ObservedAt, snapshot.GeneratedAt), Status: selected.State,
				Approximate: selected.Approximate, LivePushEnabled: selected.LivePushEnabled,
				Usage: selected.Usage, Supply: selected.Supply,
			}
		}
	}
	if len(snapshot.Hubs) == 0 {
		snapshot.Hubs = []localHubPreviewHubSummary{{
			HubID: snapshot.Hub.HubID, HubType: snapshot.Hub.HubType, Label: snapshot.Hub.Label,
			APIKeyConfigured: true, AccountConcurrency: snapshot.Hub.AccountConcurrency,
			LivePushEnabled: snapshot.Hub.LivePushEnabled, LivePushAllowed: false,
			LastValidationStatus: snapshot.Hub.Status, UpdatedAt: snapshot.GeneratedAt.UTC(),
		}}
	}
	if snapshot.Dashboard.AutoReplenish.ExecutionMode == "" {
		snapshot.Dashboard.AutoReplenish.ExecutionMode = "preview"
	}
	if snapshot.Dashboard.AutoReplenish.HubID == "" {
		snapshot.Dashboard.AutoReplenish.HubID = snapshot.HubStatus.SelectedHubID
	}
	if len(snapshot.Dashboard.AutoReplenish.TargetHubIDs) == 0 && snapshot.Dashboard.AutoReplenish.HubID != "" {
		snapshot.Dashboard.AutoReplenish.TargetHubIDs = []string{snapshot.Dashboard.AutoReplenish.HubID}
	}
	return snapshot, nil
}

func maxInt64(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}

func derefTime(value *time.Time, fallback time.Time) time.Time {
	if value != nil && !value.IsZero() {
		return value.UTC()
	}
	return fallback.UTC()
}

func loadLocalHubPreviewForListen(host, destination string) (*LocalHubPreviewSnapshot, error) {
	if strings.TrimSpace(destination) == "" {
		return nil, nil
	}
	if !localHubPreviewListenHost(host) {
		return nil, errors.New("local Hub preview only permits 127.0.0.1, ::1, or localhost")
	}
	absoluteDestination, err := filepath.Abs(destination)
	if err != nil {
		return nil, err
	}
	return loadLocalHubPreviewSnapshot(absoluteDestination)
}

func localHubPreviewListenHost(host string) bool {
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func localHubPreviewRequestAllowed(r *http.Request) bool {
	if r == nil {
		return false
	}
	requestHost := strings.TrimSpace(r.Host)
	host := requestHost
	if parsedHost, _, err := net.SplitHostPort(requestHost); err == nil {
		host = parsedHost
	} else if strings.Count(requestHost, ":") == 1 {
		return false
	}
	if !localHubPreviewListenHost(host) {
		return false
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.Trim(strings.TrimSpace(r.RemoteAddr), "[]")
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type localHubPreviewPayload struct {
	LocalPreview bool                        `json:"local_preview"`
	Notice       string                      `json:"notice"`
	Dashboard    LocalHubPreviewDashboard    `json:"dashboard"`
	Hubs         []localHubPreviewHubSummary `json:"hubs"`
	HubStatus    LocalHubPreviewStatus       `json:"hub_status"`
	HubPreview   LocalHubPreviewHub          `json:"hub_preview"`
}

type localHubPreviewHubSummary struct {
	HubID                string    `json:"hub_id"`
	HubType              string    `json:"hub_type"`
	Label                string    `json:"label"`
	APIKeyConfigured     bool      `json:"api_key_configured"`
	AccountConcurrency   int       `json:"account_concurrency"`
	LivePushEnabled      bool      `json:"live_push_enabled"`
	LivePushAllowed      bool      `json:"live_push_allowed"`
	LastValidationStatus string    `json:"last_validation_status"`
	UpdatedAt            time.Time `json:"updated_at"`
}

func newLocalHubPreviewPayload(snapshot LocalHubPreviewSnapshot) localHubPreviewPayload {
	updatedAt := snapshot.GeneratedAt.UTC()
	normalized, err := normalizeLocalHubPreviewSnapshot(snapshot)
	if err == nil {
		snapshot = normalized
	}
	if len(snapshot.Hubs) == 0 {
		snapshot.Hubs = []localHubPreviewHubSummary{{
			HubID: snapshot.Hub.HubID, HubType: snapshot.Hub.HubType, Label: snapshot.Hub.Label,
			APIKeyConfigured: true, AccountConcurrency: snapshot.Hub.AccountConcurrency,
			LivePushEnabled: snapshot.Hub.LivePushEnabled, LivePushAllowed: false,
			LastValidationStatus: snapshot.Hub.Status, UpdatedAt: updatedAt,
		}}
	}
	if len(snapshot.HubStatus.Hubs) == 0 {
		available := int64(snapshot.Hub.Available)
		item := CustomerHubStatus{HubID: snapshot.Hub.HubID, HubType: snapshot.Hub.HubType, Label: snapshot.Hub.Label,
			LivePushEnabled: snapshot.Hub.LivePushEnabled, State: snapshot.Hub.Status, ObservedAt: timePtr(snapshot.Hub.ObservedAt),
			SchedulableAccounts: &available, AccountConcurrency: snapshot.Hub.AccountConcurrency,
			Approximate: snapshot.Hub.Approximate, Usage: snapshot.Hub.Usage, Supply: snapshot.Hub.Supply,
			MonitorGroupConfigured: true}
		snapshot.HubStatus = LocalHubPreviewStatus{Hubs: []CustomerHubStatus{item}, SelectedHubID: snapshot.Hub.HubID, LiveReadEnabled: true}
	}
	return localHubPreviewPayload{
		LocalPreview: true,
		Notice:       "本机只读预览：快照只含脱敏的 Hub 容量汇总；页面内所有写操作均已禁用。",
		Dashboard:    snapshot.Dashboard,
		Hubs: []localHubPreviewHubSummary{{
			HubID: "local-preview", HubType: snapshot.Hub.HubType, Label: "脱敏容量快照",
			APIKeyConfigured: true, AccountConcurrency: snapshot.Hub.AccountConcurrency,
			LastValidationStatus: snapshot.Hub.Status, UpdatedAt: updatedAt,
		}},
		HubStatus:  snapshot.HubStatus,
		HubPreview: snapshot.Hub,
	}
}

func newLocalHubPreviewPayloadV2(snapshot LocalHubPreviewSnapshot) localHubPreviewPayload {
	normalized, err := normalizeLocalHubPreviewSnapshot(snapshot)
	if err != nil {
		normalized = snapshot
	}
	if len(normalized.Hubs) == 0 {
		normalized.Hubs = []localHubPreviewHubSummary{{
			HubID: normalized.Hub.HubID, HubType: normalized.Hub.HubType, Label: normalized.Hub.Label,
			APIKeyConfigured: true, AccountConcurrency: normalized.Hub.AccountConcurrency,
			LivePushEnabled: normalized.Hub.LivePushEnabled, LivePushAllowed: false,
			LastValidationStatus: normalized.Hub.Status, UpdatedAt: normalized.GeneratedAt.UTC(),
		}}
	}
	if len(normalized.HubStatus.Hubs) == 0 {
		available := int64(normalized.Hub.Available)
		normalized.HubStatus = LocalHubPreviewStatus{
			Hubs: []CustomerHubStatus{{
				HubID: normalized.Hub.HubID, HubType: normalized.Hub.HubType, Label: normalized.Hub.Label,
				LivePushEnabled: normalized.Hub.LivePushEnabled, State: normalized.Hub.Status,
				ObservedAt: timePtr(normalized.Hub.ObservedAt), SchedulableAccounts: &available,
				AccountConcurrency: normalized.Hub.AccountConcurrency, Approximate: normalized.Hub.Approximate,
				Usage: normalized.Hub.Usage, Supply: normalized.Hub.Supply, MonitorGroupConfigured: true,
			}},
			SelectedHubID: normalized.Hub.HubID, LiveReadEnabled: true,
		}
	}
	return localHubPreviewPayload{
		LocalPreview: true, Notice: normalized.Notice, Dashboard: normalized.Dashboard,
		Hubs: normalized.Hubs, HubStatus: normalized.HubStatus, HubPreview: normalized.Hub,
	}
}
