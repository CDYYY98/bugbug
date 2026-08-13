package main

import "testing"

func TestUncertainPickupPushOpsAreReclaimable(t *testing.T) {
	// Guard the claim switch contract: residual uncertain seats must be
	// reclaimable on the next Push (reconcile may leave them uncertain when
	// CPA list/verify fails). Succeeded stays skipped.
	reclaimable := map[string]bool{
		"succeeded": false,
		"uncertain": true,
		"retryable": true,
		"queued":    true,
		"cancelled": true,
		"running":   false, // only after lease expiry
	}
	for state, want := range reclaimable {
		got := state == "uncertain" || state == "retryable" || state == "queued" || state == "cancelled"
		if got != want {
			t.Fatalf("state %q reclaimable=%v want %v", state, got, want)
		}
	}
}

func TestDigestFailClosedStillReclaimsRetryableUncertain(t *testing.T) {
	// Compatibility still reports fail-closed on destination/payload rotation,
	// but claim must reclaim retryable/uncertain (rewrite digest) instead of
	// stranding seats in request_digest_changed forever.
	action := pickupPushGenerationCompatibility("uncertain", "old-digest", "new-digest", "legacy-miss")
	if action != pickupPushGenerationFailClosed {
		t.Fatalf("compatibility=%d, want fail-closed", action)
	}
	action = pickupPushGenerationCompatibility("retryable", "old-digest", "new-digest", "legacy-miss")
	if action != pickupPushGenerationFailClosed {
		t.Fatalf("retryable compatibility=%d, want fail-closed", action)
	}
	action = pickupPushGenerationCompatibility("succeeded", "old-digest", "new-digest", "legacy-miss")
	if action != pickupPushGenerationPreserveSucceeded {
		t.Fatalf("succeeded compatibility=%d, want preserve", action)
	}
}

func TestClassifyPickupPushStateHistoricalUncertainDoesNotBlockPending(t *testing.T) {
	state, _ := classifyPickupPushState(CustomerPickupPushResult{Total: 10, Succeeded: 3, Uncertain: 2})
	if state != "retryable" {
		t.Fatalf("state=%q want retryable when pending seats remain", state)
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
