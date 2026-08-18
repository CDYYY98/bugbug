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
		`name="replenish_on_schedule" type="checkbox"`,
		`name="replenish_on_eta" type="checkbox"`,
		`name="replenish_minimum"`,
		`name="projected_interruption_enabled"`,
		`name="interruption_lead_minutes"`,
		`name="utilization_trigger_enabled"`,
		`name="utilization_threshold_percent"`,
		`name="account_load_factor"`,
		`name="monitor_interval_seconds"`,
		`Hub 健康采样间隔（秒）`,
		`补池策略评估间隔（秒）`,
		`name="openai_passthrough"`,
		`name="openai_long_context_billing_enabled"`,
		`id="model-tags"`,
		`id="model-input"`,
		`<div class="hub-import-controls">`,
		`id="mode-schedule-fields"`,
		`id="runtime-last-execution"`,
		`id="runtime-next-schedule"`,
		`id="runtime-next-evaluation"`,
		`下一班开车`,
		`手动提货不改间隔`,
		`setRuntimeTimestamp('#runtime-next-schedule',s.next_schedule_at`,
		`手动插单和新鲜预定不改定时下一班`,
		`手动插单和预定不走自动间隔时钟`,
		`id="runtime-error"`,
		`id="runtime-reason"`,
		`id="settings-evaluation"`,
		`id="settings-evaluation-facts"`,
		`max_budget_fen:budgetFen`,
		`replenish_minimum:replenishMinimum`,
		`projected_interruption_enabled:projectedEnabled`,
		`interruption_lead_minutes:interruptionLead`,
		`utilization_trigger_enabled:utilizationEnabled`,
		`utilization_threshold_percent:utilizationThreshold`,
		`replenish_on_eta:projectedEnabled`,
		`replenish_on_schedule:scheduleEnabled`,
		`account_load_factor:loadFactor`,
		`monitor_interval_seconds:monitorInterval`,
		`openai_passthrough:!!form.openai_passthrough.checked`,
		`openai_long_context_billing_enabled:!!form.openai_long_context_billing_enabled.checked`,
		`import_models:modelTags`,
		`function triggerSelectionFromSettings`,
		`if(!scheduleEnabled&&!projectedEnabled&&!utilizationEnabled)`,
		`if(replenishMinimum>replenishLimit)`,
		`function syncTriggerModeUI`,
		`<details class="advanced-settings">`,
		`<summary>高级策略设置`,
		`>测试当前草稿</button>`,
		`测试规则只预览当前条件和预计补货数量，不会直接创建订单或扣款。`,
		`function autoReplenishSettingsDraft`,
		`body:JSON.stringify(draft)`,
		`execution_mode:mode`,
		`live_push:true`,
		`active=!!s.enabled&&s.execution_mode==='live'`,
		`name="delete_cpa_on_ttl"`,
		`name="delete_cpa_ws_on_402"`,
		`delete_cpa_on_ttl:form.delete_cpa_on_ttl`,
		`delete_cpa_ws_on_402:form.delete_cpa_ws_on_402`,
		`席位 TTL 到期后从 CPA 删除对应文件`,
		`工作区出现 402/停用时删除该工作区在 CPA 上的全部席位`,
		`按硬间隔补指定数量`,
		`到点释放未完成采购`,
		`已交付继续异步推送`,
		`function renderSettingsEvaluation`,
		`function hubConnectionConfidence`,
		`function renderHubConnectionConfidence`,
		`监控分组未就绪`,
		`const evaluationBlockedReasons`,
		`hub_capacity_unavailable`,
		`function settingsEvaluationMessage`,
		`lastSettingsEvaluation=ev`,
		`renderSettingsEvaluation(ev)`,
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
		t.Fatal("customer UI still makes replenish triggers mutually exclusive")
	}
	advancedHubSettings := strings.Index(page, `<details class="advanced-settings hub-advanced">`)
	for _, fragment := range []string{`name="openai_passthrough"`, `name="openai_long_context_billing_enabled"`, `id="model-tags"`} {
		position := strings.Index(page, fragment)
		if position < 0 || advancedHubSettings < 0 || position > advancedHubSettings {
			t.Fatalf("customer UI must keep %q visible before advanced Hub settings", fragment)
		}
	}
	if strings.Count(page, `id="settings-reason"`) != 1 {
		t.Fatal("customer UI must keep the evaluation reason ID unique")
	}
	for _, forbidden := range []string{
		`name="trigger_mode"`,
		`trigger_mode:triggerMode`,
	} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("customer UI still sends obsolete trigger state %q", forbidden)
		}
	}
	if !strings.Contains(page, `name="projected_interruption_enabled" type="checkbox" checked`) {
		t.Fatal("customer UI must enable projected interruption by default")
	}
	if strings.Contains(page, `name="replenish_on_schedule" type="checkbox" checked`) {
		t.Fatal("customer UI must not enable scheduled replenishment by default")
	}
	for _, forbidden := range []string{
		`>水位补齐<`,
		`Admin 邮箱`,
		`Admin 密码`,
		`name="update_existing"`,
		`form.update_existing`,
	} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("customer UI still exposes deprecated control %q", forbidden)
		}
	}
}

