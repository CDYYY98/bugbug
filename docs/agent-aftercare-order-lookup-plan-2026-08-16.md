# 代理售后查单实施方案

> 状态：已实现
> 日期：2026-08-16
> 基线：`main` 当前 HEAD
> 范围：客户台「代理」tab 的售后查单；**不改**客户自己的订单列表 / 详情 / 下载 / 推送 / 售后刷新接口

配套决策：`docs/knowledge/agent-system/01-decisions-locked.md` **决策 10**。

## 1. 结论

客户自己的「订单与余额」继续只显示本组织订单。售后查单是**另一条代理台能力**。

制度对齐国王站长订单列表（`apisub.php?act=orderlist` + `index/list.php` 按订单 ID 查详情），再叠我们的授权：

1. **前台站长 uid=1001**（`is_site_admin`）可以按订单号查全站提货单，也可以分页浏览全站最近订单（国王 `uid=1` 不加 `AND uid=?`）。
2. **直属顶级代理默认不能查。** 站长可在代理台按精确 UID 授予 `allow_order_lookup`（任意非站长组织，含二级）。
3. 未获授权的普通二级及以下**没有**这条接口；他们继续用本组织客户订单页。
4. 查到详情后，有权角色可下载已交付 JSON、可退未交付锁款。不能替别人推送或检查 401。
5. 不移植国王无登录 `api.php?act=chadan`，不删单、不改对接状态。已交付账号不收回。

## 2. 国王对照（学制度，不抄 PHP）

| 国王 | 本方案 |
|---|---|
| 仅 `uid=1` 列表不加归属过滤 | 1001 默认全站；他人须 `allow_order_lookup` |
| 非站长 `AND uid = 自己` | 无权角色 403；不把客户订单 API 改成全站 |
| 前端 `v-if="row.uid==1"` 才显示订单 ID / UID 搜索 | 代理 tab「售后查单」仅对有权角色显示 |
| `cx.oid` 精确查订单 | `order_id`（`cus_…`，全站 `public_id` UNIQUE） |
| `cx.uid` 按下单人过滤 | `uid`（下单组织 `customer_organizations.uid`） |
| 空条件 + 分页 = 站长看全表 | API 仍支持空条件分页；**UI 按单号一查一单**，不展示 20 分页表 |
| 列表行点开详情（含账号密码） | 卡片展示下单邮箱与交付账号邮箱；JSON 走独立下载，GET 不含 token |
| 站长可退款、删除、改 dockstatus | 有权角色可退**未交付锁款**；不删单、不改对接状态 |
| `chadan` / `chadan2` 无登录按 oid 查 | **不做** |
| 补刷/刷新多数接口只按 oid、不校验归属 | **不学这个漏洞**；download/refund 仍要查单权 |

国王证据：

- 列表过滤：`apisub.php` `orderlist`，`$userrow['uid'] != '1'` 才加 `AND uid = ?`
- 订单 ID 输入框：`index/list.php` `v-if="row.uid==1"`
- 对接查单：`api.php` `chadan` / `chadan2` 无 uid/key

## 3. 当前代码证据

| 结论 | 证据 |
|---|---|
| 客户单笔详情强制本组织 | `PickupOrder`：`WHERE pickup.public_id=$1 AND pickup.organization_id=$2` |
| 客户列表/历史/批量状态同属本组织 | `customer_order_pagination.go` 全部 `organization_id=$1` |
| 代理 API 无订单查询 | `customer_agent_routes.go` 只有 children / topup / deduct / rate / cdk / directory / reparent |
| 代理 tab 无查单区 | `templates/customer.html` `#agent`；站长工具箱仅 directory / 跨户权 / 改上级 |
| 订单 `public_id` 全站唯一 | `migrations/004_customer_pickup_orders.sql` |
| 状态/售后可 hydrate 且不含下载物 | `CustomerPickupOrder` + `hydratePickupOrderStatus`；下载走独立 `/download` |
| 顶级可挂在树根下 | 决策 7、`is_top_agent` + `parent_organization_id` |

客户订单接口保持现状。越权查单不得复用 `GET /api/customer/pickup/orders/{id}` 去掉组织条件，避免普通登录客户改 URL 读到别人的单。

## 4. 锁定规则

### 4.1 谁能查全站

```
can_lookup_all_orders =
  is_site_admin
  OR allow_order_lookup
```

