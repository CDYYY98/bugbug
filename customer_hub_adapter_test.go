package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSub2HTTPAdapterImportMatchesObservedContract(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.July, 31, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-sub2", "item-1", "identity-1", "first@example.com", "workspace-first", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if r.URL.Path == sub2HealthPath+"/123" {
			switch r.Method {
			case http.MethodGet:
				_, _ = w.Write([]byte(`{"data":{"id":123,"group_ids":[7,8]}}`))
			case http.MethodPut:
				_, _ = w.Write([]byte(`{"data":{"id":123}}`))
			default:
				t.Fatalf("account method = %s", r.Method)
			}
			return
		}
		if r.URL.Path != sub2ImportPath {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s", r.Method)
		}
		if r.Header.Get("x-api-key") != "sub2-secret" {
			t.Fatalf("x-api-key missing")
		}
		if r.Header.Get("Idempotency-Key") == "" {
			t.Fatalf("idempotency key missing")
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload["concurrency"].(float64) != 77 || payload["priority"].(float64) != 4 || payload["load_factor"].(float64) != 81 || payload["update_existing"].(bool) != false || payload["confirm_mixed_channel_risk"].(bool) != true {
			t.Fatalf("unexpected payload flags: %#v", payload)
		}
		if _, exists := payload["schedulable"]; exists {
			t.Fatalf("import JSON must not send schedulable: %#v", payload)
		}
		credentialExtras, ok := payload["credential_extras"].(map[string]any)
		if !ok {
			t.Fatalf("credential_extras = %#v", payload["credential_extras"])
		}
		modelMapping, ok := credentialExtras["model_mapping"].(map[string]any)
		if !ok || len(modelMapping) != 2 || modelMapping["gpt-5.6-sol"] != "gpt-5.6-sol" || modelMapping["gpt-5.4"] != "gpt-5.4" {
			t.Fatalf("model mapping = %#v", credentialExtras)
		}
		extra, ok := payload["extra"].(map[string]any)
		if !ok || extra["openai_passthrough"] != true || extra["openai_long_context_billing_enabled"] != true {
			t.Fatalf("extra = %#v", payload["extra"])
		}
		wantName := "Team Sub2 一小时--1小时--workspace"
		if payload["name"] != wantName {
			t.Fatalf("unexpected account name: got=%v want=%q", payload["name"], wantName)
		}
		groups := payload["group_ids"].([]any)
		if len(groups) != 3 || int(groups[0].(float64)) != 7 || int(groups[1].(float64)) != 8 || int(groups[2].(float64)) != 12 {
			t.Fatalf("unexpected groups: %#v", groups)
		}
		content := payload["content"].(string)
		var flattened map[string]any
		if err := json.Unmarshal([]byte(content), &flattened); err != nil {
			t.Fatalf("content is not valid flat JSON: %v", err)
		}
		if flattened["email"] != "first@example.com" || flattened["chatgpt_account_id"] != "workspace-first" {
			t.Fatalf("unexpected flattened identity: %#v", flattened)
		}
		if flattened["access_token"] == "" || flattened["refresh_token"] != "refresh-first" || flattened["id_token"] != "id-first" {
			t.Fatalf("unexpected flattened credentials: %#v", flattened)
		}
		for _, forbidden := range []string{"credentials", "session_token", "expires_at", "extra", "disabled"} {
			if _, exists := flattened[forbidden]; exists {
				t.Fatalf("flattened content forwarded forbidden key %q: %#v", forbidden, flattened)
			}
		}
		_, _ = w.Write([]byte(`{"created":1,"updated":0,"failed":0,"account_id":123}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_adapter_contract", BaseURL: server.URL, APIKey: "sub2-secret",
		GroupIDs: []int{7, 8}, MonitorGroupID: 12, AccountConcurrency: 77, AccountPriority: 4,
		AccountLoadFactor: 81, ImportModels: []string{"gpt-5.6-sol", "gpt-5.4"}, OpenAIPassthrough: true,
		OpenAILongContextBillingEnabled: true,
		UpdateExisting:                  false,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-sub2", DeliveryItemID: item.ID, IdempotencyKey: "idem-sub2", Item: item})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.ExternalReference == "" || receipt.AccountID != 123 {
		t.Fatalf("receipt = %#v", receipt)
	}
}

func TestSub2HTTPAdapterImportsWhenMonitorGroupIsUnavailable(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 15, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-sub2-monitor-unavailable", "item-monitor-unavailable", "identity-monitor-unavailable", "monitor-unavailable@example.com", "workspace-monitor-unavailable", 1, now)
	var importCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case sub2GroupsAllPath:
			http.Error(w, "monitor group temporarily unavailable", http.StatusBadGateway)
		case sub2ImportPath:
			importCalls.Add(1)
			_, _ = w.Write([]byte(`{"created":1,"updated":0,"failed":0,"account_id":321}`))
		default:
			if serveSub2MonitorGroupAPI(w, r) {
				return
			}
			if strings.HasPrefix(r.URL.Path, sub2HealthPath+"/321") {
				_, _ = w.Write([]byte(`{"data":{"id":321}}`))
				return
			}
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_monitor_unavailable", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	results, err := RunSupplyImportBatch(t.Context(), adapter, item.OrderID, []SupplyDeliveryItem{item}, 1, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].State != supplyOperationSucceeded {
		t.Fatalf("result = %#v, want succeeded import without monitor group", results)
	}
	if got := importCalls.Load(); got != 1 {
		t.Fatalf("import calls = %d, want 1", got)
	}
}

func TestSub2HTTPAdapterRejectsImportWhenMonitorGroupPrivacyCannotBeEnforced(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 15, 1, 30, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-sub2-monitor-public", "item-monitor-public", "identity-monitor-public", "monitor-public@example.com", "workspace-monitor-public", 1, now)
	name := sub2MonitorGroupNameForHub("hub_monitor_public")
	description := sub2MonitorGroupDescriptionForHub("hub_monitor_public")
	var importCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsPath+"/12":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": 12, "name": name, "description": description, "is_exclusive": false,
			}})
		case r.Method == http.MethodPut && r.URL.Path == sub2GroupsPath+"/12":
			http.Error(w, "privacy update unavailable", http.StatusBadGateway)
		case r.Method == http.MethodPost && r.URL.Path == sub2ImportPath:
			importCalls.Add(1)
			_, _ = w.Write([]byte(`{"created":1,"updated":0,"failed":0,"account_id":322}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_monitor_public", BaseURL: server.URL, APIKey: "sub2-secret",
		MonitorGroupID: 12, MonitorGroupName: name,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Import(t.Context(), SupplyImportOperation{
		OrderID: item.OrderID, DeliveryItemID: item.ID, IdempotencyKey: "idem-monitor-public", Item: item,
	})
	if !errors.Is(err, ErrSub2MonitorGroupUnavailable) {
		t.Fatalf("error=%v, want retryable monitor-group error", err)
	}
	if got := importCalls.Load(); got != 0 {
		t.Fatalf("import calls=%d, want 0 before privacy is confirmed", got)
	}
}

func TestSub2HTTPAdapterRejectsHTTP200WithFailedImport(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 1, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-sub2-failed", "item-1", "identity-1", "failed@example.com", "workspace-failed", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		_, _ = w.Write([]byte(`{"created":0,"updated":0,"failed":1}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", HubID: "hub_adapter_failed", BaseURL: server.URL, APIKey: "sub2-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-sub2-failed", DeliveryItemID: item.ID, IdempotencyKey: "idem-sub2-failed", Item: item})
	if err == nil || !strings.Contains(err.Error(), "failed=1") {
		t.Fatalf("HTTP 200 failed import was not rejected: %v", err)
	}
}

