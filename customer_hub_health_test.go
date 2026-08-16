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
			items := []map[string]any{{
				"id": 11, "name": "first", "status": "error", "schedulable": false,
				"expires_at": 1785459600, "error_message": "Authentication failed (401)",
				"credentials":        map[string]any{"email": "First@Example.com", "account_id": "workspace-one"},
				"credentials_status": map[string]any{"has_refresh_token": true},
			}}
			for id := 100; id < 119; id++ {
				items = append(items, map[string]any{
					"id": id, "name": fmt.Sprintf("filler-%d", id),
					"email":        fmt.Sprintf("filler-%d@example.com", id),
					"workspace_id": fmt.Sprintf("workspace-%d", id),
					"status":       "active", "schedulable": true,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"items": items, "total": 21, "page": 1, "page_size": 20, "pages": 2,
			}})
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":"12","name":"second","status":"active","schedulable":true,"expires_at":"2026-08-01T01:00:00Z","error_message":"","email":"second@example.com","workspace_id":"workspace-two","has_refresh_token":false}],"total":21,"page":2,"page_size":20,"pages":2}}`))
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
	if len(accounts) != 21 {
		t.Fatalf("accounts = %#v", accounts)
	}
	if accounts[0].Email != "first@example.com" || accounts[0].WorkspaceID != "workspace-one" || !accounts[0].HasRefreshToken {
		t.Fatalf("first = %#v", accounts[0])
	}
	if accounts[0].ExpiresAt == nil || accounts[0].ExpiresAt.Location() != time.UTC {
		t.Fatalf("first expiry = %v", accounts[0].ExpiresAt)
	}
	if accounts[20].ID != 12 || !accounts[20].Schedulable || accounts[20].ExpiresAt == nil || accounts[20].ExpiresAt.Format(time.RFC3339) != "2026-08-01T01:00:00Z" {
		t.Fatalf("second = %#v", accounts[20])
	}
}

func TestListSub2AccountsRestartsWithSmallerPagesInsteadOfParsingTruncatedJSON(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	largeIgnoredField := strings.Repeat("x", 450_000)
	requestedPageSizes := make([]int, 0, 3)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		requestedPageSizes = append(requestedPageSizes, pageSize)
		start := (page - 1) * pageSize
		stop := min(20, start+pageSize)
		items := make([]map[string]any, 0, max(0, stop-start))
		for index := start; index < stop; index++ {
			items = append(items, map[string]any{
				"id": 1000 + index, "name": fmt.Sprintf("large-%d", index),
				"email":        fmt.Sprintf("large-%d@example.com", index),
				"workspace_id": fmt.Sprintf("workspace-large-%d", index),
				"status":       "active", "schedulable": true, "ignored": largeIgnoredField,
			})
		}
		pages := max(1, (20+pageSize-1)/pageSize)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"items": items, "total": 20, "page": page, "page_size": pageSize, "pages": pages,
		}})
	}))
	defer server.Close()

	accounts, err := newSub2HealthTestAdapter(t, server).ListSub2Accounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 20 {
		t.Fatalf("accounts=%d want 20", len(accounts))
	}
	if fmt.Sprint(requestedPageSizes) != "[20 10 10]" {
		t.Fatalf("page sizes=%v want restart at 10", requestedPageSizes)
	}
}

