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
		`id="pickup-history-list"`,
		`downloadable:'1'`,
		`<th>下载</th>`,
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

func TestCustomerPortalProratedChargeFenMatchesGo(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	page := customerPortalPage(t)
	start := strings.Index(page, "function proratedChargeFen(")
	if start < 0 {
		t.Fatal("customer portal missing proratedChargeFen")
	}
	end := strings.Index(page[start:], "\n")
	if end < 0 {
		t.Fatal("proratedChargeFen is not a single line")
	}
	script := page[start:start+end] + `
const cases = [
  [300, 3000, 3600, 300],
  [300, 1800, 3600, 300],
  [300, 1799, 3600, 200],
  [300, 1200, 3600, 200],
  [500, 3600, 3600, 500],
  [500, 600, 3600, 333],
  [500, 0, 3600, 0],
];
for (const [base, remain, span, want] of cases) {
  const got = proratedChargeFen(base, remain, span);
  if (got !== want) {
    console.error(JSON.stringify({base, remain, span, got, want}));
    process.exit(1);
  }
}
`
	path := filepath.Join(t.TempDir(), "shelf-prorate.js")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(node, path).CombinedOutput(); err != nil {
		t.Fatalf("chip unit price formula drifted from Go billing: %v\n%s", err, output)
	}
}

func TestCustomerPortalLocksPickupCreateButtonsWhileInFlight(t *testing.T) {
	page := customerPortalPage(t)
	for _, fragment := range []string{
		`function setPickupCreateBusy`,
		`if(orderActionActive('new-order'))return null`,
		`setPickupCreateBusy(true)`,
		`setPickupCreateBusy(false)`,
		`await createPickupOrder({product,quantity},{successToast:`,
		`$('#pickup-slot-buy')&&($('#pickup-slot-buy').onclick=async()=>{if(orderActionActive('new-order'))return;`,
		`$('#pickup-fresh-reserve')&&($('#pickup-fresh-reserve').onclick=async()=>{if(orderActionActive('new-order'))return;`,
		`$('#create-order').onclick=async()=>{if(orderActionActive('new-order'))return;`,
		`function rememberCreatedPickupOrder`,
		`rememberCreatedPickupOrder(order)`,
		`Promise.all([loadAttentionOrders({allowPageFallback:true,mode:'mutation'}),loadDownloadableOrders({allowPageFallback:true,mode:'mutation'})`,
		`targets.slice(0,8)`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("customer pickup create lock missing %q", fragment)
		}
	}
	history := strings.Index(page, `id="pickup-history-list"`)
	attention := strings.Index(page, `id="manual-order-list"`)
	if history < 0 || attention < 0 || history > attention {
		t.Fatal("completed pickup history must render above the attention queue")
	}
	for _, stale := range []string{
		`key='pickup-'+Date.now()+'-'+Math.random()`,
		`$('#create-order').onclick=async e=>{`,
	} {
		if strings.Contains(page, stale) {
			t.Fatalf("customer pickup create still allows unlocked duplicate submits %q", stale)
		}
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
		`正在推送`,
		`结果核实中`,
		`核实并继续`,
		`待重试`,
		`推送成功`,
		`已跳过`,
		`重试中`,
		`下载失败号`,
		`push:'failed'`,
		`暂无已配置密钥的 Sub2/CPA Hub`,
		`/api/customer/orders/statuses?ids=`,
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
		`识别 401`,
		`检查 401`,
		`需人工`,
		`/api/customer/pickup/orders/${encodeURIComponent(orderID)}/aftercare/refresh`,
		`function refreshOrderAftercare`,
		`function aftercareRefreshButton`,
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
		`const downloadableOrders={items:[],page:1,pageSize:5`,
		`const orderHistory={items:[],page:1,pageSize:20`,
		`/api/customer/orders/history?`,
		`id="pickup-history-jump-form"`,
		`/api/customer/orders/attention?`,
		`/api/customer/orders/statuses?ids=`,
		`function orderPageWindow`,
		`function renderOrderPager`,
		`id="attention-jump-form"`,
		`id="order-jump-form"`,
		`id="order-page-size"`,
		`if(token.snapshot)query.set('snapshot',token.snapshot)`,
		`function orderListRequestCurrent`,
		`function orderStatusRequestCurrent`,
		`function orderAttentionStatusMergeCurrent`,
		`function settleOrderListRequest`,
		`const current=()=>orderListRequestWritable(attentionOrders,token,hasOrderActions())`,
		`if(!orderListRequestCurrent(orderHistory,token))return null`,
		`const orderActionTokens=new Map()`,
		`signal:token.read.controller.signal`,
		`const ORDER_READ_TIMEOUT_MS=15000`,
		`if(!ids.length)return null`,
		`mode:'mutation'`,
		`const delays=[3000,6000,12000,24000,30000]`,
		`document.hidden`,
		`orderRefreshRequest`,
		`order_page_out_of_range`,
		`refreshAfterOrderMutation()`,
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
		`orderActionIDs`,
		`background:true`,
		`resetHistory`,
		`.generation`,
	} {
		if strings.Contains(page, stale) {
			t.Fatalf("customer stable order pagination contains stale behavior %q", stale)
		}
	}
}

