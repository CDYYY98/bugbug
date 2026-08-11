package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAPIErrorCodeMapping(t *testing.T) {
	cases := map[int]string{
		http.StatusUnauthorized:        "unauthorized",
		http.StatusForbidden:           "forbidden",
		http.StatusNotFound:            "not_found",
		http.StatusPaymentRequired:     "insufficient_balance",
		http.StatusTooManyRequests:     "rate_limited",
		http.StatusBadRequest:          "bad_request",
		http.StatusInternalServerError: "internal_error",
	}
	for status, want := range cases {
		if got := apiErrorCode(status, "x"); got != want {
			t.Fatalf("status %d code = %q, want %q", status, got, want)
		}
	}
	if got := apiErrorCode(http.StatusConflict, "幂等键已用于不同订单内容"); got != "idempotency_conflict" {
		t.Fatalf("idempotency code = %q", got)
	}
}

func TestWriteErrorStructuredContractAndRetryAfter(t *testing.T) {
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Retry-After", "17")
	writeError(recorder, errors.New("请求过于频繁"), http.StatusTooManyRequests)

	var body struct {
		Error      string   `json:"error"`
		Code       string   `json:"code"`
		Status     int      `json:"status"`
		Fields     []string `json:"fields"`
		RetryAfter int      `json:"retry_after"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusTooManyRequests || body.Error == "" ||
		body.Code != "rate_limited" || body.Status != http.StatusTooManyRequests ||
		body.Fields == nil || body.RetryAfter != 17 {
		t.Fatalf("structured error = status %d body %#v", recorder.Code, body)
	}
}

func TestCreatedCursorRoundTrip(t *testing.T) {
	now := time.Date(2026, 7, 30, 12, 0, 0, 123456789, time.UTC)
	cursor := formatCreatedCursor(now, "cus_abc")
	parsed, id, ok := parseCreatedCursor(cursor)
	if !ok || id != "cus_abc" || !parsed.Equal(now) {
		t.Fatalf("cursor round-trip failed: ok=%v id=%q time=%v", ok, id, parsed)
	}
	if _, _, ok := parseCreatedCursor("bad"); ok {
		t.Fatal("invalid cursor accepted")
	}
}

func TestCustomerAPILimiter(t *testing.T) {
	limiter := newCustomerAPILimiter()
	now := time.Now()
	for i := 0; i < customerAPILimit; i++ {
		ok, _ := limiter.allow("org:test", now.Add(time.Duration(i)*time.Millisecond))
		if !ok {
			t.Fatalf("request %d unexpectedly limited", i+1)
		}
	}
	ok, retry := limiter.allow("org:test", now.Add(time.Second))
	if ok || retry <= 0 {
		t.Fatalf("expected rate limit, ok=%v retry=%s", ok, retry)
	}
}

func TestShadowAutoReplenishDecisionHelpers(t *testing.T) {
	// pure structural defaults
	settings := defaultCustomerAutoReplenishSettings(time.Now())
	if settings.ExecutionMode != "shadow" || settings.Enabled {
		t.Fatalf("default settings = %#v", settings)
	}
}
