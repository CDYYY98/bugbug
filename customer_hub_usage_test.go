package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func serveSub2UsageSnapshotAPIForUsageTests(w http.ResponseWriter, request *http.Request) bool {
	if request.Method != http.MethodGet {
		return false
	}
	switch request.URL.Path {
	case sub2DashboardSnapshotV2Path, sub2DashboardTrendPath:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"trend": []any{}}})
		return true
	default:
		return false
	}
}

func TestSnapshotSub2CapacityBuildsUsageAndSupplyCurves(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	expiresSoon := now.Add(15 * time.Minute).Unix()
	expiresLater := now.Add(2 * time.Hour).Unix()
	expired := now.Add(-time.Minute).Unix()
	var accountPages atomic.Int32
	var usageReads atomic.Int32

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("x-api-key") != "sub2-secret" {
			t.Fatalf("missing Sub2 x-api-key on %s", request.URL.Path)
		}
		if serveSub2MonitorGroupAPI(w, request) {
			return
		}
		switch request.URL.Path {
		case sub2HealthPath:
			accountPages.Add(1)
			query := request.URL.Query()
			if query.Get("group") != "12" || query.Get("status") != "active" || query.Get("page_size") != "100" {
				t.Fatalf("capacity query=%s", request.URL.RawQuery)
			}
			if query.Get("monitor_group_id") != "" {
				t.Fatalf("capacity query used unsupported monitor_group_id: %s", request.URL.RawQuery)
			}
			items := []any{}
			if query.Get("page") == "1" {
				items = []any{
					map[string]any{"status": "active", "schedulable": true, "expires_at": expiresSoon},
					map[string]any{"status": "inactive", "schedulable": true, "expires_at": expiresLater},
					map[string]any{"status": "active", "schedulable": true, "expires_at": expired},
					map[string]any{"status": "active", "schedulable": false, "expires_at": expiresLater},
				}
			} else if query.Get("page") == "2" {
				items = []any{
					map[string]any{"status": "active", "schedulable": true, "expires_at": expiresLater},
				}
			} else {
				t.Fatalf("unexpected capacity page %q", query.Get("page"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"items": items, "total": 5, "pages": 2,
			}})
		case sub2DashboardSnapshotV2Path:
			usageReads.Add(1)
			query := request.URL.Query()
			for key, want := range map[string]string{
				"granularity": "hour", "timezone": "UTC",
				"include_stats": "false", "include_trend": "true",
				"include_model_stats": "false", "include_group_stats": "false",
				"include_users_trend": "false",
			} {
				if got := query.Get(key); got != want {
					t.Fatalf("usage query %s=%q want %q; raw=%s", key, got, want, request.URL.RawQuery)
				}
			}
			for _, forbidden := range []string{"group", "group_id", "monitor_group_id"} {
				if query.Get(forbidden) != "" {
					t.Fatalf("Hub-wide usage query must not include %s: %s", forbidden, request.URL.RawQuery)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"granularity": "hour",
				"trend": []any{
					map[string]any{
						"date":     now.Add(-time.Hour).Truncate(time.Hour).Format("2006-01-02 15:04"),
						"requests": 3, "input_tokens": 100, "output_tokens": 40,
						"cache_creation_tokens": 10, "cache_read_tokens": 5, "total_tokens": 999999,
					},
					map[string]any{
						"date":     now.Truncate(time.Hour).Format("2006-01-02 15:04"),
						"requests": 5, "input_tokens": 200, "output_tokens": 100,
						"cache_creation_tokens": 20, "cache_read_tokens": 10, "total_tokens": 1,
					},
				},
			}})
		default:
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
		}
	}))
	defer server.Close()

	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-secret", MonitorGroupID: 12,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Available != 2 || snapshot.CurrentAvailable == nil || *snapshot.CurrentAvailable != 2 {
		t.Fatalf("capacity snapshot=%#v", snapshot)
	}
	if snapshot.NormalAvailable != 2 || len(snapshot.NormalExpiryTimes) != 2 || snapshot.SupplyHorizonUnknown {
		t.Fatalf("normal capacity breakdown=%#v", snapshot)
	}
	if snapshot.Approximate {
		t.Fatal("complete active account expiry data must be exact")
	}
	if snapshot.UsageTrend == nil || len(snapshot.UsageTrend.Points) != 2 {
		t.Fatalf("usage trend=%#v", snapshot.UsageTrend)
	}
	if got := snapshot.UsageTrend.Points[0].TotalTokens; got != 155 {
		t.Fatalf("first total_tokens=%d want component sum 155", got)
	}
	if got := snapshot.UsageTrend.CurrentHourTokens; got != 330 {
		t.Fatalf("current hour tokens=%d want component sum 330", got)
	}
	if snapshot.SupplyForecast == nil || snapshot.SupplyForecast.State != "ready" ||
		snapshot.SupplyForecast.ProjectedSchedulableAtLead == nil || *snapshot.SupplyForecast.ProjectedSchedulableAtLead != 1 {
		t.Fatalf("supply forecast=%#v", snapshot.SupplyForecast)
	}
	if accountPages.Load() != 2 || usageReads.Load() != 1 {
		t.Fatalf("account pages=%d usage reads=%d", accountPages.Load(), usageReads.Load())
	}
}