func TestCustomerPortalOrderCoordinatorRejectsStaleViews(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	page := customerPortalPage(t)
	const startMarker = "// ORDER_COORDINATOR_TEST_START"
	const endMarker = "// ORDER_COORDINATOR_TEST_END"
	start := strings.Index(page, startMarker)
	end := strings.Index(page, endMarker)
	if start < 0 || end <= start {
		t.Fatal("order coordinator test block not found")
	}
	helpers := page[start+len(startMarker) : end]
	script := helpers + `
function assert(condition,message){if(!condition)throw new Error(message)}
const state={items:[{order_id:'cus_a'}],page:1,pageSize:5,snapshot:'',viewRevision:1,requestSequence:1,statusSequence:1,navigationLoading:false,requestedPage:null,requestedPageSize:null,requestedSnapshot:null,loadingOwner:0,loading:false};
const oldRefresh={kind:'poll',viewRevision:1,requestSequence:1,navigation:false,page:1,pageSize:5,snapshot:''};
assert(orderListRequestCurrent(state,oldRefresh),'initial refresh token must be current');
assert(!orderListRequestWritable(state,oldRefresh,true),'poll remained writable during an order action');
state.viewRevision=2;state.requestSequence=2;state.navigationLoading=true;state.requestedPage=2;state.requestedPageSize=5;state.requestedSnapshot='';state.loadingOwner=2;state.loading=true;
const pageTwo={kind:'navigation',viewRevision:2,requestSequence:2,navigation:true,page:2,pageSize:5,snapshot:''};
assert(!orderListRequestCurrent(state,oldRefresh),'old refresh survived navigation');
assert(orderListRequestCurrent(state,pageTwo),'latest navigation token was rejected');
state.viewRevision=4;state.requestSequence=4;state.requestedPage=4;state.loadingOwner=4;
const pageThree={kind:'navigation',viewRevision:3,requestSequence:3,navigation:true,page:3,pageSize:5,snapshot:''};
const pageFour={kind:'navigation',viewRevision:4,requestSequence:4,navigation:true,page:4,pageSize:5,snapshot:''};
assert(!orderListRequestCurrent(state,pageThree),'superseded navigation survived');
assert(orderListRequestCurrent(state,pageFour),'last navigation did not win');
assert(!settleOrderListRequest(state,pageThree),'stale finally settled the active navigation');
assert(state.navigationLoading&&state.loading&&state.loadingOwner===4,'stale finally cleared current loading state');
assert(settleOrderListRequest(state,pageFour),'current navigation did not settle');
assert(!state.navigationLoading&&!state.loading&&state.loadingOwner===0,'current navigation left loading state behind');
state.page=4;state.items=[{order_id:'cus_b'}];
const status={statusSequence:1,viewSignature:orderViewSignature(state),idsKey:orderVisibleIDKey(state)};
assert(orderStatusRequestCurrent(state,status),'status token for current view was rejected');
state.page=5;
assert(!orderStatusRequestCurrent(state,status),'status token crossed a page change');
state.page=4;
const attentionStatus={attentionViewSignature:orderViewSignature(state),attentionRequestSequence:state.requestSequence,attentionIDsKey:orderVisibleIDKey(state)};
assert(orderAttentionStatusMergeCurrent(state,attentionStatus),'current attention status merge was rejected');
state.requestSequence+=1;
assert(!orderAttentionStatusMergeCurrent(state,attentionStatus),'old status response overwrote a newer attention list request');
const registry=new Map(),first={},second={};
addOrderActionToken(registry,'cus_order',first);addOrderActionToken(registry,'cus_order',second);
assert(registry.get('cus_order').size===2,'parallel actions were not counted');
assert(removeOrderActionToken(registry,'cus_order',first),'first action did not end');
assert(registry.get('cus_order').size===1,'first action released the second action');
assert(removeOrderActionToken(registry,'cus_order',second),'second action did not end');
assert(registry.size===0,'final action did not release the order');
assert(!removeOrderActionToken(registry,'cus_order',second),'duplicate action completion was accepted');
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("customer order coordinator behavior: %v\n%s", err, output)
	}
}

func TestCustomerPortalAttentionLoaderRejectsOutOfOrderResponses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	page := customerPortalPage(t)
	const helperStart = "// ORDER_COORDINATOR_TEST_START"
	const helperEnd = "// ORDER_COORDINATOR_TEST_END"
	helperStartIndex := strings.Index(page, helperStart)
	helperEndIndex := strings.Index(page, helperEnd)
	runtimeStart := strings.Index(page, "function hasOrderActions")
	runtimeEnd := strings.Index(page, "async function loadOrderHistory")
	if helperStartIndex < 0 || helperEndIndex <= helperStartIndex || runtimeStart < 0 || runtimeEnd <= runtimeStart {
		t.Fatal("attention loader test blocks not found")
	}
	helpers := page[helperStartIndex+len(helperStart) : helperEndIndex]
	runtime := page[runtimeStart:runtimeEnd]
	script := helpers + `
function assert(condition,message){if(!condition)throw new Error(message)}
function deferred(){let resolve,reject;const promise=new Promise((ok,fail)=>{resolve=ok;reject=fail});return{promise,resolve,reject}}
function flush(){return new Promise(resolve=>setImmediate(resolve))}
function listPayload(page,orderID,totalPages=4){return{orders:[{order_id:orderID}],page,page_size:5,total_items:totalPages*5,total_pages:totalPages,latest_order_sequence:String(totalPages*5)}}
const attentionOrders={items:[{order_id:'initial'}],page:1,pageSize:5,totalItems:20,totalPages:4,summaryTotal:20,latestOrderSequence:'20',viewRevision:0,requestSequence:0,requestedPage:null,requestedPageSize:null,requestedSnapshot:null,loadingOwner:0,navigationLoading:false,controller:null,loading:false,loaded:true,renderPending:false};
const orderHistory={snapshot:'',newerCount:0};
const orderActionTokens=new Map(),requests=[],visibleErrors=[];
let orderSummaryRequestSequence=0,orderSummaryAppliedSequence=0,renderCount=0;
const ORDER_READ_TIMEOUT_MS=5000;
function api(path,options={}){const request={path,signal:options.signal,...deferred()};requests.push(request);return request.promise}
function clearOrderRefreshTimer(){}
function scheduleOrderRefresh(){}
function renderAttentionOrders(){renderCount+=1}
function setInlineError(_target,error){if(error)visibleErrors.push(error)}
function sequenceDelta(){return 0}
function validOrderListPayload(payload){return payload}
` + runtime + `
async function scenario(){
  const pollPromise=loadAttentionOrders({page:1,mode:'poll'}),pollRequest=requests.shift();
  const pageTwoPromise=loadAttentionOrders({page:2}),pageTwoRequest=requests.shift();
  pageTwoRequest.resolve(listPayload(2,'page-two'));
  assert((await pageTwoPromise)?.page===2,'foreground page two did not commit');
  pollRequest.resolve(listPayload(1,'stale-page-one'));
  assert(await pollPromise===null,'old poll returned a writable payload');
  assert(attentionOrders.page===2&&attentionOrders.items[0].order_id==='page-two','old poll overwrote foreground navigation');

  const navTwo=loadAttentionOrders({page:2}),requestTwo=requests.shift();
  const navThree=loadAttentionOrders({page:3}),requestThree=requests.shift();
  const navFour=loadAttentionOrders({page:4}),requestFour=requests.shift();
  requestThree.resolve(listPayload(3,'page-three'));
  assert(await navThree===null,'superseded page three committed');
  assert(attentionOrders.navigationLoading&&attentionOrders.loading,'stale page three cleared page four loading');
  requestTwo.resolve(listPayload(2,'late-page-two'));
  assert(await navTwo===null,'superseded page two committed');
  requestFour.resolve(listPayload(4,'page-four'));
  assert((await navFour)?.page===4,'last navigation did not commit');
  assert(attentionOrders.page===4&&!attentionOrders.navigationLoading&&!attentionOrders.loading,'last navigation did not settle loading');

  const oldErrorPromise=loadAttentionOrders({page:4,mode:'poll'}),oldErrorRequest=requests.shift();
  const pageThreePromise=loadAttentionOrders({page:3}),pageThreeRequest=requests.shift();
  pageThreeRequest.resolve(listPayload(3,'new-page-three'));
  await pageThreePromise;
  const staleError=new Error('stale server error');staleError.status=500;oldErrorRequest.reject(staleError);
  assert(await oldErrorPromise===null,'stale error escaped to the active view');
  assert(visibleErrors.length===0,'stale error became visible');

  const actionPollPromise=loadAttentionOrders({page:3,mode:'poll'}),actionPollRequest=requests.shift(),actionToken={};
  addOrderActionToken(orderActionTokens,'order-in-flight',actionToken);
  actionPollRequest.resolve(listPayload(3,'pre-action-state'));
  assert(await actionPollPromise===null,'poll remained writable after an order action started');
  assert(attentionOrders.items[0].order_id==='new-page-three','pre-action poll overwrote current state');
  removeOrderActionToken(orderActionTokens,'order-in-flight',actionToken);

  const shrinkingPromise=loadAttentionOrders({page:3,mode:'poll'}),shrinkingRequest=requests.shift();
  const outOfRange=new Error('page out of range');outOfRange.code='order_page_out_of_range';outOfRange.payload={total_pages:2};shrinkingRequest.reject(outOfRange);
  await flush();
  const fallbackRequest=requests.shift();
  assert(fallbackRequest&&fallbackRequest.path.includes('page=2'),'attention fallback did not request the last valid page');
  const userNavigation=loadAttentionOrders({page:1}),userRequest=requests.shift();
  fallbackRequest.resolve(listPayload(2,'automatic-fallback',2));
  assert(await shrinkingPromise===null,'automatic fallback survived newer user navigation');
  userRequest.resolve(listPayload(1,'user-page-one',2));
  assert((await userNavigation)?.page===1,'newer user navigation did not commit');
  assert(attentionOrders.page===1&&attentionOrders.items[0].order_id==='user-page-one','automatic fallback overwrote user navigation');
  assert(visibleErrors.length===0,'race scenarios exposed a stale error');
}
scenario().catch(error=>{console.error(error);process.exitCode=1});
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("customer attention loader behavior: %v\n%s", err, output)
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
		`function proratedChargeFen`,
		`function shelfPriceLabel`,
		`当前单价`,
		`BEIJING_TZ='Asia/Shanghai'`,
		`function formatBeijingTime`,
		`timeZone:BEIJING_TZ`,
		`满 30 分钟 3r，不足 30 分钟 2r`,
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

func TestCustomerPortalHubForecastUsesSingleWeakestSelectedRenderer(t *testing.T) {
	page := customerPortalPage(t)
	if count := strings.Count(page, "function renderHubStatus("); count != 1 {
		t.Fatalf("Hub status renderer count=%d want 1", count)
	}
	for _, fragment := range []string{
		"renderHubOverview();hubRenderInsights(payload);renderHubConnectionConfidence()",
		"const context=selectedHubStatusContext();",
		"function chooseWeakestForecastHub(items)",
		"'effective_available','projected_schedulable_at_lead','available_now'",
		"hubState==='stale'||hubState==='degraded'||hub?.approximate",
		"const weakest=chooseWeakestForecastHub(context.items);",
		"当前采样窗口请求",
		"当前采样窗口 Tokens",
		"function hubUsageWindowText",
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("Hub forecast UI missing %q", fragment)
		}
	}
	for _, stale := range []string{"过去 1 小时请求", "过去 1 小时 Tokens", "最近 1 小时服务端聚合"} {
		if strings.Contains(page, stale) {
			t.Fatalf("Hub forecast UI still claims a complete one-hour window: %q", stale)
		}
	}
}

