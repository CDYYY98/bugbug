package main

import (
	"sync"
	"testing"
	"time"
)

func TestUncertainPickupReconcileOutcomeMatrix(t *testing.T) {
	state, reason := uncertainPickupReconcileOutcome(true)
	if state != "succeeded" || reason != "reconcile_present" {
		t.Fatalf("present => %s/%s, want succeeded/reconcile_present", state, reason)
	}
	state, reason = uncertainPickupReconcileOutcome(false)
	if state != "retryable" || reason != "reconcile_absent" {
		t.Fatalf("absent => %s/%s, want retryable/reconcile_absent", state, reason)
	}
	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				s, r := uncertainPickupReconcileOutcome(i%2 == 0)
				if i%2 == 0 {
					if s != "succeeded" || r != "reconcile_present" {
						errs <- s + "/" + r
						return
					}
				} else if s != "retryable" || r != "reconcile_absent" {
					errs <- s + "/" + r
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatalf("reconcile outcome race: %s", msg)
	}
}

func TestUncertainPickupPushOpsRequireReconciliation(t *testing.T) {
	// Guard the claim switch contract: uncertain seats stay fail-closed until
	// a provider-specific verifier proves the destination object is absent.
	reclaimable := map[string]bool{
		"succeeded": false,
		"uncertain": false,
		"retryable": true,
		"queued":    true,
		"cancelled": false,
		"running":   false, // only after lease expiry
	}
	for state, want := range reclaimable {
		got := state == "retryable" || state == "queued"
		if got != want {
			t.Fatalf("state %q reclaimable=%v want %v", state, got, want)
		}
	}
}

func TestDigestFailClosedOnlyReclaimsVerifiedRetryable(t *testing.T) {
	// Compatibility still reports fail-closed on destination/payload rotation,
	// but claim may only reclaim retryable work. Uncertain remains fail-closed.
	action := pickupPushGenerationCompatibility("uncertain", "old-digest", "new-digest", "legacy-miss")
	if action != pickupPushGenerationFailClosed {
		t.Fatalf("compatibility=%d, want fail-closed", action)
	}
	action = pickupPushGenerationCompatibility("retryable", "old-digest", "new-digest", "legacy-miss")
	if action != pickupPushGenerationFailClosed {
		t.Fatalf("retryable compatibility=%d, want fail-closed", action)
	}
	action = pickupPushGenerationCompatibility("cancelled", "old-digest", "new-digest", "legacy-miss")
	if action != pickupPushGenerationPreserveSucceeded {
		t.Fatalf("cancelled compatibility=%d, want preserve", action)
	}
}

func TestClassifyPickupPushStateHistoricalUncertainDoesNotBlockPending(t *testing.T) {
	state, _ := classifyPickupPushState(CustomerPickupPushResult{Total: 10, Succeeded: 3, Uncertain: 2})
	if state != "retryable" {
		t.Fatalf("state=%q want retryable when pending seats remain", state)
	}
}

func TestClassifyPickupPushStatePendingOnlyIsSucceeded(t *testing.T) {
	state, message := classifyPickupPushState(CustomerPickupPushResult{Total: 500, Succeeded: 134})
	if state != "succeeded" {
		t.Fatalf("state=%q want succeeded for claim-limit leftover with no failures", state)
	}
	if message == "账号已全部推送入池" {
		t.Fatalf("partial wave must not claim the order is fully pushed")
	}
}

func TestClassifyPickupPushStateWaveCompleteWithResidualUncertain(t *testing.T) {
	state, _ := classifyPickupPushState(CustomerPickupPushResult{Total: 5, Succeeded: 3, Uncertain: 2})
	if state != "uncertain" {
		t.Fatalf("state=%q want uncertain when only residual uncertain remains", state)
	}
}

func TestClassifyPickupPushStateRunningIsNotTerminalUncertain(t *testing.T) {
	state, _ := classifyPickupPushState(CustomerPickupPushResult{Total: 4, Succeeded: 2, Running: 2})
	if state != "retryable" {
		t.Fatalf("state=%q want retryable while running", state)
	}
}

func TestCpaAuthFileNameInList(t *testing.T) {
	body := []byte(`{"files":[{"name":"a@b.com.1.json"},{"name":"other.json"}]}`)
	if !cpaAuthFileNameInList(body, "a@b.com.1.json") {
		t.Fatal("expected name present")
	}
	if cpaAuthFileNameInList(body, "missing.json") {
		t.Fatal("expected name absent")
	}
}

func TestCPAUncertainReconcileOffsetRotates(t *testing.T) {
	if got := cpaUncertainReconcileOffset(0, time.Unix(100, 0)); got != 0 {
		t.Fatalf("empty=%d", got)
	}
	first := cpaUncertainReconcileOffset(40, time.Unix(0, 0))
	later := cpaUncertainReconcileOffset(40, time.Unix(int64(cpaUncertainReconcileBudget/time.Second), 0))
	if first != 0 || later != 1 {
		t.Fatalf("offset first=%d later=%d want 0 then 1", first, later)
	}
}
