# 客户 API 与订单状态机（已部署契约）

> 日期：2026-08-16
> 状态：**货架分桶 + 新鲜预定制 + 稳定订单分页**；详见 `docs/shelf-bucket-fresh-reserve.md` 与 `docs/customer-order-history-pagination-plan-2026-08-16.md`；机器可读草案见 `docs/openapi-customer-v0.yaml`。
> 证据：`server.go` 路由、`customer_*.go` / `shelf_commerce.go` 实现。  
> 相关：`docs/customer-401-recovery-api.md`、`docs/customer-portal-gap-audit.md`、`docs/openapi-customer-v0.yaml`、`docs/state-machine-test-vectors.md`、`docs/glossary.md`、`docs/authorization-scope-register.md`、`docs/platform-boundary-and-decision-register.md`、`docs/operations-deployment-boundaries.md`、`docs/postgresql-schema-and-migrations.md`、`docs/environment-and-configuration.md`、`docs/admin-operations-api.md`、`docs/README.md`。

---

## 1. 范围与非目标

### 已覆盖

- 公开页面 `GET /`（客户门户 HTML，embed `templates/customer.html`）
- 公开状态 `GET /api/public/status`
- 公开注册 / 登录 / 会话
- 组织级余额、商品、库存报价
- 预定提货订单：创建即锁款 1 小时，未钉档订单等待补货；库存到位由后台 worker 自动发货（默认 FIFO；`CODEXFLOW_ALLOCATION_POOL=1` 时按组织剩余需求比例分货），超时自动取消并释放锁款
- 完成订单可下载标准 Sub2 JSON 或 CPA auth-file ZIP，也可推送到已配置的 Sub2API / CPA Hub
- 已交付账号发生 401 后可轮询修复状态；修复成功后凭一次性票据只领取该账号的新版本 Sub2 JSON
- 账本列表
- 余额 CDK 兑换：原子入账、账本留痕、并发单次使用
- API Token 创建 / 列表 / 撤销
- 自动补池 Shadow / Live 策略、单次预算、冷却、Hub 水位与运行记录

### 明确不在本契约内

- 签字对外的 `/api/v1` 版本别名与兼容策略（工程 OpenAPI 草案已在 `docs/openapi-customer-v0.yaml`）
- 外部 Provider 在线拉货；当前真实交付来源是运营已上传并入库的 Sub2 账号
- 外部 Provider 在线自动拉货；Live 自动补池只消费平台现有库存，缺货时订单进入等待队列
- 第三方在线支付入金、退款通道

---

## 2. 传输与安全边界

| 项 | 当前规则 |
|---|---|
| 入口 | `https://example.com` → BT Nginx/TLS → `127.0.0.1:8000` |
| 客户 JSON 写请求 | `Content-Type: application/json`；body ≤ 32 KiB；`DisallowUnknownFields` |
| 浏览器写保护 | 无有效客户 API Token 时，跨站 Origin / `Sec-Fetch-Site: cross-site` → `403` |
| 客户响应缓存 | `/api/customer/*` 强制 `Cache-Control: no-store` |
| 错误体 | 最小契约 `{"error":"...","code":"not_found|…","status":404,"fields":[]}`；可选 `field` 与秒数 `retry_after`；保留 `error` 兼容旧消费者，不回显密码、Token 原文、内部 SQL |
| 客户可见标识 | 普通订单 DTO 只含组织 `organization_id`、订单 `order_id`，不返回内部 UUID/`unit_id`/`secret_ref`；成功 take 的敏感 `artifact.accounts` 会按订单 scope 返回客户实际购买的 Sub2 凭据 |
| 列表分页 | 门户订单历史使用 `page=&page_size=&snapshot=`；实时待处理使用 `page=&page_size=`；可见订单状态使用最多 50 个 `ids` 批量刷新。旧订单接口与账本继续使用 `limit=&cursor=` → `next_cursor`；401 修复列表使用 `state=&before_id=&limit=` → `next_before_id` |
| 客户 API 限流 | 约 120 次/分钟/组织（注册另有 5/15min） |

