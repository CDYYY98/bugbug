package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCustomerHubStatusJSONIsSanitized(t *testing.T) {
	now := time.Date(2026, time.August, 15, 10, 30, 0, 0, time.UTC)
	zero := int64(0)
	item := CustomerHubStatus{
		HubID:                  "hub_public_status",
		HubType:                "sub2api",
		Label:                  "production hub",
		State:                  "healthy",
		ObservedAt:             &now,
		SchedulableAccounts:    &zero,
		AccountConcurrency:     20,
		ConfiguredCapacity:     &zero,
		Approximate:            false,
		MonitorGroupConfigured: true,
	}

	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"hub_id": true, "hub_type": true, "label": true, "state": true,
		"observed_at": true, "schedulable_accounts": true, "account_concurrency": true,
		"configured_capacity": true, "approximate": true, "error_code": true,
		"monitor_group_configured": true,
	}
	for field := range fields {
		if !allowed[field] {
			t.Fatalf("Hub status exposed unapproved field %q: %s", field, raw)
		}
	}
	for _, forbidden := range []string{
		"base_url", "api_key", "api_key_cipher", "admin_password", "group_ids",
		"monitor_group_id", "workspace", "email", "account", "raw_response", "note",
	} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Fatalf("Hub status exposed sensitive field %q: %s", forbidden, raw)
		}
	}
	if got := string(fields["schedulable_accounts"]); got != "0" {
		t.Fatalf("zero schedulable accounts must remain visible, got %s", got)
	}
	if got := string(fields["configured_capacity"]); got != "0" {
		t.Fatalf("zero configured capacity must remain visible, got %s", got)
	}
}

func TestCustomerHubStatusErrorCodeMapping(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", want: ""},
		{name: "deadline", err: context.DeadlineExceeded, want: "timeout"},
		{name: "url timeout", err: &url.Error{Op: "Get", URL: "https://hub.example.test", Err: context.DeadlineExceeded}, want: "timeout"},
		{name: "configuration sentinel", err: fmt.Errorf("invalid config: %w", ErrCustomerHub), want: "configuration_error"},
		{name: "missing saved sub2 monitor group", err: errors.New(errSub2MonitorGroupNotReady), want: "monitor_group_required"},
		{name: "management unauthorized", err: &CustomerHubManagementError{Operation: "capacity", StatusCode: http.StatusUnauthorized}, want: "unauthorized"},
		{name: "management forbidden", err: &CustomerHubManagementError{Operation: "capacity", StatusCode: http.StatusForbidden}, want: "forbidden"},
		{name: "management not found", err: &CustomerHubManagementError{Operation: "capacity", StatusCode: http.StatusNotFound}, want: "not_found"},
		{name: "management rate limit", err: &CustomerHubManagementError{Operation: "capacity", StatusCode: http.StatusTooManyRequests}, want: "rate_limited"},
		{name: "management protocol", err: &CustomerHubManagementError{Operation: "capacity", StatusCode: http.StatusUnprocessableEntity}, want: "protocol_error"},
		{name: "legacy 429", err: errors.New("hub capacity http_429"), want: "rate_limited"},
		{name: "malformed response", err: errors.New("invalid JSON response from Hub"), want: "protocol_error"},
		{name: "key decrypt", err: errors.New("decrypt Hub API key failed"), want: "configuration_error"},
		{name: "generic transport", err: errors.New("dial tcp: connection refused"), want: "hub_unavailable"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := customerHubStatusErrorCode(test.err); got != test.want {
				t.Fatalf("customerHubStatusErrorCode(%v)=%q want %q", test.err, got, test.want)
			}
		})
	}
}