func TestListSub2AccountsRetriesMalformedSuccessfulResponse(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests < sub2AccountReadAttempts {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0,"page":1,"page_size":20,"pages":1}}`))
	}))
	defer server.Close()

	accounts, err := newSub2HealthTestAdapter(t, server).ListSub2Accounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 0 || requests != sub2AccountReadAttempts {
		t.Fatalf("accounts=%d requests=%d", len(accounts), requests)
	}
}

func TestGetSub2AccountRetriesTransientAndMalformedResponses(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Run("malformed_success", func(t *testing.T) {
		requests := 0
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			if requests == 1 {
				_, _ = w.Write([]byte(`{"data":`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"id":41,"email":"detail@example.com","workspace_id":"WORKSPACE-DETAIL","status":"active","schedulable":true}}`))
		}))
		defer server.Close()

		account, err := newSub2HealthTestAdapter(t, server).GetSub2Account(t.Context(), 41)
		if err != nil {
			t.Fatal(err)
		}
		if account.ID != 41 || account.WorkspaceID != "workspace-detail" || requests != 2 {
			t.Fatalf("account=%#v requests=%d", account, requests)
		}
	})

	t.Run("rate_limited", func(t *testing.T) {
		requests := 0
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			if requests == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"id":42,"email":"rate@example.com","workspace_id":"workspace-rate","status":"active","schedulable":true}}`))
		}))
		defer server.Close()

		account, err := newSub2HealthTestAdapter(t, server).GetSub2Account(t.Context(), 42)
		if err != nil {
			t.Fatal(err)
		}
		if account.ID != 42 || requests != 2 {
			t.Fatalf("account=%#v requests=%d", account, requests)
		}
	})
}

func TestGetSub2AccountRejectsMismatchedResponseID(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"data":{"id":99,"email":"wrong@example.com","workspace_id":"workspace-wrong"}}`))
	}))
	defer server.Close()

	_, err := newSub2HealthTestAdapter(t, server).GetSub2Account(t.Context(), 43)
	if !errors.Is(err, ErrCustomerHubAccountIdentityMismatch) || requests != 1 {
		t.Fatalf("err=%v requests=%d", err, requests)
	}
}

func TestGetSub2AccountDoesNotRetryConfigurationBlockedResponses(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			requests := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"management credentials rejected"}`))
			}))
			defer server.Close()

			_, err := newSub2HealthTestAdapter(t, server).GetSub2Account(t.Context(), 44)
			var management *CustomerHubManagementError
			if !errors.As(err, &management) || !management.ConfigurationBlocked() {
				t.Fatalf("err=%v", err)
			}
			if requests != 1 {
				t.Fatalf("requests=%d want 1", requests)
			}
		})
	}
}

func TestSub2RetryAfterDelay(t *testing.T) {
	now := time.Date(2026, time.August, 15, 10, 0, 0, 0, time.UTC)
	if delay, ok := sub2RetryAfterDelay("3", now); !ok || delay != 3*time.Second {
		t.Fatalf("seconds delay=%v ok=%v", delay, ok)
	}
	when := now.Add(4 * time.Second).Format(http.TimeFormat)
	if delay, ok := sub2RetryAfterDelay(when, now); !ok || delay != 4*time.Second {
		t.Fatalf("date delay=%v ok=%v", delay, ok)
	}
	if _, ok := sub2RetryAfterDelay("invalid", now); ok {
		t.Fatal("invalid Retry-After was accepted")
	}
}

func TestResolveSub2AccountUsesStoredNumericIDWithoutListing(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == sub2HealthPath {
			t.Fatal("numeric binding must not list the Hub")
		}
		if r.Method != http.MethodGet || r.URL.Path != sub2HealthPath+"/77" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":{"id":77,"email":"bound@example.com","workspace_id":"workspace-bound","status":"active","schedulable":true}}`))
	}))
	defer server.Close()

	account, err := newSub2HealthTestAdapter(t, server).ResolveSub2Account(
		t.Context(), "77", "bound@example.com", "workspace-bound",
	)
	if err != nil {
		t.Fatal(err)
	}
	if account.ID != 77 {
		t.Fatalf("account=%#v", account)
	}
}

func TestResolveSub2AccountFallsBackFromUntrustedSearch(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	searchCalls, fullCalls := 0, 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if search := r.URL.Query().Get("search"); search != "" {
			searchCalls++
			_, _ = w.Write([]byte(`{"data":{"items":[{"id":55,"email":"Target@Example.com","workspace_id":" WORKSPACE-FALLBACK "}]}}`))
			return
		}
		fullCalls++
		_, _ = w.Write([]byte(`{"data":{"items":[{"id":55,"email":"target@example.com","workspace_id":"workspace-fallback","status":"active"}],"total":1,"page":1,"page_size":20,"pages":1}}`))
	}))
	defer server.Close()

	account, err := newSub2HealthTestAdapter(t, server).ResolveSub2Account(
		t.Context(), "", "TARGET@example.com", " WORKSPACE-FALLBACK ",
	)
	if err != nil {
		t.Fatal(err)
	}
	if account.ID != 55 || searchCalls != 1 || fullCalls != 1 {
		t.Fatalf("account=%#v search_calls=%d full_calls=%d", account, searchCalls, fullCalls)
	}
}

