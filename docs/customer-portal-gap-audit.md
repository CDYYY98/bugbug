# 客户门户：实现状态与诚实缺口审计

> 更新：2026-07-31  
> 状态：**受保护的自有库存手动履约闭环已实现并在生产验证；它不是已获商业批准的外部 Provider 交付系统。**


相关文档：

- `docs/README.md`：文档索引
- `docs/glossary.md` / `docs/data-classification.md` / `docs/threat-model.md`：Phase 0 工程产物
- `docs/authorization-scope-register.md`：授权范围清单（允许/禁止/待书面授权）
- `docs/state-machine-test-vectors.md`：订单/钱包状态机测试向量
- `docs/customer-api-and-state-machine.md`：已部署客户/运营商业 API 与订单状态机
- `docs/openapi-customer-v0.yaml`：已部署客户 OpenAPI 草案
- `docs/operations-deployment-boundaries.md`：production node / 宝塔部署与路由边界
- `docs/environment-and-configuration.md`：环境变量
- `docs/postgresql-schema-and-migrations.md`：表结构
- `docs/platform-boundary-and-decision-register.md`：授权与未决业务门
- `docs/capacity-platform-development-plan.md`：目标架构与阶段验收门

## 1. 当前实现

| 模块 | 当前实现 | 生产验证 | 边界 |
|---|---|---|---|
| 注册、登录、会话 | 账号+密码开放注册；组织隔离；bcrypt；cookie token 仅存 SHA-256；绝对 1h、空闲 15m | 注册、登录、登出、重复账号拒绝 | 暂无 MFA、组织成员管理或正式 KYC。 |
| 客户概览 | PostgreSQL 余额、冻结、可用余额、商品、最近订单、最近账本、补池策略 | E2E 读取余额、订单、账本成功 | 只显示当前组织数据。 |
| 商品与库存 | SKU 可配置基准价格与 `billing_base_seconds`；报价按与真实分配一致的 FEFO 库存返回剩余时效范围、预计单价/总额和完整锁款额；可注入 `owned` ready 单元用于受控测试 | migration、商品 API、报价精确集成测试和生产字段回读通过 | `owned` 仅为自有测试库存；不调用 Provider/Hub。 |
| 钱包与账本 | 运营加款写 `adjustment` ledger；订单创建写 `hold`；take 写 `capture` 和 `release`；取消/锁款超时写 `release`；加款支持双人审批与审计 | 加款、扣款、释放的金额守恒已验收；扣款 `RowsAffected=0` 会整体回滚 | 尚未实现退款或在线支付通道。 |
| 手动提货 | `quote → waiting_inventory + hold → take → completed`；全量分配；按提货瞬间剩余秒数逐账号 half-up 到分结算；订单快照基准价与周期；锁款超时自动取消释放；重复 take 返回规范化同一 artifact | 500 分、剩余 3000 秒精确验收为 `charged=417/released=83`；PostgreSQL 全量集成回归通过 | 当前真实 Team 产物尚未接入正式 `supply_units` 事实链。 |
| API 凭据 | `cfk_` token 只在创建时回显；库内仅 SHA-256；到期/撤销拒绝；token 与浏览器会话独立 | 创建、使用、撤销后拒绝已验收 | 尚无 scope、IP allowlist、公开 SDK 或正式版本化契约。 |
| 自动补池 | 策略已持久化，可保存/回读；状态为 shadow | 注册账号后策略读取/保存已验收 | **不会建单、不会访问 Hub、不会自动交付。** |
| 运营台 | `/admin/customers/` 可管理商品计费周期、加款、测试库存和客户开通；支持多操作员 RBAC、Admin API Key、双人财务审批和审计；`/admin/operations/` 保留内部作业面 | 管理员认证、商品 migration 与页面已生产验证 | 仍缺客户列表/禁用/详情、兑换码和统一 Workspace 运营模型。 |

## 2. 已提供的客户 API

