package main

import (
	"testing"
	"time"
)

func TestHamiltonSharesMatchesFourOrgExample(t *testing.T) {
	now := time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC)
	claimants := []allocationClaimant{
		{OrgID: "a", Weight: 100, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "b", Weight: 30, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "c", Weight: 30, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "d", Weight: 30, EarliestExpiry: now.Add(time.Hour)},
	}
	got := hamiltonShares(100, claimants)
	want := []int{52, 16, 16, 16}
	if len(got) != len(want) {
		t.Fatalf("shares=%v want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("shares=%v want %v", got, want)
		}
	}
}

func TestHamiltonSharesRemainderPrefersEarlierExpiry(t *testing.T) {
	now := time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC)
	claimants := []allocationClaimant{
		{OrgID: "late", Weight: 1, EarliestExpiry: now.Add(2 * time.Hour)},
		{OrgID: "early", Weight: 1, EarliestExpiry: now.Add(time.Hour)},
	}
	got := hamiltonShares(1, claimants)
	if got[0] != 0 || got[1] != 1 {
		t.Fatalf("shares=%v want [0 1] (earlier expiry wins the leftover seat)", got)
	}
}

func TestHamiltonSharesCapsAtWeightAndUsesBigint(t *testing.T) {
	got := hamiltonShares(3000, []allocationClaimant{{OrgID: "solo", Weight: 3000}})
	if got[0] != 3000 {
		t.Fatalf("solo share=%d want 3000", got[0])
	}
	got = hamiltonShares(10, []allocationClaimant{{OrgID: "small", Weight: 3}})
	if got[0] != 3 {
		t.Fatalf("capped share=%d want 3", got[0])
	}
	got = hamiltonShares(0, []allocationClaimant{{OrgID: "a", Weight: 10}})
	if got[0] != 0 {
		t.Fatalf("zero supply share=%d", got[0])
	}
}

func TestHamiltonSharesSecondWaveUsesRemainingNeed(t *testing.T) {
	now := time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC)
	first := hamiltonShares(100, []allocationClaimant{
		{OrgID: "a", Weight: 100, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "b", Weight: 30, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "c", Weight: 30, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "d", Weight: 30, EarliestExpiry: now.Add(time.Hour)},
	})
	if got := []int{first[0], first[1], first[2], first[3]}; got[0] != 52 || got[1] != 16 || got[2] != 16 || got[3] != 16 {
		t.Fatalf("first wave=%v want 52/16/16/16", first)
	}
	second := hamiltonShares(90, []allocationClaimant{
		{OrgID: "a", Weight: 48, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "b", Weight: 14, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "c", Weight: 14, EarliestExpiry: now.Add(time.Hour)},
		{OrgID: "d", Weight: 14, EarliestExpiry: now.Add(time.Hour)},
	})
	if second[0] != 48 || second[1] != 14 || second[2] != 14 || second[3] != 14 {
		t.Fatalf("second wave=%v want remaining 48/14/14/14", second)
	}
}

func TestAllocationSelectOrgIDsPrefersHeavierThenEarlierExpiry(t *testing.T) {
	now := time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC)
	got := allocationSelectOrgIDs([]allocationClaimant{
		{OrgID: "light", Weight: 1, EarliestExpiry: now},
		{OrgID: "heavy-late", Weight: 10, EarliestExpiry: now.Add(2 * time.Hour)},
		{OrgID: "heavy-early", Weight: 10, EarliestExpiry: now.Add(time.Hour)},
	}, 2)
	if len(got) != 2 || got[0] != "heavy-early" || got[1] != "heavy-late" {
		t.Fatalf("org ids=%v want [heavy-early heavy-late]", got)
	}
}

func TestAllocationPoolEnabledDefaultsOff(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOCATION_POOL", "")
	if allocationPoolEnabled() {
		t.Fatal("allocation pool must fail closed")
	}
	t.Setenv("CODEXFLOW_ALLOCATION_POOL", "1")
	if !allocationPoolEnabled() {
		t.Fatal("CODEXFLOW_ALLOCATION_POOL=1 should enable the pool")
	}
}

func TestAllocationAssignTimeoutCapsAtPlanLimit(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOCATION_ASSIGN_TIMEOUT", "2s")
	if allocationAssignTimeout() != defaultAllocationAssignTimeout {
		t.Fatalf("assign timeout=%s want %s", allocationAssignTimeout(), defaultAllocationAssignTimeout)
	}
}

func TestAllocationClaimantsSkipExpiredHoldAndActiveBatch(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	orders := []allocationLockedOrder{
		{ID: "1", OrgID: "a", PublicID: "live", Outstanding: 2, Deadline: now.Add(time.Hour), HoldExpires: now.Add(time.Hour), HoldState: "held"},
		{ID: "2", OrgID: "a", PublicID: "hold-dead", Outstanding: 5, Deadline: now.Add(time.Hour), HoldExpires: now.Add(-time.Minute), HoldState: "held"},
		{ID: "3", OrgID: "b", PublicID: "active", Outstanding: 4, Deadline: now.Add(time.Hour), HoldExpires: now.Add(time.Hour), HoldState: "held", HasActiveBatch: true},
		{ID: "4", OrgID: "c", PublicID: "released", Outstanding: 3, Deadline: now.Add(time.Hour), HoldExpires: now.Add(time.Hour), HoldState: "released"},
	}
	claimants, live := allocationClaimantsFromLockedOrders(orders, now)
	if len(claimants) != 1 || claimants[0].OrgID != "a" || claimants[0].Weight != 2 {
		t.Fatalf("claimants=%#v want one org a weight 2", claimants)
	}
	if len(live) != 1 || live[0].PublicID != "live" {
		t.Fatalf("live=%#v want only the capturable order", live)
	}
}
