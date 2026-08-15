package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func customerPortalPage(t *testing.T) string {
	t.Helper()
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	return string(payload)
}

func TestCustomerPortalStructuredErrorsAndVisibleFailures(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`error.code=payload?.code||(res.status>=502&&res.status<=504?'gateway_error':'error')`,
		`error.status=Number(payload?.status||res.status)`,
		`error.field=payload?.field||''`,
		`error.fields=Array.isArray(payload?.fields)`,
		`error.retryAfter=Number(payload?.retry_after`,
		`id="workspace-error"`,
		`toast(apiErrorText`,
		`部分数据加载失败`,
		`enterWorkspaceAfterAuth`,
		`rememberCustomerSession`,
		`X-Customer-Session`,
		`authGate==='workspace'`,
		`Token 已撤销`,
		`订单已取消，冻结金额已释放`,
		`货架加载失败`,
		`sanitizeGatewayError`,
		`服务暂时不可用`,
		`gateway_error`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer error UI missing %q", fragment)
		}
	}
	for _, silent := range []string{`.catch(()=>{})`, `catch(_){}`, `catch(e){}`, `catch(error){}`} {
		if strings.Contains(page, silent) {
			t.Fatalf("customer portal still contains silent catch %q", silent)
		}
	}
}

func TestCustomerPortalDownloadsWithAuthenticatedFetchAndBlob(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`async function downloadOrderArtifact`,
		`credentials:'same-origin'`,
		`const blob=await response.blob()`,
		`URL.createObjectURL(blob)`,
		`下载失败`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer download UI missing %q", fragment)
		}
	}
}

func TestCustomerPortalDocuments401RecoveryAPI(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`取货与 401 修复 API 接入`,
		`['09','get','查询 401 修复记录'`,
		`/api/customer/recoveries?state=claimable&limit=50`,
		`state: repairing | claimable | claimed | manual_review | expired`,
		`claim_url / claim_ticket / claim_expires_at`,
		`recovery_query_invalid · 401 unauthorized · 429 rate_limited`,
		`仅接受客户 API Token，浏览器 Cookie 不能代替`,
		`票据最长 1 小时且不晚于权益到期`,
		`同一记录最多保留 3 张未消费票据`,
		`['10','post','领取单个已修复账号'`,
		`X-Recovery-Ticket: <claim-ticket>`,
		`Idempotency-Key: UNIQUE_RETRY_KEY`,
		`请求无 body，不发送 Content-Type`,
		`accounts 数组严格只有 1 个账号`,
		`JSON 顶层严格只有 accounts / exported_at / proxies`,
		`X-Recovery-ID / X-Credential-Version / X-Content-SHA256`,
		`recovery_ticket_required / idempotency_key_required / idempotency_key_invalid`,
		`recovery_not_claimable / recovery_ticket_invalid / idempotency_conflict`,
		`recovery_payload_invalid · 503 recovery_store_unavailable`,
		`首次成功后最多 10 分钟且不超过 recovery_expires_at`,
		`同一网络请求重试必须复用原 Ticket 和同一个 Idempotency-Key`,
		`服务端会返回字节完全一致的文件`,
		`422/503 不消费票据`,
		`429 按 Retry-After 退避`,
		`修复凭据暂不能生成合法 Sub2，票据未消费`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer recovery API docs missing %q", fragment)
		}
	}
}

func TestCustomerPasswordFormsUseUnifiedCustomerBoundary(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`maxlength="72"`,
		`8–72 个 UTF-8 字节`,
		`validateCustomerPasswordInput`,
		`validateCustomerUsernameInput`,
		`validateCustomerLoginAccount`,
		`applyAuthError`,
		`不能用中文`,
		`id="reset-form"`,
		`id="show-reset"`,
		`忘记密码`,
		`/api/customer/auth/reset-password`,
		`sendAuthOTP($('#reset-form'),'reset'`,
		`id="register-otp-row"`,
		`id="register-otp-foot"`,
		`register_email_otp_required`,
		`loadRegisterAuthPolicy`,
		`applyRegisterOTPUI`,
		`if(registerEmailOTPRequired)requireAuthField(f.get('verify_code')`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer password UI missing %q", fragment)
		}
	}

	adminPayload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	admin := string(adminPayload)
	if !strings.Contains(admin, `初始密码（8–72 UTF-8 字节）`) ||
		!strings.Contains(admin, `name="password" type="password" required minlength="8" maxlength="72"`) {
		t.Fatal("Admin CreateCustomer does not use the customer password boundary")
	}
	if !strings.Contains(admin, `新密码（≥10）`) {
		t.Fatal("high-privilege Admin operator password rule was unexpectedly relaxed")
	}
	if strings.Contains(page, "注册信息无效") {
		t.Fatal("customer portal still shows a generic registration error")
	}
	if strings.Contains(page, "客户登录已失效") || strings.Contains(page, "登录已过期，请重新登录") || strings.Contains(page, "登录成功，请再点一次登录") {
		t.Fatal("customer portal still shows a session-expired or fake-success message on the auth forms")
	}
}

