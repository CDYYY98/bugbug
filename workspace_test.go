package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testToken(t *testing.T, email string, workspaceIDs ...string) string {
	t.Helper()
	payload := `{"https://api.openai.com/profile":{"email":"` + email + `"}`
	if len(workspaceIDs) > 0 && workspaceIDs[0] != "" {
		payload += `,"https://api.openai.com/auth":{"chatgpt_account_id":"` + workspaceIDs[0] + `"}`
	}
	payload += `}`
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

func TestEmailFromAccessToken(t *testing.T) {
	token := testToken(t, "User@outlook.com")
	email, err := EmailFromAccessToken(token)
	if err != nil {
		t.Fatal(err)
	}
	if email != "User@outlook.com" {
		t.Fatalf("unexpected email: %s", email)
	}
}

func TestParseAccessTokensDeduplicatesWorkspace(t *testing.T) {
	token := testToken(t, "User@outlook.com", "workspace-1")
	items, err := ParseAccessTokens("Bearer " + token + "\n" + token)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}
	if items[0].WorkspaceID != "workspace-1" {
		t.Fatalf("unexpected workspace: %#v", items[0])
	}
}

func TestParseAccessTokensAllowsSameEmailAcrossWorkspaces(t *testing.T) {
	first := testToken(t, "same@example.com", "workspace-1")
	second := testToken(t, "same@example.com", "workspace-2")
	items, err := ParseAccessTokens(first + "\n" + second)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].WorkspaceID != "workspace-1" || items[1].WorkspaceID != "workspace-2" {
		t.Fatalf("unexpected parsed accounts: %#v", items)
	}
}

func TestParseAccessTokensUsesLatestTokenForWorkspace(t *testing.T) {
	first := testToken(t, "old@example.com", "workspace-1")
	second := testToken(t, "new@example.com", "workspace-1")
	items, err := ParseAccessTokens(first + "\n" + second)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Email != "new@example.com" || items[0].Token != second {
		t.Fatalf("latest workspace token did not win: %#v", items)
	}
}

func TestParseAccessTokensRejectsMissingWorkspace(t *testing.T) {
	if _, err := ParseAccessTokens(testToken(t, "missing@example.com")); err == nil || !strings.Contains(err.Error(), "workspace_id") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseParentSessionsBindsWorkspaceFromJSON(t *testing.T) {
	payload := `{"https://api.openai.com/profile":{"email":"owner@example.com"},"https://api.openai.com/auth":{"chatgpt_account_id":"workspace-123"}}`
	token := "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
	input, err := json.Marshal(map[string]any{
		"user":         map[string]any{"email": "owner@example.com"},
		"account":      map[string]any{"id": "workspace-123"},
		"accessToken":  token,
		"sessionToken": "must-not-be-stored",
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := ParseParentSessions(string(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("unexpected sessions: %#v", sessions)
	}
	if sessions[0].Email != "owner@example.com" || sessions[0].WorkspaceID != "workspace-123" || sessions[0].Token != token {
		t.Fatalf("unexpected parsed session: %#v", sessions[0])
	}
}

func TestParseParentSessionsRejectsMismatchedEmail(t *testing.T) {
	token := testToken(t, "token-owner@example.com")
	input, _ := json.Marshal(map[string]any{
		"user":        map[string]any{"email": "other@example.com"},
		"account":     map[string]any{"id": "workspace-123"},
		"accessToken": token,
	})
	if _, err := ParseParentSessions(string(input)); err == nil || !strings.Contains(err.Error(), "不匹配") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseProxyListSupportsBatchFormats(t *testing.T) {
	proxies, err := ParseProxyList(
		"127.0.0.1:7890\nproxy.example.com:8080:user:pass\nhttp://127.0.0.1:7890",
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(proxies) != 2 {
		t.Fatalf("expected two deduplicated proxies, got %#v", proxies)
	}
	if proxies[0] != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected first proxy: %s", proxies[0])
	}
	if proxies[1] != "http://user:pass@proxy.example.com:8080" {
		t.Fatalf("unexpected credential proxy: %s", proxies[1])
	}
}

func TestParseProxyListRejectsInvalidPort(t *testing.T) {
	if _, err := ParseProxyList("127.0.0.1:70000"); err == nil {
		t.Fatal("invalid port should fail")
	}
}

func TestWorkspaceRequestJoin(t *testing.T) {
	var called bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if r.URL.Path != "/backend-api/accounts/workspace-123/invites/request" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-at" {
			t.Errorf("unexpected authorization: %s", got)
		}
		if got := r.Header.Get("oai-device-id"); got != "device-123" {
			t.Errorf("unexpected device id: %s", got)
		}
		if r.ContentLength != 0 {
			t.Errorf("expected zero length body, got %d", r.ContentLength)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	client := WorkspaceClient{BaseURL: upstream.URL, HTTP: upstream.Client()}
	if err := client.RequestJoin(context.Background(), "workspace-123", "test-at", "device-123"); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("upstream was not called")
	}
}

func TestWorkspaceRequestTreatsExistingRequestAsSuccess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"detail":"request already pending"}`))
	}))
	defer upstream.Close()
	client := WorkspaceClient{BaseURL: upstream.URL, HTTP: upstream.Client()}
	if err := client.RequestJoin(context.Background(), "workspace-123", "test-at", ""); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceRequestJoinOnceNoRetry(t *testing.T) {
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if r.URL.Path != "/backend-api/accounts/workspace-123/invites/request" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"detail":"rate limited"}`))
	}))
	defer upstream.Close()

	client := WorkspaceClient{BaseURL: upstream.URL, HTTP: upstream.Client()}
	err := client.RequestJoinOnce(context.Background(), "workspace-123", "test-at", "device-1")
	if err == nil {
		t.Fatal("expected 429 error")
	}
	var workspaceErr *WorkspaceError
	if !errors.As(err, &workspaceErr) || workspaceErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("RequestJoinOnce must not retry, calls=%d", calls)
	}
}

