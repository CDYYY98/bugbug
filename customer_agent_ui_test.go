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
		`<th>UID</th><th>账号</th><th>费率</th><th>可用余额</th><th>上级UID</th><th>操作</th>`,
		`<option value="uid" selected>UID</option>`,
		`<option value="parent_uid">上级UID</option>`,
		`id="agent-uid"`,
		`id="agent-parent-uid"`,
		`id="agent-admin-box"`,
		`/api/customer/agent/directory?uid=`,
		`/api/customer/agent/permissions`,
		`/api/customer/agent/reparent`,
		`function agentTargetPayload`,
		`function sameAgentTarget`,
		`function childMatches`,
		`type==='uid'`,
		`type==='parent_uid'`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("agent UID UI missing %q", fragment)
		}
	}
	if strings.Contains(page, `<th>组织</th>`) {
		t.Fatal("agent table must not keep the cus_ organization column")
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
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("agent customer UI missing %q", fragment)
		}
	}
}