func TestSub2HTTPAdapterImportConflictCountsAsSuccess(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 17, 8, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-sub2-conflict", "item-conflict", "identity-conflict", "conflict@example.com", "workspace-conflict", 1, now)
	var extraCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == sub2ImportPath {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":409,"message":"account already exists","account_id":777}`))
			return
		}
		extraCalls.Add(1)
		t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_adapter_conflict", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := adapter.Import(t.Context(), SupplyImportOperation{
		OrderID: "order-sub2-conflict", DeliveryItemID: item.ID, IdempotencyKey: "idem-sub2-conflict", Item: item,
	})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.ExternalReference == "" || receipt.AccountID != 777 {
		t.Fatalf("409 receipt = %#v", receipt)
	}
	if extraCalls.Load() != 0 {
		t.Fatal("409 must not rename, enable, or list accounts")
	}
}

func TestSub2HTTPAdapterRenamesUpdatedAccount(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 2, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-sub2-update", "item-update", "identity-update", "legacy@example.com", "workspace-update", 1, now)
	wantName := "Team Sub2 一小时--1小时--workspace"
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == sub2ImportPath:
			_, _ = w.Write([]byte(`{"data":{"created":0,"updated":1,"failed":0,"items":[{"account_id":321}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == sub2HealthPath+"/321":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": 321, "group_ids": []int{9}}})
		case r.Method == http.MethodPut && r.URL.Path == sub2HealthPath+"/321":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if _, hasGroups := payload["group_ids"]; hasGroups {
				_, _ = w.Write([]byte(`{"data":{"id":321,"name":"ok"}}`))
				return
			}
			if payload["name"] != wantName {
				t.Fatalf("updated account name = %v, want %q", payload["name"], wantName)
			}
			if _, exists := payload["schedulable"]; exists {
				t.Fatalf("PUT rename must not send schedulable: %#v", payload)
			}
			_, _ = w.Write([]byte(`{"data":{"id":321,"name":"ok"}}`))
		case r.Method == http.MethodPost && r.URL.Path == sub2HealthPath+"/321/recover-state":
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.Method == http.MethodPost && r.URL.Path == sub2HealthPath+"/321/schedulable":
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", HubID: "hub_adapter_updated", BaseURL: server.URL, APIKey: "sub2-secret", UpdateExisting: true}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-sub2-update", DeliveryItemID: item.ID, IdempotencyKey: "idem-sub2-update", Item: item}); err != nil {
		t.Fatal(err)
	}
	if calls < 4 {
		t.Fatalf("calls = %d, want at least import, rename, heal get, heal put", calls)
	}
}

func TestSub2HTTPAdapterRejectsUpdatedAccountWithoutID(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 2, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-sub2-update-no-id", "item-update-no-id", "identity-update-no-id", "legacy-no-id@example.com", "workspace-update-no-id", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		_, _ = w.Write([]byte(`{"data":{"created":0,"updated":1,"failed":0}}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", HubID: "hub_adapter_updated_missing_id", BaseURL: server.URL, APIKey: "sub2-secret", UpdateExisting: true}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-sub2-update-no-id", DeliveryItemID: item.ID, IdempotencyKey: "idem-sub2-update-no-id", Item: item})
	if err == nil || !errors.Is(err, ErrSupplyOperationUncertain) || !strings.Contains(err.Error(), "account_id") {
		t.Fatalf("missing updated account_id error = %v", err)
	}
}

