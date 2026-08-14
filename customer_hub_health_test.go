package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestIsSub2AccountNotFound(t *testing.T) {
	if isSub2AccountNotFound(nil) {
		t.Fatal("nil must not be not-found")
	}
	if !isSub2AccountNotFound(ErrCustomerHubAccountNotFound) {
		t.Fatal("sentinel must match")
	}
	if !isSub2AccountNotFound(fmt.Errorf("%w: Account not found", ErrCustomerHubAccountNotFound)) {
		t.Fatal("wrapped sentinel must match")
	}
	if !isSub2AccountNotFound(&CustomerHubManagementError{Operation: "apply_oauth_credentials", StatusCode: http.StatusNotFound, Message: "ACCOUNT_NOT_FOUND"}) {
		t.Fatal("management 404 must match")
	}
	if isSub2AccountNotFound(&CustomerHubManagementError{Operation: "apply_oauth_credentials", StatusCode: http.StatusUnauthorized, Message: "bad key"}) {
		t.Fatal("management 401 must not match")
	}
	if !isSub2AccountNotFound(errors.New(`{"code":404,"message":"Account not found","reason":"ACCOUNT_NOT_FOUND"}`)) {
		t.Fatal("reason text must match")
	}
}

func TestListSub2AccountsPaginatesAndParsesHealth(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	requestedPages := make([]int, 0, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sub2HealthPath {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "sub2-secret" {
			t.Fatalf("x-api-key missing")
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		requestedPages = append(requestedPages, page)
		w.Header().Set("Content-Type", "application/json")
		if page == 1 {
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":11,"name":"first","status":"error","schedulable":false,"expires_at":1785459600,"error_message":"Authentication failed (401)","credentials":{"email":"First@Example.com","account_id":"workspace-one"},"credentials_status":{"has_refresh_token":true}}],"total":2,"page":1,"page_size":100,"pages":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":"12","name":"second","status":"active","schedulable":true,"expires_at":"2026-08-01T01:00:00Z","error_message":"","email":"second@example.com","workspace_id":"workspace-two","has_refresh_token":false}],"total":2,"page":2,"page_size":100,"pages":2}}`))
	}))
	defer server.Close()

	adapter := newSub2HealthTestAdapter(t, server)
	accounts, err := adapter.ListSub2Accounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(requestedPages) != "[1 2]" {
		t.Fatalf("requested pages = %v", requestedPages)
	}
	if len(accounts) != 2 {
		t.Fatalf("accounts = %#v", accounts)
	}
	if accounts[0].Email != "first@example.com" || accounts[0].WorkspaceID != "workspace-one" || !accounts[0].HasRefreshToken {
		t.Fatalf("first = %#v", accounts[0])
	}
	if accounts[0].ExpiresAt == nil || accounts[0].ExpiresAt.Location() != time.UTC {
		t.Fatalf("first expiry = %v", accounts[0].ExpiresAt)
	}
	if accounts[1].ID != 12 || !accounts[1].Schedulable || accounts[1].ExpiresAt == nil || accounts[1].ExpiresAt.Format(time.RFC3339) != "2026-08-01T01:00:00Z" {
		t.Fatalf("second = %#v", accounts[1])
	}
}

func TestGetAndMatchSub2AccountUsesEmailAndJWTWorkspace(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	accessToken := healthTestJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-jwt"},
	})
	detailReads := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case sub2HealthPath:
			_, _ = w.Write([]byte(`{"data":{"items":[{"id":21,"name":"matched","email":"match@example.com","status":"active","schedulable":true},{"id":22,"name":"wrong","email":"other@example.com","workspace_id":"workspace-jwt"}],"total":2,"pages":1}}`))
		case sub2HealthPath + "/21":
			detailReads++
			response := map[string]any{"data": map[string]any{
				"id": 21, "name": "matched", "status": "active", "schedulable": true,
				"credentials":        map[string]any{"email": "MATCH@example.com", "access_token": accessToken},
				"credentials_status": map[string]any{"has_refresh_token": true},
			}}
			_ = json.NewEncoder(w).Encode(response)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	adapter := newSub2HealthTestAdapter(t, server)
	account, err := adapter.MatchSub2Account(t.Context(), "Match@Example.com", "workspace-jwt")
	if err != nil {
		t.Fatal(err)
	}
	if detailReads != 1 || account.ID != 21 || account.WorkspaceID != "workspace-jwt" || account.Email != "match@example.com" {
		t.Fatalf("match = %#v detail_reads=%d", account, detailReads)
	}
	if _, err := adapter.MatchSub2Account(t.Context(), "match@example.com", "wrong-workspace"); !errors.Is(err, ErrCustomerHubAccountNotFound) {
		t.Fatalf("wrong workspace error = %v", err)
	}
}

func TestSub2AccountTestSeparatesHubAndAccountUnauthorized(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Run("account_401_inside_successful_management_sse", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != sub2HealthPath+"/31/test" || r.Method != http.MethodPost {
				t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			if r.Header.Get("Accept") != "text/event-stream" || !strings.Contains(r.Header.Get("Content-Type"), "application/json") {
				t.Fatalf("unexpected headers: %#v", r.Header)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"test_start\"}\n\ndata: {\"type\":\"error\",\"error\":\"API returned 401: bad token\"}\n\n"))
		}))
		defer server.Close()

		result, err := newSub2HealthTestAdapter(t, server).TestSub2Account(t.Context(), 31)
		if err != nil {
			t.Fatal(err)
		}
		if result.HubStatusCode != http.StatusOK || result.HubUnauthorized || !result.AccountUnauthorized || result.AccountStatusCode != http.StatusUnauthorized || result.OK {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("management_api_401", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":401,"message":"invalid api key"}`))
		}))
		defer server.Close()

		result, err := newSub2HealthTestAdapter(t, server).TestSub2Account(t.Context(), 32)
		if err != nil {
			t.Fatal(err)
		}
		if !result.HubUnauthorized || result.AccountUnauthorized || result.HubStatusCode != http.StatusUnauthorized {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("successful_account_test", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("data:{\"type\":\"content\",\"text\":\"ok\"}\n\ndata: {\"type\":\"test_complete\",\"success\":true}\n\n"))
		}))
		defer server.Close()

		result, err := newSub2HealthTestAdapter(t, server).TestSub2Account(t.Context(), 33)
		if err != nil {
			t.Fatal(err)
		}
		if !result.OK || result.HubUnauthorized || result.AccountUnauthorized || result.ErrorMessage != "" {
			t.Fatalf("result = %#v", result)
		}
	})
}

