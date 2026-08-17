package main

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(payload)
}

func TestBuyHardBoundaries_B_BUY_01_02_04_06_09(t *testing.T) {
	executor := readRepoFile(t, "customer_auto_replenish_executor.go")
	for _, forbidden := range []string{
		"CheckSub2ProxyHealth",
		"sub2_proxy_health_unknown",
		"push_backlog_limit",
	} {
		if strings.Contains(executor, forbidden) {
			t.Fatalf("B-BUY-01/02/09: AR executor still contains %q", forbidden)
		}
	}
	if !strings.Contains(executor, `case "failed":`) || !strings.Contains(executor, `policyState = "cooldown"`) {
		t.Fatal("B-BUY-04: failed AR run must cool down, not latch manual_review")
	}
	if strings.Contains(executor, `manualReview := true`) {
		t.Fatal("B-BUY-04: failed AR finish must not set manualReview")
	}
	block := executor[strings.Index(executor, "func (repository *CustomerRepository) blockAutoReplenishHub"):]
	block = block[:strings.Index(block, "\nfunc (")]
	if strings.Contains(block, "policy_state") {
		t.Fatal("B-BUY-06: management-key 401 must not write org-wide policy_state=blocked_hub")
	}

	delivery := readRepoFile(t, "customer_pickup_delivery.go")
	adapterFn := delivery[strings.Index(delivery, "func newPickupHubAdapterWithProxyFallback"):]
	adapterFn = adapterFn[:strings.Index(adapterFn, "\nfunc (")]
	if strings.Contains(adapterFn, "CheckSub2ProxyHealth") {
		t.Fatal("B-BUY-02: push adapter must not probe proxy health")
	}
	if !strings.Contains(adapterFn, "config.Sub2ProxyID = &proxyIDCopy") {
		t.Fatal("B-BUY-03: configured proxy_id must still bind")
	}
}

func TestWorkerRetryForever_B_WK_02_04(t *testing.T) {
	push := readRepoFile(t, "customer_pickup_push_queue.go")
	repush := readRepoFile(t, "customer_hub_credential_repush.go")
	for _, src := range []string{push, repush} {
		if strings.Contains(src, "pickupPushJobMaxAttempts") || strings.Contains(src, "credentialRepushMaxAttempts") {
			t.Fatal("B-WK-02: attempt caps must be gone")
		}
	}
	if !strings.Contains(push, `finishPickupPushJob(ctx, job, "retryable"`) {
		t.Fatal("B-WK-02: non-401 push errors must stay retryable")
	}
	if !strings.Contains(push, "reclaimAbandonedPickupPushJobs") {
		t.Fatal("B-WK-04: live reclaim of attempt-cap failed jobs is required")
	}
	if !strings.Contains(repush, "reclaimAbandonedCredentialRepushJobs") {
		t.Fatal("B-WK-04: live reclaim of credential_repush.manual_review is required")
	}
	reclaim := repush[strings.Index(repush, "func (repository *CustomerRepository) reclaimAbandonedCredentialRepushJobs"):]
	reclaim = reclaim[:strings.Index(reclaim, "\nfunc (")]
	if !strings.Contains(reclaim, "fingerprint") || !strings.Contains(reclaim, "ambiguous") {
		t.Fatal("B-WK-04: credential_repush reclaim must leave fingerprint/ambiguous manual_review")
	}
	if !strings.Contains(push, "last_auth_status <> 401") {
		t.Fatal("B-WK-04: management-key 401 jobs must stay failed")
	}
}

func TestLeaseSkipBusy_B_ISO_10_D_01_D_14(t *testing.T) {
	delivery := readRepoFile(t, "customer_pickup_delivery.go")
	if strings.Contains(delivery, "withHubWorkspaceLeasesSkippingBusy") {
		t.Fatal("D-01: pickup push must not take workspace leases")
	}
	if !strings.Contains(delivery, "pushPickupOrderWithAdapter") {
		t.Fatal("D-01: pickup push must run the import hot path without a workspace mutex")
	}
	lock := readRepoFile(t, "customer_hub_workspace_lock.go")
	if strings.Contains(lock, "for {") {
		t.Fatal("D-14: workspace lease try must not spin")
	}
	kill := readRepoFile(t, "customer_hub_workspace_kill.go")
	if !strings.Contains(kill, "withHubWorkspaceLeases(") {
		t.Fatal("402 kill must still take a workspace lease")
	}
}

