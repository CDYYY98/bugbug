package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
)

func newSub2Monitor402TestAdapter(t *testing.T, server *httptest.Server, hubID string, groupID int) *CustomerHubHTTPAdapter {
	t.Helper()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: hubID, BaseURL: server.URL, APIKey: "sub2-secret", MonitorGroupID: groupID,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func writeSub2Monitor402TestGroup(t *testing.T, response http.ResponseWriter, hubID string, groupID int, description string) {
	t.Helper()
	if description == "" {
		description = sub2MonitorGroupDescriptionForHub(hubID)
	}
	_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
		"id": groupID, "name": sub2MonitorGroupNameForHub(hubID), "description": description, "is_exclusive": true,
	}})
}

func TestSub2AccountReportsPaymentRequiredUsesCurrentStructuredStatus(t *testing.T) {
	tests := []struct {
		name    string
		account CustomerHubAccountHealth
		want    bool
	}{
		{name: "structured 402", account: CustomerHubAccountHealth{LastHTTPStatus: 402}, want: true},
		{name: "stale text behind 200", account: CustomerHubAccountHealth{LastHTTPStatus: 200, ErrorMessage: "upstream returned 402"}, want: false},
		{name: "text fallback without status", account: CustomerHubAccountHealth{ErrorMessage: "payment_required"}, want: true},
		{name: "embedded status is not 402", account: CustomerHubAccountHealth{ErrorMessage: "code=1402"}, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sub2AccountReportsPaymentRequired(test.account); got != test.want {
				t.Fatalf("payment required=%t want %t for %#v", got, test.want, test.account)
			}
		})
	}
}

