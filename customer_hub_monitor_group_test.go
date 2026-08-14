package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func sub2MonitorGroupResponseBody(path string) ([]byte, bool) {
	if path != sub2GroupsPath && path != sub2GroupsAllPath && !strings.HasPrefix(path, sub2GroupsPath+"/") {
		return nil, false
	}
	item := map[string]any{
		"id":          12,
		"name":        sub2MonitorGroupName,
		"description": sub2MonitorGroupDescription,
	}
	payload := any(item)
	if path == sub2GroupsAllPath {
		payload = []any{item}
	}
	raw, _ := json.Marshal(map[string]any{"data": payload})
	return raw, true
}

func serveSub2MonitorGroupAPI(w http.ResponseWriter, r *http.Request) bool {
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
				"id": 12, "name": created["name"], "description": created["description"],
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
	if group.ID != 12 || group.Name != sub2MonitorGroupName {
		t.Fatalf("group = %#v", group)
	}
	if created["name"] != sub2MonitorGroupName || created["platform"] != "openai" || created["is_exclusive"] != false {
		t.Fatalf("create payload = %#v", created)
	}
	if created["description"] != sub2MonitorGroupDescription {
		t.Fatalf("description = %#v", created["description"])
	}
	if _, copied := created["copy_accounts_from_group_ids"]; copied {
		t.Fatal("must not copy existing accounts into the monitor group")
	}
}

func TestEnsureMonitorGroupReusesOwnedName(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	posts := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
		if !serveSub2MonitorGroupAPI(w, r) {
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
	if group.ID != 12 || posts != 0 {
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
				"id": 44, "name": created["name"], "description": sub2MonitorGroupDescription,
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

func TestSnapshotSub2CapacityRequiresMonitorGroupFilter(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	future := now.Add(24 * time.Hour).Unix()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveSub2MonitorGroupAPI(w, r) {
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
					map[string]any{"schedulable": true, "expires_at": future},
					map[string]any{"schedulable": false, "expires_at": future},
				},
				"total": 500,
				"pages": 1,
			},
		})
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
		HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-secret",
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
		if strings.Contains(r.URL.Path, "groups") {
			t.Fatalf("CPA must not call groups: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode([]any{map[string]any{"name": "a.json"}, map[string]any{"name": "b.json"}})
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
	if snapshot.Available != 2 {
		t.Fatalf("available=%d", snapshot.Available)
	}
}