func TestCustomerPortalInlineJavaScriptSyntax(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	page := customerPortalPage(t)
	start := strings.LastIndex(page, "<script>")
	end := strings.LastIndex(page, "</script>")
	if start < 0 || end <= start {
		t.Fatal("customer inline script not found")
	}
	script := page[start+len("<script>") : end]
	path := filepath.Join(t.TempDir(), "customer-inline.js")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(node, "--check", path).CombinedOutput(); err != nil {
		t.Fatalf("customer inline JavaScript syntax: %v\n%s", err, output)
	}
}

func TestCustomerPortalQuoteUsesSelectedShelfBucket(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`const params=new URLSearchParams({product,quantity:String(q)})`,
		`const bucket=new Date(selectedShelfBucket);if(!Number.isNaN(bucket.getTime()))params.set('expiry_bucket_start',bucket.toISOString())`,
		`/api/customer/inventory?${params.toString()}`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer quote request missing selected shelf bucket binding %q", fragment)
		}
	}
}

func TestCustomerPortalShowsPerHubPushAndAftercareStatus(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`function renderAftercareSummary`,
		`function renderHubPushSummaries`,
		`function loadAttentionOrders`,
		`function refreshVisibleOrderStatuses`,
		`function runOrderRefresh`,
		`body:JSON.stringify({hub_id:hubID})`,
		`识别 401`,
		`重授权成功`,
		`重推成功`,
		`正在推送`,
		`结果核实中`,
		`核实并继续`,
		`待重试`,
		`推送成功`,
		`已跳过`,
		`暂无已配置密钥的 Sub2/CPA Hub`,
		`/api/customer/orders/statuses?ids=`,
		`/api/customer/pickup/orders/${encodeURIComponent(orderID)}/aftercare/refresh`,
		`检查 401`,
		`可重新下载`,
		`已接受推送，后台导入中`,
		`function sanitizeGatewayError`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer order status UI missing %q", fragment)
		}
	}
	if !strings.Contains(page, "code===502||code===503||code===504") {
		t.Fatal("sanitizeGatewayError must only rewrite 502/503/504, not 400 Hub auth errors")
	}
	for _, stale := range []string{
		`order.source==='auto_replenish'`,
		`compatibleHub()`,
		`pushPickupOrder(orderID,button)`,
		`/api/customer/orders?limit=100`,
		`function ensurePushStatusPolling`,
		`pushPollGeneration`,
	} {
		if strings.Contains(page, stale) {
			t.Fatalf("customer order status UI still contains legacy push gate %q", stale)
		}
	}
}

func TestCustomerPortalStableOrderPaginationAndRefreshCoordinator(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`const attentionOrders={items:[],page:1,pageSize:5`,
		`const orderHistory={items:[],page:1,pageSize:20`,
		`/api/customer/orders/history?`,
		`/api/customer/orders/attention?`,
		`/api/customer/orders/statuses?ids=`,
		`function orderPageWindow`,
		`function renderOrderPager`,
		`id="attention-jump-form"`,
		`id="order-jump-form"`,
		`id="order-page-size"`,
		`if(orderHistory.snapshot&&!resetSnapshot)query.set('snapshot',orderHistory.snapshot)`,
		`if(generation!==attentionOrders.generation)return null`,
		`if(generation!==orderHistory.generation)return null`,
		`attentionOrders.loaded&&!(background&&orderActionIDs.size)`,
		`if(!ids.length)return loadOrderHistory({page:orderHistory.page})`,
		`const delays=[3000,6000,12000,24000,30000]`,
		`document.hidden`,
		`orderRefreshRequest`,
		`order_page_out_of_range`,
		`refreshAfterOrderMutation({resetHistory:true})`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer stable order pagination missing %q", fragment)
		}
	}
	for _, stale := range []string{
		`id="orders-more"`,
		`ordersAcc`,
		`ordersCursor`,
		`pushPollGeneration`,
		`function ensurePushStatusPolling`,
		`setInterval(refreshDashboardSummary`,
		`/api/customer/pickup/orders/${encodeURIComponent(id)}`,
	} {
		if strings.Contains(page, stale) {
			t.Fatalf("customer stable order pagination contains stale behavior %q", stale)
		}
	}
}

