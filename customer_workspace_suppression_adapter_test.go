package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

func TestScanExplicitDisabledWorkspaceSignalsResolvesMissingWorkspaceFromDetail(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const workspaceID = "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeffff"
	detailReads := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"items": []map[string]any{{
					"id": 101, "status": "disabled", "disabled": true,
					"disabled_reason": "upstream returned 401", "last_http_status": 401,
					"email": "disabled@example.test",
				}},
				"total": 1, "page": 1, "page_size": 20, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath+"/101":
			detailReads++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"id": 101, "email": "disabled@example.test", "workspace_id": workspaceID,
				"status": "active",
			}})
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()

	adapter := newSub2HealthTestAdapter(t, server)
	signals, err := adapter.ScanExplicitDisabledWorkspaceSignals(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if detailReads != 1 {
		t.Fatalf("detail reads=%d, want 1", detailReads)
	}
	if len(signals) != 1 || signals[0].WorkspaceID != workspaceID || signals[0].ReasonCode != "401" {
		t.Fatalf("signals=%+v, want exact workspace 401", signals)
	}
}

func TestScanExplicitDisabledWorkspaceSignalsKeepsDistinctRemoteAccounts(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const workspaceID = "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeffff"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != sub2HealthPath {
			http.NotFound(w, request)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"items": []map[string]any{
				{"id": 101, "status": "disabled", "last_http_status": 401, "workspace_id": workspaceID},
				{"id": 102, "status": "disabled", "last_http_status": 401, "workspace_id": workspaceID},
			},
			"total": 2, "page": 1, "page_size": 20, "pages": 1,
		}})
	}))
	defer server.Close()

	signals, err := newSub2HealthTestAdapter(t, server).ScanExplicitDisabledWorkspaceSignals(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(signals) != 2 {
		t.Fatalf("signals=%+v, want both remote accounts", signals)
	}
	references := []string{signals[0].RemoteReference, signals[1].RemoteReference}
	sort.Strings(references)
	if strings.Join(references, ",") != "101,102" {
		t.Fatalf("remote references=%v, want 101 and 102", references)
	}
}

func TestDeleteSub2WorkspaceAccountsUsesDetailAndFullWorkspace(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const workspaceID = "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeffff"
	var deletedMu sync.Mutex
	deleted := make([]string, 0, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"items": []map[string]any{
					{"id": 101, "status": "active", "email": "missing-workspace@example.test"},
					{"id": 102, "status": "active", "email": "same-workspace@example.test", "workspace_id": workspaceID},
					{"id": 103, "status": "active", "email": "other@example.test", "workspace_id": workspaceID + "-other"},
				},
				"total": 3, "page": 1, "page_size": 20, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath+"/101":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"id": 101, "email": "missing-workspace@example.test", "workspace_id": workspaceID,
				"status": "active",
			}})
		case request.Method == http.MethodDelete && strings.HasPrefix(request.URL.Path, sub2HealthPath+"/"):
			deletedMu.Lock()
			deleted = append(deleted, strings.TrimPrefix(request.URL.Path, sub2HealthPath+"/"))
			deletedMu.Unlock()
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			http.NotFound(w, request)
		}
	}))
	defer server.Close()

	adapter := newSub2HealthTestAdapter(t, server)
	count, err := adapter.DeleteSub2WorkspaceAccounts(t.Context(), strings.ToUpper(workspaceID))
	if err != nil {
		t.Fatal(err)
	}
	deletedMu.Lock()
	sort.Strings(deleted)
	got := strings.Join(deleted, ",")
	deletedMu.Unlock()
	if count != 2 || got != "101,102" {
		t.Fatalf("deleted count=%d ids=%q, want 2 and 101,102", count, got)
	}
}