func TestSetDefaultChatGPTSeat(t *testing.T) {
	var called bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if r.URL.Path != "/backend-api/accounts/workspace-123/settings/default_seat_type" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer parent-at" {
			t.Errorf("unexpected authorization: %s", got)
		}
		if got := r.Header.Get("chatgpt-account-id"); got != "workspace-123" {
			t.Errorf("unexpected account id: %s", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != `{"value":"default"}` {
			t.Errorf("unexpected body: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"value":"default"}`))
	}))
	defer upstream.Close()

	client := WorkspaceClient{BaseURL: upstream.URL, HTTP: upstream.Client()}
	if err := client.SetDefaultChatGPTSeat(context.Background(), "workspace-123", "parent-at", "device-123"); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("upstream was not called")
	}
}

func TestListWorkspaceUsersPaginates(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/accounts/workspace-123/users" {
			http.NotFound(w, r)
			return
		}
		offset := r.URL.Query().Get("offset")
		w.Header().Set("Content-Type", "application/json")
		if offset == "0" {
			items := make([]WorkspaceUser, 100)
			for index := range items {
				items[index] = WorkspaceUser{ID: "codex-user", Email: "codex@example.com", SeatType: "usage_based"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": 101})
			return
		}
		if offset != "100" {
			t.Fatalf("unexpected offset: %s", offset)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []WorkspaceUser{{ID: "last-user", Email: "last@example.com", SeatType: "default"}},
			"total": 101,
		})
	}))
	defer upstream.Close()

	client := WorkspaceClient{BaseURL: upstream.URL, HTTP: upstream.Client()}
	users, err := client.ListWorkspaceUsers(context.Background(), "workspace-123", "parent-at", "device-123")
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 101 || users[100].ID != "last-user" {
		t.Fatalf("unexpected users: count=%d last=%#v", len(users), users[len(users)-1])
	}
}

func TestSetWorkspaceUserSeatType(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if r.URL.Path != "/backend-api/accounts/workspace-123/users/user-456" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != `{"seat_type":"default"}` {
			t.Errorf("unexpected body: %s", body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	client := WorkspaceClient{BaseURL: upstream.URL, HTTP: upstream.Client()}
	err := client.SetWorkspaceUserSeatType(
		context.Background(),
		"workspace-123",
		WorkspaceUser{ID: "user-456", Email: "user@example.com", SeatType: "usage_based"},
		"default",
		"parent-at",
		"device-123",
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestContainsWorkspace(t *testing.T) {
	data := map[string]any{"accounts": []any{map[string]any{"workspace_id": "target"}}}
	if !containsWorkspace(data, "target") {
		t.Fatal("workspace should be found")
	}
}