func TestSub2Adapt_B_S2_01_04_05_06_09(t *testing.T) {
	adapter := readRepoFile(t, "customer_hub_adapter.go")
	importFn := adapter[strings.Index(adapter, "func (adapter *CustomerHubHTTPAdapter) importSub2"):]
	importFn = importFn[:strings.Index(importFn, "\nfunc retryableSub2MonitorGroupError")]
	if !strings.Contains(importFn, "sub2ImportPath") {
		t.Fatal("B-S2-01: import must use Codex session path")
	}
	if strings.Contains(importFn, "/accounts/data") || strings.Contains(importFn, "contents") {
		t.Fatal("B-STEP-04/B-S2-09: step 1 must not batch contents[]")
	}
	if strings.Contains(importFn, "ResolveSub2Account") {
		t.Fatal("B-S2-05: import must not Resolve when account_id is present")
	}
	delivery := readRepoFile(t, "customer_pickup_delivery.go")
	reconStart := strings.Index(delivery, "func (repository *CustomerRepository) reconcileUncertainPickupPushOperations")
	if reconStart < 0 {
		t.Fatal("uncertain pickup reconcile missing")
	}
	recon := delivery[reconStart:]
	if next := strings.Index(recon, "\nfunc (repository *CustomerRepository) pickupPushResult"); next > 0 {
		recon = recon[:next]
	}
	if strings.Contains(recon, "ResolveSub2Account(") || strings.Contains(recon, "ListSub2Accounts(") {
		t.Fatal("B-S2-05: Sub2 uncertain reconcile must not full-list inventory")
	}
	if !strings.Contains(recon, "GetSub2Account") {
		t.Fatal("B-S2-05: Sub2 uncertain reconcile may GET by stored account id only")
	}
	if !strings.Contains(importFn, "forceEnableSub2Account") {
		t.Fatal("B-S2-06/R-PUSH-05: import must recover-state + POST schedulable")
	}
	recoverFn := adapter[strings.Index(adapter, "func (adapter *CustomerHubHTTPAdapter) recoverSub2AccountState"):]
	recoverFn = recoverFn[:strings.Index(recoverFn, "\nfunc (adapter *CustomerHubHTTPAdapter) forceEnableSub2Account")]
	if strings.Contains(recoverFn, "if err != nil {\n\t\treturn nil") {
		t.Fatal("B-S2-06: recover-state transport errors must not be swallowed")
	}
	if !strings.Contains(recoverFn, "ErrSupplyOperationUncertain") {
		t.Fatal("B-S2-06: recover-state 5xx must fail the import as uncertain")
	}
	enableFn := adapter[strings.Index(adapter, "func (adapter *CustomerHubHTTPAdapter) forceEnableSub2Account"):]
	enableFn = enableFn[:strings.Index(enableFn, "\nfunc (adapter *CustomerHubHTTPAdapter) enableSub2AccountScheduling")]
	if strings.Contains(enableFn, "_ = adapter.recoverSub2AccountState") {
		t.Fatal("B-S2-06: schedulable must not run after a failed recover-state")
	}
	if !strings.Contains(adapter, "outcome.Created+outcome.Updated+outcome.Skipped < 1") {
		t.Fatal("B-S2-04/R-PUSH-09: skipped must count as success")
	}

	payload := readRepoFile(t, "customer_hub.go")
	buildStart := strings.Index(payload, "func BuildSub2ImportPayloadWithHubSettings")
	if buildStart < 0 {
		t.Fatal("BuildSub2ImportPayloadWithHubSettings missing")
	}
	build := payload[buildStart:]
	if strings.Contains(build, `"schedulable"`) {
		t.Fatal("B-S2-06: import JSON must not send schedulable")
	}

	repush := readRepoFile(t, "customer_hub_credential_repush.go")
	if strings.Contains(repush, "UpdateExisting = false") || strings.Contains(repush, "UpdateExisting: false") {
		t.Fatal("B-S2-02: repush must keep update_existing=true")
	}

	if got := hubPushWriteConcurrency("sub2api", 20, 100); got != 32 {
		t.Fatalf("B-S2-09/B-ISO-06: Sub2 write concurrency=%d want 32", got)
	}
	if got := hubPushWriteConcurrency("cpa", 8, 100); got != 64 {
		t.Fatalf("B-CPA: CPA write concurrency=%d want 64", got)
	}
	t.Setenv("CODEXFLOW_SUB2_WRITE_CONCURRENCY", "48")
	t.Setenv("CODEXFLOW_CPA_WRITE_CONCURRENCY", "96")
	if got := hubPushWriteConcurrency("sub2api", 8, 100); got != 48 {
		t.Fatalf("Sub2 write concurrency override=%d want 48", got)
	}
	if got := hubPushWriteConcurrency("cpa", 8, 100); got != 96 {
		t.Fatalf("CPA write concurrency override=%d want 96", got)
	}
	t.Setenv("CODEXFLOW_SUB2_WRITE_CONCURRENCY", "")
	t.Setenv("CODEXFLOW_CPA_WRITE_CONCURRENCY", "")
	if got := hubPushWriteConcurrency("sub2api", 20, 3); got != 3 {
		t.Fatalf("Sub2 write concurrency must clamp to item count, got %d", got)
	}
}

