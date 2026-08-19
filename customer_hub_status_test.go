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

type customerHubStatusTargetScannerFunc func(dest ...any) error

func (scan customerHubStatusTargetScannerFunc) Scan(dest ...any) error {
	return scan(dest...)
}

func TestCustomerHubStatusJSONIsSanitized(t *testing.T) {
	now := time.Date(2026, time.August, 15, 10, 30, 0, 0, time.UTC)
	zero := int64(0)
	usageRequests := int64(17)
	usageTokens := int64(123456)
	coverageUntil := now.Add(6 * time.Hour)
	item := CustomerHubStatus{
		HubID:                  "hub_public_status",
		HubType:                "sub2api",
		Label:                  "production hub",
		LivePushEnabled:        true,
		State:                  "healthy",
		ObservedAt:             &now,
		SchedulableAccounts:    &zero,
		AccountConcurrency:     20,
		ConfiguredCapacity:     &zero,
		ExpiredAccounts:        1,
		ExpiryOverrideAccounts: 2,
		NonNormalAccounts:      3,
		TemporarilyUnavailable: 4,
		UnknownExpiryAccounts:  5,
		ExpiringWithin24Hours:  6,
		CoverageUntilAt:        &coverageUntil,
		CoverageWatermark:      2,
		UsageObservedAt:        &now,
		UsageWindowStart:       &now,
		UsageWindowEnd:         &coverageUntil,
		UsageRequestCount:      &usageRequests,
		UsageTokenConsumed:     &usageTokens,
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
		"hub_id": true, "hub_type": true, "label": true, "live_push_enabled": true, "state": true,
		"observed_at": true, "schedulable_accounts": true, "account_concurrency": true,
		"configured_capacity": true,
		"expired_accounts":    true, "expiry_override_accounts": true, "non_normal_accounts": true,
		"temporarily_unavailable_accounts": true, "unknown_expiry_accounts": true, "expiring_within_24_hours": true,
		"coverage_until_at": true, "coverage_watermark": true, "coverage_horizon_open_ended": true,
		"coverage_horizon_unknown": true, "coverage_below_watermark": true,
		"usage_observed_at": true, "usage_window_start": true, "usage_window_end": true,
		"usage_request_count": true, "usage_token_consumed": true,
		"monitor_interval_seconds": true, "approximate": true, "error_code": true,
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

func TestCustomerHubCoverageFromExpiry(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	soon := now.Add(time.Hour)
	later := now.Add(3 * time.Hour)

	tests := []struct {
		name      string
		snapshot  CustomerHubCapacitySnapshot
		watermark int
		until     *time.Time
		open      bool
		unknown   bool
		below     bool
	}{
		{
			name:      "at low watermark is immediately below coverage",
			snapshot:  CustomerHubCapacitySnapshot{NormalAvailable: 2, NormalExpiryTimes: []time.Time{soon, later}},
			watermark: 2,
			below:     true,
		},
		{
			name: "uses chronological expiry and combines the same instant",
			snapshot: CustomerHubCapacitySnapshot{
				NormalAvailable:   3,
				NormalExpiryTimes: []time.Time{later, soon, later},
			},
			watermark: 1,
			until:     &later,
		},
		{
			name: "non-expiring normal seat leaves coverage open ended",
			snapshot: CustomerHubCapacitySnapshot{
				NormalAvailable:           2,
				NormalExpiryTimes:         []time.Time{soon},
				NonExpiringNormalAccounts: 1,
				SupplyHorizonOpenEnded:    true,
			},
			watermark: 0,
			open:      true,
		},
		{
			name: "unknown account expiry disables prediction",
			snapshot: CustomerHubCapacitySnapshot{
				NormalAvailable:      3,
				NormalExpiryTimes:    []time.Time{soon, later, later},
				SupplyHorizonUnknown: true,
			},
			watermark: 1,
			unknown:   true,
		},
		{
			name: "approximate parsing disables prediction",
			snapshot: CustomerHubCapacitySnapshot{
				NormalAvailable:   3,
				NormalExpiryTimes: []time.Time{soon, later, later},
				Approximate:       true,
			},
			watermark: 1,
			unknown:   true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			until, open, unknown, below := customerHubCoverageFromExpiry(test.snapshot, test.watermark)
			if (until == nil) != (test.until == nil) || (until != nil && !until.Equal(*test.until)) {
				t.Fatalf("coverage until=%v, want %v", until, test.until)
			}
			if open != test.open || unknown != test.unknown || below != test.below {
				t.Fatalf("coverage flags open=%v unknown=%v below=%v, want %v/%v/%v", open, unknown, below, test.open, test.unknown, test.below)
			}
		})
	}
}

func TestCustomerHubStatusStaleAfterHonorsConfiguredMonitorInterval(t *testing.T) {
	floor := customerHubStatusRoundTimeout + customerHubStatusRequestTimeout
	if got := customerHubStatusStaleAfter(5); got != floor {
		t.Fatalf("five-second monitor stale delay=%s want floor %s", got, floor)
	}
	if got, want := customerHubStatusStaleAfter(60), 3*time.Minute; got != want {
		t.Fatalf("minute monitor stale delay=%s want %s", got, want)
	}
	if got := customerHubStatusStaleAfter(0); got != floor {
		t.Fatalf("zero monitor interval must use the sampler floor, got %s want %s", got, floor)
	}
}

func TestCustomerHubUsageDueHonorsPerHubOneMinuteReadLimit(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	if !customerHubUsageDue(nil, now) {
		t.Fatal("first usage read must be due")
	}
	checked := now
	if customerHubUsageDue(&checked, now.Add(customerHubUsageSampleInterval-time.Nanosecond)) {
		t.Fatal("usage must not be read more often than once per minute")
	}
	if !customerHubUsageDue(&checked, now.Add(customerHubUsageSampleInterval)) {
		t.Fatal("usage read must be due at the one-minute boundary")
	}
}

func TestCustomerHubProjectionDueLimitsLargeJSONPersistence(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	if !customerHubProjectionDue(nil, now) {
		t.Fatal("first projection was not due")
	}
	checkedAt := now.Add(-customerHubProjectionInterval + time.Second)
	if customerHubProjectionDue(&checkedAt, now) {
		t.Fatal("projection became due before the persistence interval")
	}
	checkedAt = now.Add(-customerHubProjectionInterval)
	if !customerHubProjectionDue(&checkedAt, now) {
		t.Fatal("projection was not due at the persistence interval")
	}
}

func TestCustomerHubExplicitDisabledScanDue(t *testing.T) {
	tests := []struct {
		name          string
		hubType       string
		projectionDue bool
		want          bool
	}{
		{name: "CPA between projection samples", hubType: "cpa", want: true},
		{name: "CPA projection sample", hubType: "CPA", projectionDue: true, want: true},
		{name: "Sub2 between projection samples", hubType: "sub2api", want: false},
		{name: "Sub2 projection sample", hubType: "sub2api", projectionDue: true, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := customerHubExplicitDisabledScanDue(test.hubType, test.projectionDue); got != test.want {
				t.Fatalf("due=%v want %v", got, test.want)
			}
		})
	}
}