- 站长组织：`is_site_admin=true` 且 `parent_organization_id IS NULL`（生产即 uid=1001）。
- `is_top_agent` **不**自动获得查单权，即使挂在 1001 直属。
- 站长通过 `POST /api/customer/agent/permissions` 按 UID 授予或撤销 `allow_order_lookup`。不能改站长自己。
- `allow_cross_topup` **不能**获得查单权。跨户充值和售后查单是两套授权。

`GET /api/customer/agent/children` 增加布尔字段 `can_lookup_all_orders`，前端只认这个字段，不在浏览器里用 `parent_uid===1001` 猜。

### 4.2 查什么

入口：`GET /api/customer/agent/orders`

查询参数：

| 参数 | 规则 |
|---|---|
| `order_id` | 可选。非空则必须是本站提货单 `public_id`（`cus_` 前缀）。精确匹配。 |
| `uid` | 可选。非空则必须 `>= 1001`。过滤下单组织。 |
| `page` | 默认 1，最小 1 |
| `page_size` | 默认 20，整数 1–100；非法 400。UI 提供 10/20/50/100 |

组合：

- 只有 `order_id`：全站精确命中 0 或 1 行。
- 只有 `uid`：该组织订单，按 `created_at DESC, public_id DESC` 分页。
- 两者都有：先精确 `order_id`，再校验所属 uid；不符视为不存在。
- 两者都空：全站最近订单分页（国王站长空搜）。
- 无权：任何组合都 403，不泄露是否存在。

未登录 401；`CODEXFLOW_AGENT_V1=0` 时 503（与其它代理 API 一致）。

`order_id` 非空但格式非法（须 `cus_` + 16 位，总长 20）：有权角色 **400**。格式合法但不存在、或与 `uid` 不符：有权角色 **404**，文案固定「订单不存在」。无权仍统一 403。

### 4.3 返回什么（只读售后视图）

列表项与详情同一形状，禁止附带下载物。

必有：

- `order_id`, `product`, `product_name`, `quantity`, `source`
- `state`, `hub_push_state`
- `quoted_total_fen`, `charged_fen`, `released_fen`
- `created_at`, `completed_at`, `reservation_expires_at`
- `delivered_quantity`, `outstanding_quantity`
- `hub_push_summaries`, `aftercare_summary`, `aftercare_targets`（沿用现有 hydrate 的状态与计数；`hub_id` 为 Hub `public_id`；**去掉 `job_error`**）
- 下单方：`owner_uid`, `owner_account`（下单邮箱，占位 `@customer.invalid` 时回退登录名）, `owner_organization_name`
- 交付账号邮箱：`account_emails`（仅命中 1 单时从 artifact 抽取邮箱，不含 token）
- `has_json_file`, `can_refund`
- 计价快照：`rate_snapshot`, `catalog_unit_price_fen`, `unit_price_fen`（列存在则返回）

禁止出现在 **GET 列表/详情 JSON**：

- 下载 URL、账号 JSON 原文、refresh token、Hub Admin Key
- 内部 UUID（订单/组织/用户 id）
- Hub `job_error` / last_error

独立写路径（同一 `can_lookup_all_orders`）：

- `GET /api/customer/agent/orders/{id}/download?format=sub2` → 已交付订单里存档的 Sub2 JSON（不依赖 Redis 刷密钥）
- `POST /api/customer/agent/orders/{id}/refund` → 等同客户取消，只释放未交付锁款

列表响应：

```json
{
  "can_lookup_all_orders": true,
  "orders": [],
  "page": 1,
  "page_size": 20,
  "total": 0,
  "last_page": 1
}
```

### 4.4 明确不做

- 不改客户自己的 `GET /api/customer/orders*`、`GET /api/customer/pickup/orders/{id}`。
- 不代推、不检查 401、不删单、不改对接状态。
- 不开放无登录查单。
- 已交付账号不因退款收回；完成态订单 409。
- 不让普通代理用此接口当自己的订单列表；他们走客户订单页。
- 不按账号密码/课程名模糊搜。
- 查单 hydrate 不打 Hub。JSON 下载走已有短事务读库路径，不握连接打 Hub。走 OLTP 池。

## 5. 实现步骤