func TestCPAPath_B_CPA_01_04_05(t *testing.T) {
	adapter := readRepoFile(t, "customer_hub_adapter.go")
	importCPA := adapter[strings.Index(adapter, "func (adapter *CustomerHubHTTPAdapter) importCPA"):]
	importCPA = importCPA[:strings.Index(importCPA, "\nfunc (adapter *CustomerHubHTTPAdapter) ensureCPAAuthFileEnabled")]
	if !strings.Contains(importCPA, "enableCPAAuthFile") {
		t.Fatal("B-CPA-01: importCPA must PATCH disabled=false")
	}
	if strings.Contains(importCPA, "errCPAWorkspacePaymentRequired") {
		t.Fatal("B-CPA-04: upload HTTP 402 must not be workspace death")
	}
	if !strings.Contains(importCPA, "cpa import http_402") {
		t.Fatal("B-CPA-04: CPA upload 402 must stay a retryable import error")
	}
	lookup := adapter[strings.Index(adapter, "func (adapter *CustomerHubHTTPAdapter) lookupCPAAuthFile"):]
	lookup = lookup[:strings.Index(lookup, "\nfunc cpaAuthFileByNamePath")]
	if strings.Contains(lookup, cpaAuthFilesPath+"\"") && !strings.Contains(adapter, `cpaAuthFilesPath + "?name="`) {
		t.Fatal("B-CPA-05: CPA lookup must be GET ?name=")
	}
	if !strings.Contains(adapter, `cpaAuthFilesPath + "?name="`) {
		t.Fatal("B-CPA-05: named GET is required")
	}
}