func TestScanCustomerHubStatusTargetKeepsCooldownState(t *testing.T) {
	lastExecution := time.Date(2026, time.August, 16, 11, 55, 0, 0, time.UTC)
	scanner := customerHubStatusTargetScannerFunc(func(dest ...any) error {
		if len(dest) != 24 {
			t.Fatalf("scan destinations=%d want 24", len(dest))
		}
		*dest[2].(*string) = "hub-selected"
		*dest[6].(*bool) = true
		*dest[7].(*bool) = true
		*dest[8].(*int) = 1
		*dest[9].(*int) = 4
		*dest[13].(*int) = 30
		*dest[14].(*bool) = true
		*dest[15].(*int) = 10
		*dest[22].(*int) = 15
		*dest[23].(**time.Time) = &lastExecution
		return nil
	})
	var target customerHubStatusTarget
	if err := scanCustomerHubStatusTarget(scanner, &target); err != nil {
		t.Fatal(err)
	}
	if !target.PolicySettings.Enabled || target.PolicySettings.CooldownMinutes != 15 ||
		target.PolicySettings.LastExecutionAt == nil || !target.PolicySettings.LastExecutionAt.Equal(lastExecution) {
		t.Fatalf("scanned policy=%+v", target.PolicySettings)
	}
}

func TestSnapshotCustomerHubPolicyUtilizationIsProjectionLimitedAndSelectedOnly(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	var fail atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != sub2ConcurrencyPath {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
		}
		calls.Add(1)
		if fail.Load() {
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"active":8,"capacity":10}}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-admin-api-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	settings := CustomerAutoReplenishSettings{Enabled: true, UtilizationTriggerEnabled: true}
	if got := snapshotCustomerHubPolicyUtilization(t.Context(), adapter, settings, false, now); got != nil {
		t.Fatalf("non-due projection returned utilization %v", *got)
	}
	settings.Enabled = false
	if got := snapshotCustomerHubPolicyUtilization(t.Context(), adapter, settings, true, now); got != nil {
		t.Fatalf("unselected policy returned utilization %v", *got)
	}
	settings.Enabled = true
	settings.UtilizationTriggerEnabled = false
	if got := snapshotCustomerHubPolicyUtilization(t.Context(), adapter, settings, true, now); got != nil {
		t.Fatalf("disabled utilization trigger returned %v", *got)
	}
	if calls.Load() != 0 {
		t.Fatalf("guarded utilization requests=%d want 0", calls.Load())
	}

	settings.UtilizationTriggerEnabled = true
	if got := snapshotCustomerHubPolicyUtilization(t.Context(), adapter, settings, true, now); got == nil || *got != 80 {
		t.Fatalf("sampled utilization=%v want 80", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("due utilization requests=%d want 1", calls.Load())
	}
	fail.Store(true)
	if got := snapshotCustomerHubPolicyUtilization(t.Context(), adapter, settings, true, now); got != nil {
		t.Fatalf("failed utilization endpoint returned %v", *got)
	}
	if calls.Load() != 2 {
		t.Fatalf("failed utilization requests=%d want 2", calls.Load())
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

	t.Run("unsampled CPA is not a measured zero", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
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
		if snapshot.CurrentAvailable != nil {
			t.Fatalf("unsampled current=%v", snapshot.CurrentAvailable)
		}
		sample := customerHubStatusSample{AccountConcurrency: 7}
		if snapshot.CurrentAvailable != nil {
			available := int64(*snapshot.CurrentAvailable)
			sample.SchedulableAccounts = &available
			sample.ConfiguredCapacity = customerHubConfiguredCapacity(*snapshot.CurrentAvailable, 7)
		}
		if sample.SchedulableAccounts != nil || sample.ConfiguredCapacity != nil {
			t.Fatalf("unsampled CPA must not display zero capacity, got accounts=%v capacity=%v", sample.SchedulableAccounts, sample.ConfiguredCapacity)
		}
	})

	t.Run("CPA does not treat a list outage as measured capacity", func(t *testing.T) {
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
		snapshot, err := snapshotCustomerHubReadOnlyCapacity(t.Context(), adapter, now)
		if err != nil {
			t.Fatalf("unsampled CPA must not fail closed on unused list HTTP: %v", err)
		}
		if snapshot.CurrentAvailable != nil {
			t.Fatalf("unsampled current=%v must not become a measured value", snapshot.CurrentAvailable)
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
	legacyHub, err := repository.UpsertHubConnection(ctx, ownerA, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "tenant-a-legacy-admin-password",
		BaseURL: "https://tenant-a-legacy.example.invalid", APIKey: "temporary-admin-api-key",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	legacyPasswordCipher, _, err := sealCustomerSecret("legacy-password-must-not-be-used")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET api_key_cipher=NULL, api_key_fingerprint='',
		    admin_email=$1, admin_password_cipher=$2
		WHERE public_id=$3 AND organization_id=$4`,
		"legacy@example.test", legacyPasswordCipher, legacyHub.PublicID, ownerA.OrganizationID); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	targetA, err := repository.loadCustomerHubStatusTarget(ctx, ownerA, hubA.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	legacyTarget, err := repository.loadCustomerHubStatusTarget(ctx, ownerA, legacyHub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	if legacyTarget.APIKeyConfigured {
		t.Fatal("legacy admin email/password must not make a Hub eligible for status sampling")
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
	var tenantAStatus, legacyStatus *CustomerHubStatus
	for index := range itemsA {
		switch itemsA[index].HubID {
		case hubA.PublicID:
			tenantAStatus = &itemsA[index]
		case legacyHub.PublicID:
			legacyStatus = &itemsA[index]
		}
	}
	if len(itemsA) != 2 || tenantAStatus == nil || tenantAStatus.State != "healthy" ||
		tenantAStatus.SchedulableAccounts == nil || *tenantAStatus.SchedulableAccounts != 0 ||
		tenantAStatus.ConfiguredCapacity == nil || *tenantAStatus.ConfiguredCapacity != 0 {
		t.Fatalf("tenant A statuses=%#v", itemsA)
	}
	if legacyStatus == nil || legacyStatus.State != "not_configured" || legacyStatus.ErrorCode != "hub_not_configured" {
		t.Fatalf("legacy admin-only status=%#v", legacyStatus)
	}
	dueTargets, err := repository.listCustomerHubStatusTargets(ctx, now.Add(-time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(dueTargets) != 0 {
		t.Fatalf("legacy admin-only Hub entered scheduled sampling: %#v", dueTargets)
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

func TestCustomerHubStatusProjectionPersistenceIsRateLimited(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))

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
	owner := mustCreateCustomerHubStatusTestCustomer(t, repository, "projection-rate-limit", now)
	hub := mustCreateCustomerHubStatusTestHub(t, repository, owner, "projection-rate-limit", "projection-rate-limit-key", now)
	target, err := repository.loadCustomerHubStatusTarget(ctx, owner, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	usage := &CustomerHubTokenTrend{
		State:       "ready",
		Scope:       "hub_instance",
		ObservedAt:  now,
		WindowStart: now.Add(-time.Hour),
		WindowEnd:   now,
		Granularity: "hour",
		SampleHours: 1,
		Confidence:  "exact",
		Points: []CustomerHubTokenTrendPoint{{
			BucketAt: now.Add(-time.Hour),
			Requests: 1,
		}},
	}
	supply := &CustomerHubSupplyForecast{
		State:        "ready",
		ObservedAt:   now,
		AvailableNow: 1,
		Confidence:   "exact",
		Reason:       "expiry_curve_ready",
		Points: []CustomerHubSupplyPoint{{
			At:                  now,
			SchedulableAccounts: 1,
		}},
	}
	if err := repository.saveCustomerHubStatus(ctx, target, customerHubStatusSample{
		State: "healthy", ObservedAt: now, SchedulableAccounts: &zero,
		AccountConcurrency: 7, ConfiguredCapacity: &zero,
		ProjectionCheckedAt: &now, UsageTrend: usage, Supply: supply,
	}, now); err != nil {
		t.Fatal(err)
	}

	var initialUsage, initialSupply string
	var initialProjection time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT usage_json::text, supply_json::text, projection_checked_at
		FROM customer_hub_status_latest
		WHERE hub_connection_id=$1::uuid`, target.ConnectionID).Scan(
		&initialUsage, &initialSupply, &initialProjection,
	); err != nil {
		t.Fatal(err)
	}

	nextSampleAt := now.Add(5 * time.Second)
	if err := repository.saveCustomerHubStatus(ctx, target, customerHubStatusSample{
		State: "healthy", ObservedAt: nextSampleAt, SchedulableAccounts: &zero,
		AccountConcurrency: 7, ConfiguredCapacity: &zero,
	}, nextSampleAt); err != nil {
		t.Fatal(err)
	}

	var currentUsage, currentSupply string
	var currentProjection time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT usage_json::text, supply_json::text, projection_checked_at
		FROM customer_hub_status_latest
		WHERE hub_connection_id=$1::uuid`, target.ConnectionID).Scan(
		&currentUsage, &currentSupply, &currentProjection,
	); err != nil {
		t.Fatal(err)
	}
	if currentUsage != initialUsage || currentSupply != initialSupply {
		t.Fatalf("non-projection status update replaced persisted curves: usage changed=%v supply changed=%v",
			currentUsage != initialUsage, currentSupply != initialSupply)
	}
	if !currentProjection.Equal(initialProjection) {
		t.Fatalf("projection_checked_at=%s want %s", currentProjection, initialProjection)
	}
}

func TestCustomerHubStatusRoundSamplesSub2AdminAPIKeyHub(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_MASTER_KEY", fmt.Sprintf("%064x", 0))
	t.Setenv("CODEXFLOW_HUB_LIVE_READ", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")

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
	future := now.Add(24 * time.Hour).Unix()
	var capacityReads atomic.Int32
	var disabledReads atomic.Int32
	var usageReads atomic.Int32
	var cleanupReads atomic.Int32
	var hubPublicID string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == fmt.Sprintf("%s/%d", sub2GroupsPath, 917):
			writeSub2Monitor402TestGroup(t, w, hubPublicID, 917, "")
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath && request.URL.Query().Get("group") == "917" && request.URL.Query().Get("sort_by") == "id":
			cleanupReads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"items": []any{}, "total": 0, "page": 1, "page_size": 20, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath && request.URL.Query().Get("group") != "":
			if request.Header.Get("Authorization") != "" {
				t.Errorf("capacity request unexpectedly used Authorization=%q", request.Header.Get("Authorization"))
			}
			if request.Header.Get("x-api-key") != "status-round-admin-api-key" {
				t.Errorf("capacity API key=%q", request.Header.Get("x-api-key"))
			}
			if request.URL.Query().Get("group") != "917" {
				t.Errorf("capacity monitor group=%q", request.URL.Query().Get("group"))
			}
			capacityReads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"items": []any{map[string]any{
					"status": "active", "schedulable": true, "auto_pause_on_expired": true, "expires_at": future,
				}},
				"total": 1, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			if request.Header.Get("Authorization") != "" {
				t.Errorf("disabled scan unexpectedly used Authorization=%q", request.Header.Get("Authorization"))
			}
			if request.Header.Get("x-api-key") != "status-round-admin-api-key" {
				t.Errorf("disabled scan API key=%q", request.Header.Get("x-api-key"))
			}
			query := request.URL.Query()
			if query.Get("page") != "1" || query.Get("page_size") != "20" ||
				query.Get("sort_by") != "id" || query.Get("sort_order") != "asc" {
				t.Errorf("disabled scan query=%s", request.URL.RawQuery)
			}
			disabledReads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"items": []any{}, "total": 0, "page": 1, "page_size": 20, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path == sub2UsageOverviewPath:
			if request.URL.Query().Get("group_id") != "917" || request.URL.Query().Get("time_range") != "1h" || request.URL.Query().Get("platform") != "openai" {
				t.Errorf("usage query=%s", request.URL.RawQuery)
			}
			usageReads.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"request_count_total": 17,
				"token_consumed":      123456,
				"start_time":          now.Add(-time.Hour).Unix(),
				"end_time":            now.Unix(),
			}})
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	repository := NewCustomerRepository(database)
	owner := mustCreateCustomerHubStatusTestCustomer(t, repository, "status-round-admin-api-key", now)
	if _, err := repository.UpsertHubConnection(ctx, owner, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "status-round-missing-api-key", BaseURL: server.URL,
	}, now); !errors.Is(err, ErrCustomerHub) {
		t.Fatalf("Sub2 Hub without admin API key error=%v, want ErrCustomerHub", err)
	}
	hub, err := repository.UpsertHubConnection(ctx, owner, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "status-round-admin-api-key", BaseURL: server.URL,
		APIKey: "status-round-admin-api-key", AccountConcurrency: 4,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	hubPublicID = hub.PublicID
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_hub_connections
		SET monitor_group_id=$1, monitor_group_name=$2,
		    admin_email='legacy@example.test', admin_password_cipher=$3
		WHERE public_id=$4 AND organization_id=$5`,
		917, "codexflow-monitor-status-round", []byte("legacy-password-cipher-must-not-be-read"), hub.PublicID, owner.OrganizationID); err != nil {
		t.Fatal(err)
	}

	processed, err := repository.ProcessCustomerHubStatusRound(ctx, now, 10, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if processed != 1 {
		t.Fatalf("processed=%d want 1", processed)
	}
	if got := capacityReads.Load(); got != 1 {
		t.Fatalf("capacity reads=%d want 1", got)
	}
	if got := disabledReads.Load(); got != 0 {
		t.Fatalf("B-ID-02: Sub2 sampler disabled scans=%d want 0", got)
	}
	if got := usageReads.Load(); got != 1 {
		t.Fatalf("usage reads=%d want 1", got)
	}
	if got := cleanupReads.Load(); got != 1 {
		t.Fatalf("402 cleanup reads=%d want 1", got)
	}

	items, err := repository.ListCustomerHubStatuses(ctx, owner, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].State != "healthy" || items[0].SchedulableAccounts == nil || *items[0].SchedulableAccounts != 1 ||
		items[0].ConfiguredCapacity == nil || *items[0].ConfiguredCapacity != 4 ||
		items[0].UsageRequestCount == nil || *items[0].UsageRequestCount != 17 ||
		items[0].UsageTokenConsumed == nil || *items[0].UsageTokenConsumed != 123456 ||
		items[0].ErrorCode != "" {
		t.Fatalf("status items=%#v", items)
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

func TestCustomerHubLiveReadAllowedInheritsLivePushUnlessExplicitlyDisabled(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_HUB_LIVE_READ", "")
	if !customerHubLiveReadAllowed() {
		t.Fatal("live status reads must inherit the enabled live-push gate")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_READ", "0")
	if customerHubLiveReadAllowed() {
		t.Fatal("explicit live-read disable must override live push")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_READ", "1")
	if !customerHubLiveReadAllowed() {
		t.Fatal("explicit live-read enable must be allowed")
	}
}
