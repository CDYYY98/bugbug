package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func quotaTestBody(t *testing.T, item map[string]any) []byte {
	t.Helper()
	return quotaTestBodyItems(t, []map[string]any{item})
}

func quotaTestBodyItems(t *testing.T, items []map[string]any) []byte {
	t.Helper()
	values := make([]any, 0, len(items))
	for _, item := range items {
		values = append(values, item)
	}
	body, err := json.Marshal(map[string]any{
		"data": map[string]any{"items": values, "total": len(items), "pages": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func quotaTestItem(now time.Time, id int, used float64, sourceAt, resetAt time.Time) map[string]any {
	return map[string]any{
		"id":              id,
		"status":          "active",
		"schedulable":     true,
		"expires_at":      now.Add(24 * time.Hour).Unix(),
		"quota_dimension": "codex",
		"extra": map[string]any{
			"codex_5h_used_percent":  used,
			"codex_5h_reset_at":      resetAt.Format(time.RFC3339),
			"codex_usage_updated_at": sourceAt.Format(time.RFC3339),
		},
	}
}

func TestCustomerHubQuotaCurveKeepsOtherAccountsAvailable(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	blocked := quotaTestItem(now, 101, 100, now.Add(-time.Minute), now.Add(10*time.Minute))
	normal := quotaTestItem(now, 102, 20, now.Add(-time.Minute), now.Add(time.Hour))
	page, err := parseSub2CapacityInventoryPageWithQuota(
		quotaTestBodyItems(t, []map[string]any{blocked, normal}), now, "quota-test-multi", newCustomerHubQuotaCache(8, time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	if page.Current != 2 || page.NormalAvailable != 1 || page.TemporarilyUnavailable != 1 {
		t.Fatalf("page=%+v", page)
	}
	forecast := buildCustomerHubSupplyForecastWithEvents(now, 30*time.Minute, page.NormalAvailable, page.NormalSupplyEvents, true, page.Quota)
	if len(forecast.Points) < 3 || forecast.Points[0].SchedulableAccounts != 1 ||
		forecast.Points[1].SchedulableAccounts != 2 || forecast.Points[2].SchedulableAccounts != 2 {
		t.Fatalf("forecast points=%+v", forecast.Points)
	}
}

func TestCustomerHubQuotaBlockedAndPredictedWindowsAreExclusive(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	cache := newCustomerHubQuotaCache(8, time.Hour)
	reset5h := now.Add(time.Hour)
	first := quotaTestItem(now, 103, 50, now.Add(-2*time.Minute), reset5h)
	second := quotaTestItem(now, 103, 60, now, reset5h)
	secondExtra := second["extra"].(map[string]any)
	secondExtra["codex_7d_used_percent"] = 100
	secondExtra["codex_7d_reset_at"] = now.Add(2 * time.Hour).Format(time.RFC3339)
	if _, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, first), now, "quota-test-exclusive", cache); err != nil {
		t.Fatal(err)
	}
	page, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, second), now, "quota-test-exclusive", cache)
	if err != nil {
		t.Fatal(err)
	}
	if page.Quota.AccountsBlocked != 1 || page.Quota.AccountsPredicted != 0 || page.Quota.NextExhaustionAt != nil {
		t.Fatalf("quota summary=%+v", page.Quota)
	}
}

func TestCustomerHubQuotaExhaustedAccountLeavesNormalSupply(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	item := quotaTestItem(now, 11, 100, now.Add(-time.Minute), now.Add(time.Hour))
	page, err := parseSub2CapacityInventoryPageWithQuota(
		quotaTestBody(t, item), now, "quota-test-exhausted", newCustomerHubQuotaCache(8, time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	if page.Current != 1 || page.NormalAvailable != 0 || page.TemporarilyUnavailable != 1 {
		t.Fatalf("page=%+v", page)
	}
	if page.Quota.AccountsObserved != 1 || page.Quota.AccountsBlocked != 1 || page.Quota.AccountsUnknown != 0 {
		t.Fatalf("quota summary=%+v", page.Quota)
	}
	forecast := buildCustomerHubSupplyForecastWithEvents(now, 30*time.Minute, page.NormalAvailable, page.NormalSupplyEvents, true, page.Quota)
	if forecast.ProjectedSchedulableAtLead == nil || *forecast.ProjectedSchedulableAtLead != 0 || forecast.Reason != "quota_curve_ready" {
		t.Fatalf("forecast=%+v", forecast)
	}
}

func TestCustomerHubQuotaPredictsExhaustionFromFreshSlope(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	cache := newCustomerHubQuotaCache(8, time.Hour)
	resetAt := now.Add(time.Hour)
	first := quotaTestItem(now, 12, 50, now.Add(-2*time.Minute), resetAt)
	second := quotaTestItem(now, 12, 60, now, resetAt)
	if _, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, first), now, "quota-test-slope", cache); err != nil {
		t.Fatal(err)
	}
	page, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, second), now, "quota-test-slope", cache)
	if err != nil {
		t.Fatal(err)
	}
	if page.Quota.AccountsPredicted != 1 || page.Quota.NextExhaustionAt == nil {
		t.Fatalf("quota summary=%+v", page.Quota)
	}
	eta := page.Quota.NextExhaustionAt.Sub(now)
	if eta < 6*time.Minute || eta > 8*time.Minute {
		t.Fatalf("quota ETA=%s, want conservative 6-8 minutes", eta)
	}
	if len(page.NormalSupplyEvents) != 3 || page.NormalSupplyEvents[0].Delta != -1 || page.NormalSupplyEvents[1].Delta != 1 {
		t.Fatalf("supply events=%v quota=%v", page.NormalSupplyEvents, page.Quota.NextExhaustionAt)
	}
	forecast := buildCustomerHubSupplyForecastWithEvents(now, 10*time.Minute, page.NormalAvailable, page.NormalSupplyEvents, true, page.Quota)
	if forecast.ProjectedSchedulableAtLead == nil || *forecast.ProjectedSchedulableAtLead != 0 {
		t.Fatalf("forecast=%+v", forecast)
	}
}

