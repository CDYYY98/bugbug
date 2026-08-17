package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type deliveryRaceEvidence struct {
	Kind   string
	Source string
	Note   string
}

var customerParallelDeliveryEvidence = map[string]deliveryRaceEvidence{
	"R-DELIV-01": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "same-order concurrent take"},
	"R-DELIV-02": {Kind: "executable+benchmark", Source: "customer_parallel_delivery_race_test.go;customer_parallel_delivery_benchmark_test.go", Note: "cross-order uniqueness; exact 100x20 in gated grid"},
	"R-DELIV-03": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "ordinary-order partial conservation; shelf all-or-nothing remains separate"},
	"R-DELIV-04": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "reserve commit recovers after simulated restart"},
	"R-DELIV-05": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "missing Redis secret rolls back"},
	"R-DELIV-06": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "identity mutation uses snapshots and credential rotation fails closed"},
	"R-DELIV-07": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "injected SQLSTATE 40001 rolls back and retries as a complete stage"},
	"R-DELIV-08": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "expired lease with dual recovery finalises exactly once"},
	"R-DELIV-09": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "expiry races take to one terminal state"},
	"R-DELIV-10": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "cancel races take to one terminal state"},
	"R-DELIV-11": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "parallel-ingest versioned secret becomes sellable only after ready"},
	"R-DELIV-12": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "wallet guarded capture under concurrent orders"},
	"R-DELIV-13": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "7+13 waves merge to one strict payload"},
	"R-DELIV-14": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "download sees complete old or new payload"},
	"R-DELIV-15": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "100 concurrent downloads retain one SHA"},
	"R-DELIV-16": {Kind: "executable", Source: "customer_pickup_worker_integration_test.go;supply_allocation_pool_integration_test.go", Note: "pool-off FIFO uniqueness; pool-on single lease and share conservation"},
	"R-DELIV-17": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "concurrent Hub push uses one operation per item"},
	"R-DELIV-18": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "uncertain is not blind-retried; expired running reclaims; download remains available"},
	"R-DELIV-19": {Kind: "executable+benchmark", Source: "customer_parallel_delivery_benchmark_test.go", Note: "gated 100x20 grid probes dashboard, quote, and download during delivery"},
	"R-DELIV-20": {Kind: "executable", Source: "customer_parallel_delivery_race_test.go", Note: "repository and Redis client restart recover reserved work without duplicate delivery"},
}

func TestCustomerParallelDeliveryPlanDocumentsEveryRaceID(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate parallel delivery coverage test")
	}
	root := filepath.Dir(filename)
	planPath := filepath.Join(root, "docs", "knowledge", "parallel-delivery", "PLAN.md")
	plan, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("read parallel delivery plan: %v", err)
	}
	for number := 1; number <= 20; number++ {
		id := fmt.Sprintf("R-DELIV-%02d", number)
		if !strings.Contains(string(plan), id) {
			t.Errorf("%s is missing from %s", id, planPath)
		}
		evidence, exists := customerParallelDeliveryEvidence[id]
		if !exists {
			t.Errorf("%s has no test/evidence classification", id)
			continue
		}
		if strings.TrimSpace(evidence.Kind) == "" || strings.TrimSpace(evidence.Source) == "" || strings.TrimSpace(evidence.Note) == "" {
			t.Errorf("%s has incomplete evidence metadata: %#v", id, evidence)
		}
		if evidence.Kind == "planned-api-gap" {
			t.Errorf("%s still has an unimplemented acceptance gap", id)
		}
	}
	if len(customerParallelDeliveryEvidence) != 20 {
		t.Fatalf("delivery evidence entries = %d, want exactly 20", len(customerParallelDeliveryEvidence))
	}
}

func TestCustomerParallelDeliveryExecutableEvidenceMentionsRaceIDs(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate parallel delivery coverage test")
	}
	root := filepath.Dir(filename)
	cache := make(map[string]string)
	for id, evidence := range customerParallelDeliveryEvidence {
		if evidence.Kind != "executable" && evidence.Kind != "executable+benchmark" {
			continue
		}
		for _, source := range strings.Split(evidence.Source, ";") {
			path := filepath.Join(root, filepath.FromSlash(source))
			content, exists := cache[path]
			if !exists {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read evidence for %s: %v", id, err)
				}
				content = string(raw)
				cache[path] = content
			}
			if !strings.Contains(content, id) {
				t.Errorf("%s evidence file %s does not mention the race ID", id, source)
			}
		}
	}
}