func TestSnapshotSub2CapacityUsageFallbackIsNarrow(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var fallbackReads atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if serveSub2MonitorGroupAPI(w, request) {
					return
				}
				switch request.URL.Path {
				case sub2HealthPath:
					_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"pages":1}}`))
				case sub2DashboardSnapshotV2Path:
					w.WriteHeader(status)
				case sub2DashboardTrendPath:
					fallbackReads.Add(1)
					if request.URL.Query().Get("granularity") != "hour" {
						t.Fatalf("fallback query=%s", request.URL.RawQuery)
					}
					_, _ = w.Write([]byte(`{"data":{"trend":[],"granularity":"hour"}}`))
				default:
					t.Fatalf("unexpected %s", request.URL.Path)
				}
			}))
			defer server.Close()
			adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
				HubType: "sub2api", BaseURL: server.URL, APIKey: "key", MonitorGroupID: 12,
			}, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if fallbackReads.Load() != 1 || snapshot.UsageTrend == nil || snapshot.UsageTrend.Reason != "no_usage_samples" {
				t.Fatalf("fallback reads=%d usage=%#v", fallbackReads.Load(), snapshot.UsageTrend)
			}
		})
	}
}

func TestSnapshotSub2CapacityDoesNotFallbackOnAuthOrServerErrors(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	for _, status := range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var fallbackReads atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if serveSub2MonitorGroupAPI(w, request) {
					return
				}
				switch request.URL.Path {
				case sub2HealthPath:
					_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"pages":1}}`))
				case sub2DashboardSnapshotV2Path:
					w.WriteHeader(status)
				case sub2DashboardTrendPath:
					fallbackReads.Add(1)
				default:
					t.Fatalf("unexpected %s", request.URL.Path)
				}
			}))
			defer server.Close()
			adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
				HubType: "sub2api", BaseURL: server.URL, APIKey: "key", MonitorGroupID: 12,
			}, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute); err == nil || !strings.Contains(err.Error(), "http_") {
				t.Fatalf("usage status %d error=%v", status, err)
			}
			if fallbackReads.Load() != 0 {
				t.Fatalf("status %d unexpectedly used fallback", status)
			}
		})
	}
}

func TestSnapshotSub2CapacityMissingExpiryCannotPredictSupply(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if serveSub2MonitorGroupAPI(w, request) || serveSub2UsageSnapshotAPIForUsageTests(w, request) {
			return
		}
		if request.URL.Path != sub2HealthPath {
			t.Fatalf("unexpected %s", request.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"items": []any{
				map[string]any{"status": "active", "schedulable": true, "expires_at": now.Add(time.Hour).Unix()},
				map[string]any{"status": "active", "schedulable": true},
			},
			"total": 2, "pages": 1,
		}})
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "key", MonitorGroupID: 12,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.CurrentAvailable == nil || *snapshot.CurrentAvailable != 1 || !snapshot.Approximate ||
		snapshot.NormalAvailable != 1 || snapshot.UnknownExpiryAccounts != 1 || !snapshot.SupplyHorizonUnknown {
		t.Fatalf("snapshot=%#v", snapshot)
	}
	if snapshot.SupplyForecast == nil || snapshot.SupplyForecast.State != "unknown" ||
		snapshot.SupplyForecast.ProjectedSchedulableAtLead != nil {
		t.Fatalf("incomplete expiry must not produce an ETA: %#v", snapshot.SupplyForecast)
	}
}

func TestSnapshotSub2CapacityForWorkerBootstrapsLegacyMonitorGroup(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	var persistedID atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if serveSub2MonitorGroupAPI(w, request) {
			return
		}
		if request.Method != http.MethodGet || request.URL.Path != sub2HealthPath {
			t.Fatalf("unexpected worker request %s %s", request.Method, request.URL.Path)
		}
		if request.URL.Query().Get("group") != "12" {
			t.Fatalf("worker capacity group=%q want 12", request.URL.Query().Get("group"))
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"pages":1}}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_legacy_worker", BaseURL: server.URL, APIKey: "key",
		PersistMonitorGroup: func(_ context.Context, groupID int, _ string) error {
			persistedID.Store(int32(groupID))
			return nil
		},
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.snapshotSub2CapacityForWorker(t.Context(), now, 30*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if persistedID.Load() != 12 || adapter.config.MonitorGroupID != 12 {
		t.Fatalf("monitor group persisted=%d adapter=%d", persistedID.Load(), adapter.config.MonitorGroupID)
	}
	if snapshot.SupplyForecast == nil || snapshot.SupplyForecast.State != "ready" {
		t.Fatalf("worker snapshot=%#v", snapshot)
	}
}

func TestSnapshotSub2CapacityRejectsExcessivePagination(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if serveSub2MonitorGroupAPI(w, request) {
			return
		}
		if request.URL.Path != sub2HealthPath {
			t.Fatalf("usage must not be read after invalid pagination: %s", request.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":100100,"pages":1001}}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "key", MonitorGroupID: 12,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute); err == nil || !strings.Contains(err.Error(), "safety limit") {
		t.Fatalf("pagination error=%v", err)
	}
}

func TestCPASnapshotMarksUsageAndSupplyUnsupported(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		t.Fatalf("unexpected %s %s", request.Method, request.URL.Path)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "cpa", BaseURL: server.URL, APIKey: "key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.CurrentAvailable != nil {
		t.Fatalf("unsampled current=%v", snapshot.CurrentAvailable)
	}
	if snapshot.UsageTrend == nil || snapshot.UsageTrend.State != "unsupported" ||
		snapshot.SupplyForecast == nil || snapshot.SupplyForecast.State != "unsupported" {
		t.Fatalf("CPA snapshot=%#v", snapshot)
	}
}