### 公开只读面（无需客户会话）

| 方法 | 路径 | 成功 | 说明 |
|---|---|---|---|
| `GET` | `/` | `200` `text/html` | 客户工作台单页；未登录显示注册/登录 |
| `GET` | `/api/public/status` | `200` | `{"status":"online","message":"…"}`；无密钥、无客户数据 |

安全响应头（全站 Handler 包装）：`X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`。客户 API 额外 `Cache-Control: no-store` 与 `Vary: Cookie, Authorization, X-Customer-Token`。

### 认证

1. **浏览器会话**
   - Cookie：`codexflow_customer_session`
   - 属性：`Secure`、`HttpOnly`、`SameSite=Strict`、`Path=/`
   - 绝对寿命：`1h`
   - 空闲寿命：`15m`
   - 库内只存 token 的 SHA-256

2. **服务端 API Token**
   - 创建时一次性返回 `cfk_...`
   - 请求头：`X-Customer-Token: cfk_...` 或 `Authorization: Bearer cfk_...`
   - 默认寿命：30 天
   - 库内只存 SHA-256；列表只回 `prefix`
   - 撤销 / 过期 → `401`

Token 与 Cookie 彼此独立；撤销其一不影响另一通道，直到各自失效。

---

## 3. 客户 API 一览

### 3.1 身份

| 方法 | 路径 | 鉴权 | 成功 | 说明 |
|---|---|---|---|---|
| `POST` | `/api/customer/register` | 无 | `201` | 账号+密码+确认；自动建组织与零余额钱包；写会话 Cookie |
| `POST` | `/api/customer/login` | 无 | `200` | `account` 或遗留 `email` + `password` |
| `POST` | `/api/customer/logout` | 会话可选 | `204` | 撤销会话并清 Cookie |
| `GET` | `/api/customer/me` | 会话/Token | `200` | 当前组织主体 |
| `GET` | `/api/customer/dashboard` | 会话/Token | `200` | 主体 + 钱包 + 商品 + 策略 + 最近订单/账本 |

**注册约束**

```text
account: 3–64，[a-z0-9._-]，入库小写
password: 合法 UTF-8，8–72 个 UTF-8 字节；仅长度，不要求大小写/数字/符号组合
password_confirmation 必须一致
每客户端 15 分钟最多 5 次注册；超限 429 + Retry-After: 900
```

公开注册会创建：

```text
organization_name = "<account> 的组织"
display_name      = "<account>"
synthetic email   = "<account>@customer.invalid"   # 仅内部兼容，不作为客户面主键
```

### 3.2 商品 / 余额 / 库存

| 方法 | 路径 | 成功 | 响应要点 |
|---|---|---|---|
| `GET` | `/api/customer/products` | `200` | 仅 `enabled` 商品：`code/name/fulfillment_kind/price_fen/billing_base_seconds` |
| `GET` | `/api/customer/balance` | `200` | `currency/balance_fen/held_fen/available_fen` |
| `POST` | `/api/customer/redeem` | `200` | `{code}`；CDK 原子兑换入账。平台码仅顶级 1:1 到账。代理码按 `halfUp(票面 × 兑入费率 / 发行快照费率)` 到账，`amount_fen` 是到账、`face_fen` 是票面、`rate_adjusted` 表示是否折算。同一码重复提交 `409`，过期 `410`，缺发行快照 `409`，折算不足 1 分 `422`（码保持 unused） |
| `GET` | `/api/customer/inventory?product=&quantity=` | `200` | FEFO 现货时效范围、预计单价/总价、完整锁款额；**不锁库存、不冻余额** |

`quantity`：API 为 1–3000 的整数，客户网页表单为 1–500；商品不存在或未启用 → `404`。

