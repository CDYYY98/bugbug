package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestMigrateSub2ProxyFailoverBatchClearsOnlyMatchedDeadProxy(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var mu sync.Mutex
	cleared := false
	detailChecked := false
	putCount := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "admin-key" {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2HealthPath && r.URL.Query().Get("page") != "":
			mu.Lock()
			firstProxy := any(float64(77))
			if cleared {
				firstProxy = nil
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"items": []map[string]any{
					{"id": 101, "email": "one@example.test", "workspace_id": "ws-one", "proxy_id": firstProxy},
					{"id": 102, "email": "two@example.test", "workspace_id": "ws-two", "proxy_id": 88},
				},
				"total": 2, "pages": 1,
			}})
		case r.Method == http.MethodPut && r.URL.Path == sub2HealthPath+"/101":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if proxyID, ok := payload["proxy_id"].(float64); !ok || proxyID != 0 {
				t.Fatalf("clear payload = %#v, want proxy_id=0", payload)
			}
			mu.Lock()
			cleared = true
			putCount++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"message":"success"}`))
		case r.Method == http.MethodGet && r.URL.Path == sub2HealthPath+"/101":
			mu.Lock()
			if !detailChecked {
				detailChecked = true
				mu.Unlock()
				_, _ = w.Write([]byte(`{"code":0,"data":{"id":101,"email":"one@example.test","workspace_id":"ws-one","proxy_id":77}}`))
				return
			}
			isCleared := cleared
			mu.Unlock()
			if !isCleared {
				t.Fatal("account was verified before the proxy clear completed")
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":101,"email":"one@example.test","workspace_id":"ws-one","proxy_id":null}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "admin-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	job := &sub2ProxyFailoverJob{ID: "job-1", PrimaryProxyID: 77, FallbackMode: "direct"}
	result := (&CustomerRepository{}).migrateSub2ProxyFailoverBatch(t.Context(), adapter, job, []sub2ProxyFailoverCandidate{
		{Email: "one@example.test", WorkspaceID: "ws-one", DeliveryID: "delivery-1"},
		{Email: "two@example.test", WorkspaceID: "ws-two", DeliveryID: "delivery-2"},
	})
	if result.Err != nil || result.Migrated != 1 || result.Skipped != 1 || result.Failed != 0 || result.Unresolved {
		t.Fatalf("migration result = %#v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if !cleared || putCount != 1 {
		t.Fatalf("cleared=%v put_count=%d", cleared, putCount)
	}
}

func TestSub2ProxyFailoverRequiresExplicitProxyField(t *testing.T) {
	direct := CustomerHubAccountHealth{ProxyIDPresent: true}
	if !sub2ProxyFailoverProxyMatches(direct, nil) {
		t.Fatal("explicit proxy_id=null must verify direct routing")
	}
	if sub2ProxyFailoverProxyMatches(CustomerHubAccountHealth{}, nil) {
		t.Fatal("missing proxy_id field must not verify direct routing")
	}
}

func TestParseSub2ProxyIDFieldFailsClosedOnInvalidValue(t *testing.T) {
	if proxyID, present := parseSub2ProxyIDField(map[string]any{}); present || proxyID != nil {
		t.Fatalf("missing proxy_id = (%v, %v), want (nil, false)", proxyID, present)
	}
	if proxyID, present := parseSub2ProxyIDField(map[string]any{"proxy_id": nil}); !present || proxyID != nil {
		t.Fatalf("null proxy_id = (%v, %v), want (nil, true)", proxyID, present)
	}
	if proxyID, present := parseSub2ProxyIDField(map[string]any{"proxy_id": float64(0)}); !present || proxyID != nil {
		t.Fatalf("zero proxy_id = (%v, %v), want (nil, true)", proxyID, present)
	}
	proxyID, present := parseSub2ProxyIDField(map[string]any{"proxy_id": "dead"})
	if present || proxyID != nil {
		t.Fatalf("invalid proxy_id = (%v, %v), want (nil, false)", proxyID, present)
	}
	proxyID, present = parseSub2ProxyIDField(map[string]any{"proxy_id": "77"})
	if !present || proxyID == nil || *proxyID != 77 {
		t.Fatalf("string proxy_id = (%v, %v), want (77, true)", proxyID, present)
	}
}

func TestSub2ProxyFailoverManagementPauseClassifies401And403(t *testing.T) {
	if !sub2ProxyFailoverManagementPause(&CustomerHubManagementError{StatusCode: http.StatusUnauthorized}) {
		t.Fatal("401 must pause failover")
	}
	if !sub2ProxyFailoverManagementPause(&CustomerHubManagementError{StatusCode: http.StatusForbidden}) {
		t.Fatal("403 must pause failover")
	}
	if sub2ProxyFailoverManagementPause(&CustomerHubManagementError{StatusCode: http.StatusBadGateway}) {
		t.Fatal("502 should remain retryable")
	}
}

func TestSub2ProxyFailoverSuccessResetsFailureSequenceOnPostgres(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "proxy-failover-reset", 100_000)
	ctx := context.Background()
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	proxyID := int64(707)
	if err := repository.observeSub2ProxyFailure(ctx, principal.OrganizationID, config.InternalID, hub.PublicID, proxyID, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := repository.observeSub2ProxyFailure(ctx, principal.OrganizationID, config.InternalID, hub.PublicID, proxyID, nil, now.Add(sub2ProxyFailoverObservationGap+time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := repository.observeSub2ProxySuccess(ctx, principal.OrganizationID, config.InternalID, proxyID, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var state string
	var failureCount int
	if err := database.pool.QueryRow(ctx, `
		SELECT state, failure_count
		FROM customer_sub2_proxy_failovers
		WHERE organization_id=$1 AND hub_id=$2 AND primary_proxy_id=$3
		ORDER BY created_at DESC LIMIT 1`, principal.OrganizationID, config.InternalID, proxyID).Scan(&state, &failureCount); err != nil {
		t.Fatal(err)
	}
	if state != "completed" || failureCount != 2 {
		t.Fatalf("recovered observation state=%s failures=%d", state, failureCount)
	}
	if err := repository.observeSub2ProxyFailure(ctx, principal.OrganizationID, config.InternalID, hub.PublicID, proxyID, nil, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var activeCount, activeFailures int
	if err := database.pool.QueryRow(ctx, `
		SELECT count(*), COALESCE(max(failure_count), 0)
		FROM customer_sub2_proxy_failovers
		WHERE organization_id=$1 AND hub_id=$2 AND primary_proxy_id=$3
		  AND state IN ('observing','queued','running','retryable')`, principal.OrganizationID, config.InternalID, proxyID).Scan(&activeCount, &activeFailures); err != nil {
		t.Fatal(err)
	}
	if activeCount != 1 || activeFailures != 1 {
		t.Fatalf("new failure sequence active=%d failures=%d", activeCount, activeFailures)
	}
}