func TestCustomerHubQuotaDoesNotPredictAcrossResetOrBadSamples(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		firstUsed   float64
		secondUsed  float64
		firstReset  time.Time
		secondReset time.Time
		firstAt     time.Time
		secondAt    time.Time
	}{
		{name: "reset_changed", firstUsed: 40, secondUsed: 60, firstReset: now.Add(time.Hour), secondReset: now.Add(2 * time.Hour), firstAt: now.Add(-2 * time.Minute), secondAt: now},
		{name: "negative_slope", firstUsed: 60, secondUsed: 40, firstReset: now.Add(time.Hour), secondReset: now.Add(time.Hour), firstAt: now.Add(-2 * time.Minute), secondAt: now},
		{name: "old_latest", firstUsed: 40, secondUsed: 60, firstReset: now.Add(time.Hour), secondReset: now.Add(time.Hour), firstAt: now.Add(-40 * time.Minute), secondAt: now.Add(-20 * time.Minute)},
		{name: "same_timestamp", firstUsed: 40, secondUsed: 60, firstReset: now.Add(time.Hour), secondReset: now.Add(time.Hour), firstAt: now, secondAt: now},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cache := newCustomerHubQuotaCache(8, time.Hour)
			first := quotaTestItem(now, 20, test.firstUsed, test.firstAt, test.firstReset)
			second := quotaTestItem(now, 20, test.secondUsed, test.secondAt, test.secondReset)
			if _, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, first), now, "quota-test-"+test.name, cache); err != nil {
				t.Fatal(err)
			}
			page, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, second), now, "quota-test-"+test.name, cache)
			if err != nil {
				t.Fatal(err)
			}
			if page.Quota.AccountsPredicted != 0 || page.Quota.NextExhaustionAt != nil {
				t.Fatalf("unexpected prediction=%+v", page.Quota)
			}
		})
	}
}

func TestCustomerHubQuotaResetAfterAndInvalidValues(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	base := map[string]any{
		"id": 21, "status": "active", "schedulable": true, "expires_at": now.Add(time.Hour).Unix(),
		"extra": map[string]any{
			"codex_5h_used_percent":        100,
			"codex_5h_reset_after_seconds": 3600,
			"codex_usage_updated_at":       now.Add(-time.Minute).Format(time.RFC3339),
		},
	}
	page, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, base), now, "quota-test-reset-after", newCustomerHubQuotaCache(8, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if page.Quota.AccountsBlocked != 1 || page.NormalAvailable != 0 {
		t.Fatalf("reset_after quota=%+v page=%+v", page.Quota, page)
	}

	bad := quotaTestItem(now, 22, -1, now.Add(-time.Minute), now.Add(time.Hour))
	bad["extra"].(map[string]any)["codex_5h_reset_at"] = "not-a-time"
	badPage, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, bad), now, "quota-test-invalid", newCustomerHubQuotaCache(8, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if badPage.Quota.AccountsObserved != 0 || badPage.Quota.AccountsUnknown != 1 || badPage.NormalAvailable != 1 {
		t.Fatalf("invalid quota=%+v page=%+v", badPage.Quota, badPage)
	}
}