### 3.3 提货订单

| 方法 | 路径 | 成功 | 说明 |
|---|---|---|---|
| `POST` | `/api/customer/pickup/orders` | `201` | 必须带 `Idempotency-Key`（8–256 字符）；返回 `reservation_expires_at`，订单创建后由 worker 自动履约 |
| `GET` | `/api/customer/pickup/orders/{id}` | `200` | 仅本组织订单 |
| `GET` | `/api/customer/orders` | `200` | 兼容接口：cursor 分页，默认最多 50；非法 `limit/cursor` 明确返回 `400` |
| `GET` | `/api/customer/orders/history` | `200` | 全部历史的稳定页码分页；首次省略 `snapshot`，后续翻页原样回传；`downloadable=1` 只返回已交付订单 |
| `GET` | `/api/customer/orders/attention` | `200` | 实时待处理队列；覆盖订单、Hub 推送与 401 售后状态 |
| `GET` | `/api/customer/orders/statuses` | `200` | 批量刷新最多 50 个可见订单；任一跨租户/不存在 ID 整体 `404` |
| `POST` | `/api/customer/pickup/orders/{id}/take` | `200` / `202` | 兼容保留的幂等手动触发接口；网页端和普通 API 客户无需调用 |
| `POST` | `/api/customer/pickup/orders/{id}/cancel` | `200` | 释放未捕获 hold |
| `GET` | `/api/customer/pickup/orders/{id}/download?format=sub2` | `200` | 下载标准 Sub2 JSON；省略 `format` 时默认 Sub2 |
| `GET` | `/api/customer/pickup/orders/{id}/download?format=cpa` | `200` | 下载 CPA ZIP：`manifest.json` + `accounts/item-NNNN.json` |
| `POST` | `/api/customer/pickup/orders/{id}/push` | `202` | 请求体 `{"hub_id":"…"}`；入队后立即返回，后台按 100 座一波导入。轮询 `GET /orders/{id}` 的 `hub_push_summaries` |
| `GET` | `/api/customer/ledger` | `200` | `{"entries":[...]}` |

**创建请求**

```json
{
  "product": "oauth_30d",
  "quantity": 1
}
```

**订单对象**

```json
{
  "order_id": "…",
  "product": "oauth_30d",
  "quantity": 1,
  "quoted_total_fen": 1000,
  "charged_fen": 0,
  "released_fen": 0,
  "state": "waiting_inventory",
  "created_at": "…",
  "reservation_expires_at": "2026-07-31T12:30:00Z",
  "hub_push_summaries": [{
    "hub_id": "…",
    "hub_type": "sub2api",
    "state": "partial",
    "total": 10,
    "succeeded": 7,
    "pending": 3,
    "running": 0,
    "retryable": 0,
    "uncertain": 0,
    "cancelled": 0
  }],
  "aftercare_summary": {
    "detected_401": 1,
    "reauthorized": 1,
    "repushed": 1
  }
}
```

`hub_push_summaries` 按 Sub2/CPA Hub 独立聚合；`running` 与结果未知的
`uncertain` 不得合并。`aftercare_summary` 来自无凭据的幂等审计事件，
分别表示 401 识别、重授权成功和重推成功，不能互相替代。当前 workspace
kill 后的补货缺口是组织级排程，尚无可靠的原订单归属，因此订单 API 不伪造
“补号完成”计数。

**订单列表与实时刷新**

