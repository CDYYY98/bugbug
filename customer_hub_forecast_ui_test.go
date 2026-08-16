package main

import (
	"os"
	"strings"
	"testing"
)

func TestCustomerHubForecastUIContract(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	required := []string{
		`id="token-usage-chart"`,
		`id="token-chart-plot"`,
		`id="supply-forecast-chart"`,
		`id="supply-chart-plot"`,
		`id="usage-tokens"`,
		`id="usage-rate"`,
		`latestUsagePoint?.point?.requests`,
		`id="valid-quota"`,
		`id="coverage-cell"`,
		`function hubSelectedInsight(payload)`,
		`for(const key of ['effective_available','projected_schedulable_at_lead','available_now'])`,
		`payload?.selected_hub_id`,
		`dashboard?.auto_replenish?.hub_id`,
		`usage_trend`,
		`token_trend`,
		`supply_forecast`,
		`function hubInsightState(insight,hub,kind)`,
		`leftTrigger=leftSupply?.would_trigger===true,rightTrigger=rightSupply?.would_trigger===true`,
		`const HUB_INSIGHT_STATES=new Set(['ready','cold_start','stale','unsupported','unknown','unavailable'])`,
		`function hubRenderTokenChart(usage,state)`,
		`function hubRenderSupplyChart(supply,state,policyEnabled=true,etaStrategyEnabled=hubEtaStrategyEnabled())`,
		`function hubEtaStrategyEnabled()`,
		`function hubMarkerTiming(label,date,now=Date.now())`,
		`function hubStatusTime(value){return formatBeijingTime(value)||'未知时间'}`,
		`beijingDayKey(start)===beijingDayKey(now)`,
		`function hubSupplyDepletionAt(supply)`,
		`function hubSetSupplyPolicyUI(enabled,effective=false)`,
		`function hubCoverage(supply,state)`,
		`depletion_at`,
		`watermark_at`,
		`replenish_at`,
		`id="supply-depletion-legend"`,
		`id="supply-watermark-at-legend"`,
		`id="supply-replenish-legend"`,
		`hub-chart-depletion`,
		`function hubChartSetVisible(chart,visible)`,
		`chart.removeAttribute('hidden')`,
		`localHubPreviewMode&&policy.execution_mode==='preview'`,
		`function resetHubInsightCharts`,
		`function renderLoadedHubStatus(payload=`,
		`if(hubStatusLoaded&&!hubStatusLoadFailed)renderLoadedHubStatus()`,
		`if(hubStatusLoaded)hubRenderInsights({hubs:hubStatusItems,live_read_enabled:hubLiveReadEnabled})`,
		`resetHubInsightCharts('Hub 状态读取失败，等待重新采样。')`,
		`would_trigger`,
		`suggested_quantity`,
		`trigger_at`,
		`CPA 没有 Token 趋势接口`,
		`没有精确到期数据，不承诺曲线或连续供给 ETA`,
		`document.createElementNS(HUB_SVG_NS`,
	}
	for _, fragment := range required {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer Hub forecast UI missing %q", fragment)
		}
	}
	for _, forbidden := range []string{
		"Chart.js",
		"new Chart(",
		"expiring-quota",
		"calculateAutoReplenishQuantity",
		"if(hubStatusLoaded)renderHubOverview()",
		"if(hubStatusLoaded)renderHubStatus(",
	} {
		if strings.Contains(page, forbidden) {
			t.Fatalf("customer Hub forecast UI contains forbidden client-side behavior %q", forbidden)
		}
	}
	unsupportedState := strings.Index(page, "if(explicit==='unsupported')return explicit")
	degradedState := strings.Index(page, "if(hubState==='stale'||hubState==='degraded'||hub?.approximate)")
	if unsupportedState < 0 || degradedState < 0 || unsupportedState > degradedState {
		t.Fatal("explicit unsupported insights must remain unsupported before degraded Hub fallback")
	}
}