func TestForceEnableSub2AccountRequiresRecoverState(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 17, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-recover-502", "item-recover-502", "identity-recover-502", "recover-502@example.com", "workspace-recover-502", 1, now)
	var schedulableCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/recover-state") {
			http.Error(w, "recover failed", http.StatusBadGateway)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/schedulable") {
			schedulableCalls.Add(1)
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if r.URL.Path == sub2ImportPath {
			_, _ = w.Write([]byte(`{"created":0,"updated":1,"failed":0,"account_id":321}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, sub2HealthPath+"/321") {
			_, _ = w.Write([]byte(`{"data":{"id":321,"group_ids":[12]}}`))
			return
		}
		t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", HubID: "hub_recover_502", BaseURL: server.URL, APIKey: "sub2-secret", UpdateExisting: true}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-recover-502", DeliveryItemID: item.ID, IdempotencyKey: "idem-recover-502", Item: item})
	if err == nil || !errors.Is(err, ErrSupplyOperationUncertain) || !strings.Contains(err.Error(), "recover_state") {
		t.Fatalf("recover-state 502 error = %v", err)
	}
	if schedulableCalls.Load() != 0 {
		t.Fatalf("schedulable calls = %d, want 0 after recover-state failure", schedulableCalls.Load())
	}
}

func TestForceEnableSub2AccountAllowsMissingRecoverStateEndpoint(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 17, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-recover-404", "item-recover-404", "identity-recover-404", "recover-404@example.com", "workspace-recover-404", 1, now)
	var schedulableCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/recover-state") {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/schedulable") {
			schedulableCalls.Add(1)
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if r.URL.Path == sub2ImportPath {
			_, _ = w.Write([]byte(`{"created":1,"updated":0,"failed":0,"account_id":321}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, sub2HealthPath+"/321") {
			_, _ = w.Write([]byte(`{"data":{"id":321,"group_ids":[12]}}`))
			return
		}
		t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", HubID: "hub_recover_404", BaseURL: server.URL, APIKey: "sub2-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-recover-404", DeliveryItemID: item.ID, IdempotencyKey: "idem-recover-404", Item: item}); err != nil {
		t.Fatal(err)
	}
	if schedulableCalls.Load() != 1 {
		t.Fatalf("schedulable calls = %d, want 1 when recover-state is missing", schedulableCalls.Load())
	}
}

func TestFlattenSub2AccountForImportUsesTokenIdentityAndStrictAllowlist(t *testing.T) {
	now := time.Date(2026, time.August, 1, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-flat", "item-flat", "identity-flat", "flat@example.com", "workspace-token", 1, now)
	content, err := flattenSub2AccountForImport(item.Sub2Account, item)
	if err != nil {
		t.Fatal(err)
	}
	var flattened map[string]any
	if err := json.Unmarshal([]byte(content), &flattened); err != nil {
		t.Fatal(err)
	}
	if flattened["chatgpt_account_id"] != "workspace-token" || flattened["chatgpt_user_id"] != "user-flat@example.com" {
		t.Fatalf("token identity was not used: %#v", flattened)
	}
	if flattened["plan_type"] != "team" || flattened["organization_id"] != "org-flat@example.com" {
		t.Fatalf("profile fields were not mapped: %#v", flattened)
	}
	allowed := map[string]bool{
		"access_token": true, "refresh_token": true, "id_token": true, "email": true,
		"chatgpt_account_id": true, "chatgpt_user_id": true, "organization_id": true, "plan_type": true,
	}
	for key := range flattened {
		if !allowed[key] {
			t.Fatalf("unexpected forwarded key %q in %#v", key, flattened)
		}
	}
}

func TestFlattenSub2AccountForImportRejectsIdentityMismatchWithoutLeakingToken(t *testing.T) {
	now := time.Date(2026, time.August, 1, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-mismatch", "item-mismatch", "identity-mismatch", "right@example.com", "workspace-right", 1, now)
	var account map[string]any
	if err := json.Unmarshal(item.Sub2Account, &account); err != nil {
		t.Fatal(err)
	}
	credentials := account["credentials"].(map[string]any)
	token := credentials["access_token"].(string)
	refreshToken := credentials["refresh_token"].(string)
	credentials["email"] = "wrong@example.com"
	item.Sub2Account, _ = json.Marshal(account)
	_, err := flattenSub2AccountForImport(item.Sub2Account, item)
	if err == nil || !strings.Contains(err.Error(), "email does not match") {
		t.Fatalf("mismatch error = %v", err)
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), refreshToken) {
		t.Fatalf("error leaked credential material: %v", err)
	}
}

func TestFlattenSub2AccountForImportRejectsCanonicalWorkspaceMismatch(t *testing.T) {
	now := time.Date(2026, time.August, 1, 1, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-workspace", "item-workspace", "identity-workspace", "workspace@example.com", "workspace-token", 1, now)
	item.WorkspaceID = "workspace-canonical-other"
	_, err := flattenSub2AccountForImport(item.Sub2Account, item)
	if err == nil || !strings.Contains(err.Error(), "workspace does not match") {
		t.Fatalf("workspace mismatch error = %v", err)
	}
}

func TestSub2AndCPAUseSharedDeliveryAccountName(t *testing.T) {
	now := time.Date(2026, time.August, 1, 1, 0, 0, 0, time.UTC)
	first := sub2AdapterFixtureItem(t, "order-name", "item-one", "identity-one", "shared@example.com", "aaa11111-bbbb-cccc-dddd-eeeeeeeeeeee", 1, now)
	second := sub2AdapterFixtureItem(t, "order-name", "item-two", "identity-two", "shared@example.com", "ffff2222-bbbb-cccc-dddd-eeeeeeeeeeee", 2, now)
	firstName := sub2ImportName(first.Sub2Account, first)
	secondName := sub2ImportName(second.Sub2Account, second)
	if firstName != "Team Sub2 一小时--1小时--aaa11111" {
		t.Fatalf("first name = %q", firstName)
	}
	if secondName != "Team Sub2 一小时--1小时--ffff2222" {
		t.Fatalf("second name = %q", secondName)
	}
	if firstName == secondName {
		t.Fatalf("different workspace prefixes produced the same name %q", firstName)
	}
	if got := hubDeliveryAccountName(second); got != secondName {
		t.Fatalf("shared helper mismatch: %q vs %q", got, secondName)
	}
	wantCPAStem := secondName + "--" + cpaAccountDiscriminator(second)
	if got := strings.TrimSuffix(cpaFilename([]byte(`{"email":"shared@example.com","account_id":"ffff2222-bbbb-cccc-dddd-eeeeeeeeeeee"}`), second), ".json"); got != wantCPAStem {
		t.Fatalf("CPA filename stem = %q want %q", got, wantCPAStem)
	}
}

func TestHubDeliveryAccountNameUsesFrozenSecondsAndSafeProductLabel(t *testing.T) {
	reference := time.Date(2026, time.August, 1, 1, 0, 0, 0, time.UTC)
	item := SupplyDeliveryItem{
		ProductName:      " Team / Plan ",
		WorkspaceID:      "ABCDEF12-3456-7890-abcd-ef1234567890",
		EffectiveSeconds: 3661,
		ReferenceAt:      reference,
		ExpiresAt:        reference.Add(24 * time.Hour),
	}
	if got, want := hubDeliveryAccountName(item), "Team - Plan--1小时1分钟1秒--abcdef12"; got != want {
		t.Fatalf("hubDeliveryAccountName=%q want %q", got, want)
	}
}

func TestFormatSub2ImportRemainingUsesFrozenSeconds(t *testing.T) {
	tests := map[int]string{
		0:       "已到期",
		45:      "45秒",
		50 * 60: "50分钟",
		3600:    "1小时",
		3661:    "1小时1分钟1秒",
	}
	for seconds, want := range tests {
		if got := formatSub2ImportRemaining(seconds); got != want {
			t.Fatalf("seconds=%d got=%q want=%q", seconds, got, want)
		}
	}
}

func sub2AdapterFixtureItem(t *testing.T, orderID, itemID, identityID, email, workspaceID string, ordinal int, now time.Time) SupplyDeliveryItem {
	t.Helper()
	token := supplyUploadTestJWT(t, map[string]any{
		"sub":                            email,
		"https://api.openai.com/profile": map[string]any{"email": email},
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": workspaceID,
			"chatgpt_user_id":    "user-" + email,
			"chatgpt_plan_type":  "team",
		},
	})
	account, err := json.Marshal(map[string]any{
		"name":     "fixture-" + email,
		"disabled": true,
		"extra":    map[string]any{"must_not": "forward"},
		"credentials": map[string]any{
			"access_token":    token,
			"refresh_token":   "refresh-" + strings.TrimSuffix(email, "@example.com"),
			"id_token":        "id-" + strings.TrimSuffix(email, "@example.com"),
			"session_token":   "session-must-not-forward",
			"email":           email,
			"organization_id": "org-" + email,
			"plan_type":       "credential-plan-must-lose-to-token",
			"expires_at":      now.Add(time.Hour).Unix(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := supplyFixtureItem(orderID, itemID, identityID, email, ordinal, now)
	item.Sub2Account = account
	item.WorkspaceID = workspaceID
	item.ProductName = "Team Sub2 一小时"
	item.ReferenceAt = now.UTC()
	item.EffectiveSeconds = 3600
	return item
}

func TestValidateSub2ImportResult(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantError bool
		uncertain bool
	}{
		{name: "created", body: `{"created":1,"updated":0,"failed":0}`},
		{name: "updated nested", body: `{"data":{"created":0,"updated":1,"failed":0}}`},
		{name: "explicit failure", body: `{"created":0,"updated":0,"failed":1}`, wantError: true},
		{name: "skipped is success", body: `{"created":0,"updated":0,"skipped":1,"failed":0}`},
		{name: "zero effect", body: `{"created":0,"updated":0,"failed":0}`, wantError: true, uncertain: true},
		{name: "missing counters", body: `{"ok":true}`, wantError: true, uncertain: true},
		{name: "invalid json", body: `not-json`, wantError: true, uncertain: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateSub2ImportResult([]byte(test.body))
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v, wantError=%t", err, test.wantError)
			}
			if errors.Is(err, ErrSupplyOperationUncertain) != test.uncertain {
				t.Fatalf("uncertain = %t, want %t; err=%v", errors.Is(err, ErrSupplyOperationUncertain), test.uncertain, err)
			}
		})
	}
}

func TestSub2HTTPAdapterReadsGroups(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sub2GroupsPath {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "sub2-secret" {
			t.Fatalf("x-api-key missing")
		}
		_, _ = w.Write([]byte(`{"data":{"groups":[{"id":7,"name":"Codex"},{"group_id":8,"title":"OpenAI"}]}}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	probe, err := adapter.ListGroups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !probe.OK || len(probe.Groups) != 2 || probe.Groups[0].ID != 7 || probe.Groups[1].Name != "OpenAI" {
		t.Fatalf("unexpected probe: %#v", probe)
	}
}

func TestCPAHTTPAdapterImportMatchesObservedContract(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.July, 31, 1, 0, 0, 0, time.UTC)
	item := supplyFixtureItem("order-cpa", "item-1", "identity-1", "first@example.com", 1, now)
	var sawPost, sawPatch bool
	var patchName string
	var patchDisabled *bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cpa-secret" || r.Header.Get("X-Management-Key") != "cpa-secret" {
			t.Fatalf("management auth missing: %#v", r.Header)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == cpaAuthFilesPath:
			sawPost = true
			reader, err := r.MultipartReader()
			if err != nil {
				t.Fatal(err)
			}
			part, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			if part.FormName() != "file" || !strings.HasSuffix(part.FileName(), ".json") {
				t.Fatalf("unexpected part: form=%s file=%s", part.FormName(), part.FileName())
			}
			body, err := io.ReadAll(part)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), "first@example.com") || !json.Valid(body) {
				t.Fatalf("unexpected auth-file body: %s", body)
			}
			if !strings.Contains(string(body), `"disabled":false`) {
				t.Fatalf("CPA auth-file must force disabled=false: %s", body)
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && r.URL.Path == cpaAuthFilesStatusPath:
			sawPatch = true
			var payload struct {
				Name     string `json:"name"`
				Disabled *bool  `json:"disabled"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			patchName = payload.Name
			patchDisabled = payload.Disabled
			_, _ = w.Write([]byte(`{"disabled":false,"status":"ok"}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-cpa", DeliveryItemID: item.ID, IdempotencyKey: "idem-cpa", Item: item})
	if err != nil {
		t.Fatal(err)
	}
	if !sawPost || !sawPatch {
		t.Fatalf("sawPost=%t sawPatch=%t", sawPost, sawPatch)
	}
	if patchName == "" || patchName != receipt.ExternalReference {
		t.Fatalf("patch name=%q receipt=%q", patchName, receipt.ExternalReference)
	}
	if patchDisabled == nil || *patchDisabled {
		t.Fatalf("patch disabled=%v want false", patchDisabled)
	}
}

func TestCPAHTTPAdapterEnableFailureIsUncertain(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.July, 31, 1, 0, 0, 0, time.UTC)
	item := supplyFixtureItem("order-cpa", "item-enable-fail", "identity-enable-fail", "enable-fail@example.com", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == cpaAuthFilesPath:
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && r.URL.Path == cpaAuthFilesStatusPath:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`error code: 502`))
		case r.Method == http.MethodGet && r.URL.Path == cpaAuthFilesPath:
			_ = cpaAuthFilesGETName(t, r)
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-cpa", DeliveryItemID: item.ID, IdempotencyKey: "idem-cpa-enable", Item: item})
	if err == nil {
		t.Fatal("expected enable failure")
	}
	if !errors.Is(err, ErrSupplyOperationUncertain) {
		t.Fatalf("want uncertain enable failure, got %v", err)
	}
}

func TestCPAHTTPAdapterOmittedReadbackAfterImportStillSucceeds(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.July, 31, 1, 0, 0, 0, time.UTC)
	item := supplyFixtureItem("order-cpa", "item-omitted", "identity-omitted", "omitted@example.com", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == cpaAuthFilesPath:
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && r.URL.Path == cpaAuthFilesStatusPath:
			_, _ = w.Write([]byte(`{"disabled":false}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-cpa", DeliveryItemID: item.ID, IdempotencyKey: "idem-omitted", Item: item})
	if err != nil {
		t.Fatalf("omitted readback after POST must still succeed, got %v", err)
	}
	if receipt.ExternalReference == "" {
		t.Fatal("expected filename receipt")
	}
}

func TestCPAHTTPAdapterTransportPresentBecomesSucceeded(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.July, 31, 1, 0, 0, 0, time.UTC)
	item := supplyFixtureItem("order-cpa", "item-transport-present", "identity-transport-present", "present@example.com", 1, now)
	filename := ""
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == cpaAuthFilesPath:
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("hijack unsupported")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
		case r.Method == http.MethodGet && r.URL.Path == cpaAuthFilesPath:
			gotName := cpaAuthFilesGETName(t, r)
			if filename == "" {
				raw, _ := validateCPAAuthFile(item)
				filename = cpaFilename(raw, item)
			}
			if gotName != filename {
				t.Fatalf("name=%q want %q", gotName, filename)
			}
			_, _ = w.Write([]byte(`{"files":[{"name":"` + filename + `"}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == cpaAuthFilesStatusPath:
			_, _ = w.Write([]byte(`{"disabled":false}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-cpa", DeliveryItemID: item.ID, IdempotencyKey: "idem-present", Item: item})
	if err != nil {
		t.Fatalf("transport+present should succeed: %v", err)
	}
	if strings.TrimSpace(receipt.ExternalReference) == "" {
		t.Fatal("expected external reference")
	}
}

func TestCPAHTTPAdapterAuthFilePresentCachesNamedGET(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var gets atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != cpaAuthFilesPath {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		name := cpaAuthFilesGETName(t, r)
		gets.Add(1)
		if name == "a.json" {
			_, _ = w.Write([]byte(`{"files":[{"name":"a.json"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"files":[]}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := adapter.AuthFilePresent(context.Background(), "a.json")
			if err != nil || !ok {
				t.Errorf("present a: %v %v", ok, err)
			}
			ok, err = adapter.AuthFilePresent(context.Background(), "missing.json")
			if err != nil || ok {
				t.Errorf("absent missing: %v %v", ok, err)
			}
		}()
	}
	wg.Wait()
	if got := gets.Load(); got != 2 {
		t.Fatalf("auth-files GET count=%d, want 2 (one per name, cached)", got)
	}
	ok, err := adapter.AuthFilePresent(context.Background(), "a.json")
	if err != nil || !ok {
		t.Fatalf("cached a.json present=%v err=%v", ok, err)
	}
	if got := gets.Load(); got != 2 {
		t.Fatalf("name lookup should hit cache, GET count=%d", got)
	}
}

func TestCPAHTTPAdapterTransportAbsentIsRetryable(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.July, 31, 1, 0, 0, 0, time.UTC)
	item := supplyFixtureItem("order-cpa", "item-transport-absent", "identity-transport-absent", "absent@example.com", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == cpaAuthFilesPath:
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("hijack unsupported")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
		case r.Method == http.MethodGet && r.URL.Path == cpaAuthFilesPath:
			_ = cpaAuthFilesGETName(t, r)
			_, _ = w.Write([]byte(`{"files":[]}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-cpa", DeliveryItemID: item.ID, IdempotencyKey: "idem-absent", Item: item})
	if err == nil {
		t.Fatal("expected retryable absence error")
	}
	if errors.Is(err, ErrSupplyOperationUncertain) {
		t.Fatalf("absent after transport must be retryable, got uncertain: %v", err)
	}
}

func TestCPAHTTPAdapterDoesNotEchoRejectedAuthFile(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.July, 31, 1, 0, 0, 0, time.UTC)
	item := supplyFixtureItem("order-cpa", "item-secret", "identity-secret", "secret@example.com", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"rejected fixture-access for secret@example.com"}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-cpa", DeliveryItemID: item.ID, IdempotencyKey: "idem-cpa-secret", Item: item})
	if err == nil {
		t.Fatal("rejected CPA import unexpectedly succeeded")
	}
	if strings.Contains(err.Error(), "fixture-access") || strings.Contains(err.Error(), "secret@example.com") {
		t.Fatalf("CPA rejection echoed credential material: %v", err)
	}
}

func TestCPAHTTPAdapterDoesNotFollowCredentialRedirects(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.July, 31, 1, 0, 0, 0, time.UTC)
	item := supplyFixtureItem("order-cpa", "item-redirect", "identity-redirect", "redirect@example.com", 1, now)
	redirectReached := false
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectReached = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL+"/stolen")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: source.URL, APIKey: "cpa-secret"}, source.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Import(t.Context(), SupplyImportOperation{OrderID: "order-cpa", DeliveryItemID: item.ID, IdempotencyKey: "idem-cpa-redirect", Item: item}); err == nil || !strings.Contains(err.Error(), "http_307") {
		t.Fatalf("redirect response = %v", err)
	}
	if redirectReached {
		t.Fatal("CPA auth-file request followed a cross-host redirect")
	}
}

func TestHubAdapterProbePreservesQueryString(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/panel"+sub2HealthPath || r.URL.Query().Get("limit") != "1" {
			t.Fatalf("unexpected probe URL path=%s query=%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: server.URL + "/panel", APIKey: "sub2-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	probe, err := adapter.Probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !probe.OK {
		t.Fatalf("probe failed: %#v", probe)
	}
}

func TestSub2HTTPAdapterUsesAdminAPIKeyForManagementRequests(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var managementCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != sub2HealthPath {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
		}
		if got := request.Header.Get("x-api-key"); got != "sub2-admin-api-key" {
			t.Fatalf("Sub2 admin API key=%q", got)
		}
		if got := request.Header.Get("Authorization"); got != "" {
			t.Fatalf("Sub2 management request unexpectedly used Authorization=%q", got)
		}
		managementCalls.Add(1)
		_, _ = w.Write([]byte(`{"data":{"items":[]}}`))
	}))
	defer server.Close()

	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-admin-api-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		probe, err := adapter.Probe(t.Context())
		if err != nil || !probe.OK {
			t.Fatalf("probe=%#v err=%v", probe, err)
		}
	}
	if got := managementCalls.Load(); got != 2 {
		t.Fatalf("management calls=%d want 2", got)
	}
}

func TestSub2HTTPAdapterDoesNotLoginOrRetryOnManagement401(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var managementCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != sub2HealthPath {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
		}
		if got := request.Header.Get("x-api-key"); got != "sub2-admin-api-key" {
			t.Fatalf("Sub2 admin API key=%q", got)
		}
		managementCalls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-admin-api-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	probe, err := adapter.Probe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if probe.StatusCode != http.StatusUnauthorized || probe.OK {
		t.Fatalf("probe=%#v, want final 401", probe)
	}
	if got := managementCalls.Load(); got != 1 {
		t.Fatalf("management calls=%d want one request without login/retry", got)
	}
}

func TestSub2HTTPAdapterRejectsMissingAdminAPIKey(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	if _, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: "https://127.0.0.1:9443"}, nil); err == nil {
		t.Fatal("Sub2 adapter accepted a missing admin API key")
	}
}

func TestNormalizeHubBaseURLRejectsLocalTargets(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_ALLOW_INSECURE", "")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "")
	for _, raw := range []string{"https://localhost", "https://127.0.0.1:9443", "https://10.0.0.2", "https://[::1]"} {
		if _, err := normalizeHubBaseURL(raw); err == nil {
			t.Fatalf("accepted unsafe hub URL %s", raw)
		}
	}
}

func TestSnapshotCPACapacityDoesNotGETAuthFiles(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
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
	snapshot, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.CurrentAvailable != nil || snapshot.Available != 0 || snapshot.NormalAvailable != 0 {
		t.Fatalf("unsampled CPA capacity=%d current=%v normal=%d", snapshot.Available, snapshot.CurrentAvailable, snapshot.NormalAvailable)
	}
	if snapshot.Approximate {
		t.Fatal("unsampled CPA capacity must not be marked approximate")
	}
	if !snapshot.SupplyHorizonUnknown || snapshot.SupplyForecast == nil || snapshot.SupplyForecast.State != "unsupported" {
		t.Fatalf("CPA supply forecast=%#v horizon_unknown=%v", snapshot.SupplyForecast, snapshot.SupplyHorizonUnknown)
	}
}

func TestSnapshotSub2CapacityDoesNotTreatTotalAsSchedulable(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	future := now.Add(24 * time.Hour).Unix()
	past := now.Add(-time.Hour).Unix()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if serveSub2UsageSnapshotAPIForUsageTests(w, r) {
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != sub2HealthPath {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Query().Get("group") != "12" {
			t.Fatalf("missing group filter: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"items": []any{
					map[string]any{"status": "active", "schedulable": true, "expires_at": future, "auto_pause_on_expired": true},
					map[string]any{"status": "active", "schedulable": false, "expires_at": future, "auto_pause_on_expired": true},
					map[string]any{"status": "active", "schedulable": true, "expires_at": past, "auto_pause_on_expired": true},
					map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": true},
				},
				"total": 500,
				"pages": 1,
			},
		})
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", HubID: "hub_snapshot_schedulable", BaseURL: server.URL, APIKey: "sub2-secret", MonitorGroupID: 12}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Available != 1 {
		t.Fatalf("available=%d, want 1 schedulable seat rather than data.total=500", snapshot.Available)
	}
	if !snapshot.Approximate {
		t.Fatal("missing expiry should mark the snapshot approximate without inflating available")
	}
}

func TestParseSub2CapacityBreakdownSeparatesNormalExpiredAndBlockedAccounts(t *testing.T) {
	now := time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC)
	soon := now.Add(10 * time.Hour)
	later := now.Add(48 * time.Hour)
	past := now.Add(-time.Hour)
	blockedUntil := now.Add(5 * time.Minute)
	body, err := json.Marshal(map[string]any{
		"data": map[string]any{
			"total": 9,
			"pages": 1,
			"items": []any{
				// An old diagnostic alone must not remove an otherwise active seat.
				map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": true, "expires_at": later.Unix(), "error_message": "previous refresh error"},
				map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": true, "expires_at": soon.Unix()},
				// A Hub may be configured to keep expired seats schedulable. It is
				// native capacity, but must not be presented as a normal customer seat.
				map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": false, "expires_at": past.Unix()},
				map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": true, "expires_at": past.Unix()},
				map[string]any{"status": "inactive", "schedulable": true, "auto_pause_on_expired": true, "expires_at": later.Unix()},
				map[string]any{"status": "active", "schedulable": false, "auto_pause_on_expired": true, "expires_at": later.Unix()},
				map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": true, "expires_at": later.Unix(), "rate_limit_reset_at": blockedUntil.Unix()},
				map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": true, "expires_at": nil},
				map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": true},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	breakdown, err := parseSub2CapacityBreakdown(body, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if breakdown.Available != 4 {
		t.Fatalf("native available=%d, want 4 (including one manually retained expired seat)", breakdown.Available)
	}
	if breakdown.NormalAvailable != 3 {
		t.Fatalf("normal available=%d, want 3; expired retained seat must be excluded", breakdown.NormalAvailable)
	}
	if breakdown.ExpiredAccounts != 1 || breakdown.ExpiryOverrideAccounts != 1 {
		t.Fatalf("expiry accounting expired=%d override=%d, want 1/1", breakdown.ExpiredAccounts, breakdown.ExpiryOverrideAccounts)
	}
	if breakdown.NonNormalAccounts != 2 || breakdown.TemporarilyUnavailable != 1 {
		t.Fatalf("non-normal=%d temporary=%d, want 2/1", breakdown.NonNormalAccounts, breakdown.TemporarilyUnavailable)
	}
	if breakdown.UnknownExpiryAccounts != 1 || breakdown.ExpiringWithin24Hours != 1 {
		t.Fatalf("unknown expiry=%d expiring within 24h=%d, want 1/1", breakdown.UnknownExpiryAccounts, breakdown.ExpiringWithin24Hours)
	}
	if breakdown.Exact {
		t.Fatal("missing explicit expires_at must make the breakdown approximate")
	}
	if !breakdown.SupplyHorizonOpenEnded || !breakdown.SupplyHorizonUnknown {
		t.Fatalf("supply horizon open_ended=%v unknown=%v, want both true", breakdown.SupplyHorizonOpenEnded, breakdown.SupplyHorizonUnknown)
	}
	if breakdown.NextExpiryAt == nil || !breakdown.NextExpiryAt.Equal(soon) {
		t.Fatalf("next expiry=%v, want %s", breakdown.NextExpiryAt, soon)
	}
	if breakdown.SupplyUntilAt == nil || !breakdown.SupplyUntilAt.Equal(later) {
		t.Fatalf("supply until=%v, want %s", breakdown.SupplyUntilAt, later)
	}
	if len(breakdown.NormalExpiryTimes) != 2 || breakdown.NonExpiringNormalAccounts != 1 {
		t.Fatalf("normal expiry inventory=%v non-expiring=%d, want two dated plus one open-ended", breakdown.NormalExpiryTimes, breakdown.NonExpiringNormalAccounts)
	}
}

func TestSub2HTTPAdapterSnapshotUsageRequestsSavedGroupAndParsesOneHourOverview(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 15, 12, 30, 0, 0, time.UTC)
	windowStart := now.Add(-customerHubUsageWindow)
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != sub2UsageOverviewPath {
			t.Fatalf("unexpected usage request %s %s", r.Method, r.URL.Path)
		}
		if got := r.URL.Query().Get("time_range"); got != "1h" {
			t.Fatalf("time_range=%q, want 1h", got)
		}
		if got := r.URL.Query().Get("platform"); got != "openai" {
			t.Fatalf("platform=%q, want openai", got)
		}
		if got := r.URL.Query().Get("group_id"); got != "12" {
			t.Fatalf("group_id=%q, want saved monitor group 12", got)
		}
		if got := r.Header.Get("x-api-key"); got != "sub2-usage-secret" {
			t.Fatalf("x-api-key=%q", got)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Fatalf("unexpected Authorization header=%q", got)
		}
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"request_count_total": "17",
				"token_consumed":      123456,
				"start_time":          windowStart.Unix(),
				"end_time":            now.Unix(),
			},
		})
	}))
	defer server.Close()

	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_usage", BaseURL: server.URL, APIKey: "sub2-usage-secret", MonitorGroupID: 12,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.SnapshotUsage(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("usage calls=%d, want one", calls.Load())
	}
	if snapshot.RequestCount != 17 || snapshot.TokenConsumed != 123456 {
		t.Fatalf("usage snapshot=%#v, want request_count=17 token_consumed=123456", snapshot)
	}
	if !snapshot.ObservedAt.Equal(now) || !snapshot.WindowStart.Equal(windowStart) || !snapshot.WindowEnd.Equal(now) {
		t.Fatalf("usage timestamps=%#v, want observed=%s window=%s..%s", snapshot, now, windowStart, now)
	}
}