- `history` 默认 `page=1&page_size=20`，`page_size` 范围 1–100；响应包含 `total_items/total_pages/snapshot/newer_count`。
- `downloadable=1` 只返回 `delivered_quantity > 0` 的订单。新鲜预定不会占用该列表，已交付历史仍可翻页下载。
- `snapshot` 是组织内 `order_sequence` 的十进制字符串。首次读取时固定列表成员；新订单只增加 `newer_count`，不会挤动当前页。订单状态仍显示最新值。
- `attention` 默认每页 5 笔，不使用 snapshot。主状态 `waiting_inventory/ready/partial/uncertain`，Hub 状态 `pushing/verifying/retryable/partial`，或售后状态 `pending/manual` 时进入队列。
- `statuses?ids=...` 对 ID 去重并保持请求顺序；任一订单不属于当前组织时不返回部分结果，统一 `404 order_not_found`。
- 页码超过最后一页返回 `400 order_page_out_of_range` 并携带 `total_pages`；空集合只允许请求第 1 页。
- `page/page_size/snapshot/downloadable/limit/cursor` 均严格校验，非法输入不会静默回到默认值。
- 客户页只有一个订单刷新协调器：预定提货刷新当前 attention 页和已交付历史页；订单与余额用一次 statuses 请求刷新当前页。页面隐藏时暂停，失败按 3/6/12/24/30 秒退避，不再每 3 秒刷新完整 dashboard，也不逐订单发 N+1 请求。

`order_sequence` 仅是数据库内部组织序号，不进入客户 JSON，不替代 `order_id`。migration `056_customer_order_history_pagination.sql` 负责历史回填、组织唯一索引和 `BEFORE INSERT` 自动分配；建单事务回滚时钱包序号同时回滚。

**创建副作用（同一事务）**

1. 锁钱包行
2. 计算 `available = posted_balance - open_holds`
3. 不足 → `402 可用余额不足`
4. 写 `customer_wallet_holds`（`held`，1h）
5. 写订单 `waiting_inventory`
6. 写 ledger `kind=hold`，`amount_fen = -quoted_total_fen`

**自动履约 worker**

- 服务启动后立即执行，之后每 2 秒扫描一次。
- 未钉档订单进入商品短窗；开火只锁此刻可售号，按组织剩余需求切开。某商品缺货不会阻塞其他商品。开关关闭时仍按商品 FIFO 处理开放订单。
- 份额池只 reserve batch；收尾走 `RecoverParallelDeliveries`。未钉档 HTTP `take` 只收尾已挂 batch，否则 202。选档 `take` 不变。
- `reservation_expires_at` 或钱包 hold 到期后，订单自动变为 `cancelled`，写 `reservation_timeout` release ledger 并释放全部冻结金额。
- 多实例并发时，同一订单、同一库存单元和同一 take 均由现有锁与唯一约束保证幂等。

**幂等**

- 同组织 + 同 `Idempotency-Key` + 同 `product/quantity` → 返回已有订单（不双 hold）
- 同 key + **不同** `product` 或 `quantity` → `409`，错误文案：`幂等键已用于不同订单内容`
- 请求摘要落库字段：`customer_pickup_orders.request_hash_sha256`（migration `007`）

### 3.4 take 结果

```json
{
  "order": { "...": "..." },
  "status": "completed",
  "charged_fen": 417,
  "released_fen": 83,
  "storage_state": "ready",
  "download_url": "https://…r2…/…?X-Amz-Signature=…",
  "download_expires_at": "2026-07-30T…Z",
  "artifact": {
    "order_id": "…",
    "product": "oauth_30d",
    "quantity": 1,
    "requested": 1,
    "fulfillment_kind": "sub2_bundle_v1",
    "base_unit_price_fen": 500,
    "billing_base_seconds": 3600,
    "rounding_mode": "half_up_to_fen",
    "charged_fen": 417,
    "released_fen": 83,
    "generated_at": "…",
    "exported_at": "…",
    "proxies": [],
    "accounts": [
      {
        "credentials": {
          "access_token": "<purchased-secret>",
          "refresh_token": "<purchased-secret>",
          "id_token": "<purchased-secret>",
          "email": "account@example.com"
        }
      }
    ],
    "billing_items": [
      {
        "ordinal": 1,
        "base_price_fen": 500,
        "billing_base_seconds": 3600,
        "remaining_seconds": 3000,
        "effective_seconds": 3000,
        "charged_fen": 417,
        "expires_at": "…",
        "fulfillment_kind": "sub2_bundle_v1"
      }
    ]
  }
}
```