1. **授权函数**（L0 单测）：`agentCanLookupAllPickupOrders(is_site_admin, allow_order_lookup)`，覆盖站长、未授权顶级、授权 UID、二级、仅跨户权。
2. **Repository**：新文件 `customer_agent_order_lookup.go`。按 `order_id` / `uid` 查 `customer_pickup_orders`，JOIN 商品与下单组织；**不加** `organization_id = 当前登录`。命中后调用现有 `hydratePickupOrderStatus`。组装售后 DTO，不把 `CustomerPickupOrder` 原样 JSON 出去（避免以后结构加下载字段被顺手暴露）。
3. **HTTP**：`customer_agent_http.go` + `registerAgentRoutes` 注册 `GET /api/customer/agent/orders`。无权 403 `agent_order_lookup_forbidden`。分页非法 400，口径对齐 children。
4. **children 响应**：增加 `can_lookup_all_orders`。现有 `parent_agent_name` 可见性测试继续绿。
5. **UI**：`templates/customer.html` 代理 tab「售后查单」卡片。输入完整订单号后一查一单。无 20 分页表。有 JSON 下载与退款按钮。文案禁止出现 wk / 国王。
6. **索引**：先用 `public_id` UNIQUE 与 `organization_id`。全站空搜若 `EXPLAIN` 不能走合理排序，再加 `created_at DESC, public_id DESC` 迁移；没有证据不先加。
7. **文档收尾**：实现后更新 `16-http-route-verification.md` 路由表；本 plan 状态改为已实现。

建议文件：

- `customer_agent_order_lookup.go`
- `customer_agent_order_lookup_test.go`
- `customer_agent_order_lookup_integration_test.go`
- `customer_agent_http.go` / `customer_agent_routes.go` / `customer_agent.go`（flags + 错误）
- `templates/customer.html`
- `customer_agent_ui_test.go` / `customer_agent_routes_test.go`

## 6. 验收矩阵

| ID | 场景 | 期望 |
|---|---|---|
| R-AGENT-ORDER-01 | 1001 用别人的 `order_id` 查 | 200，含 `owner_uid` |
| R-AGENT-ORDER-02 | 1001 直属 `is_top_agent` 未授权 | 403 |
| R-AGENT-ORDER-02b | 站长授予该 UID `allow_order_lookup`（含二级） | 200 |
| R-AGENT-ORDER-03 | 二级未授权 | 403，无行 |
| R-AGENT-ORDER-04 | `is_top_agent` 但上级不是站长、且未授权 | 403 |
| R-AGENT-ORDER-05 | 仅 `allow_cross_topup` | 403 |
| R-AGENT-ORDER-06 | 客户 `PickupOrder` 仍带本组织条件 | 别人的单 404 |
| R-AGENT-ORDER-07 | 不存在的 `order_id`；非法格式 | 有权 404「订单不存在」；非法 400 |
| R-AGENT-ORDER-08 | 响应 JSON 无 download / artifact / token / 内部 UUID | 断言字段集 |
| R-AGENT-ORDER-09 | `uid` 过滤只返回该组织 | 其它组织不出现 |
| R-AGENT-ORDER-10 | `order_id` + 错误 `uid` | 404 |
| R-AGENT-ORDER-11 | 空条件分页 | 有权 200；`page_size=101` 400 |
| R-AGENT-ORDER-12 | 未登录 | 401；路由存在（禁止再现代理 404 事故） |
| R-AGENT-ORDER-13 | 前端无权账号不渲染查单面板 | UI 测试 |
| R-AGENT-ORDER-14 | 本接口不能 take/push；POST `/orders` 本身 404 | refund/download 是独立 `{id}` 路由 |

L0：授权与 DTO。L1：PG 串行。不必 L2 并发（只读查询）。

## 7. 威胁

| 威胁 | 缓解 |
|---|---|
| 普通客户改 URL 读全站 | 新路由 + 授权；旧详情仍组织隔离 |
| 顶级代理拿到 token | GET DTO 禁止 token；JSON 仅独立 download |
| 用 404/403 枚举订单号 | 无权统一 403；有权才 404 |
| 空搜打穿全表 | `page_size` 上限 100；禁止 5000/页 |
| 查单时握连接打 Hub | 禁止；只读 PG hydrate |
| 把跨户权当成查单权 | 授权函数不看 `allow_cross_topup` |
| 把顶级身份当成查单权 | 授权函数不看 `is_top_agent`；须显式 `allow_order_lookup` |

## 8. 实施顺序

1. 授权 L0 + children 字段
2. Repository + HTTP + 路由注册
3. 集成测试 R-AGENT-ORDER-01..12
4. 代理 tab UI + UI 测试
5. 更新 `16-http-route-verification.md` 与本页状态

未改本文件与决策 10 之前，不得扩大到：无登录查单、默认给全体 `is_top_agent`、或代理代执行推送/检查 401。站长可按 UID 授权任意非站长组织。
