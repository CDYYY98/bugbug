package main

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHubWorkspaceModuleRegistryR20(t *testing.T) {
	cpa := hubWorkspaceModuleFor("cpa")
	if cpa == nil || cpa.HubType() != "cpa" {
		t.Fatal("R20: cpa module missing")
	}
	sub2 := hubWorkspaceModuleFor("sub2api")
	if sub2 == nil || sub2.HubType() != "sub2api" {
		t.Fatal("R20: sub2api module missing")
	}
	if hubWorkspaceModuleFor("unknown") != nil {
		t.Fatal("R20: unknown hub type must not fallback")
	}
	if hubWorkspaceModuleFor("CPA") == nil {
		t.Fatal("R20: hub type match is case-insensitive")
	}
}

func TestCPAWorkspaceClassify(t *testing.T) {
	module := cpaWorkspaceModule{}
	if got := module.Classify(ProbeHit{Pinned: true, HTTPStatus: 402}); got != probeClassWorkspaceDead {
		t.Fatalf("402=%s", got)
	}
	if got := module.Classify(ProbeHit{Pinned: false, HTTPStatus: 402}); got != probeClassUnpinned {
		t.Fatalf("unpinned 402=%s", got)
	}
	if got := module.Classify(ProbeHit{Pinned: true, HTTPStatus: 401}); got != probeClassAccountDead {
		t.Fatalf("401=%s", got)
	}
	if got := module.Classify(ProbeHit{Pinned: true, HTTPStatus: 429}); got != probeClassRateLimit {
		t.Fatalf("429=%s", got)
	}
	if got := module.Classify(ProbeHit{Pinned: true, HTTPStatus: 200}); got != probeClassOK {
		t.Fatalf("200=%s", got)
	}
	if got := module.Classify(ProbeHit{Pinned: true, HTTPStatus: 0}); got != probeClassTimeout {
		t.Fatalf("timeout=%s", got)
	}
}

func TestSub2WorkspaceClassifyR16R17(t *testing.T) {
	module := sub2WorkspaceModule{}
	if got := module.Classify(ProbeHit{Class: probeClassHubAuth, HTTPStatus: 401}); got != probeClassHubAuth {
		t.Fatalf("R16 hub auth=%s", got)
	}
	if got := module.Classify(ProbeHit{Pinned: true, HTTPStatus: 401}); got != probeClassAccountDead {
		t.Fatalf("R17 account 401=%s", got)
	}
	if got := module.Classify(ProbeHit{Pinned: true, HTTPStatus: 402, Note: "payment_required"}); got != probeClassWorkspaceDead {
		t.Fatalf("sub2 402=%s", got)
	}
	if got := module.Classify(ProbeHit{Pinned: false, HTTPStatus: 402}); got != probeClassUnpinned {
		t.Fatalf("unpinned=%s", got)
	}
}

func TestDecideHubWorkspaceProbeOutcomeR4R5(t *testing.T) {
	class, dead, alive, _ := decideHubWorkspaceProbeOutcome([]ProbeHit{
		{Attempt: 2, Pinned: true, Class: probeClassWorkspaceDead},
		{Attempt: 7, Pinned: true, Class: probeClassOK, HTTPStatus: 200},
	})
	if class != probeClassWorkspaceDead || !dead || alive {
		t.Fatalf("R4 class=%s dead=%t alive=%t", class, dead, alive)
	}
	class, dead, alive, _ = decideHubWorkspaceProbeOutcome([]ProbeHit{
		{Pinned: false, Class: probeClassTimeout},
		{Pinned: false, Class: probeClassUnpinned, HTTPStatus: 402},
	})
	if dead || alive || class != probeClassTimeout {
		t.Fatalf("R5 class=%s dead=%t alive=%t", class, dead, alive)
	}
}

func TestCPAProbePinnedRequiresEcho(t *testing.T) {
	ws := "d4b5a19d-1111-4111-8111-111111111111"
	if cpaProbePinned([]byte(`{"error":"payment_required"}`), "a@x.d4b5a19d.json", ws) {
		t.Fatal("R3: 402 without auth_file echo must not pin")
	}
	if !cpaProbePinned([]byte(`{"auth_file":"a@x.d4b5a19d.json","account_id":"`+ws+`"}`), "a@x.d4b5a19d.json", ws) {
		t.Fatal("matching account_id must pin")
	}
}

