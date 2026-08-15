package main

import (
	"os"
	"strings"
	"testing"
)

func TestCustomerAutoReplenishUIExposesLiveControlsAndRuntime(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	required := []string{
		`<input name="execution_mode" value="live" hidden>`,
		`name="live_push"`,
		`name="target_watermark"`,
		`name="max_budget_yuan"`,
		`name="cooldown_minutes"`,
		`id="hub-list"`,
		`id="hub-select-all"`,
		`id="hub-clear-selection"`,
		`id="hub-add"`,
		`id="modal-hub"`,
		`name="api_key" type="password"`,
		`function openHubModal`,
		`function setHubSelection`,
		`function deleteHubConnection`,
		`method:'DELETE'`,
		`makeIcon('trash')`,
		`grid-template-columns:repeat(auto-fit`,
		`hub-card-groups`,
		`hubGroupCatalog`,
		`hydrateHubGroupNames`,
		`/groups`,
		`formatHubGroupLabel`,
		`z-index:120`,
		`/selection`,
		`JSON.stringify({selected})`,
		`selectedHubs=hubs.filter(hub=>hub.live_push_enabled)`,
		`name="trigger_mode"`,
		`name="replenish_on_schedule" type="checkbox"`,
		`name="replenish_on_eta" type="checkbox"`,
		`id="mode-schedule-fields"`,
		`id="mode-watermark-fields"`,
		`id="runtime-last-execution"`,
		`id="runtime-next-evaluation"`,
		`id="runtime-error"`,
		`max_budget_fen:budgetFen`,
		`target_watermark:target`,
		`trigger_mode:triggerMode`,
		`replenish_on_eta:watermarkEnabled`,
		`replenish_on_schedule:scheduleEnabled`,
		`function triggerSelectionFromSettings`,
		`return 'both'`,
		`if(!scheduleEnabled&&!watermarkEnabled)`,
		`const replenishLimit=Math.max(configuredReplenishLimit,scheduleEnabled?scheduleQty:1);`,
		`function syncTriggerModeUI`,
		`<details class="advanced-settings">`,
		`<summary>高级设置`,
		`>保存并测试规则</button>`,
		`测试规则只预览当前条件和预计补货数量，不会直接创建订单或扣款。`,
		`await saveAutoReplenishSettings($('#settings-form'),false)`,
		`execution_mode:mode`,
		`live_push:true`,
		`active=!!s.enabled&&s.execution_mode==='live'`,
		`name="delete_cpa_on_ttl"`,
		`name="delete_cpa_ws_on_402"`,
		`delete_cpa_on_ttl:form.delete_cpa_on_ttl`,
		`delete_cpa_ws_on_402:form.delete_cpa_ws_on_402`,
		`席位 TTL 到期后从 CPA 删除对应文件`,
		`工作区出现 402/停用时删除该工作区在 CPA 上的全部席位`,
	}
	for _, fragment := range required {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer auto-replenish UI missing %q", fragment)
		}
	}
	if strings.Contains(page, "只监控 Hub，不自动生产或推送") {
		t.Fatal("customer UI still describes automatic replenishment as shadow-only")
	}
	if strings.Contains(page, `<select name="execution_mode"`) || strings.Contains(page, `Shadow（仅评估）`) {
		t.Fatal("customer UI still exposes the internal shadow/live mode selector")
	}
	if strings.Contains(page, `<input type="radio" name="trigger_mode"`) {
		t.Fatal("customer UI still makes schedule and watermark mutually exclusive")
	}
	for _, removed := range []string{
		`id="settings-hub"`, `name="hub_id"`, `id="hub-rows"`,
		`id="hub-api-key-toggle"`, `function setHubAPIKeyVisibility`, `.secret-toggle`, `id="i-eye"`, `id="i-eye-off"`,
	} {
		if strings.Contains(page, removed) {
			t.Fatalf("customer UI still exposes legacy single-Hub control %q", removed)
		}
	}
}

func TestCustomerHubSelectionRouteIsRegistered(t *testing.T) {
	payload, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `PATCH /api/customer/hubs/{id}/selection`) {
		t.Fatal("Hub selection route is not registered")
	}
	if !strings.Contains(string(payload), `DELETE /api/customer/hubs/{id}`) {
		t.Fatal("Hub deletion route is not registered")
	}
}
