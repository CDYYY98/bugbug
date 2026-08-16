package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestClassifyHubPushSummary(t *testing.T) {
	tests := []struct {
		name    string
		summary CustomerHubPushSummary
		want    string
	}{
		{"no delivery", CustomerHubPushSummary{}, "not_ready"},
		{"not started", CustomerHubPushSummary{Total: 4, Pending: 4}, "not_started"},
		{"partial", CustomerHubPushSummary{Total: 4, Succeeded: 2, Pending: 2}, "partial"},
		{"running wins", CustomerHubPushSummary{Total: 4, Succeeded: 2, Running: 1, Uncertain: 1}, "pushing"},
		{"queued job is pushing before claim", CustomerHubPushSummary{Total: 4, Pending: 4, JobState: "queued"}, "pushing"},
		{"running job is pushing before claim", CustomerHubPushSummary{Total: 4, Pending: 4, JobState: "running"}, "pushing"},
		{"retryable job remains actionable before claim", CustomerHubPushSummary{Total: 4, Pending: 4, JobState: "retryable"}, "retryable"},
		{"uncertain is distinct", CustomerHubPushSummary{Total: 4, Succeeded: 3, Uncertain: 1}, "verifying"},
		{"retryable", CustomerHubPushSummary{Total: 4, Succeeded: 3, Retryable: 1}, "retryable"},
		{"success", CustomerHubPushSummary{Total: 4, Succeeded: 4}, "succeeded"},
		{"skips are not success", CustomerHubPushSummary{Total: 4, Succeeded: 3, Cancelled: 1}, "completed_with_skips"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := classifyHubPushSummary(test.summary); got != test.want {
				t.Fatalf("state=%q want %q", got, test.want)
			}
		})
	}
}

func TestClassifyAftercareSummary(t *testing.T) {
	tests := []struct {
		name    string
		summary CustomerAftercareSummary
		want    string
	}{
		{"no targets", CustomerAftercareSummary{}, "not_started"},
		{"pending", CustomerAftercareSummary{Total: 2, Succeeded: 1, Pending: 1}, "pending"},
		{"manual is not terminal", CustomerAftercareSummary{Total: 2, Succeeded: 1, Manual: 1}, "pending"},
		{"all verified", CustomerAftercareSummary{Total: 2, Succeeded: 2}, "succeeded"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := classifyAftercareSummary(test.summary); got != test.want {
				t.Fatalf("state=%q want %q", got, test.want)
			}
		})
	}
}

func TestAftercareProjectionKeepsLatestJobPerHub(t *testing.T) {
	payload, err := os.ReadFile("customer_order_status.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(payload)
	for _, required := range []string{
		"DISTINCT ON (candidate.hub_id)",
		"ORDER BY candidate.hub_id, candidate.created_at DESC, candidate.id DESC",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("aftercare target projection missing %q", required)
		}
	}
}

func TestPickupPushRunningTimeoutIsSharedWithStatusProjection(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_RUNNING_TIMEOUT", "75s")
	if got := pickupPushRunningTimeout(); got != 75*time.Second {
		t.Fatalf("running timeout=%v want 75s", got)
	}
	payload, err := os.ReadFile("customer_order_status.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "pickupPushRunningTimeout()") {
		t.Fatal("order status projection does not share the push reclaim timeout")
	}
}

func TestAftercareWorkersFenceLeaseOwners(t *testing.T) {
	for _, file := range []string{
		"customer_delivery_warranty_worker.go",
		"customer_hub_credential_repush.go",
	} {
		payload, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(payload), "lease_token=") {
			t.Fatalf("%s does not CAS worker completion on lease_token", file)
		}
	}
	migration, err := os.ReadFile("migrations/042_customer_order_aftercare.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"customer_delivery_warranties",
		"customer_hub_credential_repush",
		"ADD COLUMN IF NOT EXISTS lease_token",
	} {
		if !strings.Contains(string(migration), required) {
			t.Fatalf("migration 042 missing lease fencing %q", required)
		}
	}
}