func TestCustomerAutoReplenishRuntimeStatusUsesCustomerFacingData(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`id="runtime-summary"`,
		`id="runtime-order-link"`,
		`function autoReplenishRuntimeMeta`,
		`function autoReplenishReasonText`,
		`function renderStoredAutoReplenishRun`,
		`Math.max(0,Number(run?.delivered_quantity)||0,Number(order?.delivered_quantity)||0)`,
		`已交付部分已推送到 Hub，正在等待剩余库存`,
		`function shortOrderID`,
		`function runtimeFutureTime`,
		`function openRuntimeOrder`,
		`/api/customer/auto-replenish/runs?limit=1`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer runtime status UI missing %q", fragment)
		}
	}
	for _, stale := range []string{
		`state.toUpperCase()`,
		`$('#runtime-reason').textContent=s.last_trigger_reason`,
		`$('#runtime-order').textContent=s.last_order_public_id||s.last_order_id||'—'`,
		`run?.delivered_quantity??order?.delivered_quantity`,
	} {
		if strings.Contains(page, stale) {
			t.Fatalf("customer runtime status still exposes raw runtime value %q", stale)
		}
	}
}

func TestCustomerSettingsDraftPreviewDoesNotSave(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	start := strings.Index(page, "$('#evaluate-settings').onclick")
	if start < 0 {
		t.Fatal("customer draft preview handler is missing")
	}
	end := strings.Index(page[start:], "if($('#restore-models'))")
	if end < 0 {
		t.Fatal("customer draft preview handler terminator is missing")
	}
	handler := page[start : start+end]
	if strings.Contains(handler, "saveAutoReplenishSettings") {
		t.Fatal("draft preview must not persist settings before evaluation")
	}
	if !strings.Contains(handler, "JSON.stringify(draft)") {
		t.Fatal("draft preview must send the current form draft")
	}
	if !strings.Contains(handler, "settingsEvaluationMessage(ev)") {
		t.Fatal("draft preview must distinguish unavailable Hub data from no replenishment")
	}

	serverSource, err := os.ReadFile("customer_server.go")
	if err != nil {
		t.Fatal(err)
	}
	server := string(serverSource)
	start = strings.Index(server, "func (s *Server) customerEvaluateSettings")
	if start < 0 {
		t.Fatal("customer draft preview endpoint is missing")
	}
	end = strings.Index(server[start:], "func (s *Server) customerListAutoReplenishRuns")
	if end < 0 {
		t.Fatal("customer draft preview endpoint terminator is missing")
	}
	handler = server[start : start+end]
	if strings.Contains(handler, "SaveAutoReplenishSettings(") {
		t.Fatal("draft preview endpoint must not persist settings")
	}
	if !strings.Contains(handler, "evaluateAutoReplenishPreviewWithSettings") {
		t.Fatal("draft preview endpoint must evaluate its in-memory draft")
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

func TestCustomerAutoReplenishUIExposesSub2ProxyFailoverControls(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`id="sub2-proxy-card"`,
		`data-proxy-mode="none"`,
		`data-proxy-mode="custom"`,
		`data-proxy-mode="hub"`,
		`name="sub2_proxy_mode"`,
		`name="sub2_proxy_url"`,
		`name="sub2_proxy_id"`,
		`id="sub2-proxy-refresh"`,
		`/proxies`,
		`function loadSub2ProxyOptions`,
		`function syncSub2ProxyModeUI`,
		`sub2_proxy_mode:proxyMode`,
		`sub2_proxy_id:proxyID`,
		`sub2_proxy_url:proxyURL`,
		`只有 Hub 明确判定代理失效，才临时改走直连`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer UI missing Sub2 proxy failover control %q", fragment)
		}
	}
	for _, forbidden := range []string{
		`name="sub2_proxy_password"`,
		`name="sub2_proxy_admin_key"`,
		`proxy.password`,
	} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("customer UI must not expose proxy secret field %q", forbidden)
		}
	}
}
