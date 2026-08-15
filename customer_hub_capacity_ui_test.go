package main

import (
	"os"
	"strings"
	"testing"
)

func TestCustomerHubCapacityOverviewUsesFreshExactSelectedHubData(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`stale:'采样超时'`,
		`String(item?.state||'')==='healthy'&&!item?.approximate&&hubStatusAccountCount(item)!==null`,
		`live_push_enabled`,
		`function chooseWeakestHub`,
		`const capacity=(hubStatusAccountCount(left)||0)-(hubStatusAccountCount(right)||0)`,
		`if(eligible.length!==context.items.length)`,
		`全部选中目标均为新鲜、精确的采样后，才显示组织级容量和预计连续供给。`,
		`容量与连续供给均取最弱目标；消耗流量不跨 Hub 相加。`,
		`已到期但 Hub 手动保留调度`,
		`临时不可调度`,
		`有效期未知`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer Hub capacity UI missing %q", fragment)
		}
	}
	if strings.Contains(page, `stale:'已过期'`) {
		t.Fatal("stale Hub samples must be labelled as sampling timeouts")
	}
}

func TestCustomerHubCapacityOverviewUsesUsageAndCoverageSnapshots(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`id="usage-requests"`,
		`id="usage-tokens"`,
		`usage_request_count`,
		`usage_token_consumed`,
		`usage_observed_at`,
		`usage_stale_after_seconds`,
		`消耗采样已超时`,
		`coverage_until_at`,
		`coverage_horizon_open_ended`,
		`coverage_horizon_unknown`,
		`coverage_below_watermark`,
		`不含 OAuth 配额耗尽和未验证补池`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer Hub capacity UI missing %q", fragment)
		}
	}
	for _, stale := range []string{
		`当前 Hub 接口未提供 OAuth 额度、消耗速率或实时并发占用。`,
		`for(const id of ['raw-quota','valid-quota','expiring-quota','effective-quota'])`,
	} {
		if strings.Contains(page, stale) {
			t.Fatalf("customer Hub capacity UI still unconditionally suppresses metrics with %q", stale)
		}
	}
}