- `artifact.accounts`：真实原始 Sub2 account object；这是购买交付物，可能包含 email 和 access/refresh/id token；只允许返回给订单所属组织
- `artifact.billing_items`：与 `accounts` 按 ordinal 对应的剩余时长、阶梯实扣和到期时间；不含内部 `unit_id`/`secret_ref`
- `download_url`：R2 加密对象 1h 预签名；Sub2 对象格式/文件名为 `sub2_bundle_v1` / `sub2.json`
- `storage_state`：`inline`（无 R2）/ `pending`（outbox 排队）/ `ready` / `failed`
- `artifact` 是敏感响应；服务端保持 `Cache-Control: no-store`，前端、反向代理、APM 和日志不得记录正文

| HTTP | `status` | 含义 |
|---|---|---|
| `200` | `completed` | 全量交付并结算；重复 take 返回同一 artifact |
| `202` | `waiting_inventory` | 现货不足；**事务回滚**，不扣款、不消耗 ready 单元 |
| `402` | — | 锁款失效后余额不足，整体回滚且不交付 |
| `400` | — | 已取消等非法状态 |
| `409` | — | 订单锁款已过期，冻结金额已释放，必须重新下单 |
| `404` | — | 订单不存在或不属于本组织 |

**计费公式（每个 item）**

```text
remaining_seconds = min(max(expires_at - take_time, 0), billing_base_seconds)
item_charge_fen   = round_half_up(unit_price_fen * remaining_seconds / billing_base_seconds)
charged_fen       = sum(item_charge_fen)   # 不超过 quoted_total_fen
released_fen      = quoted_total_fen - charged_fen
```

`billing_base_seconds` 与 `unit_price_fen` 都在建单时快照。默认完整周期为 3600 秒；
500 分商品在剩余 3000 秒时按商业四舍五入扣 417 分（¥4.17），释放 83 分。

守恒：

```text
charged_fen + released_fen = quoted_total_fen
```

### 3.5 已交付账号 401 修复与单账号领取

| 方法 | 路径 | 成功 | 说明 |
|---|---|---|---|
| `POST` | `/api/customer/pickup/orders/{order_id}/aftercare/refresh` | `200` | 浏览器会话即可。只探本单无成功 Hub import 的已交付未过期号；连续两次 401 才换票。关开关返回 `retail_401_recovery_disabled`；组限流 30s 返回 `429`；换票进行中 `retail_401_repair_in_progress`；整单已过期 `retail_401_order_expired` |
| `GET` | `/api/customer/recoveries?state=&before_id=&limit=` | `200` | 轮询本组织修复记录；`limit` 为 1–100，默认 50 |
| `POST` | `/api/customer/recoveries/{id}/claim` | `200` | 必须带 `X-Recovery-Ticket` 与 `Idempotency-Key`；返回只含一个账号的标准 Sub2 JSON |

这两个接口面向服务端接入，使用 `X-Customer-Token: cfk_...` 或
`Authorization: Bearer cfk_...`。列表和领取响应均强制
`Cache-Control: no-store`；恢复列表不返回 access token、refresh token、
`secret_ref` 或内部供给 UUID。

状态与票据规则：

- `repairing`：已确认 401，系统/操作员仍在更新凭据；不返回票据。
- `claimable`：新凭据已经形成，返回 `claim_url`、`claim_ticket` 和
  `claim_expires_at`；票据最长有效 1 小时，且不超过 `recovery_expires_at`。
- 每次 GET 会签发新票据，同一恢复记录最多保留 3 张未消费票据；客户端应立即领取，
  不应长期缓存旧票据。
