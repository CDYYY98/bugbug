package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCustomerParallelDeliveryBenchmarkGrid(t *testing.T) {
	// Exact-load evidence for R-DELIV-02 and throughput evidence for R-DELIV-19.
	if os.Getenv("CODEXFLOW_DELIVERY_BENCH") != "1" {
		t.Skip("set CODEXFLOW_DELIVERY_BENCH=1 to run the 100x20 delivery grid")
	}
	if os.Getenv("CODEXFLOW_TEST_DATABASE_URL") == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	workers := deliveryBenchGrid(t, "CODEXFLOW_DELIVERY_BENCH_WORKERS", []int{1, 2, 4, 8, 12})
	admissionValues := deliveryBenchGrid(t, "CODEXFLOW_DELIVERY_BENCH_ADMISSION", []int{1, 2, 4, 8, 16, 24})
	probeWorker := deliveryBenchGrid(t, "CODEXFLOW_DELIVERY_BENCH_PROBE_WORKER", []int{4})[0]
	probeAdmission := deliveryBenchGrid(t, "CODEXFLOW_DELIVERY_BENCH_PROBE_ADMISSION", []int{1})[0]

	const orderCount = 100
	const quantity = 20
	const customerProbeInterval = 100 * time.Millisecond
	for _, workerCount := range workers {
		for _, admission := range admissionValues {
			workerCount := workerCount
			admission := admission
			t.Run(fmt.Sprintf("workers=%d/admission=%d", workerCount, admission), func(t *testing.T) {
				t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT", strconv.Itoa(workerCount))
				t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT", strconv.Itoa(admission))
				suffix := fmt.Sprintf("bench-w%d-a%d", workerCount, admission)
				fixture := newDeliveryRaceFixture(t, suffix, 100000000)
				fixture.seed(t, 0, orderCount*quantity)

				orders := make([]CustomerPickupOrder, orderCount)
				for index := range orders {
					var err error
					orders[index], err = fixture.repository.CreatePickupOrder(
						fixture.ctx,
						fixture.principal,
						fixture.product,
						quantity,
						fmt.Sprintf("%s-order-%03d", suffix, index),
						fixture.now,
					)
					if err != nil {
						t.Fatalf("create order %d: %v", index, err)
					}
				}

				type outcome struct {
					result  CustomerPickupTakeResult
					err     error
					elapsed time.Duration
				}
				outcomes := make([]outcome, orderCount)
				jobs := make(chan int)
				admissionGate := make(chan struct{}, admission)
				var baselineDashboard []time.Duration
				var baselineQuote []time.Duration
				var baselineDownload []time.Duration
				probeOrderID := ""
				expectedProbeRows := 0
				if workerCount == probeWorker && admission == probeAdmission {
					fixture.seed(t, orderCount*quantity, 1)
					probeOrder, err := fixture.repository.CreatePickupOrder(
						fixture.ctx, fixture.principal, fixture.product, 1, suffix+"-probe", fixture.now,
					)
					if err != nil {
						t.Fatalf("create customer probe order: %v", err)
					}
					if result, err := fixture.repository.TakePickupOrder(
						fixture.ctx, fixture.principal, probeOrder.PublicID, fixture.now.Add(time.Second),
					); err != nil || result.Status != "completed" {
						t.Fatalf("complete customer probe order: result=%#v err=%v", result, err)
					}
					probeOrderID = probeOrder.PublicID
					expectedProbeRows = 1
					baselineDashboard = make([]time.Duration, 0, 40)
					baselineQuote = make([]time.Duration, 0, 40)
					baselineDownload = make([]time.Duration, 0, 40)
					for range 40 {
						started := time.Now()
						if _, err := fixture.repository.Dashboard(fixture.ctx, fixture.principal); err != nil {
							t.Fatalf("baseline dashboard: %v", err)
						}
						baselineDashboard = append(baselineDashboard, time.Since(started))
						started = time.Now()
						if _, err := fixture.repository.PickupInventory(fixture.ctx, fixture.product, 1, fixture.now); err != nil {
							t.Fatalf("baseline quote: %v", err)
						}
						baselineQuote = append(baselineQuote, time.Since(started))
						started = time.Now()
						if _, _, err := fixture.repository.DownloadPickupSub2(
							fixture.ctx, fixture.principal, probeOrderID,
						); err != nil {
							t.Fatalf("baseline download: %v", err)
						}
						baselineDownload = append(baselineDownload, time.Since(started))
						time.Sleep(customerProbeInterval)
					}
				}
				burstStarted := time.Now()
				probeCtx, cancelProbe := context.WithCancel(fixture.ctx)
				var probeWait sync.WaitGroup
				var dashboardDuring []time.Duration
				var quoteDuring []time.Duration
				var downloadDuring []time.Duration
				var dashboardProbeErr error
				if len(baselineDashboard) > 0 {
					probeWait.Add(1)
					go func() {
						defer probeWait.Done()
						for {
							select {
							case <-probeCtx.Done():
								return
							default:
							}
							started := time.Now()
							if _, err := fixture.repository.Dashboard(probeCtx, fixture.principal); err != nil {
								if probeCtx.Err() == nil {
									dashboardProbeErr = err
								}
								return
							}
							dashboardDuring = append(dashboardDuring, time.Since(started))
							started = time.Now()
							if _, err := fixture.repository.PickupInventory(probeCtx, fixture.product, 1, fixture.now); err != nil {
								if probeCtx.Err() == nil {
									dashboardProbeErr = err
								}
								return
							}
							quoteDuring = append(quoteDuring, time.Since(started))
							started = time.Now()
							if _, _, err := fixture.repository.DownloadPickupSub2(
								probeCtx, fixture.principal, probeOrderID,
							); err != nil {
								if probeCtx.Err() == nil {
									dashboardProbeErr = err
								}
								return
							}
							downloadDuring = append(downloadDuring, time.Since(started))
							select {
							case <-probeCtx.Done():
								return
							case <-time.After(customerProbeInterval):
							}
						}
					}()
				}
				var wait sync.WaitGroup
				for worker := 0; worker < workerCount; worker++ {
					wait.Add(1)
					go func() {
						defer wait.Done()
						for index := range jobs {
							admissionGate <- struct{}{}
							result, err := fixture.repository.TakePickupOrder(
								fixture.ctx,
								fixture.principal,
								orders[index].PublicID,
								fixture.now.Add(time.Second),
							)
							outcomes[index] = outcome{
								result: result, err: err, elapsed: time.Since(burstStarted),
							}
							<-admissionGate
						}
					}()
				}
				for index := range orders {
					jobs <- index
				}
				close(jobs)
				wait.Wait()
				cancelProbe()
				probeWait.Wait()
				wall := time.Since(burstStarted)
				if dashboardProbeErr != nil {
					t.Fatalf("dashboard probe: %v", dashboardProbeErr)
				}

				latencies := make([]time.Duration, 0, orderCount)
				globalAccounts := make(map[string]string, orderCount*quantity)
				for index := range outcomes {
					if outcomes[index].err != nil {
						t.Fatalf("take order %d: %v", index, outcomes[index].err)
					}
					if outcomes[index].result.Status != "completed" {
						t.Fatalf("order %d status = %q", index, outcomes[index].result.Status)
					}
					latencies = append(latencies, outcomes[index].elapsed)
					for account := range strictDeliveryAccounts(t, outcomes[index].result.Artifact, quantity) {
						if previous, exists := globalAccounts[account]; exists {
							t.Fatalf("account %q delivered to orders %s and %s", account, previous, orders[index].PublicID)
						}
						globalAccounts[account] = orders[index].PublicID
					}
				}
				if len(globalAccounts) != orderCount*quantity {
					t.Fatalf("global unique accounts = %d, want %d", len(globalAccounts), orderCount*quantity)
				}

				var completed, delivered, allocations, activeAllocations, takes int
				if err := fixture.database.pool.QueryRow(fixture.ctx, `
					SELECT
						(SELECT COUNT(*) FROM customer_pickup_orders WHERE state = 'completed'),
						(SELECT COUNT(*) FROM supply_units WHERE status = 'delivered'),
						(SELECT COUNT(*) FROM supply_allocations),
						(SELECT COUNT(*) FROM supply_allocations WHERE state = 'active'),
						(SELECT COUNT(*) FROM customer_pickup_takes)`,
				).Scan(&completed, &delivered, &allocations, &activeAllocations, &takes); err != nil {
					t.Fatal(err)
				}
				expectedOrders := orderCount + expectedProbeRows
				expectedAccounts := orderCount*quantity + expectedProbeRows
				if completed != expectedOrders || delivered != expectedAccounts ||
					allocations != expectedAccounts || activeAllocations != 0 || takes != expectedOrders {
					t.Fatalf(
						"database invariants completed=%d delivered=%d allocations=%d active_allocations=%d takes=%d",
						completed, delivered, allocations, activeAllocations, takes,
					)
				}

				sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
				p50 := deliveryBenchPercentile(latencies, 50)
				p95 := deliveryBenchPercentile(latencies, 95)
				p99 := deliveryBenchPercentile(latencies, 99)
				ordersPerSecond := float64(orderCount) / wall.Seconds()
				accountsPerSecond := float64(orderCount*quantity) / wall.Seconds()
				t.Logf(
					"workers=%d admission=%d orders=%d quantity=%d wall=%s p50=%s p95=%s p99=%s orders_per_second=%.2f accounts_per_second=%.2f unique_accounts=%d",
					workerCount, admission, orderCount, quantity, wall, p50, p95, p99,
					ordersPerSecond, accountsPerSecond, len(globalAccounts),
				)
				if wall > 60*time.Second || p95 > 30*time.Second || p99 > 60*time.Second {
					t.Fatalf("delivery SLA exceeded: wall=%s p95=%s p99=%s", wall, p95, p99)
				}
				if len(baselineDashboard) > 0 {
					assertDeliveryCustomerProbe(t, "dashboard", baselineDashboard, dashboardDuring)
					assertDeliveryCustomerProbe(t, "quote", baselineQuote, quoteDuring)
					assertDeliveryCustomerProbe(t, "download", baselineDownload, downloadDuring)
				}
			})
		}
	}
}

