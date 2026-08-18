package main

import (
	"os"
	"strings"
	"testing"
)

func TestCustomerAgentRateUIHasRateControls(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`fillRateOptions($('#agent-rate-value'),agentMyRate,Number(c.rate))`,
		`/api/customer/agent/rate/preview`,
		`/api/customer/agent/rate/commit`,
		`expected_available_fen`,
		`expected_wallet_version`,
		`idempotency_key:key`,
		`数值费率上调：余额不变`,
		`销毁额`,
		`residual_hold`,
		`unused_self_issued_cdk`,
		`cooldown`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("agent rate UI missing %q", fragment)
		}
	}
	if strings.Contains(page, `api('/api/customer/agent/rate',`) {
		t.Fatal("agent UI must not call the disabled legacy rate endpoint")
	}
}

func TestCustomerAgentUIDConsoleContracts(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`uid：`,
		`<th>UID</th><th>层级</th><th>账号</th><th>费率</th><th>可用余额</th><th>总充值</th><th>上级UID</th><th>操作</th>`,
		`<option value="uid" selected>UID</option>`,
		`<option value="parent_uid">上级UID</option>`,
		`id="agent-uid"`,
		`id="agent-parent-uid"`,
		`id="agent-admin-box"`,
		`id="agent-cross-topup-btn"`,
		`id="agent-page-size"`,
		`id="agent-pager-pages"`,
		`/api/customer/agent/directory?uid=`,
		`id="agent-perm-uid"`,
		`id="agent-perm-cross"`,
		`id="agent-perm-lookup"`,
		`allow_order_lookup`,
		`保存权限`,
		`/api/customer/agent/permissions`,
		`/api/customer/agent/reparent`,
		`/api/customer/agent/topup-history?uid=`,
		`/api/customer/agent/deduct/preview`,
		`/api/customer/agent/deduct`,
		`扣除余额`,
		`下级扣除金额（元）`,
		`expected_refund_fen`,
		`/api/customer/agent/children?`,
		`function agentTargetPayload`,
		`function sameAgentTarget`,
		`function renderAgentPager`,
		`function normalizeAgentPageSize`,
		`page_size`,
		`agentPage=1`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("agent UID UI missing %q", fragment)
		}
	}
	if strings.Contains(page, `<th>组织</th>`) {
		t.Fatal("agent table must not keep the cus_ organization column")
	}
	if strings.Contains(page, `function childMatches`) {
		t.Fatal("agent list must not filter children in the browser")
	}
}

func TestCustomerAgentMoneyAndInviteUIContracts(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`上级代理 <b id="agent-parent-name">加载中…</b>`,
		`function setAgentParentName(value){const node=$('#agent-parent-name');if(node)node.textContent=value}`,
		`const parentAgentName=String(data.parent_agent_name||'').trim()`,
		`data.is_top_agent?'平台主管':'未配置'`,
		`setAgentParentName('加载失败')`,
		`下级到账金额（元）`,
		`expected_debit_fen`,
		`确认线下已收款`,
		`预估毛差`,
		`父费率 / 子费率`,
		`单张面额（元）`,
		`function yuanToFen`,
		`最多两位小数`,
		`总扣款：`,
		`邀请码可无限次使用`,
		`id="agent-invite-rate"></select>`,
		`id="agent-invite-copy"`,
		`currentInviteCode=String(data.invite_code||'')`,
		`data.invite_default_rate`,
		`$('#agent-invite-copy').disabled=!currentInviteCode`,
		`copyText(currentInviteCode,'邀请码已复制')`,
		`上游联系方式 <b id="agent-upstream-contact" class="agent-contact-value">—</b>`,
		`id="agent-contact-modal-btn"`,
		`配置联系方式`,
		`id="agent-contact-input"`,
		`function setAgentUpstreamContact(value){const node=$('#agent-upstream-contact');if(!node)return;`,
		`node.textContent=compact||'—'`,
		`/api/customer/agent/contact`,
		`contact_info:String($('#agent-contact-input')?.value||'')`,
		`setAgentUpstreamContact(data.parent_uid?data.parent_contact_info:currentContactInfo)`,
		`id="agent-announcement-modal-btn"`,
		`配置公告`,
		`id="agent-announcement-view-btn"`,
		`查看上级公告`,
		`id="agent-announcement-input"`,
		`id="modal-agent-announcement-view"`,
		`id="modal-recharge-contact"`,
		`id="recharge-announcement-box"`,
		`id="recharge-announcement-dismiss"`,
		`点击充值`,
		`/api/customer/agent/announcement`,
		`announcement:String($('#agent-announcement-input')?.value||'')`,
		`function visibleUpstreamAnnouncement()`,
		`function openRechargeContact()`,
		`await ensureAgentNoticeMeta();openRechargeContact()`,
		`node.textContent=text||'暂无上级公告'`,
		`contactNode.textContent=contact||'—'`,
		`annNode.textContent=announcement`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("agent customer UI missing %q", fragment)
		}
	}
	if strings.Contains(page, `$('#agent-upstream-contact').innerHTML`) {
		t.Fatal("upstream contact must use textContent, not innerHTML")
	}
	if strings.Contains(page, `$('#agent-announcement-view-text').innerHTML`) ||
		strings.Contains(page, `$('#recharge-contact-text').innerHTML`) ||
		strings.Contains(page, `$('#recharge-announcement-text').innerHTML`) {
		t.Fatal("announcement and recharge text must use textContent, not innerHTML")
	}
	if strings.Contains(page, `请联系运营购买兑换码`) {
		t.Fatal("buy-code action must open recharge modal instead of the old toast")
	}
	if strings.Contains(page, `购买兑换码`) || strings.Contains(page, `立即购买`) {
		t.Fatal("buy-code labels must be 点击充值")
	}
	if strings.Contains(page, `id="agent-upstream-announcement"`) {
		t.Fatal("announcement must not appear on the agent-meta bar")
	}
}

