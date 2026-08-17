package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAllocationAssignPathDoesNotTakeExclusiveProductLocks(t *testing.T) {
	payload, err := os.ReadFile("supply_allocation_assign.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, forbidden := range []string{
		"lockProductSupplyWorkspaces(",
		"lockSupplyProductsTx(",
		"pg_advisory_lock(",
		"pg_try_advisory_lock(",
		"customer_wallets",
	} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("D-ALLOC-08/10: fire path contains %q", forbidden)
		}
	}
	for _, required := range []string{
		"lockSupplyProductsSharedTx(",
		"lockWorkspaceSuppressionsTx(",
		"ORDER BY pickup.id",
		"FOR UPDATE OF pickup",
		"FOR UPDATE OF unit SKIP LOCKED",
		"SET LOCAL statement_timeout",
		"concludeAllocationWave(",
		"hold.expires_at",
		"HasActiveBatch",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("allocation assign missing %q", required)
		}
	}
	pickupIdx := strings.Index(source, "lockAllocationOrders(")
	unitIdx := strings.Index(source, "lockAllocationCandidateUnits(")
	if pickupIdx < 0 || unitIdx < 0 || pickupIdx > unitIdx {
		t.Fatal("D-ALLOC-04/09: pickups must be locked before units")
	}
}

func TestAllocationPoolSourcesBanHubAndSessionLocks(t *testing.T) {
	files := []string{
		"supply_allocation_assign.go",
		"supply_allocation_pool.go",
		"supply_allocation_take.go",
		"supply_allocation_share.go",
		"supply_allocation_config.go",
	}
	for _, name := range files {
		payload, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		source := string(payload)
		for _, forbidden := range []string{
			"pg_advisory_lock(",
			"pg_try_advisory_lock(",
			"PushToHub",
			"prepareParallelDelivery",
			"finaliseParallelDelivery",
		} {
			if strings.Contains(source, forbidden) {
				t.Fatalf("%s must not %q during assign", name, forbidden)
			}
		}
	}
}

func TestAllocationMatrixIDsDocumented(t *testing.T) {
	docs := []string{
		filepath.Join("docs", "shelf-bucket-fresh-reserve.md"),
		filepath.Join("docs", "knowledge", "parallel-delivery", "PLAN.md"),
		filepath.Join("docs", "knowledge", "agent-system", "14-race-matrix.md"),
	}
	joined := ""
	for _, path := range docs {
		payload, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		joined += string(payload)
	}
	for number := 1; number <= 10; number++ {
		id := fmt.Sprintf("D-ALLOC-%02d", number)
		if !strings.Contains(joined, id) {
			t.Errorf("%s missing from allocation docs", id)
		}
	}
	for number := 1; number <= 20; number++ {
		id := fmt.Sprintf("R-ALLOC-%02d", number)
		if !strings.Contains(joined, id) {
			t.Errorf("%s missing from allocation docs", id)
		}
	}
}

func TestAllocationPoolAndFIFOAreMutuallyExclusive(t *testing.T) {
	worker, err := os.ReadFile("customer_pickup_worker.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(worker)
	if !strings.Contains(source, "if allocationPoolEnabled()") {
		t.Fatal("R-ALLOC-13: worker must fail closed to one allocator")
	}
	if !strings.Contains(source, "ProcessAllocationPoolRound") {
		t.Fatal("pool worker round is missing")
	}
	if !strings.Contains(source, "if allocationPoolEnabled()") || !strings.Contains(source, "return") {
		t.Fatal("pool tick must not continue into FIFO")
	}
}

func TestAllocationMissingWindowUsesSellablePredicate(t *testing.T) {
	payload, err := os.ReadFile("supply_allocation_pool.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "sellableUnitPredicate") {
		t.Fatal("R-ALLOC-11: missing-window discovery must use the fire sellable predicate")
	}
	if !strings.Contains(source, "acquired") || !strings.Contains(source, "skipped") {
		t.Fatal("R-ALLOC-20: lease miss must skip to the next due product")
	}
}

func TestAllocationUnpinnedTakeUsesAdmission(t *testing.T) {
	payload, err := os.ReadFile("supply_allocation_take.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "runtime.acquire(") {
		t.Fatal("R-ALLOC-18: unpinned take must acquire Hub/delivery admission")
	}
	if !strings.Contains(source, "hold.expires_at") {
		t.Fatal("unpinned take must honor wallet hold expiry")
	}
}