```text
POST   /api/customer/register
POST   /api/customer/login
POST   /api/customer/logout
GET    /api/customer/me
GET    /api/customer/dashboard
GET    /api/customer/products
GET    /api/customer/balance
GET    /api/customer/inventory?product={code}&quantity={n}
POST   /api/customer/pickup/orders
GET    /api/customer/pickup/orders/{id}
POST   /api/customer/pickup/orders/{id}/take
POST   /api/customer/pickup/orders/{id}/cancel
GET    /api/customer/orders
GET    /api/customer/ledger
GET    /api/customer/settings
PUT    /api/customer/settings
GET    /api/customer/api-credentials
POST   /api/customer/api-credentials
DELETE /api/customer/api-credentials/{id}
```

运营端点都在 Basic-Auth 保护的 `/admin/api/` 下：

```text
GET/POST /admin/api/products
POST     /admin/api/wallets/topup
POST     /admin/api/inventory/seed
POST     /admin/api/customers
```

## 3. 已验证状态机与守恒规则

生产环境在 2026-07-30 使用临时隔离账户完成以下流程。所有调用都通过 TLS 客户入口或受保护的运营入口；验收未打印 token、密码或 artifact 内容。

```text
product upsert → owned inventory seed → register → topup
→ inventory → create order / hold → take → completed
→ repeat take (same artifact) → balance + orders + ledger

register → topup → create order / hold → cancel → hold released
```

验收结果：

- 每个 HTTP 步骤返回 2xx；
- `take` 及重试均为 `200`，第二次返回同一 artifact；
- 逐单满足 `charged_fen + released_fen = quoted_total_fen`；精确回归 `500 × 3000 / 3600` 按 half-up 为 `417` 分，释放 `83` 分；部分库存 `quantity=2` 仅 1 ready 时 `202 waiting_inventory` 且 ready/余额不变；
- 结算后 `held_fen = 0`，余额仅减少 `charged_fen`；
- 取消后 `held_fen = 0`，账面余额不变，账本含 `hold` 与 `release`（`note=cancel_release`）；
- 本地 `go test ./...` 通过；新增 PostgreSQL 集成回归测试覆盖结算、重复 take 与取消释放，需配置 `CODEXFLOW_TEST_DATABASE_URL` 才执行。
- 浏览器在 `390px` 视口完成真实公开注册后，工作区、目录、提货动作、订单表和账本表均渲染，`scrollWidth = viewport = 390`；期间发现并修复了过期 `#wallet-policy` DOM 写入导致工作区隐藏的问题。

## 4. 未完成项：不得误称为已交付

1. **外部履约仍关闭**：没有已授权 Hub/Provider adapter、sandbox 契约、回执、撤销或对账；不得把 `owned` 测试库存当成外部容量供应。
2. **正式对外 API 合同未完成**：已有工程草案 `docs/openapi-customer-v0.yaml`；仍无签字 `/api/v1` 别名与兼容性政策。
3. **自动补池无副作用执行**：影子评估器已部署（会写 `last_trigger_reason`/`last_evaluated_at`），**不会**建单/扣款/打 Hub。
4. **参考站业务闭环仍有差距**：手动直推 Hub、真实自动补池、Hub 实时采样/ETA、兑换码、客户列表与禁用、统一 Workspace/runner/monitor、SMS/邮箱池尚未完成。
5. **生产商品目录需治理**：当前仍存在历史测试 SKU；未确认业务影响前不自动禁用，需运营确认保留名单后清理。

已关闭（本轮及上轮）：
- 订单幂等 payload 冲突 `409`
- 订单 R2 artifact + 1h 预签名
- 加款双人审批 + 运营审计
- commerce outbox crash recovery
- **admin 商品 `enabled` 真字段**（不再 name 后缀）
- **orders/ledger 游标分页**（`limit` + `next_cursor`）
- **统一错误码** `{"error","code"}`
- **客户 API 限流** 120/min/org
- **影子补池评估** `/api/customer/settings/evaluate` + admin evaluate + 60s worker

因此，当前可安全称为：**受保护、组织隔离、以 PostgreSQL 为账务事实来源的自有库存手动履约 MVP**。它尚未达到 `docs/capacity-platform-development-plan.md` 的 Phase 2–7 全部验收门，也不能替代业务、财务、法务与 Provider 授权决策。