func TestListSub2AccountsReturnsTypedManagementUnauthorized(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"invalid key"}`))
	}))
	defer server.Close()

	_, err := newSub2HealthTestAdapter(t, server).ListSub2Accounts(t.Context())
	var managementErr *CustomerHubManagementError
	if !errors.As(err, &managementErr) || !managementErr.Unauthorized() {
		t.Fatalf("error = %T %v", err, err)
	}
}

func newSub2HealthTestAdapter(t *testing.T, server *httptest.Server) *CustomerHubHTTPAdapter {
	t.Helper()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api",
		BaseURL: server.URL,
		APIKey:  "sub2-secret",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func TestApplySub2OAuthCredentialsEnablesScheduling(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var applyCalls, enableCalls int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == sub2HealthPath+"/21/apply-oauth-credentials":
			applyCalls++
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.Method == http.MethodPost && r.URL.Path == sub2HealthPath+"/21/schedulable":
			enableCalls++
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if payload["schedulable"] != true {
				t.Fatalf("enable payload = %#v", payload)
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.Method == http.MethodPut && r.URL.Path == sub2HealthPath+"/21":
			t.Fatalf("enable must not use PUT /accounts/:id; Sub2 Update ignores schedulable")
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	adapter := newSub2HealthTestAdapter(t, server)
	accountJSON := json.RawMessage(`{"credentials":{"access_token":"new-access","refresh_token":"new-refresh","email":"match@example.com"}}`)
	if err := adapter.ApplySub2OAuthCredentials(t.Context(), 21, accountJSON, "idem-apply"); err != nil {
		t.Fatal(err)
	}
	if applyCalls != 1 || enableCalls != 1 {
		t.Fatalf("apply=%d enable=%d, want 1 each", applyCalls, enableCalls)
	}
}

func healthTestJWT(t *testing.T, payload map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return "header." + base64.RawURLEncoding.EncodeToString(raw) + ".signature"
}
