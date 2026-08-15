package main

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHubAuthStatusFromError(t *testing.T) {
	if got := hubAuthStatusFromError(nil); got != 0 {
		t.Fatalf("nil=%d", got)
	}
	if got := hubAuthStatusFromError(errors.New("sub2 import http_502")); got != 0 {
		t.Fatalf("502=%d, want 0 so Cloudflare/5xx keep retrying", got)
	}
	if got := hubAuthStatusFromError(errors.New("sub2 import http_401")); got != http.StatusUnauthorized {
		t.Fatalf("401=%d", got)
	}
	if got := hubAuthStatusFromError(&CustomerHubManagementError{Operation: "list_accounts", StatusCode: 401, Message: "Invalid admin API key"}); got != http.StatusUnauthorized {
		t.Fatalf("management 401=%d", got)
	}
	if got := hubAuthStatusFromError(ErrCustomerHubAuth); got != 0 {
		t.Fatalf("sentinel without http code should not look like a remote 401: %d", got)
	}
}

func TestCustomerHubProbeHTTPStatusMapsAuthAndTransport(t *testing.T) {
	if got := customerHubProbeHTTPStatus(CustomerHubProbeResult{OK: true, Status: "valid_live"}); got != http.StatusOK {
		t.Fatalf("ok=%d", got)
	}
	if got := customerHubProbeHTTPStatus(CustomerHubProbeResult{OK: true, Status: "not_applicable"}); got != http.StatusOK {
		t.Fatalf("cpa=%d", got)
	}
	if got := customerHubProbeHTTPStatus(CustomerHubProbeResult{StatusCode: http.StatusUnauthorized, Status: "invalid"}); got != http.StatusBadRequest {
		t.Fatalf("401=%d want 400", got)
	}
	if got := customerHubProbeHTTPStatus(CustomerHubProbeResult{StatusCode: http.StatusForbidden, Status: "invalid"}); got != http.StatusBadRequest {
		t.Fatalf("403=%d want 400", got)
	}
	if got := customerHubProbeHTTPStatus(CustomerHubProbeResult{StatusCode: http.StatusBadGateway, Status: "uncertain"}); got != http.StatusServiceUnavailable {
		t.Fatalf("502=%d want 503", got)
	}
	if got := customerHubProbeHTTPStatus(CustomerHubProbeResult{Status: "uncertain"}); got != http.StatusServiceUnavailable {
		t.Fatalf("timeout=%d want 503", got)
	}
}

func TestEnqueuePickupPushResultContract(t *testing.T) {
	queue, err := os.ReadFile("customer_pickup_push_queue.go")
	if err != nil {
		t.Fatal(err)
	}
	server, err := os.ReadFile("customer_server.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		`State:     "accepted"`,
		`Accepted:  true`,
		`Message:   "已接受推送，后台导入中"`,
	} {
		if !strings.Contains(string(queue), required) {
			t.Fatalf("enqueue result missing %q", required)
		}
	}
	if !strings.Contains(string(server), "EnqueuePickupPushJob") {
		t.Fatal("POST /push must enqueue instead of calling Hub inline")
	}
	if !strings.Contains(string(server), "http.StatusAccepted") {
		t.Fatal("POST /push must return 202")
	}
	if strings.Contains(string(server), "PushPickupOrderToHub") {
		t.Fatal("POST /push must not call PushPickupOrderToHub")
	}
}

func TestPickupPushJobStopsWhenUncertainMakesNoProgress(t *testing.T) {
	if pickupPushJobNoProgress(CustomerPickupPushResult{State: "uncertain", Uncertain: 2}) != true {
		t.Fatal("uncertain leftover with 0 succeeded must count as no progress")
	}
	if pickupPushJobNoProgress(CustomerPickupPushResult{State: "succeeded", Succeeded: 100, Total: 1000}) {
		t.Fatal("a productive wave must keep going without hitting the attempt cap")
	}
	if !pickupPushJobNoProgress(CustomerPickupPushResult{State: "retryable"}) {
		t.Fatal("empty retryable waves must count as no progress")
	}
}

func TestEnqueuePickupPushResetsAttemptAndOpsAuthLatch(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_push_queue.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(payload)
	for _, required := range []string{
		`ELSE 0`,
		`WHEN EXCLUDED.source IN ('manual', 'ops') THEN NULL`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("enqueue upsert missing %q", required)
		}
	}
	hub, err := os.ReadFile("customer_hub.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hub), "clear pickup push auth latch") {
		t.Fatal("re-saving a Hub key must clear the 401 job latch")
	}
}

func TestPickupPushJobBackoffClamps(t *testing.T) {
	if got := pickupPushJobBackoff(1); got != 5*time.Second {
		t.Fatalf("attempt 1 = %s", got)
	}
	if got := pickupPushJobBackoff(40); got != 2*time.Minute {
		t.Fatalf("attempt 40 = %s want 2m", got)
	}
}
