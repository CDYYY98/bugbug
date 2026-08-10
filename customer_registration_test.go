package main

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestCustomerRegistrationLimiter(t *testing.T) {
	limiter := newCustomerRegistrationLimiter()
	now := time.Date(2026, time.July, 30, 12, 0, 0, 0, time.UTC)
	for attempt := 0; attempt < customerRegistrationLimit; attempt++ {
		if !limiter.allow("203.0.113.9", now) {
			t.Fatalf("attempt %d rejected before the configured limit", attempt+1)
		}
	}
	if limiter.allow("203.0.113.9", now) {
		t.Fatal("attempt above the configured limit was accepted")
	}
	if !limiter.allow("203.0.113.10", now) {
		t.Fatal("independent client was rejected")
	}
	if !limiter.allow("203.0.113.9", now.Add(customerRegistrationWindow)) {
		t.Fatal("expired registration window was not released")
	}
}

func TestCustomerRegistrationClient(t *testing.T) {
	t.Setenv("CODEXFLOW_TRUST_PROXY", "")
	request := httptest.NewRequest("POST", "https://example.com/api/customer/register", nil)
	request.RemoteAddr = "198.51.100.20:443"
	request.Header.Set("X-Real-IP", "203.0.113.12")
	if got := customerRegistrationClient(request); got != "198.51.100.20" {
		t.Fatalf("untrusted proxy header must be ignored, got %q", got)
	}
	t.Setenv("CODEXFLOW_TRUST_PROXY", "1")
	if got := customerRegistrationClient(request); got != "203.0.113.12" {
		t.Fatalf("trusted real client address = %q", got)
	}
}