func TestHubWorkspaceLockOrderL0L2(t *testing.T) {
	ctx := withHubLockStack(context.Background())
	if err := recordHubLockAcquire(ctx, hubWorkspaceLockName("hub_abcd1234", "aaaa1111-0000-4000-8000-000000000001")); err != nil {
		t.Fatal(err)
	}
	if err := recordHubLockAcquire(ctx, pickupPushLockName("ord1")); err != nil {
		t.Fatal(err)
	}
	ctx2 := withHubLockStack(context.Background())
	if err := recordHubLockAcquire(ctx2, pickupPushLockName("ord1")); err != nil {
		t.Fatal(err)
	}
	err := recordHubLockAcquire(ctx2, hubWorkspaceLockName("hub_abcd1234", "aaaa1111-0000-4000-8000-000000000001"))
	if err == nil || !strings.Contains(err.Error(), "lock_order") {
		t.Fatalf("L2 want lock_order, got %v", err)
	}
}

func TestSortHubWorkspaceLockKeysL4(t *testing.T) {
	names := sortHubWorkspaceLockKeys("hub_zzzz", []string{
		"491409ba-0000-4000-8000-000000000002",
		"28a86359-0000-4000-8000-000000000001",
	})
	if len(names) != 2 || names[0] > names[1] {
		t.Fatalf("L4 unsorted %v", names)
	}
	if !strings.Contains(names[0], "28a86359") {
		t.Fatalf("L4 want 28a86359 first, got %v", names)
	}
}

func TestHubWorkspaceKillCacheUsesFullUUIDR14(t *testing.T) {
	t.Cleanup(func() {
		cpaWorkspaceCooldownMu.Lock()
		delete(cpaWorkspaceKilled, "d4b5a19d-aaaa-4bbb-8ccc-111111111111")
		delete(cpaWorkspaceKilled, "d4b5a19d-bbbb-4bbb-8ccc-222222222222")
		delete(cpaWorkspaceKilledShort, "d4b5a19d")
		cpaWorkspaceCooldownMu.Unlock()
	})
	markCPAWorkspaceKilled("d4b5a19d-aaaa-4bbb-8ccc-111111111111")
	if !cpaWorkspaceIsKilled("d4b5a19d-aaaa-4bbb-8ccc-111111111111") {
		t.Fatal("R14: full UUID must match cache")
	}
	if cpaWorkspaceIsKilled("d4b5a19d-bbbb-4bbb-8ccc-222222222222") {
		t.Fatal("R14: same short different UUID must not share kill cache")
	}
}