func TestSnapshotCustomerHubReadOnlyCapacityDoesNotCreateSub2MonitorGroup(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 15, 11, 0, 0, 0, time.UTC)

	t.Run("missing saved group fails before a remote request", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			calls.Add(1)
			http.Error(w, "monitoring must not discover or create a group", http.StatusInternalServerError)
		}))
		defer server.Close()

		adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
			HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-status-secret",
		}, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := snapshotCustomerHubReadOnlyCapacity(t.Context(), adapter, now); customerHubStatusErrorCode(err) != "monitor_group_required" {
			t.Fatalf("missing monitor group error=%v code=%q", err, customerHubStatusErrorCode(err))
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("missing saved monitor group made %d remote requests; monitoring must not discover/create one", got)
		}
	})

	t.Run("saved group uses only the account list GET", func(t *testing.T) {
		var capacityReads atomic.Int32
		var forbiddenCalls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodGet && request.URL.Path == sub2HealthPath && request.URL.Query().Get("group") == "17" {
				capacityReads.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"pages":1}}`))
				return
			}
			forbiddenCalls.Add(1)
			http.Error(w, "monitoring must not list or create groups", http.StatusMethodNotAllowed)
		}))
		defer server.Close()

		adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
			HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-status-secret", MonitorGroupID: 17,
		}, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := snapshotCustomerHubReadOnlyCapacity(t.Context(), adapter, now)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Available != 0 {
			t.Fatalf("available=%d want 0", snapshot.Available)
		}
		if got := capacityReads.Load(); got != 1 || forbiddenCalls.Load() != 0 {
			t.Fatalf("capacity_reads=%d forbidden_calls=%d; status sampling must not touch groups", got, forbiddenCalls.Load())
		}
	})
}

func TestCustomerHubStatusSnapshotDistinguishesZeroCapacityFromFailure(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 15, 11, 30, 0, 0, time.UTC)

	t.Run("zero is a valid healthy measurement", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.Method != http.MethodGet || request.URL.Path != cpaAuthFilesPath {
				t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
			}
			_, _ = w.Write([]byte(`{"total":0}`))
		}))
		defer server.Close()

		adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
			HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-status-secret",
		}, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := snapshotCustomerHubReadOnlyCapacity(t.Context(), adapter, now)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Available != 0 {
			t.Fatalf("available=%d want 0", snapshot.Available)
		}
		capacity := customerHubConfiguredCapacity(snapshot.Available, 7)
		if capacity == nil || *capacity != 0 {
			t.Fatalf("zero capacity must be represented by a non-nil zero, got %v", capacity)
		}
	})

	t.Run("Hub failure does not become a zero", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		}))
		defer server.Close()

		adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
			HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-status-secret",
		}, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := snapshotCustomerHubReadOnlyCapacity(t.Context(), adapter, now); err == nil {
			t.Fatal("failed Hub response must not be converted into a zero-capacity sample")
		} else if code := customerHubStatusErrorCode(err); code != "hub_unavailable" {
			t.Fatalf("failed Hub error code=%q want hub_unavailable; err=%v", code, err)
		}
	})
}

func TestCustomerHubStatusTenantIsolationAndRBAC(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))
	t.Setenv("CODEXFLOW_HUB_LIVE_READ", "1")

	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Microsecond)
	repository := NewCustomerRepository(database)
	ownerA := mustCreateCustomerHubStatusTestCustomer(t, repository, "status-tenant-a", now)
	ownerB := mustCreateCustomerHubStatusTestCustomer(t, repository, "status-tenant-b", now.Add(time.Second))

	hubA := mustCreateCustomerHubStatusTestHub(t, repository, ownerA, "tenant-a", "tenant-a-status-secret", now)
	hubB := mustCreateCustomerHubStatusTestHub(t, repository, ownerB, "tenant-b", "tenant-b-status-secret", now)
	zero := int64(0)
	targetA, err := repository.loadCustomerHubStatusTarget(ctx, ownerA, hubA.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	targetB, err := repository.loadCustomerHubStatusTarget(ctx, ownerB, hubB.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.saveCustomerHubStatus(ctx, targetA, customerHubStatusSample{
		State: "healthy", ObservedAt: now, SchedulableAccounts: &zero,
		AccountConcurrency: 7, ConfiguredCapacity: &zero,
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := repository.saveCustomerHubStatus(ctx, targetB, customerHubStatusSample{
		State: "unavailable", ObservedAt: now, AccountConcurrency: 11, ErrorCode: "unauthorized",
	}, now); err != nil {
		t.Fatal(err)
	}

	itemsA, err := repository.ListCustomerHubStatuses(ctx, ownerA, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(itemsA) != 1 || itemsA[0].HubID != hubA.PublicID || itemsA[0].State != "healthy" ||
		itemsA[0].SchedulableAccounts == nil || *itemsA[0].SchedulableAccounts != 0 ||
		itemsA[0].ConfiguredCapacity == nil || *itemsA[0].ConfiguredCapacity != 0 {
		t.Fatalf("tenant A statuses=%#v", itemsA)
	}
	if _, err := repository.loadCustomerHubStatusTarget(ctx, ownerA, hubB.PublicID); !errors.Is(err, ErrHubNotFound) {
		t.Fatalf("tenant A loaded tenant B Hub: %v", err)
	}
	itemsB, err := repository.ListCustomerHubStatuses(ctx, ownerB, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(itemsB) != 1 || itemsB[0].HubID != hubB.PublicID || itemsB[0].State != "unavailable" ||
		itemsB[0].SchedulableAccounts != nil || itemsB[0].ConfiguredCapacity != nil || itemsB[0].ErrorCode != "unauthorized" {
		t.Fatalf("tenant B statuses=%#v", itemsB)
	}

	viewer := mustCreateCustomerHubStatusTestViewer(t, database, ownerA, now)
	token, err := repository.CreateSession(ctx, viewer, now)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{customers: repository}
	readRequest := httptest.NewRequest(http.MethodGet, "/api/customer/hub-status", nil)
	readRequest.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	readResponse := httptest.NewRecorder()
	server.customerHubStatus(readResponse, readRequest)
	if readResponse.Code != http.StatusOK {
		t.Fatalf("viewer status read code=%d body=%s", readResponse.Code, readResponse.Body.String())
	}
	for _, secret := range []string{"tenant-a-status-secret", "https://tenant-a.example.invalid/private-path", hubB.PublicID} {
		if strings.Contains(readResponse.Body.String(), secret) {
			t.Fatalf("viewer status response leaked %q: %s", secret, readResponse.Body.String())
		}
	}

	refreshRequest := httptest.NewRequest(http.MethodPost, "/api/customer/hubs/"+hubA.PublicID+"/status/refresh", nil)
	refreshRequest.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	refreshResponse := httptest.NewRecorder()
	server.customerRefreshHubStatus(refreshResponse, refreshRequest)
	if refreshResponse.Code != http.StatusForbidden {
		t.Fatalf("viewer status refresh code=%d body=%s", refreshResponse.Code, refreshResponse.Body.String())
	}
	if !customerHubManager(ownerA) || !customerHubManager(CustomerPrincipal{Role: "customer_operator"}) || customerHubManager(viewer) {
		t.Fatalf("unexpected Hub role matrix owner=%v operator=%v viewer=%v", customerHubManager(ownerA), customerHubManager(CustomerPrincipal{Role: "customer_operator"}), customerHubManager(viewer))
	}
}

func mustCreateCustomerHubStatusTestCustomer(t *testing.T, repository *CustomerRepository, suffix string, now time.Time) CustomerPrincipal {
	t.Helper()
	principal, err := repository.CreateCustomer(t.Context(), CreateCustomerInput{
		OrganizationName: "Hub status " + suffix,
		Login:            suffix + "-owner",
		Email:            suffix + "@example.test",
		DisplayName:      "Hub status " + suffix,
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return principal
}

func mustCreateCustomerHubStatusTestHub(t *testing.T, repository *CustomerRepository, principal CustomerPrincipal, label, apiKey string, now time.Time) CustomerHubConnection {
	t.Helper()
	hub, err := repository.UpsertHubConnection(t.Context(), principal, CustomerHubUpsertInput{
		HubType:            "cpa",
		Label:              label,
		BaseURL:            "https://" + label + ".example.invalid/private-path",
		APIKey:             apiKey,
		AccountConcurrency: 7,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return hub
}

func mustCreateCustomerHubStatusTestViewer(t *testing.T, database *SupplyPostgres, owner CustomerPrincipal, now time.Time) CustomerPrincipal {
	t.Helper()
	userID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	viewer := CustomerPrincipal{
		UserID:             userID,
		OrganizationID:     owner.OrganizationID,
		OrganizationPublic: owner.OrganizationPublic,
		OrganizationName:   owner.OrganizationName,
		Account:            "status-viewer-a",
		Email:              "status-viewer-a@example.test",
		DisplayName:        "Status viewer",
		Role:               "customer_viewer",
		EmailVerified:      true,
	}
	if _, err := database.pool.Exec(t.Context(), `
		INSERT INTO customer_users(
			id, organization_id, email_normalized, login_normalized, display_name,
			password_hash, role_code, status, email_verified_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,'active',$8,$8,$8)`,
		viewer.UserID, viewer.OrganizationID, viewer.Email, viewer.Account, viewer.DisplayName,
		"test-password-hash-not-used", viewer.Role, now.UTC()); err != nil {
		t.Fatal(err)
	}
	return viewer
}