func TestListSub2AccountsRestartsAfterPaginationDrift(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	pageOneCalls, pageTwoCalls := 0, 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		switch page {
		case 1:
			pageOneCalls++
			items := make([]map[string]any, 0, pageSize)
			for id := 1; id <= pageSize; id++ {
				items = append(items, map[string]any{"id": id, "email": fmt.Sprintf("%d@example.com", id), "workspace_id": fmt.Sprintf("workspace-%d", id)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"items": items, "total": 21, "page": 1, "page_size": pageSize, "pages": 2,
			}})
		case 2:
			pageTwoCalls++
			total := 22
			if pageTwoCalls > 1 {
				total = 21
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"items": []map[string]any{{"id": 21, "email": "21@example.com", "workspace_id": "workspace-21"}},
				"total": total, "page": 2, "page_size": pageSize, "pages": 2,
			}})
		default:
			t.Fatalf("unexpected page %d", page)
		}
	}))
	defer server.Close()

	accounts, err := newSub2HealthTestAdapter(t, server).ListSub2Accounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 21 || pageOneCalls != 2 || pageTwoCalls != 2 {
		t.Fatalf("accounts=%d page1=%d page2=%d", len(accounts), pageOneCalls, pageTwoCalls)
	}
}

func TestListSub2AccountsRepeatedPaginationDriftReturnsNoPartialResult(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	pageOneCalls, pageTwoCalls := 0, 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		switch page {
		case 1:
			pageOneCalls++
			items := make([]map[string]any, 0, pageSize)
			for id := 1; id <= pageSize; id++ {
				items = append(items, map[string]any{
					"id": id, "email": fmt.Sprintf("%d@example.test", id),
					"workspace_id": fmt.Sprintf("workspace-%d", id),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"items": items, "total": 21, "page": 1, "page_size": pageSize, "pages": 2,
			}})
		case 2:
			pageTwoCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"items": []map[string]any{{"id": 21, "email": "21@example.test", "workspace_id": "workspace-21"}},
				"total": 22, "page": 2, "page_size": pageSize, "pages": 2,
			}})
		default:
			t.Fatalf("unexpected page %d", page)
		}
	}))
	defer server.Close()

	accounts, err := newSub2HealthTestAdapter(t, server).ListSub2Accounts(t.Context())
	if !errors.Is(err, ErrSub2AccountListInconsistent) {
		t.Fatalf("err=%v", err)
	}
	if accounts != nil {
		t.Fatalf("partial accounts returned: %#v", accounts)
	}
	if pageOneCalls != 2 || pageTwoCalls != 2 {
		t.Fatalf("page1=%d page2=%d want 2/2", pageOneCalls, pageTwoCalls)
	}
}

func TestListSub2AccountsAcceptsChunkedLargeIgnoredField(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	largeField := strings.Repeat("x", 1400*1024)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"items":[{"id":61,"email":"chunked@example.com","workspace_id":"workspace-chunked","ignored":"`))
		for start := 0; start < len(largeField); start += 32 * 1024 {
			end := min(len(largeField), start+32*1024)
			_, _ = w.Write([]byte(largeField[start:end]))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
		_, _ = w.Write([]byte(`"}],"total":1,"page":1,"page_size":20,"pages":1}}`))
	}))
	defer server.Close()

	accounts, err := newSub2HealthTestAdapter(t, server).ListSub2Accounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].ID != 61 {
		t.Fatalf("accounts=%#v", accounts)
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
		case r.Method == http.MethodPost && r.URL.Path == sub2HealthPath+"/21/recover-state":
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
