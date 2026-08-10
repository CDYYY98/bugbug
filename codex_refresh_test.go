package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodexRefreshClientUsesFormAndRetainsRefreshToken(t *testing.T) {
	const oldRefreshToken = "rt-old"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method=%s", r.Method)
		}
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			t.Fatalf("content-type=%q", got)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		wantForm := url.Values{
			"client_id":     {DefaultCodexOAuthClientID},
			"grant_type":    {"refresh_token"},
			"refresh_token": {oldRefreshToken},
		}
		if r.Form.Encode() != wantForm.Encode() {
			t.Fatalf("form=%q want=%q", r.Form.Encode(), wantForm.Encode())
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"at-new","id_token":"id-new","expires_in":3600}`)
	}))
	defer server.Close()

	client := NewCodexRefreshClient(server.Client(), server.URL+"/api/oauth/oauth2/token")
	response, err := client.Refresh(context.Background(), oldRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if response.AccessToken != "at-new" || response.RefreshToken != oldRefreshToken || response.IDToken != "id-new" || response.ExpiresIn != 3600 {
		t.Fatalf("unexpected response: %+v", response)
	}
}

func TestCodexRefreshClientFallsBackAndAcceptsRotatedRefreshToken(t *testing.T) {
	var primaryCalls atomic.Int32
	var fallbackCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/oauth/oauth2/token":
			primaryCalls.Add(1)
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		case "/oauth/token":
			fallbackCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"at-new","refresh_token":"rt-rotated"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewCodexRefreshClient(
		server.Client(),
		server.URL+"/api/oauth/oauth2/token",
		server.URL+"/oauth/token",
	)
	response, err := client.Refresh(context.Background(), "rt-old")
	if err != nil {
		t.Fatal(err)
	}
	if response.AccessToken != "at-new" || response.RefreshToken != "rt-rotated" {
		t.Fatalf("unexpected response: %+v", response)
	}
	if primaryCalls.Load() != 1 || fallbackCalls.Load() != 1 {
		t.Fatalf("calls primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}
}

func TestCodexRefreshClientDoesNotFollowRedirect(t *testing.T) {
	var redirectedCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirectedCalls.Add(1)
			fmt.Fprint(w, `{"access_token":"must-not-be-used"}`)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	client := NewCodexRefreshClient(server.Client(), server.URL+"/token")
	_, err := client.Refresh(context.Background(), "rt-old")
	var httpErr *CodexOAuthHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("expected redirect HTTP error, got %T: %v", err, err)
	}
	if redirectedCalls.Load() != 0 {
		t.Fatalf("redirect target was called %d times", redirectedCalls.Load())
	}
}

func TestCodexRefreshClientTypedErrors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		headers    map[string]string
		body       string
		assert     func(*testing.T, error)
	}{
		{
			name:       "invalid_grant",
			statusCode: http.StatusBadRequest,
			body:       `{"error":"invalid_grant","error_description":"expired rt-old"}`,
			assert: func(t *testing.T, err error) {
				var target *CodexInvalidGrantError
				if !errors.As(err, &target) || target.StatusCode != http.StatusBadRequest {
					t.Fatalf("got %T: %v", err, err)
				}
				if strings.Contains(err.Error(), "rt-old") || !strings.Contains(err.Error(), "[redacted]") {
					t.Fatalf("refresh token was not redacted: %v", err)
				}
			},
		},
		{
			name:       "rate_limit",
			statusCode: http.StatusTooManyRequests,
			headers:    map[string]string{"Retry-After": "7"},
			body:       `{"error":"rate_limit_exceeded"}`,
			assert: func(t *testing.T, err error) {
				var target *CodexRateLimitError
				if !errors.As(err, &target) || target.RetryAfter != 7*time.Second {
					t.Fatalf("got %T: %v", err, err)
				}
			},
		},
		{
			name:       "server_error",
			statusCode: http.StatusServiceUnavailable,
			body:       `{"error":{"code":"temporarily_unavailable","message":"retry later"}}`,
			assert: func(t *testing.T, err error) {
				var target *CodexServerError
				if !errors.As(err, &target) || target.StatusCode != http.StatusServiceUnavailable {
					t.Fatalf("got %T: %v", err, err)
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for key, value := range test.headers {
					w.Header().Set(key, value)
				}
				w.WriteHeader(test.statusCode)
				fmt.Fprint(w, test.body)
			}))
			defer server.Close()

			client := NewCodexRefreshClient(server.Client(), server.URL+"/token")
			_, err := client.Refresh(context.Background(), "rt-old")
			if err == nil {
				t.Fatal("expected error")
			}
			test.assert(t, err)
		})
	}
}

func TestCodexRefreshClientReturnsNetworkError(t *testing.T) {
	httpClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}
	client := NewCodexRefreshClient(httpClient, "https://auth.example/token")
	_, err := client.Refresh(context.Background(), "rt-old")
	var networkErr *CodexNetworkError
	if !errors.As(err, &networkErr) || !strings.Contains(networkErr.Error(), "dial failed") {
		t.Fatalf("got %T: %v", err, err)
	}
}

func TestCodexRefreshClientEnforcesTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		fmt.Fprint(w, `{"access_token":"too-late"}`)
	}))
	defer server.Close()

	client := NewCodexRefreshClient(server.Client(), server.URL+"/token")
	client.Timeout = 25 * time.Millisecond
	_, err := client.Refresh(context.Background(), "rt-old")
	var networkErr *CodexNetworkError
	if !errors.As(err, &networkErr) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline network error, got %T: %v", err, err)
	}
}

func TestCodexRefreshClientLimitsResponseSize(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"access_token":"`+strings.Repeat("a", 256)+`"}`)
	}))
	defer server.Close()

	client := NewCodexRefreshClient(server.Client(), server.URL+"/token")
	client.MaxResponseBytes = 64
	_, err := client.Refresh(context.Background(), "rt-old")
	var responseErr *CodexOAuthResponseError
	if !errors.As(err, &responseErr) || !strings.Contains(err.Error(), "exceeds 64 bytes") {
		t.Fatalf("got %T: %v", err, err)
	}
}

func TestCodexRefreshClientRequiresAccessToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"refresh_token":"rt-rotated"}`)
	}))
	defer server.Close()

	client := NewCodexRefreshClient(server.Client(), server.URL+"/token")
	_, err := client.Refresh(context.Background(), "rt-old")
	var responseErr *CodexOAuthResponseError
	if !errors.As(err, &responseErr) || !strings.Contains(err.Error(), "missing access_token") {
		t.Fatalf("got %T: %v", err, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}