func TestCustomerHubQuotaForecastUsesWindowMinimumAndRecoversAtReset(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	cache := newCustomerHubQuotaCache(8, time.Hour)
	resetAt := now.Add(12 * time.Minute)
	first := quotaTestItem(now, 23, 50, now.Add(-2*time.Minute), resetAt)
	second := quotaTestItem(now, 23, 60, now, resetAt)
	if _, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, first), now, "quota-test-recovery", cache); err != nil {
		t.Fatal(err)
	}
	page, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, second), now, "quota-test-recovery", cache)
	if err != nil {
		t.Fatal(err)
	}
	forecast := buildCustomerHubSupplyForecastWithEvents(now, 30*time.Minute, page.NormalAvailable, page.NormalSupplyEvents, true, page.Quota)
	if forecast.ProjectedSchedulableAtLead == nil || *forecast.ProjectedSchedulableAtLead != 1 ||
		forecast.MinimumSchedulableWithinLead == nil || *forecast.MinimumSchedulableWithinLead != 0 {
		t.Fatalf("forecast=%+v", forecast)
	}
	snapshot := CustomerHubCapacitySnapshot{
		Available: page.Current, CurrentAvailable: &page.NormalAvailable, SupplyForecast: &forecast,
	}
	available, triggered := customerHubForecastDecision(snapshot, 0, 0, true)
	if available != 0 || !triggered {
		t.Fatalf("decision available=%d triggered=%v forecast=%+v", available, triggered, forecast)
	}
}

func TestCustomerHubQuotaPredictionAfterExpiryIsNotReported(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 1, 0, 0, time.UTC)
	cache := newCustomerHubQuotaCache(8, time.Hour)
	resetAt := now.Add(time.Hour)
	first := quotaTestItem(now, 27, 90, now.Add(-time.Minute), resetAt)
	second := quotaTestItem(now, 27, 91, now, resetAt)
	first["expires_at"] = now.Add(5 * time.Minute).Unix()
	second["expires_at"] = now.Add(5 * time.Minute).Unix()
	if _, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, first), now, "quota-test-expiry-limit", cache); err != nil {
		t.Fatal(err)
	}
	page, err := parseSub2CapacityInventoryPageWithQuota(quotaTestBody(t, second), now, "quota-test-expiry-limit", cache)
	if err != nil {
		t.Fatal(err)
	}
	if page.Quota.AccountsObserved != 1 || page.Quota.AccountsPredicted != 0 || page.Quota.NextExhaustionAt != nil {
		t.Fatalf("quota summary=%+v", page.Quota)
	}
	if len(page.NormalSupplyEvents) != 1 || page.NormalSupplyEvents[0].Delta != -1 {
		t.Fatalf("supply events=%+v", page.NormalSupplyEvents)
	}
}

