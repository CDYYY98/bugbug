package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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
		`State:    "accepted"`,
		`Accepted: true`,
		`Message:  "已接受推送，后台导入中"`,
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
	if !pickupPushJobNoProgress(CustomerPickupPushResult{Succeeded: 20, Retryable: 5, Total: 25}) {
		t.Fatal("retryable leftovers must back off even after a partial success")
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
		`AND hub.live_push_enabled = TRUE`,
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

func TestPickupPushWorkerStartsInsteadOfWaitingTheBatch(t *testing.T) {
	worker, err := os.ReadFile("customer_pickup_push_worker.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(worker)
	if !strings.Contains(text, "StartPickupPushRound") {
		t.Fatal("pickup-push worker must overlap rounds with StartPickupPushRound")
	}
	if strings.Contains(text, "ProcessPickupPushRound") {
		t.Fatal("pickup-push worker must not wait on ProcessPickupPushRound")
	}
	queue, err := os.ReadFile("customer_pickup_push_queue.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(queue), "wait.Wait()") {
		t.Fatal("ProcessPickupPushRound must still wait for tests and ops-repush")
	}
}

func TestStartPickupPushRoundOverlapsSlowJob(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_PICKUP_PUSH_CLAIM_LIMIT", "2")
	t.Cleanup(func() {
		pickupPushClaimJobsTestHook = nil
		pickupPushRunJobTestHook = nil
	})

	var claims atomic.Int32
	hold := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	})
	var started sync.WaitGroup
	pickupPushClaimJobsTestHook = func(_ context.Context, _ time.Time, limit int) ([]pickupPushJob, error) {
		if limit < 1 {
			t.Fatalf("claim limit=%d", limit)
		}
		n := int(claims.Add(1))
		if n == 1 {
			return []pickupPushJob{{ID: "slow", OrderPublicID: "cus_slow", HubPublicID: "hub_cpa"}}, nil
		}
		if n == 2 {
			return []pickupPushJob{{ID: "fast", OrderPublicID: "cus_fast", HubPublicID: "hub_sub2"}}, nil
		}
		return nil, nil
	}
	pickupPushRunJobTestHook = func(_ context.Context, _ pickupPushJob, _ time.Time, _ *http.Client) error {
		started.Done()
		<-hold
		return nil
	}

	repo := &CustomerRepository{}
	started.Add(1)
	first, err := repo.StartPickupPushRound(context.Background(), time.Now().UTC(), nil)
	if err != nil || first != 1 {
		t.Fatalf("first start=%d err=%v, want 1", first, err)
	}
	waitStarted(t, &started)
	if got := repo.pickupPushInFlightCount(); got != 1 {
		t.Fatalf("in-flight after slow claim=%d, want 1", got)
	}

	started.Add(1)
	second, err := repo.StartPickupPushRound(context.Background(), time.Now().UTC(), nil)
	if err != nil || second != 1 {
		t.Fatalf("second start=%d err=%v, want 1 while the slow CPA job is still running", second, err)
	}
	waitStarted(t, &started)
	if got := repo.pickupPushInFlightCount(); got != 2 {
		t.Fatalf("in-flight after overlap=%d, want 2", got)
	}

	third, err := repo.StartPickupPushRound(context.Background(), time.Now().UTC(), nil)
	if err != nil || third != 0 {
		t.Fatalf("third start=%d err=%v, want 0 when in-flight is at the claim cap", third, err)
	}
	close(hold)
	waitInFlightIdle(t, repo)
}

func waitStarted(t *testing.T, started *sync.WaitGroup) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		started.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("job did not start")
	}
}

func waitInFlightIdle(t *testing.T, repo *CustomerRepository) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if repo.pickupPushInFlightCount() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("in-flight stuck at %d", repo.pickupPushInFlightCount())
}