- `claimed`：领取已完成；成功票据和其余未消费票据立即失效。
- `manual_review` / `expired`：不能领取；修复完成或状态变化后重新查询。
- 票据不放进 URL，客户把 `claim_ticket` 放入 `X-Recovery-Ticket`；
  过期、重放、版本落后或状态不再可领取均返回 `409`，随后重新 GET。
- 同一领取请求的网络重试必须复用原票据和同一个 `Idempotency-Key`；首次成功后
  10 分钟内且不超过权益到期时间，会返回字节完全相同的加密快照；冲突复用返回 `409`。

领取成功正文保持标准 Sub2 三字段结构，并且 `accounts` 长度固定为 1：

```json
{
  "accounts": [
    {
      "type": "oauth",
      "credentials": {
        "access_token": "<repaired-secret>",
        "refresh_token": "<repaired-secret>",
        "id_token": "<repaired-secret>",
        "email": "account@example.com"
      }
    }
  ],
  "exported_at": "2026-08-14T12:00:00Z",
  "proxies": []
}
```

凭据版本不写入 Sub2 正文，防止破坏现有导入器；从响应头读取：

```text
X-Recovery-ID: <recovery uuid>
X-Credential-Version: 2
X-Content-SHA256: <response body sha256>
Content-Disposition: attachment; filename="sub2-recovery-<id>-v2.json"
```

401 修复领取和 Hub 推送是两条独立链路：Hub 尚未重推、重推超时或最终
失败时，只要新凭据已安全形成，客户仍可领取该单账号 JSON 手动导入。
领取不会创建新订单、重复扣款、回收账号到公共库存或延长原有效期。

完整请求、响应与错误码见 `docs/customer-401-recovery-api.md`。

### 3.6 API 凭据与策略

| 方法 | 路径 | 成功 |
|---|---|---|
| `GET` | `/api/customer/api-credentials` | `200` `{"credentials":[...]}` |
| `POST` | `/api/customer/api-credentials` | `201`（含一次性 `token`） |
| `DELETE` | `/api/customer/api-credentials/{id}` | `204` |
| `GET` | `/api/customer/hubs` | `200`，返回连接池及服务器出站开关 |
| `PUT` | `/api/customer/hubs` | `200`，按 `hub_type + label` 新增或更新连接 |
| `DELETE` | `/api/customer/hubs/{id}` | `204`；存在业务记录、运行或重推引用时返回 `409 hub_in_use` |
| `PATCH` | `/api/customer/hubs/{id}/selection` | `200`，请求体 `{"selected":true|false}` |
| `GET` | `/api/customer/settings` | `200` |
| `PUT` | `/api/customer/settings` | `200` |

策略字段范围：

```text
trigger_mode: schedule | watermark | both  # 同步 replenish_on_schedule / replenish_on_eta
low_watermark: 0–999                 # 仅水位补齐模式必用
target_watermark: 1–3000             # 水位模式必须 > low_watermark
replenish_limit / schedule_quantity: 1–3000
forecast_lead_minutes: 1–1440
schedule_interval_minutes: 5–10080   # 定时模式：默认 50 分钟补一轮
poll_interval_seconds: 5–3600
```

启用时必须：

- 选择已启用 `product_code`
- 选择至少一种触发方式：定时触发、水位补齐，或两者同时启用
- Hub 连接池至少勾选一个推送目标；勾选状态由连接的 `live_push_enabled` 保存
- 兼容旧客户端：仍可直接传 `replenish_on_eta` / `replenish_on_schedule`；两者都开时回读为 `trigger_mode=both`

`execution_mode` 支持 `shadow` 与 `live`：

