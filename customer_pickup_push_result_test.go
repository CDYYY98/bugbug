package main

import "testing"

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