func TestCustomerAgentOrderLookupUIContracts(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`id="agent-order-lookup-box" hidden`,
		`<h3>售后查单</h3>`,
		`id="agent-order-id"`,
		`id="agent-order-uid"`,
		`id="agent-order-search"`,
		`id="agent-order-card-wrap"`,
		`agentCanLookupAllOrders=!!data.can_lookup_all_orders`,
		`lookupTab.hidden=!agentCanLookupAllOrders`,
		`async function loadAgentOrders()`,
		`function renderAgentOrderCard(order)`,
		`function copyOwnerUID(uid)`,
		`api('/api/customer/agent/orders?'+q)`,
		`/api/customer/agent/orders/${encodeURIComponent(orderID)}/download?format=sub2`,
		`/api/customer/agent/orders/${encodeURIComponent(orderID)}/refund`,
		`客户 UID`,
		`下单邮箱`,
		`下载 JSON`,
		`退款`,
		`<h5>售后查单</h5>`,
		`仅站长默认可查全站`,
		`卡片展示状态、客户 UID、下单邮箱、交付账号邮箱。`,
		`已交付可下载 JSON；未交付锁款可退回下单人钱包。已交付账号不收回。`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("agent order lookup UI missing %q", fragment)
		}
	}
	if strings.Contains(page, `仅站长及其直属顶级代理可见`) {
		t.Fatal("lookup help must not grant direct top agents by default")
	}
	start := strings.Index(page, `id="agent-order-lookup-box"`)
	end := strings.Index(page, `<section class="panel" id="help"`)
	if start < 0 || end < 0 || end <= start {
		t.Fatal("agent order lookup panel bounds missing")
	}
	panel := page[start:end]
	for _, forbidden := range []string{"国王", "wk", "推送入池", "检查 401", "/pickup/orders/", "/push", "/take"} {
		if strings.Contains(panel, forbidden) {
			t.Fatalf("lookup panel must not contain %q", forbidden)
		}
	}
	fnStart := strings.Index(page, "async function loadAgentOrders()")
	if fnStart < 0 {
		t.Fatal("loadAgentOrders missing")
	}
	relEnd := strings.Index(page[fnStart:], "document.addEventListener('click'")
	if relEnd < 0 {
		t.Fatal("loadAgentOrders trailing click listener missing")
	}
	lookupJS := page[fnStart : fnStart+relEnd]
	for _, forbidden := range []string{"/pickup/orders/", "检查 401", "推送入池", "国王", "wk"} {
		if strings.Contains(lookupJS, forbidden) {
			t.Fatalf("lookup JS must not contain %q", forbidden)
		}
	}
}

func TestCustomerAgentCDKListUIContracts(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`data-agent-subtab="agents"`,
		`data-agent-subtab="cdk"`,
		`data-agent-subtab="lookup"`,
		`id="agent-subtab-lookup"`,
		`<h3>卡密批次</h3>`,
		`id="agent-cdk-pager-pages"`,
		`id="agent-cdk-page-size"`,
		`id="agent-cdk-refresh"`,
		`async function loadAgentCDK()`,
		`function renderAgentCDKPager()`,
		`function setAgentSubtab(tab)`,
		`/api/customer/agent/cdk/batches?'+q`,
		`page_size:String(agentCDKPageSize)`,
		`<th>批次</th><th>面额</th><th>数量</th><th>可用</th><th>已兑</th><th>已作废</th><th>时间</th><th>操作</th>`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("agent CDK list UI missing %q", fragment)
		}
	}
	start := strings.Index(page, "async function loadAgent()")
	if start < 0 {
		t.Fatal("loadAgent missing")
	}
	relEnd := strings.Index(page[start:], "function agentCDKBatchCreated")
	if relEnd < 0 {
		t.Fatal("loadAgent trailing CDK helper missing")
	}
	if strings.Contains(page[start:start+relEnd], "/api/customer/agent/cdk/batches") {
		t.Fatal("agent list must not load CDK batches")
	}
}