func TestCustomerPortalSelectsWeakestEffectiveHub(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	page := customerPortalPage(t)
	lines := make([]string, 0, 3)
	for _, prefix := range []string{
		"function hubSupplyInsight(",
		"function hubForecastSelectionCount(",
		"function chooseWeakestForecastHub(",
	} {
		start := strings.Index(page, prefix)
		if start < 0 {
			t.Fatalf("customer portal missing %s", prefix)
		}
		end := strings.IndexByte(page[start:], '\n')
		if end < 0 {
			t.Fatalf("customer portal function %s is not line-delimited", prefix)
		}
		lines = append(lines, page[start:start+end])
	}
	script := strings.Join(lines, "\n") + `
function hubStatusAccountCount(item){const value=Number(item?.schedulable_accounts);return Number.isFinite(value)&&value>=0?Math.floor(value):null}
function hubInsightState(insight,hub){if(!insight||hub?.state==='degraded'||hub?.approximate)return 'unknown';return String(insight.state||'unknown')}
function hubSupplyDepletionAt(supply){const value=supply?.depletion_at;if(!value)return null;const date=new Date(value);return Number.isFinite(date.getTime())?date:null}
function hubStatusName(item){return String(item?.label||item?.hub_id||'')}
function assert(condition,message){if(!condition)throw new Error(message)}
const projectedRisk=[
  {hub_id:'current-low',schedulable_accounts:40,state:'healthy',supply:{state:'ready',projected_schedulable_at_lead:30}},
  {hub_id:'future-zero',schedulable_accounts:50,state:'healthy',supply:{state:'ready',projected_schedulable_at_lead:0}},
];
assert(chooseWeakestForecastHub(projectedRisk).hub_id==='future-zero','did not select the lowest projected supply');
const effectiveRisk=[
  {hub_id:'raw-low',schedulable_accounts:40,state:'healthy',supply:{state:'ready',projected_schedulable_at_lead:0,effective_available:15}},
  {hub_id:'effective-low',schedulable_accounts:50,state:'healthy',supply:{state:'ready',projected_schedulable_at_lead:1,effective_available:1}},
];
assert(chooseWeakestForecastHub(effectiveRisk).hub_id==='effective-low','did not select the worker-aligned effective supply');
const unknown={hub_id:'unknown',schedulable_accounts:100,state:'degraded',approximate:true,supply:null};
assert(chooseWeakestForecastHub([projectedRisk[0],unknown]).hub_id==='unknown','unknown target did not fail closed');
assert(hubForecastSelectionCount({schedulable_accounts:12,supply:{state:'ready',projected_schedulable_at_lead:null,effective_available:7}})===7,'null projected supply became zero');
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("weakest projected Hub selection failed: %v\n%s", err, output)
	}
}