func TestCustomerHubQuotaOverlappingWindowsRecoverOnlyAfterBothReset(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	item := quotaTestItem(now, 24, 100, now.Add(-time.Minute), now.Add(10*time.Minute))
	extra := item["extra"].(map[string]any)
	extra["codex_7d_used_percent"] = 101
	extra["codex_7d_reset_at"] = now.Add(20 * time.Minute).Format(time.RFC3339)
	page, err := parseSub2CapacityInventoryPageWithQuota(
		quotaTestBody(t, item), now, "quota-test-overlap", newCustomerHubQuotaCache(8, time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	if page.NormalAvailable != 0 || page.Quota.AccountsBlocked != 1 || len(page.NormalSupplyEvents) != 2 {
		t.Fatalf("page=%+v events=%v", page, page.NormalSupplyEvents)
	}
	if got := page.NormalSupplyEvents[0]; got.Delta != 1 || !got.At.Equal(now.Add(20*time.Minute)) {
		t.Fatalf("first recovery event=%+v", got)
	}
}

func TestCustomerHubQuotaHardExhaustionPersistsUntilReset(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	item := map[string]any{
		"id": 25, "status": "active", "schedulable": true, "expires_at": now.Add(14 * 24 * time.Hour).Unix(),
		"extra": map[string]any{
			"codex_7d_used_percent":  100,
			"codex_7d_reset_at":      now.Add(4 * 24 * time.Hour).Format(time.RFC3339),
			"codex_usage_updated_at": now.Add(-6 * time.Hour).Format(time.RFC3339),
		},
	}
	page, err := parseSub2CapacityInventoryPageWithQuota(
		quotaTestBody(t, item), now, "quota-test-hard-block", newCustomerHubQuotaCache(8, time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	if page.NormalAvailable != 0 || page.TemporarilyUnavailable != 1 ||
		page.Quota.AccountsBlocked != 1 || page.Quota.AccountsUnknown != 0 {
		t.Fatalf("hard-block quota=%+v page=%+v", page.Quota, page)
	}
	if len(page.NormalSupplyEvents) != 2 || page.NormalSupplyEvents[0].Delta != 1 ||
		!page.NormalSupplyEvents[0].At.Equal(now.Add(4*24*time.Hour)) {
		t.Fatalf("hard-block supply events=%+v", page.NormalSupplyEvents)
	}
}

func TestCustomerHubQuotaStalePartialUsageFallsBackToExpiry(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	item := quotaTestItem(now, 26, 99, now.Add(-customerHubQuotaBlockMaxAge), now.Add(time.Hour))
	page, err := parseSub2CapacityInventoryPageWithQuota(
		quotaTestBody(t, item), now, "quota-test-stale-partial", newCustomerHubQuotaCache(8, time.Hour),
	)
	if err != nil {
		t.Fatal(err)
	}
	if page.NormalAvailable != 1 || page.Quota.AccountsBlocked != 0 || page.Quota.AccountsUnknown != 1 {
		t.Fatalf("stale partial quota=%+v page=%+v", page.Quota, page)
	}
	forecast := buildCustomerHubSupplyForecastWithEvents(now, 30*time.Minute, page.NormalAvailable, page.NormalSupplyEvents, true, page.Quota)
	if forecast.QuotaState != "partial" && forecast.QuotaState != "unavailable" {
		t.Fatalf("stale partial quota state=%q", forecast.QuotaState)
	}
	if forecast.Confidence != "low" {
		t.Fatalf("stale partial quota confidence=%q", forecast.Confidence)
	}
}

func TestCustomerHubQuotaTimeAcceptsUnixMilliseconds(t *testing.T) {
	want := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	got, ok := customerHubQuotaTime(want.UnixMilli())
	if !ok || !got.Equal(want) {
		t.Fatalf("quota time=%s ok=%v want=%s", got, ok, want)
	}
}

func TestCustomerHubQuotaCacheIsBoundedAndConcurrent(t *testing.T) {
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	cache := newCustomerHubQuotaCache(8, time.Hour)
	var group sync.WaitGroup
	for id := 1; id <= 100; id++ {
		id := id
		group.Add(1)
		go func() {
			defer group.Done()
			item := quotaTestItem(now, id, 10, now.Add(-time.Minute), now.Add(time.Hour))
			_ = cache.assess(parseCustomerHubQuotaObservation(item, "quota-test-bound"), now)
		}()
	}
	group.Wait()
	if got := cache.size(); got > 8 {
		t.Fatalf("cache size=%d exceeds bound", got)
	}
}

func TestCustomerHubQuotaSamplingDoesNotCallUsageBatch(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)
	var accountReads atomic.Int32
	var batchReads atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case sub2HealthPath:
			accountReads.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"items": []any{quotaTestItem(now, 31, 100, now.Add(-time.Minute), now.Add(time.Hour))}, "total": 1, "pages": 1,
			}})
		case "/api/v1/admin/accounts/usage/batch":
			batchReads.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", HubID: "quota-test-no-batch", BaseURL: server.URL, APIKey: "key", MonitorGroupID: 12,
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.snapshotSub2CapacityForStatus(t.Context(), now, 30*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if accountReads.Load() != 1 || batchReads.Load() != 0 || snapshot.NormalAvailable != 0 {
		t.Fatalf("account reads=%d batch reads=%d snapshot=%+v", accountReads.Load(), batchReads.Load(), snapshot)
	}
}
