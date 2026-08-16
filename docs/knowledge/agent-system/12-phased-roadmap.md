# 12 — 分期路线图

与实现顺序一致。知识库（Phase 0）已落盘于本目录。

## Phase 0 — 知识库

- 本目录全部文件；无行为变更。

## Phase 1 — 骨架

**迁移** `024_agent_system.sql`：org 列、tiers、平台邀请码、邀请审计、ledger kinds 扩展占位、订单快照列、redeem batch issuer。

**代码**：邀请码必填注册；admin 档位/种子码；UI 邀请码字段；`is_top_agent`。

**文件**：`customer_email_otp.go`、`customer_registration.go`、`customer_agent_*.go`、`server.go`、`templates/customer.html`、admin 模板。

## Phase 2 — 钱

费率差充值、手动开户、双分录、幂等键；可选改费率。

**API**：`POST /api/customer/agent/children`、`/topup`、可选 `/rate`。

## Phase 3 — 计价

报价/hold/capture 乘费率；快照；货架矩阵回归。

## Phase 4 — CDK

平台码仅顶级；代理 mint；兑码鉴权。

## Phase 5 — UI / 运营

代理 tab；admin 种子/等级；端到端剧本；旗标与回滚说明。

## Phase 6 — 售后查单

决策 **10**：`GET /api/customer/agent/orders`。仅站长默认可按单号查全站提货单；站长可按 UID 授 `allow_order_lookup`。可下载 JSON、可退未交付锁款。客户订单 API 仍组织隔离。`allow_cross_topup` 与 `is_top_agent` 均不授查单权。

**代码**：`migrations/060_agent_order_lookup.sql`、`customer_agent_order_lookup.go`、`customer_agent_uid.go`（`allow_order_lookup`）、`customer_agent_http.go`、`customer_agent_ops.go`（`can_lookup_all_orders`）、`templates/customer.html` 代理 tab 查单面板与站长按 UID 授权。

**验收**：R-AGENT-ORDER-01..14；非法 `order_id` → 400；未登录 `/orders` 为 401 不是 404。

## 纪律

- 测试名含矩阵 ID
- 禁止跳过 ledger
- Phase2/4 合并前资金相关安全审阅