func TestStrip401_B_ID_02_03_B_UI_01(t *testing.T) {
	server := readRepoFile(t, "server.go")
	if strings.Contains(server, "runRetail401RecoveryWorker") {
		t.Fatal("B-ID-02: retail 401 worker must not start")
	}
	round := readRepoFile(t, "customer_delivery_warranty_worker.go")
	round = round[strings.Index(round, "func (repository *CustomerRepository) ProcessDeliveryWarrantyRound"):]
	round = round[:strings.Index(round, "\nfunc (repository *CustomerRepository) processDeliveryWarranty")]
	if strings.Contains(round, "TestSub2Account") || strings.Contains(round, "ListSub2") {
		t.Fatal("B-ID-02: warranty round must not scan 401")
	}
	status := readRepoFile(t, "customer_hub_status.go")
	sampleStart := strings.Index(status, "sample.hubType = config.HubType")
	if sampleStart < 0 {
		t.Fatal("hub status sample marker missing")
	}
	sample := status[sampleStart:]
	if next := strings.Index(sample, "\nfunc "); next > 0 {
		sample = sample[:next]
	}
	if strings.Contains(sample, "ScanExplicitDisabledWorkspaceSignals") {
		t.Fatal("B-ID-02: sampler must not full-list Sub2 disabled accounts")
	}
	if !strings.Contains(round, "expireAndDeleteCPAAuthFiles") {
		t.Fatal("B-ID-03: warranty round must keep CPA TTL delete")
	}

	page := readRepoFile(t, "templates/customer.html")
	for _, forbidden := range []string{"检查 401", "识别 401", "需人工", "aftercare/refresh"} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("B-UI-01: portal still contains %q", forbidden)
		}
	}
	if !strings.Contains(page, "下载失败号") || !strings.Contains(page, "push:'failed'") {
		t.Fatal("B-UI-03: failed-seat download chip is required")
	}
	openapi := readRepoFile(t, "docs/openapi-customer-v0.yaml")
	if !strings.Contains(openapi, "enum: [failed]") || !strings.Contains(openapi, "error_code:") {
		t.Fatal("B-UI-02/03: OpenAPI must document error_code and push=failed")
	}
}

func TestClassifyPickupPushErrorCode_B_UI_02(t *testing.T) {
	tests := []struct {
		state, err string
		auth       int
		want       string
		label      string
	}{
		{"failed", "hub unauthorized", http.StatusUnauthorized, "401", "Hub 密钥无效"},
		{"retryable", "customer Sub2 proxy configuration is invalid", 0, "config", "代理配置无效"},
		{"retryable", "ws_killed:sub2api", 0, "402", "已跳过"},
		{"retryable", "cpa import http_402", 0, "timeout", "重试中"},
		{"retryable", "cpa enable http_402", 0, "timeout", "重试中"},
		{"retryable", "workspace payment required", 0, "402", "已跳过"},
		{"retryable", "runtime lease busy", 0, "lease_busy", "重试中"},
		{"retryable", "context deadline exceeded", 0, "timeout", "重试中"},
		{"retryable", "admission timed out", 0, "timeout", "重试中"},
		{"retryable", "http_429", 0, "429", "重试中"},
		{"retryable", "http_503", 0, "5xx", "重试中"},
	}
	for _, test := range tests {
		code := classifyPickupPushErrorCode(test.state, test.err, test.auth)
		if code != test.want {
			t.Fatalf("code=%q want %q for %#v", code, test.want, test)
		}
		if pickupPushErrorLabel(code) != test.label {
			t.Fatalf("label=%q want %q", pickupPushErrorLabel(code), test.label)
		}
	}
}

func TestAdmissionOrder_D_05_D_20(t *testing.T) {
	src := readRepoFile(t, "customer_parallel_delivery_config.go")
	fn := src[strings.Index(src, "func acquireHubDelivery"):]
	fn = fn[:strings.Index(fn, "\nfunc ")]
	global := strings.Index(fn, "gate.global.Acquire")
	perHub := strings.Index(fn, "hubSemaphore")
	if global < 0 || perHub < 0 || global > perHub {
		t.Fatal("D-05/B-ISO-08: admission must take global then per-hub")
	}
}

func TestLeaseBusyIsNotTerminal_R_PUSH_D_01(t *testing.T) {
	push := readRepoFile(t, "customer_pickup_push_queue.go")
	run := push[strings.Index(push, "func (repository *CustomerRepository) runPickupPushJob"):]
	run = run[:strings.Index(run, "\nfunc (repository *CustomerRepository) finishPickupPushJob")]
	if strings.Contains(run, `"failed"`) && !strings.Contains(run, "StatusUnauthorized") {
		t.Fatal("lease busy / import errors must not fail the job")
	}
	if strings.Count(run, `"failed"`) != 1 {
		t.Fatalf("runPickupPushJob failed terminals=%d want 1 (management 401 only)", strings.Count(run, `"failed"`))
	}
}