func TestReconcileSub2MonitorGroup402RemovesOnlyMonitorMembership(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const (
		hubID   = "hub-monitor-402"
		groupID = 12
	)
	type accountState struct {
		WorkspaceID    string
		GroupIDs       []int
		ListHTTPStatus int
		HTTPStatus     int
	}
	states := map[int64]*accountState{
		101: {WorkspaceID: "WORKSPACE-TARGET", GroupIDs: []int{7, groupID, 8}, ListHTTPStatus: http.StatusPaymentRequired, HTTPStatus: http.StatusPaymentRequired},
		102: {WorkspaceID: "workspace-target", GroupIDs: []int{9, groupID}},
		103: {WorkspaceID: "workspace-other", GroupIDs: []int{groupID}},
		104: {WorkspaceID: "workspace-target", GroupIDs: []int{77}},
		105: {WorkspaceID: "workspace-target", GroupIDs: []int{groupID}},
	}
	var mu sync.Mutex
	putPayloads := make(map[int64][]int)
	listCalls := 0
	deleteCalls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("x-api-key") != "sub2-secret" {
			http.Error(response, "missing admin key", http.StatusUnauthorized)
			return
		}
		switch {
		case request.Method == http.MethodGet && request.URL.Path == fmt.Sprintf("%s/%d", sub2GroupsPath, groupID):
			writeSub2Monitor402TestGroup(t, response, hubID, groupID, "")
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			if request.URL.Query().Get("group") != strconv.Itoa(groupID) {
				http.Error(response, "missing monitor group filter", http.StatusBadRequest)
				return
			}
			mu.Lock()
			listCalls++
			mu.Unlock()
			// Always return the same rows to simulate an upstream deployment
			// which ignores the group filter. Detail membership remains the
			// authority before every PUT.
			items := make([]map[string]any, 0, len(states))
			for id, state := range states {
				items = append(items, map[string]any{
					"id": id, "name": fmt.Sprintf("account-%d", id), "workspace_id": state.WorkspaceID,
					"status": "active", "last_http_status": state.ListHTTPStatus,
				})
			}
			_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
				"items": items, "total": len(items), "page": 1, "page_size": 20, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path != sub2HealthPath:
			id, err := strconv.ParseInt(request.URL.Path[len(sub2HealthPath)+1:], 10, 64)
			if err != nil || states[id] == nil {
				http.NotFound(response, request)
				return
			}
			mu.Lock()
			state := *states[id]
			state.GroupIDs = append(make([]int, 0, len(states[id].GroupIDs)), states[id].GroupIDs...)
			mu.Unlock()
			_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
				"id": id, "name": fmt.Sprintf("account-%d", id), "workspace_id": state.WorkspaceID,
				"status": "active", "last_http_status": state.HTTPStatus, "group_ids": state.GroupIDs,
			}})
		case request.Method == http.MethodPut:
			id, err := strconv.ParseInt(request.URL.Path[len(sub2HealthPath)+1:], 10, 64)
			if err != nil || states[id] == nil {
				http.NotFound(response, request)
				return
			}
			var payload struct {
				GroupIDs []int `json:"group_ids"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				http.Error(response, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			states[id].GroupIDs = append(make([]int, 0, len(payload.GroupIDs)), payload.GroupIDs...)
			putPayloads[id] = append(make([]int, 0, len(payload.GroupIDs)), payload.GroupIDs...)
			mu.Unlock()
			_ = json.NewEncoder(response).Encode(map[string]any{"success": true})
		case request.Method == http.MethodDelete:
			mu.Lock()
			deleteCalls++
			mu.Unlock()
			http.Error(response, "account DELETE is forbidden", http.StatusMethodNotAllowed)
		default:
			http.Error(response, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	adapter := newSub2Monitor402TestAdapter(t, server, hubID, groupID)
	result, err := adapter.ReconcileSub2MonitorGroup402(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Workspaces != 1 || result.Accounts != 3 {
		t.Fatalf("cleanup=%+v, want one workspace and three monitor memberships", result)
	}
	mu.Lock()
	if !slices.Equal(states[101].GroupIDs, []int{7, 8}) || !slices.Equal(states[102].GroupIDs, []int{9}) || len(states[105].GroupIDs) != 0 {
		t.Fatalf("target memberships=%v %v %v", states[101].GroupIDs, states[102].GroupIDs, states[105].GroupIDs)
	}
	if !slices.Equal(states[103].GroupIDs, []int{groupID}) || !slices.Equal(states[104].GroupIDs, []int{77}) {
		t.Fatalf("unrelated memberships changed: other=%v business-only=%v", states[103].GroupIDs, states[104].GroupIDs)
	}
	if !slices.Equal(putPayloads[101], []int{7, 8}) || !slices.Equal(putPayloads[102], []int{9}) || putPayloads[105] == nil || len(putPayloads[105]) != 0 {
		t.Fatalf("PUT payloads=%v", putPayloads)
	}
	if deleteCalls != 0 {
		t.Fatalf("account DELETE calls=%d", deleteCalls)
	}
	mu.Unlock()

	mu.Lock()
	states[101].GroupIDs = []int{7, groupID, 8}
	states[101].HTTPStatus = http.StatusOK
	mu.Unlock()
	second, err := adapter.ReconcileSub2MonitorGroup402(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if second.Workspaces != 0 || second.Accounts != 0 {
		t.Fatalf("idempotent cleanup=%+v", second)
	}
	mu.Lock()
	if len(putPayloads) != 3 || listCalls != 2 || deleteCalls != 0 {
		t.Fatalf("after retry PUTs=%d lists=%d DELETEs=%d", len(putPayloads), listCalls, deleteCalls)
	}
	mu.Unlock()
}

func TestReconcileSub2MonitorGroup402FailsClosedWithoutOwnershipMarker(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const (
		hubID   = "hub-monitor-unowned"
		groupID = 12
	)
	accountRequests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == fmt.Sprintf("%s/%d", sub2GroupsPath, groupID) {
			writeSub2Monitor402TestGroup(t, response, hubID, groupID, "ordinary customer group")
			return
		}
		accountRequests++
		http.Error(response, "must not inspect accounts", http.StatusInternalServerError)
	}))
	defer server.Close()

	_, err := newSub2Monitor402TestAdapter(t, server, hubID, groupID).ReconcileSub2MonitorGroup402(t.Context())
	if !errors.Is(err, ErrSub2MonitorGroupUnavailable) {
		t.Fatalf("error=%v, want ErrSub2MonitorGroupUnavailable", err)
	}
	if accountRequests != 0 {
		t.Fatalf("account requests=%d", accountRequests)
	}
}

func TestReconcileSub2MonitorGroup402FailsClosedWhenMembershipIsMissing(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const (
		hubID   = "hub-monitor-missing-membership"
		groupID = 12
	)
	putCalls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == fmt.Sprintf("%s/%d", sub2GroupsPath, groupID):
			writeSub2Monitor402TestGroup(t, response, hubID, groupID, "")
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
				"items": []any{map[string]any{"id": 201, "workspace_id": "workspace-missing", "last_http_status": 402}},
				"total": 1, "page": 1, "page_size": 20, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath+"/201":
			_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
				"id": 201, "workspace_id": "workspace-missing", "last_http_status": 402,
			}})
		case request.Method == http.MethodPut:
			putCalls++
			http.Error(response, "must fail before PUT", http.StatusInternalServerError)
		default:
			http.Error(response, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	_, err := newSub2Monitor402TestAdapter(t, server, hubID, groupID).ReconcileSub2MonitorGroup402(t.Context())
	if !errors.Is(err, ErrSupplyOperationUncertain) {
		t.Fatalf("error=%v, want ErrSupplyOperationUncertain", err)
	}
	if putCalls != 0 {
		t.Fatalf("PUT calls=%d", putCalls)
	}
}

func TestReconcileSub2MonitorGroup402DoesNotTreatManagement402AsAccountSignal(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const (
		hubID   = "hub-monitor-management-402"
		groupID = 12
	)
	mutations := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == fmt.Sprintf("%s/%d", sub2GroupsPath, groupID):
			writeSub2Monitor402TestGroup(t, response, hubID, groupID, "")
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			response.WriteHeader(http.StatusPaymentRequired)
			_, _ = response.Write([]byte(`{"message":"management billing error"}`))
		default:
			mutations++
			http.Error(response, "must not mutate", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	_, err := newSub2Monitor402TestAdapter(t, server, hubID, groupID).ReconcileSub2MonitorGroup402(t.Context())
	var managementErr *CustomerHubManagementError
	if !errors.As(err, &managementErr) || managementErr.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("error=%T %v", err, err)
	}
	if mutations != 0 {
		t.Fatalf("mutations=%d", mutations)
	}
}

func TestRemoveSub2MonitorGroupWorkspaceRequiresMonitorGroup402Signal(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const (
		hubID   = "hub-monitor-after-kill"
		groupID = 12
	)
	listStatusCode := http.StatusOK
	detailStatusCode := http.StatusOK
	groupIDs := []int{7, groupID}
	putCalls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == fmt.Sprintf("%s/%d", sub2GroupsPath, groupID):
			writeSub2Monitor402TestGroup(t, response, hubID, groupID, "")
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
				"items": []any{map[string]any{"id": 301, "workspace_id": "workspace-after-kill", "status": "active", "last_http_status": listStatusCode}},
				"total": 1, "page": 1, "page_size": 20, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath+"/301":
			_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
				"id": 301, "workspace_id": "workspace-after-kill", "status": "active", "last_http_status": detailStatusCode, "group_ids": groupIDs,
			}})
		case request.Method == http.MethodPut && request.URL.Path == sub2HealthPath+"/301":
			putCalls++
			var payload struct {
				GroupIDs []int `json:"group_ids"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			groupIDs = append(make([]int, 0, len(payload.GroupIDs)), payload.GroupIDs...)
			_ = json.NewEncoder(response).Encode(map[string]any{"success": true})
		default:
			http.Error(response, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	adapter := newSub2Monitor402TestAdapter(t, server, hubID, groupID)

	removed, err := adapter.RemoveSub2MonitorGroupWorkspace(t.Context(), "workspace-after-kill")
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 || putCalls != 0 {
		t.Fatalf("healthy workspace removal=%d PUTs=%d", removed, putCalls)
	}

	listStatusCode = http.StatusPaymentRequired
	detailStatusCode = http.StatusOK
	removed, err = adapter.RemoveSub2MonitorGroupWorkspace(t.Context(), "workspace-after-kill")
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 || putCalls != 0 {
		t.Fatalf("stale 402 removal=%d PUTs=%d", removed, putCalls)
	}

	detailStatusCode = http.StatusPaymentRequired
	removed = 0
	err = (sub2WorkspaceModule{}).ComplementAfterKill(t.Context(), nil, adapter, "", "workspace-after-kill")
	if err != nil {
		t.Fatal(err)
	}
	if putCalls != 1 || len(groupIDs) != 1 || groupIDs[0] != 7 {
		t.Fatalf("402 workspace removal PUTs=%d groups=%v", putCalls, groupIDs)
	}
}

func TestRemoveSub2MonitorGroupWorkspaceMergesLatestGroupsWithETag(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	const (
		hubID   = "hub-monitor-etag"
		groupID = 12
	)
	readCount := 0
	groupIDs := []int{7, groupID}
	server := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == fmt.Sprintf("%s/%d", sub2GroupsPath, groupID):
			writeSub2Monitor402TestGroup(t, response, hubID, groupID, "")
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
				"items": []any{map[string]any{"id": 401, "workspace_id": "workspace-etag", "last_http_status": 402}},
				"total": 1, "page": 1, "page_size": 20, "pages": 1,
			}})
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath+"/401":
			readCount++
			current := append([]int(nil), groupIDs...)
			etag := `"v1"`
			if readCount == 3 {
				// Simulate another operator adding a business group between
				// our initial read and the mutation.
				current = []int{7, groupID, 99}
				etag = `"v2"`
			}
			response.Header().Set("ETag", etag)
			_ = json.NewEncoder(response).Encode(map[string]any{"data": map[string]any{
				"id": 401, "workspace_id": "workspace-etag", "last_http_status": 402, "group_ids": current,
			}})
		case request.Method == http.MethodPut && request.URL.Path == sub2HealthPath+"/401":
			if request.Header.Get("If-Match") != `"v2"` {
				t.Fatalf("If-Match=%q", request.Header.Get("If-Match"))
			}
			var payload struct {
				GroupIDs []int `json:"group_ids"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(payload.GroupIDs, []int{7, 99}) {
				t.Fatalf("PUT groups=%v", payload.GroupIDs)
			}
			groupIDs = append(make([]int, 0, len(payload.GroupIDs)), payload.GroupIDs...)
			_ = json.NewEncoder(response).Encode(map[string]any{"success": true})
		default:
			http.Error(response, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	removed, err := newSub2Monitor402TestAdapter(t, server, hubID, groupID).RemoveSub2MonitorGroupWorkspace(t.Context(), "workspace-etag")
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 || !slices.Equal(groupIDs, []int{7, 99}) || readCount != 4 {
		t.Fatalf("removed=%d groups=%v detail_reads=%d", removed, groupIDs, readCount)
	}
}