- `shadow`：只评估并记录条件，不建单、不锁款、不访问 Hub。
- `live`：必须至少选择一个允许实时推送的 Hub，配置 `cooldown_minutes`、`max_budget_fen`，并开启 `live_push`。旧请求中的 `hub_id` 继续接受，但目标由连接池选择状态决定。
- 定时模式按 `schedule_interval_minutes` + `schedule_quantity` 补货，不强制水位差；水位模式按 `low_watermark` / `target_watermark` 补齐。
- Hub 水位优先按 Sub2 `schedulable=true` 且有效期晚于 `forecast_lead_minutes` 的账号统计；多个目标按最低可用量决定是否补池，字段缺失时退化为显式 `total` 并标记 approximate。
- 触发后以组织级唯一 active run 防重，使用固定订单幂等键创建锁款订单；库存到位后自动履约并依次推送到全部已选 Hub，已成功的 `(订单, Hub)` 不会重复导入。
- `uncertain` 为 item 级真模糊终态（不自动重试该 item），run 会写 `completed_at` 并可进入 `manual_review`；组织级 active run 仅看 `completed_at IS NULL`，已完成的 uncertain 不再永久挡下一轮。`running` 是推送进行中，不是终态 uncertain。`retryable` 只重试失败 item；成功或终态后从完成时间开始计算冷却。`manual_review` 期间 claim due 不会开新买单（冷却约 15 分钟），超时且无 active run 时自愈回 `monitoring`。
- 全局 `CODEXFLOW_HUB_LIVE_PUSH=1`、连接池选择状态和策略开关三者必须同时开启，外部写入才会执行。

运行记录：`GET /api/customer/auto-replenish/runs?limit=20`。

---

## 4. 订单状态机

```text
                  create(+hold)
                        │
                        ▼
               waiting_inventory
                  │           │
     take(库存不足)│           │ take(全量分配)
        202 保持    │           ▼
                    │         ready
                    │           │
                    │           │ take(结算)
                    │           ▼
                    │       completed  ←── 重复 take（同 artifact）
                    │
                    └── cancel ──► cancelled
```

| 状态 | 可 take | 可 cancel | 资金 |
|---|---|---|---|
| `waiting_inventory` | 是（可能 202） | 是 | hold 占用 available |
| `ready` | 是 | 是 | hold 仍占用；尚未 capture |
| `completed` | 幂等返回 | 否（返回当前状态） | capture + release 已完成 |
| `cancelled` | 否 | 幂等返回 | 未捕获 hold 已 release |

### 全量分配不变量（2026-07-30 修复）

请求 `quantity=N` 时：

- 必须一次拿到 N 个 `ready` 单元，否则 **整个 take 事务回滚**
- 禁止“交付 1 个、订单标 completed、仍按 N 报价结算”
- 生产已验证：`quantity=2` 且仅 1 个 ready → `202 waiting_inventory`，ready 仍为 1，余额/冻结不变
- 每次选择库存使用 `FOR UPDATE SKIP LOCKED`，状态按 `ready -> reserved -> delivered` 推进；同 unit/同 delivery item 的 active allocation 均由唯一索引约束
- 在扣款前按 `secret_ref` 批量读取 Redis AES-GCM 密文，并校验 identity workspace、secret_ref workspace 和 Token `chatgpt_account_id` 三者一致；任一错误整体回滚

### 取消

- 仅 `waiting_inventory` / `ready`
- 释放 `original - captured - released`
- ledger：`kind=release`，`note=cancel_release`
- 若存在 reserved 单元，回写 `ready`

---

## 5. 账本 kind

| kind | 符号 | 何时 |
|---|---|---|
| `adjustment` | `+` | 运营加款 |
| `redeem` | `+` | 客户兑换余额 CDK；金额是兑入到账（可能已按费率折算）；`note` 记录批次号，折算时带 `face=` / `credit=` |
| `hold` | `-` | 建单冻结 |
| `capture` | `-` | take 实扣 |
| `release` | `+` | take 未用释放，或 cancel 释放（看 `note`） |

`note` 示例：

```text
admin_topup / e2e_topup
CDK cdkb_xxx
CDK cdkb_xxx face=1000 credit=857
take_capture
take_release_unused
cancel_release
```

