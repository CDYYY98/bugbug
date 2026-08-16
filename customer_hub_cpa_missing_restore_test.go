package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAftercarePUTEnqueuesManualRepushWhenAutoRepushOff(t *testing.T) {
	src, err := os.ReadFile("supply_account_manual_health.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	if strings.Count(text, "enqueueCredentialRepushForUpdatedIdentities") < 2 {
		t.Fatal("credentials PUT must enqueue credential_repush")
	}
	if strings.Contains(text, "now.UTC(), false)") {
		t.Fatal("credentials PUT must not enqueue auto-only (manual_requested=false) jobs")
	}
	if !strings.Contains(text, "now.UTC(), true)") {
		t.Fatal("credentials PUT must enqueue aftercare/manual credential_repush")
	}
}

func TestMissingCPAFileEnqueuesSameNameRepush(t *testing.T) {
	src, err := os.ReadFile("customer_hub_cpa_missing_restore.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	if !strings.Contains(text, "enqueueCredentialRepushForUpdatedIdentities") || !strings.Contains(text, "manual_requested=TRUE") {
		t.Fatal("missing CPA files must requeue aftercare/manual jobs")
	}
	if !strings.Contains(text, "cpa auth-file missing; aftercare restore") {
		t.Fatal("missing-file requeue must be labeled aftercare restore")
	}
}

func TestReconcileSkipsWorkspaceWhenUsage402(t *testing.T) {
	ws := "eeeeeeee-ffff-4111-8222-333333333333"
	t.Cleanup(func() { clearCPAWorkspaceKilled(ws) })
	markCPAWorkspaceKilled(ws)
	resetCPAMissingFileReconcileForTest()
	repo := &CustomerRepository{}
	n, err := repo.reconcileMissingCPAAuthFiles(context.Background(), time.Now().UTC(), nil)
	if err != nil || n != 0 {
		t.Fatalf("nil repo reconcile n=%d err=%v", n, err)
	}
	if !cpaWorkspaceIsKilled(ws) {
		t.Fatal("usage 402 latch must keep the workspace killed during restore")
	}
}

func TestCPAMissingFileReconcileCursorAdvances(t *testing.T) {
	resetCPAMissingFileReconcileForTest()
	if got := nextCPAMissingFileReconcileStart("hub-a", 100); got != 0 {
		t.Fatalf("start=%d want 0", got)
	}
	advanceCPAMissingFileReconcileCursor("hub-a", 0, 20, 100)
	if got := nextCPAMissingFileReconcileStart("hub-a", 100); got != 20 {
		t.Fatalf("start=%d want 20", got)
	}
	advanceCPAMissingFileReconcileCursor("hub-a", 80, 20, 100)
	if got := nextCPAMissingFileReconcileStart("hub-a", 100); got != 0 {
		t.Fatalf("wrapped start=%d want 0", got)
	}
	if got := nextCPAMissingFileReconcileStart("hub-b", 50); got != 0 {
		t.Fatalf("other hub start=%d want 0", got)
	}
}

func TestApplyCentralUsageProbeWorkspaceLatch(t *testing.T) {
	ws := "ffffffff-0000-4111-8222-444444444444"
	t.Cleanup(func() { clearCPAWorkspaceKilled(ws) })
	applyCentralUsageProbeWorkspaceLatch(centralAccountProbeResult{StatusCode: 402, Message: "payment required"}, ws)
	if !cpaWorkspaceIsKilled(ws) {
		t.Fatal("usage 402 must latch killed")
	}
	applyCentralUsageProbeWorkspaceLatch(centralAccountProbeResult{Healthy: true, StatusCode: 200}, ws)
	if cpaWorkspaceIsKilled(ws) {
		t.Fatal("usage 200 must clear killed")
	}
}