func TestHubWorkspaceProbeFlagsDefaultDryLog(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_WORKSPACE_PROBE_KILL", "")
	if hubWorkspaceProbeKillEnabled() {
		t.Fatal("rollout: kill must default off (dry-log)")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_HUB_WORKSPACE_PROBE", "")
	if !hubWorkspaceProbeEnabled() {
		t.Fatal("probe worker follows live push when unset")
	}
	t.Setenv("CODEXFLOW_HUB_WORKSPACE_PROBE", "0")
	if hubWorkspaceProbeEnabled() {
		t.Fatal("probe=0 must disable worker")
	}
}

func TestWorkspaceDeadText(t *testing.T) {
	if !workspaceDeadText("deactivated_workspace") || !workspaceDeadText("Payment Required") {
		t.Fatal("want workspace dead phrases")
	}
	if workspaceDeadText("unauthorized") || workspaceDeadText("rate limited") {
		t.Fatal("401/429 must not be workspace dead")
	}
}

func TestRootProbeWorkspaceAllowedRejectsJunk(t *testing.T) {
	if !rootProbeWorkspaceAllowed("D4B5A19D-1111-4111-8111-111111111111") {
		t.Fatal("real uuid must be allowed")
	}
	for _, junk := range []string{"test-workspace", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "ws_autopilot", "not-a-uuid", ""} {
		if rootProbeWorkspaceAllowed(junk) {
			t.Fatalf("junk allowed: %q", junk)
		}
	}
}

func TestHubWorkspaceInventoryTimestampCast(t *testing.T) {
	payload, err := os.ReadFile("customer_hub_workspace_probe.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "'pending', $1::timestamptz, $1::timestamptz, $1::timestamptz") {
		t.Fatal("inventory upsert must cast next_probe_at/created_at/updated_at to timestamptz")
	}
	if !strings.Contains(source, "next_probe_at = $1::timestamptz + interval '60 seconds'") {
		t.Fatal("probe finish must cast next_probe_at to timestamptz")
	}
	if !strings.Contains(source, "INSERT INTO chatgpt_workspace_probe") || !strings.Contains(source, "FROM supply_identities identity") {
		t.Fatal("root probe inventory must come from supply_identities, not customer hubs")
	}
	if strings.Contains(source, "executeHubWorkspaceProbeHTTP(ctx, target, adapters") {
		t.Fatal("worker must not probe through customer hub adapters")
	}
	if !strings.Contains(source, "probeCentralSupplyUsage(") {
		t.Fatal("root probe must use GET /backend-api/wham/usage")
	}
	if strings.Contains(source, "probeCentralSupplyAccount(") {
		t.Fatal("root probe must not POST /backend-api/codex/responses")
	}
	if !strings.Contains(source, "NOT LIKE 'aaaaaaaa%'") || !strings.Contains(source, "~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'") {
		t.Fatal("inventory upsert must skip junk/non-uuid workspaces")
	}
}

func TestHubWorkspaceProbeRoundLimit(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_WORKSPACE_PROBE_CONCURRENCY", "")
	if hubWorkspaceProbeRoundLimit() != 80 {
		t.Fatalf("default limit=%d", hubWorkspaceProbeRoundLimit())
	}
	t.Setenv("CODEXFLOW_HUB_WORKSPACE_PROBE_CONCURRENCY", "12")
	if hubWorkspaceProbeRoundLimit() != 12 {
		t.Fatalf("env limit=%d", hubWorkspaceProbeRoundLimit())
	}
	t.Setenv("CODEXFLOW_HUB_WORKSPACE_PROBE_CONCURRENCY", "999")
	if hubWorkspaceProbeRoundLimit() != 200 {
		t.Fatalf("cap limit=%d", hubWorkspaceProbeRoundLimit())
	}
}

func TestHubWorkspaceProbeBatchCollect(t *testing.T) {
	now := time.Date(2026, 8, 13, 15, 0, 0, 0, time.UTC)
	results := []hubWorkspaceProbeResult{
		{
			Target:  hubWorkspaceProbeTarget{HubID: "h1", WorkspaceID: "ws-a"},
			ProbeID: "p1",
			Alive:   true,
			Hits: []ProbeHit{
				{HTTPStatus: 200, Class: probeClassOK, Pinned: true, PinRef: "a.json", Attempt: 0},
				{HTTPStatus: 0, Class: "", PinRef: ""},
			},
		},
		{
			Target:  hubWorkspaceProbeTarget{HubID: "h1", WorkspaceID: "ws-b"},
			ProbeID: "p2",
			Miss:    1,
			Hits:    []ProbeHit{{HTTPStatus: 401, Class: probeClassAccountDead, PinRef: "b.json", Attempt: 0}},
		},
		{
			Target: hubWorkspaceProbeTarget{HubID: "h2", WorkspaceID: "ws-c"},
			Dead:   true,
			Hits:   []ProbeHit{{HTTPStatus: 402, Class: probeClassWorkspaceDead, Pinned: true, PinRef: "c.json", Attempt: 0}},
		},
	}
	rows := collectProbeHitRows(results, now)
	if len(rows) != 3 {
		t.Fatalf("hit rows=%d want 3 (empty hit dropped)", len(rows))
	}
	hubs, wss, states, misses := collectProbeSettlements(results)
	if len(hubs) != 2 || states[0] != "alive" || states[1] != "pending" || misses[1] != 1 {
		t.Fatalf("settlements hubs=%v states=%v misses=%v", hubs, states, misses)
	}
	if wss[0] != "ws-a" || wss[1] != "ws-b" {
		t.Fatalf("dead workspace leaked into settlement: %v", wss)
	}
}

func TestHubWorkspaceRunClaimedProbesParallel(t *testing.T) {
	var current atomic.Int64
	var max atomic.Int64
	targets := make([]hubWorkspaceProbeTarget, 8)
	started := time.Now()
	got := runClaimedHubWorkspaceProbes(targets, func(hubWorkspaceProbeTarget) {
		n := current.Add(1)
		for {
			old := max.Load()
			if n <= old || max.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		current.Add(-1)
	})
	elapsed := time.Since(started)
	if got != 8 {
		t.Fatalf("processed=%d", got)
	}
	if max.Load() < 4 {
		t.Fatalf("want parallel in-flight, max=%d", max.Load())
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("serial-ish elapsed=%s", elapsed)
	}
}
