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
const localHubPreviewVersion = 1

type LocalHubPreviewSnapshot struct {
	Version     int                `json:"version"`
	GeneratedAt time.Time          `json:"generated_at"`
	Hub         LocalHubPreviewHub `json:"hub"`
}

type LocalHubPreviewHub struct {
	HubType            string    `json:"hub_type"`
	AccountConcurrency int       `json:"account_concurrency"`
	Available          int       `json:"available"`
	ObservedAt         time.Time `json:"observed_at"`
	Status             string    `json:"status"`
	Note               string    `json:"note"`
	Approximate        bool      `json:"approximate"`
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
	snapshot, err := snapshotLocalHubPreviewCapacity(ctx, adapter, now)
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
	return LocalHubPreviewSnapshot{
		Version:     localHubPreviewVersion,
		GeneratedAt: now.UTC(),
		Hub: LocalHubPreviewHub{
			HubType: config.HubType, AccountConcurrency: concurrency, Available: snapshot.Available,
			ObservedAt: snapshot.ObservedAt, Status: snapshot.Status, Note: note, Approximate: snapshot.Approximate,
		},
	}, nil
}

// snapshotLocalHubPreviewCapacity avoids the normal Sub2 monitor-group
// bootstrap path. A preview must never create a group or write the resulting
// ID back to the customer configuration just to observe capacity.
func snapshotLocalHubPreviewCapacity(ctx context.Context, adapter *CustomerHubHTTPAdapter, now time.Time) (CustomerHubCapacitySnapshot, error) {
	if adapter == nil {
		return CustomerHubCapacitySnapshot{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType == "sub2api" {
		if adapter.config.MonitorGroupID <= 0 {
			return CustomerHubCapacitySnapshot{}, errors.New("local Hub preview requires an existing Sub2 monitor group; refusing to create one")
		}
		return adapter.snapshotSub2Capacity(ctx, now, 0)
	}
	return adapter.SnapshotCapacity(ctx, now, 0)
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
	return &snapshot, nil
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
	if snapshot.Version != localHubPreviewVersion {
		return fmt.Errorf("unsupported local Hub preview snapshot version %d", snapshot.Version)
	}
	if snapshot.GeneratedAt.IsZero() {
		return errors.New("local Hub preview snapshot generation time is missing")
	}
	if snapshot.Hub.HubType == "" || snapshot.Hub.Status == "" || snapshot.Hub.ObservedAt.IsZero() || snapshot.Hub.Available < 0 || snapshot.Hub.AccountConcurrency < 1 {
		return errors.New("local Hub preview snapshot Hub data is incomplete")
	}
	return nil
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
	Dashboard    struct{}                    `json:"dashboard"`
	Hubs         []localHubPreviewHubSummary `json:"hubs"`
	HubPreview   LocalHubPreviewHub          `json:"hub_preview"`
}

type localHubPreviewHubSummary struct {
	HubID                string    `json:"hub_id"`
	HubType              string    `json:"hub_type"`
	Label                string    `json:"label"`
	APIKeyConfigured     bool      `json:"api_key_configured"`
	AccountConcurrency   int       `json:"account_concurrency"`
	LastValidationStatus string    `json:"last_validation_status"`
	UpdatedAt            time.Time `json:"updated_at"`
}

func newLocalHubPreviewPayload(snapshot LocalHubPreviewSnapshot) localHubPreviewPayload {
	updatedAt := snapshot.GeneratedAt.UTC()
	return localHubPreviewPayload{
		LocalPreview: true,
		Notice:       "本机只读预览：快照只含脱敏的 Hub 容量汇总；页面内所有写操作均已禁用。",
		Dashboard:    struct{}{},
		Hubs: []localHubPreviewHubSummary{{
			HubID: "local-preview", HubType: snapshot.Hub.HubType, Label: "脱敏容量快照",
			APIKeyConfigured: true, AccountConcurrency: snapshot.Hub.AccountConcurrency,
			LastValidationStatus: snapshot.Hub.Status, UpdatedAt: updatedAt,
		}},
		HubPreview: snapshot.Hub,
	}
}
