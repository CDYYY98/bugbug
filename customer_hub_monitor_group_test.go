package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func sub2MonitorGroupResponseBody(path string) ([]byte, bool) {
	if path != sub2GroupsPath && path != sub2GroupsAllPath && !strings.HasPrefix(path, sub2GroupsPath+"/") {
		return nil, false
	}
	item := map[string]any{
		"id":           12,
		"name":         sub2MonitorGroupName,
		"description":  sub2MonitorGroupDescription,
		"is_exclusive": true,
	}
	payload := any(item)
	if path == sub2GroupsAllPath {
		payload = []any{item}
	}
	raw, _ := json.Marshal(map[string]any{"data": payload})
	return raw, true
}

func serveSub2ForceEnableAPI(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	if strings.HasSuffix(r.URL.Path, "/recover-state") || strings.HasSuffix(r.URL.Path, "/schedulable") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
		return true
	}
	return false
}

func serveSub2MonitorGroupAPI(w http.ResponseWriter, r *http.Request) bool {
	if serveSub2ForceEnableAPI(w, r) {
		return true
	}
	if r.Method == http.MethodPost && r.URL.Path == sub2GroupsPath {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return true
		}
		item := map[string]any{
			"id":           12,
			"name":         payload["name"],
			"description":  payload["description"],
			"is_exclusive": payload["is_exclusive"],
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": item})
		return true
	}
	if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, sub2GroupsPath+"/") {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return true
		}
		if payload["is_exclusive"] != true {
			http.Error(w, "is_exclusive must be true", http.StatusBadRequest)
			return true
		}
		body, _ := sub2MonitorGroupResponseBody(sub2GroupsPath + "/12")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		return true
	}
	body, ok := sub2MonitorGroupResponseBody(r.URL.Path)
	if !ok {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
	return true
}

func TestUnionHubGroupIDsIncludesMonitorAndDedups(t *testing.T) {
	got := unionHubGroupIDs([]int{8, 7, 12}, 12, 7)
	if len(got) != 3 || got[0] != 7 || got[1] != 8 || got[2] != 12 {
		t.Fatalf("union = %#v", got)
	}
	if stripped := stripHubGroupID([]int{7, 12, 8}, 12); len(stripped) != 2 || stripped[0] != 7 || stripped[1] != 8 {
		t.Fatalf("strip = %#v", stripped)
	}
}

func TestEnsureMonitorGroupCreatesStableName(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var created map[string]any
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsAllPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == sub2GroupsPath:
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Fatal(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": 12, "name": created["name"], "description": created["description"], "is_exclusive": true,
			}})
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_test", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	group, err := adapter.EnsureMonitorGroup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wantName := sub2MonitorGroupNameForHub("hub_test")
	wantDescription := sub2MonitorGroupDescriptionForHub("hub_test")
	if group.ID != 12 || group.Name != wantName {
		t.Fatalf("group = %#v", group)
	}
	if created["name"] != wantName || created["platform"] != "openai" || created["is_exclusive"] != true {
		t.Fatalf("create payload = %#v", created)
	}
	if created["description"] != wantDescription {
		t.Fatalf("description = %#v", created["description"])
	}
	if _, copied := created["copy_accounts_from_group_ids"]; copied {
		t.Fatal("must not copy existing accounts into the monitor group")
	}
}

func TestEnsureMonitorGroupUpgradesExistingPublicGroup(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	name := sub2MonitorGroupNameForHub("hub_public")
	description := sub2MonitorGroupDescriptionForHub("hub_public")
	updated := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsAllPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
				"id": 12, "name": name, "description": description, "is_exclusive": false,
			}}})
		case r.Method == http.MethodPut && r.URL.Path == sub2GroupsPath+"/12":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload["is_exclusive"] != true {
				t.Fatalf("privacy payload = %#v", payload)
			}
			updated = true
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": 12, "name": name, "description": description, "is_exclusive": true,
			}})
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_public", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	group, err := adapter.EnsureMonitorGroup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !updated || group.ID != 12 || group.IsExclusive == nil || !*group.IsExclusive {
		t.Fatalf("group=%#v updated=%v", group, updated)
	}
}

func TestEnsureMonitorGroupRejectsUpdateWithoutPrivacyConfirmation(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	name := sub2MonitorGroupNameForHub("hub_unconfirmed")
	description := sub2MonitorGroupDescriptionForHub("hub_unconfirmed")
	putCalls := 0
	verifyCalls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsAllPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
				"id": 12, "name": name, "description": description, "is_exclusive": false,
			}}})
		case r.Method == http.MethodPut && r.URL.Path == sub2GroupsPath+"/12":
			putCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": 12, "name": name, "description": description,
			}})
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsPath+"/12":
			verifyCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": 12, "name": name, "description": description,
			}})
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_unconfirmed", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.EnsureMonitorGroup(t.Context())
	if !errors.Is(err, ErrSub2MonitorGroupPrivacyUnconfirmed) {
		t.Fatalf("error=%v, want privacy-unconfirmed", err)
	}
	if putCalls != 1 || verifyCalls != 1 {
		t.Fatalf("put_calls=%d verify_calls=%d, want 1/1", putCalls, verifyCalls)
	}
}

func TestEnsureMonitorGroupReusesOwnedName(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	posts := 0
	name := sub2MonitorGroupNameForHub("hub_owned")
	description := sub2MonitorGroupDescriptionForHub("hub_owned")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsAllPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{
				"id": 12, "name": name, "description": description, "is_exclusive": true,
			}}})
		case r.Method == http.MethodPost && r.URL.Path == sub2GroupsPath:
			posts++
			t.Fatalf("must reuse the connection-scoped monitor group")
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_owned", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	group, err := adapter.EnsureMonitorGroup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if group.ID != 12 || group.Name != name || posts != 0 {
		t.Fatalf("group=%#v posts=%d", group, posts)
	}
}