func TestCustomerPortalModuleHelpFirstVisit(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`data-tab="help"`,
		`id="help"`,
		`id="modal-module-help"`,
		`本模块说明不再自动弹出`,
		`MODULE_HELP_STORAGE='bugteam.moduleHelp.v1'`,
		`function maybeShowModuleHelp`,
		`function activateCustomerTab`,
		`localStorage.getItem(MODULE_HELP_STORAGE`,
		`maybeShowModuleHelp(document.querySelector('.tab.active')?.dataset.tab||'overview')`,
		`automation:{title:'自动补池'`,
		`pickup:{title:'预定提货'`,
		`agent:{title:'代理'`,
		`data-help="automation"`,
		`data-help="pickup"`,
		`恢复自动弹出`,
		`当前组织费率 / 下级组织费率`,
		`查看说明`,
		`发车时间`,
		`function remainClock`,
		`timeZone:'Asia/Shanghai'`,
		`发车时间为北京时间`,
		`id="reset-form"`,
		`id="show-reset"`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer module help missing %q", fragment)
		}
	}
	for _, banned := range []string{`查看弹窗说明`, `剩余 ${b.minimum_remaining_seconds||0}-${b.maximum_remaining_seconds||0}s`, `高费率发行的 CDK 不能兑入更低费率组织`} {
		if strings.Contains(page, banned) {
			t.Fatalf("customer page still has stale copy %q", banned)
		}
	}

	start := strings.Index(page, "const MODULE_HELP={")
	end := strings.Index(page, "const MODULE_HELP_ORDER=")
	if start < 0 || end <= start {
		t.Fatal("MODULE_HELP block not found")
	}
	help := page[start:end]
	for _, word := range []string{"你", "您", "我的", "我们", "替你", "向你", "自己的", "请立刻", "告知对方"} {
		if strings.Contains(help, word) {
			t.Fatalf("MODULE_HELP still uses addressed wording %q", word)
		}
	}
}

func TestCustomerPortalAgentRulesExplainCDK(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`id="modal-agent-rules"`,
		`到账 = 票面`,
		`购买力对齐`,
		`作废未用码按票面退回`,
		`规则见用户规则；费率不同按购买力到账`,
		`result.rate_adjusted`,
		`已按费率折算，票面`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer agent rules UI missing %q", fragment)
		}
	}
	if strings.Contains(page, "高费率发行的 CDK 不能兑入更低费率组织") {
		t.Fatal("customer portal still shows the old downward CDK reject copy")
	}
	redeemSource, err := os.ReadFile("customer_redeem_codes.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(redeemSource), "高费率发行的 CDK 不能兑入更低费率组织") {
		t.Fatal("redeem HTTP still returns the old downward CDK reject copy")
	}
	for _, fragment := range []string{
		`这张代理 CDK 缺少发行费率快照，无法兑换`,
		`http.StatusConflict`,
		`按费率折算后到账不足 1 分，无法兑换`,
		`http.StatusUnprocessableEntity`,
	} {
		if !strings.Contains(string(redeemSource), fragment) {
			t.Fatalf("redeem HTTP missing %q", fragment)
		}
	}
}

func TestCustomerPortalHubPriorityWithoutSchedulableControl(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`id="hub-priority-field"`,
		`name="account_priority"`,
		`优先级`,
		`数值越小越优先，与每账号并发无关。`,
		`function syncHubTypeFields`,
		`account_priority:type==='cpa'?0`,
		`form.account_priority.value=hub?.account_priority??0`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer Hub priority UI missing %q", fragment)
		}
	}
	for _, banned := range []string{`name="schedulable"`, `schedulable:true`, `schedulable:`, `允许调度`} {
		if strings.Contains(page, banned) {
			t.Fatalf("customer Hub settings still exposes schedulable control %q", banned)
		}
	}
}
