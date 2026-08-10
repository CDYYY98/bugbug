package main

import (
	"testing"
	"time"
)

func TestParseSupplyServiceExpiry(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	parsed, err := parseSupplyServiceExpiry("2026-07-31T13:00:00Z", now)
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.Equal(now.Add(time.Hour)) {
		t.Fatalf("parsed expiry = %s", parsed)
	}
	if _, err := parseSupplyServiceExpiry("", now); err == nil {
		t.Fatal("missing service_expires_at must fail")
	}
	if _, err := parseSupplyServiceExpiry("2026-07-31T11:59:59Z", now); err == nil {
		t.Fatal("expired service_expires_at must fail")
	}
}