---

## 6. 运营商业 API（Basic Auth，`/admin/api/*`）

| 方法 | 路径 | 成功 | 作用 |
|---|---|---|---|
| `GET` | `/admin/api/products` | `200` | 全部商品；含真实 `enabled` 布尔字段 |
| `POST` | `/admin/api/products` | `200` | upsert；返回含 `enabled`；`fulfillment_kind` ∈ `sub2_bundle_v1` / `cpa_zip_v1` |
| `POST` | `/admin/api/wallets/topup` | `202` | **兼容别名** → 创建双人审批单（不立即入账） |
| `POST` | `/admin/api/wallets/topup/request` | `202` | 加款申请（operator/finance/admin） |
| `POST` | `/admin/api/wallets/topup/direct` | `200` | **仅 admin** 直充 + 审计（应急） |
| `GET` | `/admin/api/finance/approvals` | `200` | 审批列表 |
| `POST` | `/admin/api/finance/approvals/{id}/decide` | `200` | finance/admin 异账号 approve/reject；自批 `409` |
| `POST` | `/admin/api/operators` | `200` | admin 创建/更新运营账号（role+password） |
| `GET` | `/admin/api/audit` | `200` | 运营审计事件 |
| `POST` | `/admin/api/outbox/process` | `200` | 手动推进 commerce outbox |
| `POST` | `/admin/api/inventory/seed` | `410` | 已停用；历史 `owned.invalid` 占位库存由 migration 013 隔离 |
| `POST` | `/admin/api/supply/uploads` | `202` | NDJSON 异步上传真实 team-sub2；按 `(workspace_id,email)` 去重并进入 PG 可售库存 |
| `GET` | `/admin/api/supply/uploads` | `200` | 供货批次列表 |
| `GET` | `/admin/api/supply/uploads/{id}` | `200` | 批次逐账号结果 |
| `GET` | `/admin/api/supply/operators/stats` | `200` | 分操作员供货统计 |
| `POST` | `/admin/api/customers` | `201` | 人工开通客户 |

`inventory/seed` 已停用，不能再创建占位库存；正式 Sub2 入库使用 `supply/uploads`。上传格式、Redis/PG 边界与去重规则见 `docs/supply-upload-and-delivery.md`。

内部 join/账号池/代理/父号/作业等 **完整** `/admin/api/*` 清单见 `docs/admin-operations-api.md`。

---

## 7. 已验证证据（摘要）

1. 生产 take + 重复 take：同 artifact；`charged + released = quoted`
2. 生产 cancel：`held_fen` 归零，账面不变
3. 生产部分库存：`202 waiting_inventory`，ready 不减，余额不变
4. Sub2 artifact 不含内部 `unit_id`/`secret_ref`；`accounts` 为所购真实 account object，`billing_items` 包含基准价、基准秒数、剩余秒数、实扣和到期时间
5. 500 分、剩余 3000 秒、基准 3600 秒的 PostgreSQL 精确回归为 `charged=417/released=83`
6. 锁款超时自动取消释放；钱包条件扣款 0 行会整体回滚，不会免费完成交付
7. 浏览器 390px 注册后工作区、订单表、账本表可见
8. 本地普通测试与临时 PostgreSQL 全量集成测试通过
9. 两个并发 take 通过 `FOR UPDATE SKIP LOCKED` 与 active allocation 唯一索引隔离；同一账号只能完成一次交付
10. completed 重复 take 读取同一 `customer_pickup_takes.artifact_json`；凭据缺失/错配时事务回滚，不扣款、不消耗库存

---

## 8. 文档维护

- 任何路由、状态、计费、鉴权变更必须同步本文件与 gap audit。
- 未上线能力不得从本文件删除“非目标”段落后伪装为已交付。
- 外部参考站（如 sogouedu）只作产品参考，不覆盖本契约。
