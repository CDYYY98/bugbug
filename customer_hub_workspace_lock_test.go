package main

import (
	"os"
	"strings"
	"testing"
)

func TestWorkspaceKillCIRACEEnabledL12(t *testing.T) {
	payload, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "go test -race") {
		t.Fatal("L12: CI must run workspace tests with -race")
	}
}

func TestHubWorkspaceLockOrderSourceL0(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_delivery.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if strings.Contains(source, "withHubWorkspaceLeasesSkippingBusy") || strings.Contains(source, "withHubWorkspaceLeases(") {
		t.Fatal("L0: pickup push must not take workspace leases")
	}
	if strings.Contains(source, "withPickupPushOrderLock") {
		t.Fatal("L0: Push must not take a session order lock")
	}
}

func TestHubWorkspaceTryLockWaitsL5(t *testing.T) {
	payload, err := os.ReadFile("customer_hub_workspace_lock.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if strings.Contains(source, "50 * time.Millisecond") {
		t.Fatal("L5: workspace leases must return busy immediately, not spin")
	}
	if !strings.Contains(source, "ErrHubWorkspaceLockBusy") {
		t.Fatal("L5: busy lease must surface ErrHubWorkspaceLockBusy")
	}
}

func TestClaimOrdersNeverProbedFirstR15(t *testing.T) {
	payload, err := os.ReadFile("customer_hub_workspace_probe.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "ORDER BY k.last_probed_at NULLS FIRST") {
		t.Fatal("R15: claim must prefer never-probed workspaces")
	}
}

func TestFinishCredentialRepushDoesNotOverrideSkippedR13(t *testing.T) {
	payload, err := os.ReadFile("customer_hub_credential_repush.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "AND state='applying'") {
		t.Fatal("R13: finishCredentialRepush must not overwrite Kill skipped")
	}
}

func TestPushKeepsWorkspaceLockAcrossHTTPL7(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_delivery.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if strings.Contains(source, "withPickupPushOrderLock") {
		t.Fatal("L7: order session lock must be gone")
	}
	if !strings.Contains(source, "pushPickupOrderWithAdapter") || !strings.Contains(source, "executePickupPushSession") {
		t.Fatal("L7: Push must run import after claim commits, with no workspace lease around Hub HTTP")
	}
	if strings.Contains(source, "withHubWorkspaceLeases") {
		t.Fatal("L7: pickup push must not hold workspace leases across Hub HTTP")
	}
	if strings.Contains(source, "pool.Acquire") && strings.Contains(source, "RunSupplyImportBatch") {
		acquire := strings.Index(source, "pool.Acquire")
		importAt := strings.Index(source, "RunSupplyImportBatch")
		if acquire >= 0 && importAt > acquire && !strings.Contains(source[acquire:importAt], "Release") {
			t.Fatal("L7: RunSupplyImportBatch must not run while a pool.Acquire connection is unreleased")
		}
	}
}

func TestHotPathNoLongerCPAOnly(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_delivery.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), `ok && strings.EqualFold(config.HubType, "cpa")`) {
		t.Fatal("hot path still gates skip on CPA only")
	}
}