func TestEnsureMonitorGroupAvoidsUnmarkedNameCollision(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var created map[string]any
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsAllPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
				map[string]any{"id": 3, "name": sub2MonitorGroupName, "description": "customer business group"},
			}})
		case r.Method == http.MethodPost && r.URL.Path == sub2GroupsPath:
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Fatal(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": 44, "name": created["name"], "description": created["description"], "is_exclusive": true,
			}})
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_abc", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	group, err := adapter.EnsureMonitorGroup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wantName := sub2MonitorGroupNameForHub("hub_abc")
	if group.ID != 44 || created["name"] != wantName {
		t.Fatalf("created=%#v group=%#v want %q", created, group, wantName)
	}
}

func TestEnsureMonitorGroupScopesGroupsByHubConnection(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	groups := []CustomerHubGroup{{
		ID: 12, Name: sub2MonitorGroupName, Description: sub2MonitorGroupDescription,
	}}
	nextID := 20
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsAllPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": groups})
		case r.Method == http.MethodPost && r.URL.Path == sub2GroupsPath:
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			nextID++
			group := CustomerHubGroup{
				ID:          nextID,
				Name:        payload["name"].(string),
				Description: payload["description"].(string),
				IsExclusive: func() *bool { value := true; return &value }(),
			}
			groups = append(groups, group)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": group})
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	first, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_first", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_second", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	firstGroup, err := first.EnsureMonitorGroup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	secondGroup, err := second.EnsureMonitorGroup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if firstGroup.ID == 12 || secondGroup.ID == 12 || firstGroup.ID == secondGroup.ID {
		t.Fatalf("legacy/shared monitor group was reused: first=%#v second=%#v", firstGroup, secondGroup)
	}
	if firstGroup.Name != sub2MonitorGroupNameForHub("hub_first") || secondGroup.Name != sub2MonitorGroupNameForHub("hub_second") {
		t.Fatalf("connection-scoped names not used: first=%#v second=%#v", firstGroup, secondGroup)
	}
	if !strings.Contains(firstGroup.Description, sub2MonitorGroupConnMarker+"=hub_first") || !strings.Contains(secondGroup.Description, sub2MonitorGroupConnMarker+"=hub_second") {
		t.Fatalf("connection ownership markers missing: first=%#v second=%#v", firstGroup, secondGroup)
	}
}

func TestEnsureMonitorGroupReusesPersistedLegacyGroup(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	private := true
	legacy := CustomerHubGroup{ID: 12, Name: sub2MonitorGroupName, Description: sub2MonitorGroupDescription, IsExclusive: &private}
	posts := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsPath+"/12":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": legacy})
		case r.Method == http.MethodGet && r.URL.Path == sub2GroupsAllPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{legacy}})
		case r.Method == http.MethodPost && r.URL.Path == sub2GroupsPath:
			posts++
			t.Fatal("persisted legacy monitor group must not be replaced")
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_legacy", BaseURL: server.URL, APIKey: "sub2-secret", MonitorGroupID: legacy.ID,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	group, err := adapter.EnsureMonitorGroup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if group.ID != legacy.ID || group.Name != legacy.Name || posts != 0 {
		t.Fatalf("legacy group was not reused: group=%#v posts=%d", group, posts)
	}
}

func TestSnapshotSub2CapacityRequiresMonitorGroupFilter(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	future := now.Add(24 * time.Hour).Unix()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
			return
		}
		if serveSub2UsageSnapshotAPIForUsageTests(w, r) {
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != sub2HealthPath {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Query().Get("group") != "12" {
			t.Fatalf("missing group filter: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"items": []any{
					map[string]any{"status": "active", "schedulable": true, "auto_pause_on_expired": true, "expires_at": future},
					map[string]any{"status": "active", "schedulable": false, "auto_pause_on_expired": true, "expires_at": future},
				},
				"total": 500,
				"pages": 1,
			},
		})
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_snapshot_filter", BaseURL: server.URL, APIKey: "sub2-secret", MonitorGroupID: 12,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.SnapshotCapacity(t.Context(), now, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Available != 1 {
		t.Fatalf("available=%d, want 1", snapshot.Available)
	}
	if !strings.Contains(snapshot.Note, "monitor_group=12") {
		t.Fatalf("note=%q", snapshot.Note)
	}
}

func TestSnapshotSub2CapacityFailsClosedWithoutMonitorGroup(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	listedAll := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == sub2HealthPath {
			t.Fatal("watermark must not list all accounts when monitor group is missing")
		}
		if r.URL.Path == sub2GroupsAllPath {
			listedAll = true
		}
		http.Error(w, "no groups", http.StatusBadGateway)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "hub_snapshot_missing", BaseURL: server.URL, APIKey: "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.SnapshotCapacity(t.Context(), time.Now().UTC(), 0); err == nil {
		t.Fatal("missing monitor group must fail closed")
	}
	if !listedAll {
		t.Fatal("expected ensure to list groups before failing")
	}
}

func TestCPASnapshotDoesNotCallGroups(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("CPA must not call Hub HTTP for capacity: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.SnapshotCapacity(t.Context(), time.Now().UTC(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.CurrentAvailable != nil {
		t.Fatalf("unsampled current=%v", snapshot.CurrentAvailable)
	}
}