func TestSub2HTTPAdapterUsesAdminAPIKeyOnly(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var keyCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case sub2HealthPath:
			if r.Header.Get("x-api-key") != "still-valid-key" {
				t.Fatalf("expected admin API key, got auth=%q key=%q", r.Header.Get("Authorization"), r.Header.Get("x-api-key"))
			}
			keyCalls.Add(1)
			_, _ = w.Write([]byte(`{"items":[]}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "still-valid-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	probe, err := adapter.Probe(t.Context())
	if err != nil || !probe.OK {
		t.Fatalf("probe=%#v err=%v", probe, err)
	}
	if keyCalls.Load() != 1 {
		t.Fatalf("key_calls=%d, want 1", keyCalls.Load())
	}
}

func TestSub2HTTPAdapterSkippedWithoutAccountID_B_S2_04(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 17, 6, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-skipped", "item-skipped", "identity-skipped", "skipped@example.com", "workspace-skipped", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == sub2ImportPath {
			_, _ = w.Write([]byte(`{"created":0,"updated":0,"skipped":1,"failed":0}`))
			return
		}
		t.Fatalf("B-S2-04: skipped without account_id must not resolve, list, or force-enable: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_skipped", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	results, err := RunSupplyImportBatch(t.Context(), adapter, item.OrderID, []SupplyDeliveryItem{item}, 1, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].State != supplyOperationSucceeded {
		t.Fatalf("result=%#v, want succeeded skipped import", results)
	}
	if results[0].Receipt.AccountID != 0 {
		t.Fatalf("account id=%d, want 0 for official skipped without account_id", results[0].Receipt.AccountID)
	}
}

func TestSub2HTTPAdapterOmitsAccountIDWithoutListing_B_S2_05(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 15, 2, 0, 0, 0, time.UTC)
	item := sub2AdapterFixtureItem(t, "order-omit-id", "item-omit-id", "identity-omit-id", "omit@example.com", "workspace-omit", 1, now)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == sub2ImportPath {
			_, _ = w.Write([]byte(`{"created":1,"updated":0,"failed":0}`))
			return
		}
		t.Fatalf("B-S2-05: omitted account_id must not list or resolve: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_omit_id", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	results, err := RunSupplyImportBatch(t.Context(), adapter, item.OrderID, []SupplyDeliveryItem{item}, 1, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].State != supplyOperationUncertain {
		t.Fatalf("result=%#v, want uncertain without Resolve/list", results)
	}
	if results[0].Receipt.AccountID != 0 {
		t.Fatalf("account id=%d, want 0 when import omitted account_id", results[0].Receipt.AccountID)
	}
}

func TestSub2HTTPAdapterGroupsAuthFailureIsInvalid(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: server.URL, APIKey: "stale"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	probe, err := adapter.ListGroups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if probe.OK || probe.Status != "invalid" || probe.StatusCode != http.StatusUnauthorized || probe.Note != "Hub 密钥或账密无效" {
		t.Fatalf("probe=%#v", probe)
	}
}

func TestSub2HTTPAdapterGroupsTransportFailureIsUncertain(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: server.URL, APIKey: "ok"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	probe, err := adapter.ListGroups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if probe.OK || probe.Status != "uncertain" || probe.StatusCode != http.StatusBadGateway {
		t.Fatalf("5xx groups must stay uncertain, got %#v", probe)
	}
}

func TestHubHTTPTimeoutDefaults(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_IMPORT_HTTP_TIMEOUT", "")
	t.Setenv("CODEXFLOW_HUB_GROUPS_HTTP_TIMEOUT", "")
	if got := hubImportHTTPTimeout(); got != 60*time.Second {
		t.Fatalf("import timeout=%s want 60s", got)
	}
	if got := hubGroupsHTTPTimeout(); got != 5*time.Second {
		t.Fatalf("groups timeout=%s want 5s", got)
	}
}

func cpaAuthFilesGETName(t *testing.T, r *http.Request) string {
	t.Helper()
	if r.URL.Path != cpaAuthFilesPath {
		t.Fatalf("path=%s want %s", r.URL.Path, cpaAuthFilesPath)
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		t.Fatal("CPA GET /auth-files must include name=")
	}
	return name
}

func TestCPAHTTPAdapterRejectsUnfilteredNameLookup(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = cpaAuthFilesGETName(t, r)
		_, _ = w.Write([]byte(`{"files":[{"name":"a.json"},{"name":"b.json"}]}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ok, err := adapter.AuthFilePresent(t.Context(), "a.json")
	if ok || !errors.Is(err, errCPAAuthNameFilterIgnored) {
		t.Fatalf("present=%v err=%v want filter-ignored", ok, err)
	}
}

func TestCPAProbeUsesNamedLookup(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != cpaAuthFilesPath {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if got := cpaAuthFilesGETName(t, r); got != cpaAuthFileProbeName {
			t.Fatalf("name=%q want %q", got, cpaAuthFileProbeName)
		}
		_, _ = w.Write([]byte(`{"files":[]}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	probe, err := adapter.Probe(t.Context())
	if err != nil || !probe.OK || probe.Status != "valid_live" {
		t.Fatalf("probe=%#v err=%v", probe, err)
	}
}

func TestParseCPAAuthFileByNameRejectsWrongName(t *testing.T) {
	present, _, err := parseCPAAuthFileByName([]byte(`{"files":[{"name":"other.json"}]}`), "wanted.json")
	if present || !errors.Is(err, errCPAAuthNameFilterIgnored) {
		t.Fatalf("present=%v err=%v", present, err)
	}
	present, disabled, err := parseCPAAuthFileByName([]byte(`{"files":[{"name":"wanted.json","disabled":true}]}`), "wanted.json")
	if err != nil || !present || !disabled {
		t.Fatalf("present=%v disabled=%v err=%v", present, disabled, err)
	}
	present, _, err = parseCPAAuthFileByName([]byte(`{"files":[]}`), "wanted.json")
	if err != nil || present {
		t.Fatalf("empty list present=%v err=%v", present, err)
	}
}

func TestCPAForceLookupDoesNotReuseInflightAbsent(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	started := make(chan struct{})
	release := make(chan struct{})
	var gets atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != cpaAuthFilesPath {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if got := cpaAuthFilesGETName(t, r); got != "a.json" {
			t.Fatalf("name=%q", got)
		}
		n := gets.Add(1)
		if n == 1 {
			close(started)
			<-release
			_, _ = w.Write([]byte(`{"files":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"files":[{"name":"a.json"}]}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		ok, lookupErr := adapter.AuthFilePresent(context.Background(), "a.json")
		if lookupErr != nil || ok {
			t.Errorf("stale inflight present=%v err=%v", ok, lookupErr)
		}
	}()
	<-started
	forceDone := make(chan struct{})
	var present bool
	var forceErr error
	go func() {
		defer close(forceDone)
		present, forceErr = adapter.authFilePresent(context.Background(), "a.json", true)
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)
	<-forceDone
	<-staleDone
	if forceErr != nil || !present {
		t.Fatalf("force lookup present=%v err=%v want present after upload", present, forceErr)
	}
	if got := gets.Load(); got < 2 {
		t.Fatalf("GET count=%d want at least 2 (fresh force GET)", got)
	}
}

func TestCPANamedLookupTimesOutFast(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_HUB_GROUPS_HTTP_TIMEOUT", "1s")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = cpaAuthFilesGETName(t, r)
		<-r.Context().Done()
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	ok, lookupErr := adapter.AuthFilePresent(context.Background(), "a.json")
	elapsed := time.Since(started)
	if lookupErr == nil || ok {
		t.Fatalf("present=%v err=%v want timeout", ok, lookupErr)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("named GET took %s, want ~1s groups timeout", elapsed)
	}
}

func TestCPANamedLookupRejectsOversizedBody(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = cpaAuthFilesGETName(t, r)
		_, _ = w.Write([]byte(`{"files":[{"name":"a.json","pad":"` + strings.Repeat("x", int(cpaAuthFileByNameBodyLimit)) + `"}]}`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ok, lookupErr := adapter.AuthFilePresent(context.Background(), "a.json")
	if ok || !errors.Is(lookupErr, errCPAAuthNameFilterIgnored) {
		t.Fatalf("present=%v err=%v want filter-ignored oversized body", ok, lookupErr)
	}
}
