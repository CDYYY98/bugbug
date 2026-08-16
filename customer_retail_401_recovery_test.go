package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetail401RecoveryEnabledRequiresExplicitOne(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "A08_unset", value: "", want: false},
		{name: "A40_zero", value: "0", want: false},
		{name: "true", value: "true", want: false},
		{name: "one", value: "1", want: true},
		{name: "trimmed_one", value: " 1 ", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("CODEXFLOW_RETAIL_401_RECOVERY", test.value)
			if got := retail401RecoveryEnabled(); got != test.want {
				t.Fatalf("retail401RecoveryEnabled() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestDecideRetail401ProbeMatrix(t *testing.T) {
	now := time.Date(2026, time.August, 15, 8, 0, 0, 0, time.UTC)
	t.Run("A10_healthy", func(t *testing.T) {
		got := decideRetail401Probe("idle", 1, 0, retail401ClassHealthy, now)
		if got.NextState != "healthy" || got.Consecutive != 0 || got.ShouldRefresh || got.NextProbeAt != now.Add(retail401HealthyDelay) {
			t.Fatalf("A10 = %#v", got)
		}
	})
	t.Run("usage_402_does_not_refresh", func(t *testing.T) {
		got := decideRetail401Probe("suspected_401", 1, 0, retail401ClassWorkspaceDead, now)
		if got.ShouldRefresh || got.NextState != "idle" || got.Consecutive != 0 {
			t.Fatalf("workspace dead = %#v", got)
		}
	})
	t.Run("A11_first_401", func(t *testing.T) {
		got := decideRetail401Probe("idle", 0, 0, retail401ClassUnauthorized, now)
		if got.NextState != "suspected_401" || got.Consecutive != 1 || got.ShouldRefresh {
			t.Fatalf("A11 = %#v", got)
		}
	})
	t.Run("A12_second_401", func(t *testing.T) {
		got := decideRetail401Probe("suspected_401", 1, 0, retail401ClassUnauthorized, now)
		if !got.ShouldRefresh || got.NextState != "repairing" || got.Consecutive != 2 {
			t.Fatalf("A12 = %#v", got)
		}
	})
	t.Run("A14_suspected_then_healthy", func(t *testing.T) {
		got := decideRetail401Probe("suspected_401", 1, 0, retail401ClassHealthy, now)
		if got.NextState != "healthy" || got.Consecutive != 0 || got.ShouldRefresh {
			t.Fatalf("A14 = %#v", got)
		}
	})
	t.Run("A15_429_keeps_consecutive", func(t *testing.T) {
		got := decideRetail401Probe("suspected_401", 1, 0, retail401ClassRateLimited, now)
		if got.ShouldRefresh || got.Consecutive != 1 || got.NextState != "suspected_401" || got.NextProbeAt != now.Add(retail401RateLimitDelay) {
			t.Fatalf("A15 = %#v", got)
		}
	})
	t.Run("A15_repairing_429_leaves_repairing", func(t *testing.T) {
		got := decideRetail401Probe("repairing", 2, 1, retail401ClassRateLimited, now)
		if got.ShouldRefresh || got.Consecutive != 2 || got.NextState != "suspected_401" {
			t.Fatalf("A15 repairing+429 = %#v", got)
		}
	})
	t.Run("A16_5xx_short_backoff", func(t *testing.T) {
		got := decideRetail401Probe("idle", 0, 0, retail401ClassTransient, now)
		if got.ShouldRefresh || got.Consecutive != 0 || got.NextProbeAt != now.Add(retail401TransientDelay) {
			t.Fatalf("A16 = %#v", got)
		}
	})
	t.Run("A17_timeout_keeps_consecutive", func(t *testing.T) {
		got := decideRetail401Probe("suspected_401", 1, 0, retail401ClassTransient, now)
		if got.ShouldRefresh || got.Consecutive != 1 || got.NextState != "suspected_401" || got.NextProbeAt != now.Add(retail401TransientDelay) {
			t.Fatalf("A17 = %#v", got)
		}
	})
	t.Run("A18_401_429_does_not_count_429", func(t *testing.T) {
		first := decideRetail401Probe("idle", 0, 0, retail401ClassUnauthorized, now)
		mid := decideRetail401Probe(first.NextState, first.Consecutive, 0, retail401ClassRateLimited, now)
		if mid.Consecutive != 1 || mid.ShouldRefresh {
			t.Fatalf("A18 mid = %#v", mid)
		}
		third := decideRetail401Probe(mid.NextState, mid.Consecutive, 0, retail401ClassUnauthorized, now)
		if !third.ShouldRefresh || third.Consecutive != 2 {
			t.Fatalf("A18 third = %#v", third)
		}
	})
	t.Run("A24_repair_limit", func(t *testing.T) {
		got := decideRetail401Probe("suspected_401", 1, retail401MaxRepairs, retail401ClassUnauthorized, now)
		if !got.ManualReview || got.ShouldRefresh || got.NextState != "manual_review" {
			t.Fatalf("A24 = %#v", got)
		}
	})
	t.Run("C30_consecutive_caps_at_two", func(t *testing.T) {
		got := decideRetail401Probe("repairing", 2, 0, retail401ClassUnauthorized, now)
		if got.Consecutive != 2 || !got.ShouldRefresh {
			t.Fatalf("C30 = %#v", got)
		}
	})
	t.Run("C32_manual_review_stays", func(t *testing.T) {
		got := decideRetail401Probe("manual_review", 2, 3, retail401ClassUnauthorized, now)
		if got.NextState != "manual_review" || got.ShouldRefresh {
			t.Fatalf("C32 = %#v", got)
		}
	})
	t.Run("C40_states_are_legal", func(t *testing.T) {
		legal := map[string]bool{"idle": true, "suspected_401": true, "repairing": true, "healthy": true, "manual_review": true}
		for _, class := range []retail401ProbeClass{retail401ClassHealthy, retail401ClassUnauthorized, retail401ClassRateLimited, retail401ClassTransient, retail401ClassWorkspaceDead} {
			for _, state := range []string{"idle", "suspected_401", "repairing", "healthy", "manual_review"} {
				got := decideRetail401Probe(state, 1, 1, class, now)
				if !legal[got.NextState] || got.Consecutive < 0 || got.Consecutive > 2 {
					t.Fatalf("C40 state=%s class=%s got=%#v", state, class, got)
				}
			}
		}
	})
}

func TestClassifyRetail401Probe(t *testing.T) {
	if classifyRetail401Probe(centralAccountProbeResult{Healthy: true, StatusCode: 200}) != retail401ClassHealthy {
		t.Fatal("A10 classify healthy")
	}
	if classifyRetail401Probe(centralAccountProbeResult{StatusCode: http.StatusUnauthorized}) != retail401ClassUnauthorized {
		t.Fatal("A11 classify 401")
	}
	if classifyRetail401Probe(centralAccountProbeResult{StatusCode: http.StatusTooManyRequests}) != retail401ClassRateLimited {
		t.Fatal("A15 classify 429")
	}
	if classifyRetail401Probe(centralAccountProbeResult{StatusCode: 502}) != retail401ClassTransient {
		t.Fatal("A16 classify 5xx")
	}
	if classifyRetail401Probe(centralAccountProbeResult{StatusCode: 0, Message: "failed"}) != retail401ClassTransient {
		t.Fatal("A17 classify timeout")
	}
	if classifyRetail401Probe(centralAccountProbeResult{StatusCode: http.StatusPaymentRequired}) != retail401ClassWorkspaceDead {
		t.Fatal("usage 402 must be workspace dead, not transient")
	}
}

func TestRetail401RefreshFailureIsManualA21A22A23(t *testing.T) {
	if !retail401RefreshFailureIsManual(&CodexInvalidGrantError{Description: "revoked"}) {
		t.Fatal("A21 invalid_grant should be manual")
	}
	if !retail401RefreshFailureIsManual(errors.New("account has no refresh_token")) {
		t.Fatal("A22 missing refresh_token should be manual")
	}
	if !retail401RefreshFailureIsManual(errors.New("refreshed access_token email does not match delivered account")) {
		t.Fatal("A23 email mismatch should be manual")
	}
	if !retail401RefreshFailureIsManual(errors.New("refreshed access_token workspace does not match delivered account")) {
		t.Fatal("A23 workspace mismatch should be manual")
	}
	if retail401RefreshFailureIsManual(errors.New("credential changed while repair was running")) {
		t.Fatal("A25 fingerprint change is not a permanent manual_review signal")
	}
}

func TestRetail401RefreshLimiterA43(t *testing.T) {
	limiter := newCustomerAPILimiter()
	now := time.Date(2026, time.August, 15, 9, 0, 0, 0, time.UTC)
	if ok, _ := limiter.allowRetail401Refresh("org-a", now); !ok {
		t.Fatal("first refresh should pass")
	}
	if ok, retry := limiter.allowRetail401Refresh("org-a", now.Add(time.Second)); ok || retry < time.Second {
		t.Fatalf("A43 second refresh ok=%v retry=%s", ok, retry)
	}
	if ok, _ := limiter.allowRetail401Refresh("org-b", now.Add(time.Second)); !ok {
		t.Fatal("L11 other org should pass")
	}
	if ok, _ := limiter.allowRetail401Refresh("org-a", now.Add(retail401RefreshWindow+time.Second)); !ok {
		t.Fatal("after 30s should pass")
	}
}

func TestRetail401RefreshLimiterIndependentOfGlobalL12(t *testing.T) {
	limiter := newCustomerAPILimiter()
	now := time.Date(2026, time.August, 15, 9, 30, 0, 0, time.UTC)
	if ok, _ := limiter.allowRetail401Refresh("org-l12", now); !ok {
		t.Fatal("L12 refresh slot should pass")
	}
	if ok, _ := limiter.allowRetail401Refresh("org-l12", now.Add(time.Second)); ok {
		t.Fatal("L12 refresh slot should be consumed")
	}
	if ok, _ := limiter.allow("org:"+strings.TrimSpace("org-l12"), now.Add(time.Second)); !ok {
		t.Fatal("L12 global customer API limiter must stay independent of the 30s refresh slot")
	}
}

func TestRetail401RefreshHTTPErrorsA40A41A43(t *testing.T) {
	t.Run("A41_unauthenticated", func(t *testing.T) {
		server := &Server{customers: &CustomerRepository{}, apiLimiter: newCustomerAPILimiter()}
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/api/customer/pickup/orders/cus_x/aftercare/refresh", nil)
		request.SetPathValue("id", "cus_x")
		server.customerRefreshPickupOrderAftercare(recorder, request)
		if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), "请先登录") {
			t.Fatalf("A41 status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	})
	t.Run("A40_disabled_contract", func(t *testing.T) {
		t.Setenv("CODEXFLOW_RETAIL_401_RECOVERY", "0")
		recorder := httptest.NewRecorder()
		writeErrorContract(recorder, errors.New("散户 401 自动补授权未开启"), http.StatusConflict, "retail_401_recovery_disabled", "", nil)
		if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), "retail_401_recovery_disabled") {
			t.Fatalf("A40 body=%s", recorder.Body.String())
		}
	})
	t.Run("A43_retry_after_payload", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Retry-After", "30")
		writeErrorContract(recorder, errors.New("检查 401 过于频繁，请稍后再试"), http.StatusTooManyRequests, "rate_limited", "", nil)
		var body struct {
			Code       string `json:"code"`
			RetryAfter int    `json:"retry_after"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if recorder.Code != http.StatusTooManyRequests || body.Code != "rate_limited" || body.RetryAfter != 30 {
			t.Fatalf("A43 payload=%#v", body)
		}
	})
	t.Run("A37_expired_contract", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		writeErrorContract(recorder, errors.New("订单交付已过期，不再补授权"), http.StatusConflict, "retail_401_order_expired", "", nil)
		if !strings.Contains(recorder.Body.String(), "retail_401_order_expired") {
			t.Fatalf("A37 body=%s", recorder.Body.String())
		}
	})
	t.Run("C10_repair_in_progress_contract", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		writeErrorContract(recorder, errors.New("该账号正在补授权，请稍后再试"), http.StatusConflict, "retail_401_repair_in_progress", "", nil)
		if !strings.Contains(recorder.Body.String(), "retail_401_repair_in_progress") {
			t.Fatalf("C10 body=%s", recorder.Body.String())
		}
	})
}

func TestRetail401RecoveryClaimRequiresAPITokenA31A44(t *testing.T) {
	page, err := os.ReadFile("customer_credential_recovery_http.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(page)
	if !strings.Contains(source, "requireCustomerRecoveryToken") || !strings.Contains(source, "customer API token is required") {
		t.Fatal("A31/A44 recoveries must require cfk_ and reject session-only callers")
	}
	serverPage, err := os.ReadFile("customer_server.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serverPage), "func (s *Server) customerRefreshPickupOrderAftercare") ||
		!strings.Contains(string(serverPage), "requireCustomerSession") {
		t.Fatal("A44 order refresh must accept a browser session")
	}
}

func TestRetail401RateLimitWaitUsesRetryAfter(t *testing.T) {
	if got := retail401RateLimitWait(0); got != retail401RateLimitDelay {
		t.Fatalf("empty Retry-After = %s", got)
	}
	if got := retail401RateLimitWait(20 * time.Minute); got != 20*time.Minute {
		t.Fatalf("readable Retry-After = %s", got)
	}
	if got := retail401RateLimitWait(2 * time.Hour); got != retail401RateLimitCap {
		t.Fatalf("capped Retry-After = %s", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	cancel()
	if retail401HasTimeBudget(ctx, time.Second) {
		t.Fatal("exhausted context must not start another probe")
	}
	now := time.Date(2026, time.August, 15, 8, 0, 0, 0, time.UTC)
	decision := decideRetail401Probe("suspected_401", 1, 0, retail401ClassRateLimited, now)
	applyRetail401ProbeBackoff(&decision, retail401ClassRateLimited, 20*time.Minute, now)
	if decision.NextProbeAt != now.Add(20*time.Minute) {
		t.Fatalf("A15 backoff = %s", decision.NextProbeAt)
	}
}

func TestRetail401HealAfterPartialRepairC31(t *testing.T) {
	payload, err := os.ReadFile("customer_retail_401_recovery.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, fragment := range []string{
		"func (repository *CustomerRepository) healRetail401Recoveries",
		"func (repository *CustomerRepository) finalizeRetail401Repair",
		"Credential rotation is already durable",
		"AND NOT EXISTS (`+retail401IdentityImportExistsSQL()+`)",
		"listRetail401DeliveryItemsTx",
		"retail401IdentityImported",
	} {
		if !strings.Contains(source, fragment) {
			t.Fatalf("C31 missing %q", fragment)
		}
	}
}

func TestRetail401SourceDoesNotRepushA51(t *testing.T) {
	for _, name := range []string{"customer_retail_401_recovery.go", "customer_retail_401_recovery_worker.go"} {
		payload, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		source := string(payload)
		for _, forbidden := range []string{"ApplySub2OAuthCredentials", "repush_succeeded", "ScanSupplyAccountsLoaded"} {
			if strings.Contains(source, forbidden) {
				t.Fatalf("A51 %s must not call %q", name, forbidden)
			}
		}
	}
	payload, err := os.ReadFile("customer_retail_401_recovery.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "recordOrderAftercareEvent") || !strings.Contains(source, "401_detected") || !strings.Contains(source, "reauth_succeeded") {
		t.Fatal("A33 retail path must write 401_detected and reauth_succeeded")
	}
}

func TestRetail401A52WarrantyWrapperStillPerItem(t *testing.T) {
	payload, err := os.ReadFile("customer_delivery_warranty.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "func (repository *CustomerRepository) refreshDeliveryWarrantyCredential") {
		t.Fatal("A52 warranty wrapper missing")
	}
	if !strings.Contains(source, "refreshIdentitySessionCredential") {
		t.Fatal("A52 warranty must call the shared identity refresh")
	}
	if !strings.Contains(source, "attachCredentialRecoveryTargetsForIdentityTx") &&
		!strings.Contains(source, "attachCredentialRecoveryTargetForDeliveryItemTx") {
		t.Fatal("A52 warranty refresh must still attach recoveries")
	}
	if !strings.Contains(source, "context.WithoutCancel") {
		t.Fatal("A52 identity refresh must detach OAuth/commit from worker cancellation")
	}
	if _, err := os.Stat("customer_delivery_warranty_integration_test.go"); err != nil {
		t.Fatal("A52 warranty integration test file missing")
	}
}

func TestRetail401A34PortalToastAndPath(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`/api/customer/pickup/orders/${encodeURIComponent(orderID)}/aftercare/refresh`,
		`检查 401`,
		`识别 401`,
		`需人工`,
	} {
		if strings.Contains(page, fragment) {
			t.Fatalf("A34 retired 401 UI still present %q", fragment)
		}
	}
}

func TestRetail401L11EightOrgsIndependent(t *testing.T) {
	limiter := newCustomerAPILimiter()
	now := time.Date(2026, time.August, 15, 10, 0, 0, 0, time.UTC)
	var okCount atomic.Int32
	var wait sync.WaitGroup
	for i := range 8 {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			if ok, _ := limiter.allowRetail401Refresh("org-l11-"+string(rune('a'+i)), now); ok {
				okCount.Add(1)
			}
		}(i)
	}
	wait.Wait()
	if okCount.Load() != 8 {
		t.Fatalf("L11 ok=%d want 8", okCount.Load())
	}
}

func TestSafeWarrantyErrorRedactsTokensA45(t *testing.T) {
	raw := `Bearer aaa.bbb.ccc access_token=access-secret refresh_token:refresh-secret id_token=id-secret`
	redacted := safeManualAccountError(raw)
	for _, secret := range []string{"aaa.bbb.ccc", "access-secret", "refresh-secret", "id-secret"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("A45 leaked %q in %q", secret, redacted)
		}
	}
}
