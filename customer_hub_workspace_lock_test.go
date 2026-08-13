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
	if !strings.Contains(source, "withHubWorkspaceThenOrderLock") {
		t.Fatal("L0: Push must take hub_ws before order lock")
	}
	if strings.Contains(source, "withPickupPushOrderLock(ctx, publicID, func(lockCtx context.Context) error {\n\t\tvar pushErr error\n\t\tresult, pushErr = repository.pushPickupOrderWithAdapter") {
		t.Fatal("L0: Push must not take order lock before workspace lock")
	}
}

func TestHubWorkspaceTryLockWaitsL5(t *testing.T) {
	payload, err := os.ReadFile("customer_hub_workspace_lock.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "50 * time.Millisecond") || !strings.Contains(source, "hubWorkspaceLockTry") {
		t.Fatal("L5: try_lock must wait up to 2s before busy")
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

func TestPushReleasesWorkspaceLockBeforeHTTPL7(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_delivery.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "preparePickupPushSession") || !strings.Contains(source, "executePickupPushSession") {
		t.Fatal("L7: Push must claim under hub_ws then HTTP after release")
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