func assertDeliveryCustomerProbe(t *testing.T, name string, baseline, during []time.Duration) {
	t.Helper()
	sort.Slice(baseline, func(i, j int) bool { return baseline[i] < baseline[j] })
	sort.Slice(during, func(i, j int) bool { return during[i] < during[j] })
	baselineP95 := deliveryBenchPercentile(baseline, 95)
	duringP95 := deliveryBenchPercentile(during, 95)
	t.Logf("%s baseline_p95=%s burst_p95=%s samples=%d", name, baselineP95, duringP95, len(during))
	allowedP95 := max(baselineP95*120/100, baselineP95+5*time.Millisecond)
	if len(during) < 5 || duringP95 > allowedP95 {
		t.Fatalf(
			"%s p95 degradation exceeded 20%% plus 5ms jitter budget: baseline=%s burst=%s allowed=%s samples=%d",
			name, baselineP95, duringP95, allowedP95, len(during),
		)
	}
}

func deliveryBenchGrid(t *testing.T, name string, fallback []int) []int {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	parts := strings.Split(raw, ",")
	values := make([]int, 0, len(parts))
	seen := make(map[int]struct{}, len(parts))
	for _, part := range parts {
		value, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || value < 1 {
			t.Fatalf("%s contains invalid positive integer %q", name, part)
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	if len(values) == 0 {
		t.Fatalf("%s did not contain any values", name)
	}
	return values
}

func deliveryBenchPercentile(sorted []time.Duration, percentile int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	index := (len(sorted)*percentile + 99) / 100
	if index < 1 {
		index = 1
	}
	if index > len(sorted) {
		index = len(sorted)
	}
	return sorted[index-1]
}
