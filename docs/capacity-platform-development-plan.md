# 容量交付与资源编排平台：完整开发计划

> 状态：架构与交付基线，非“已实现”声明。  
> 日期：2026-07-30。  
> 依据：现有 `codexflow` 源码、`cpa-protocol` 离线调研、`sogouedu.cc` 的公开客户端与授权客户侧只读证据。  
> 范围：仅管理已获授权、且符合相应上游服务条款的组织、Workspace、成员与交付资源；不包含自动注册、接码、伪造设备、规避平台限制或未授权账号操作。

配套文档（实现/部署事实，不替代本计划的阶段门）：

- `docs/README.md`（索引）
- `docs/customer-api-and-state-machine.md`
- `docs/admin-operations-api.md`
- `docs/operations-deployment-boundaries.md`
- `docs/environment-and-configuration.md`
- `docs/postgresql-schema-and-migrations.md`
- `docs/customer-portal-gap-audit.md`
- `docs/platform-boundary-and-decision-register.md`
- `docs/supply-adapter-and-artifact-knowledge-base.md`
- `docs/sogouedu-portal-ui-system-research.md`（外部只读参考）
- `docs/cpa-protocol-pool-automation-research.md`（离线风险调研）
- `docs/barrier-1000-concurrency.md`（内部 join 齐射，非客户账本）

---

## 1. 要建设的系统

这是一个面向中转大户的 **B2B 容量交付平台**，而不是一个账号列表后台。一个后端内核服务三张隔离的工作台：

```mermaid
flowchart LR
  C[客户门户\n报价·余额·订单·API·自动补池] --> F[商业履约内核\n报价·冻结·交付·结算]
  O[运营总控台\n客户·商品·库存·Hub·账务·审计] --> F
  W[资源编排台 / 搓号台\nWorkspace·母号轮换·子号绑定] --> J[持久化作业系统\n锁·限流·重试·补偿]
  F --> J
  J --> H[Hub Adapter\n客户侧交付端]
  J --> P[授权 Provider Adapter\n组织 / Workspace 资源]
  F --> PG[(PostgreSQL\n业务事实与账本)]
  J --> RD[(Redis\n队列·锁·缓存·限流)]
  J --> S[加密凭据与交付物存储]
```

| 工作台 | 使用者 | 能做什么 | 明确不能做什么 |
|---|---|---|---|
| 客户门户 | 中转客户及其操作员 | 看库存/ETA、充值后下单、取货、配 Hub、管理自己的 API 凭据与自动补池策略 | 不见源资源、母号、子号、上游凭据、其他客户数据、内部作业日志。 |
| 运营总控台 | 运营、财务、支持、审计 | 管客户/商品/价格/信用、人工复核订单、Hub 与库存、异常处理、审计 | 不直接暴露资源原始密钥；高风险动作须审批和理由。 |
| 资源编排台 | 最小化授权的资源运营员 | 管已授权 Workspace、管理主体、成员绑定、生命周期和恢复作业 | 不创建或伪造身份；不绕过 Provider 规则；不直接改客户余额。 |

### 1.1 关键结论

1. **一个控制内核，不是三个独立后台。** 三张台可有不同 UI、路由和 RBAC，但订单、资源、作业、审计的事实来源必须唯一。
2. **PostgreSQL 是交易事实来源；Redis 不是账本。** Redis 只承担内部 join 队列、短锁、速率控制、缓存与加密账号池。余额、冻结、订单、资源分配均在 PostgreSQL 事务内落账。
3. **资源编排与商业履约解耦。** 客户订单只表达“交付某 SKU 的容量/资源”；客户永远不直接调度母号、成员或 Workspace。
4. **现有 `codexflow` 是执行内核的起点。** 客户门户与运营面已拆路由：客户 API 使用会话/Token；`/admin/` 使用 Basic Auth（全表 `docs/admin-operations-api.md`）；旧公网 `/api/...` 运营路径返回 `404`。完整 RBAC、AuditEvent、独立 Worker 网络分区仍未完成。
5. **“搓号台”应实现为可审计的资源编排策略，不是按分钟盲目踢换。** 所有轮换/绑定有授权范围、状态机、锁、冷却期、预算和人工止损。

---

## 2. 不可妥协的系统不变量

这些要求必须写成数据库约束、服务层检查和验收测试，不能只靠页面提示。

### 2.1 资金与订单

- `available_fen = posted_balance_fen - open_hold_fen`；不能靠前端计算决定是否可下单。
- 任一订单的 **创建、冻结、库存/生产预留、作业投递** 必须使用同一个数据库事务或可恢复的 outbox 事务。
- 一笔订单只允许一次有效结算；每个交付 item 的 `charged_fen` 加总，加上 `released_fen`，必须严格等于原始 `held_fen`。
- 取消只能释放尚未捕获的金额；已成功交付的 item 不可因订单取消被退款或重复交付。
- 所有可重放写请求必须有客户端 `Idempotency-Key` 与服务端持久化的请求摘要、响应摘要和过期策略。

### 2.2 资源、凭据与交付

- 业务表不保存明文 Token、密码、Hub Key、邮箱凭据或交付 JSON；只保存 `secret_ref`、指纹、有效期、版本和状态。
- 一个可分配资源在同一时刻最多属于一个活动 allocation；数据库唯一约束和事务锁必须强制该规则。
- 一个 Workspace 同一时刻最多一个 `active_controller`；切换使用 fencing token，旧控制器不得在新控制器生效后继续提交副作用。
- 交付 artifact 必须版本化、加密、带完整性哈希和最小化访问控制；重复 `take` 返回同一版本，绝不重新生产、重复扣款或泄露其他订单内容。
- 任何上游资源异常、未知状态、交付超时都进入 `quarantined` / `uncertain`，不能自动标记为成功。

### 2.3 作业与并发

- 每个外部副作用作业都具有：`job_id`、`attempt`、`idempotency_key`、输入快照、事件时间线、可恢复 checkpoint、取消语义和死信原因。
- 每个 customer、Hub、Workspace、resource、order 各有必要的逻辑锁；锁超时只能重试安全读/幂等调用，不能盲目重复写。
- Worker 崩溃后必须可从数据库和 outbox 恢复；不依赖内存 goroutine 状态。
- 隔离失败：一个 Hub、一个 Provider 或一个 Workspace 的错误不能饿死其他队列。

---

## 3. 有界上下文与职责边界

| 上下文 | 聚合根 | 写入责任 | 读取责任 |
|---|---|---|---|
| Identity & Access | User、ServiceCredential、RoleBinding | 登录、MFA、会话/API 凭据、撤销、权限 | 各工作台身份和作用域。 |
| Customer Commerce | Customer、Product、PricePolicy | 客户状态、SKU、客户可见配置 | 客户商品与限制。 |
| Wallet & Ledger | Wallet、LedgerEntry、Hold | 余额、冻结、捕获、释放、调整 | 可用余额、账单、对账。 |
| Order & Fulfillment | Quote、PickupOrder、Fulfillment、DeliveryArtifact | 报价快照、订单、交付、结算、取消 | 客户订单及运营工作台。 |
| Inventory & Capacity | SupplyUnit、CapacitySnapshot、AvailabilityReservation | 可售库存、寿命/配额、保留 | 库存、ETA、规划信号。 |
| Hub Integration | Hub、HubCredential、HubHealth、HubDelivery | Hub 配置、探测、投递、回执 | 客户 Hub 的摘要状态。 |
| Resource Orchestration | Controller、Workspace、MemberResource、Binding、Allocation | 母号/Workspace/子号生命周期与绑定 | 仅供授权运营员审计。 |
| Job & Audit | Job、OutboxEvent、AuditEvent、Approval | 作业调度、事件、审批、审计 | 脱敏日志、状态、告警。 |

跨域只能通过明确的服务接口或 outbox 事件交互，禁止客户页面直接写资源编排表，禁止资源 Worker 直接修改钱包余额。

---

## 4. 数据模型：首版必须具备的表

所有表使用 UUID 主键、`created_at`、`updated_at`、`version`；货币金额均为整数分；时间均为 UTC；软删除只用于非交易数据。

### 4.1 身份、租户、权限

```text
organizations(id, name, status, risk_level)
users(id, organization_id?, login_name, password_hash, mfa_state, status)
roles(id, code)                               # customer_owner/operator/viewer; ops/finance/auditor/resource_operator
role_bindings(id, user_id, role_id, scope_type, scope_id)
sessions(id, user_id, token_hash, expires_at, revoked_at, last_seen_at)
service_credentials(id, organization_id, label, secret_hash, scopes, expires_at, revoked_at, last_used_at)
```

- 浏览器 Session 使用 Secure、HttpOnly、SameSite Cookie；服务端 API 使用独立、可撤销、带 scope 的凭据。
- 不把“网页登录接口返回 12 小时 token”照搬为唯一设计；客户应可以创建、查看最后使用时间、轮换、撤销多个服务凭据，原文密钥只显示一次。

### 4.2 商业、账本与订单

```text
products(id, code, name, enabled, fulfillment_kind, base_price_fen, policy_version)
price_policies(id, product_id, effective_at, rules_json, version)
wallets(id, organization_id, currency, posted_balance_fen, version)
ledger_entries(id, wallet_id, type, amount_fen, balance_after_fen, reference_type, reference_id, idempotency_key)
holds(id, wallet_id, order_id, original_fen, captured_fen, released_fen, state, expires_at)
quotes(id, organization_id, product_id, requested_quantity, availability_snapshot_json, price_snapshot_json, expires_at)
pickup_orders(id, organization_id, quote_id?, product_id, requested_quantity, status, trigger, idempotency_key, request_hash, held_fen, charged_fen, released_fen)
order_items(id, order_id, allocation_id?, status, remaining_seconds, base_price_fen, charged_fen, delivered_at)
delivery_artifacts(id, order_id, version, storage_ref, content_sha256, encryption_key_ref, created_at, expires_at)
```

必须建立：`UNIQUE (organization_id, idempotency_key)`、`UNIQUE (order_id, version)`、以及对同一活动 hold 的完整约束。`ledger_entries` 只追加，不允许 update/delete。

### 4.3 资源编排与库存

```text
providers(id, code, status, configuration_ref)
workspaces(id, provider_id, external_id, status, policy_id, active_controller_id?, fencing_token)
controllers(id, provider_id, secret_ref, status, priority, cooldown_until, health_summary)
member_resources(id, provider_id, external_subject_ref, secret_ref, state, verified_at, quarantine_reason)
bindings(id, workspace_id, member_resource_id, status, controller_id, generation, joined_at, released_at)
allocations(id, member_resource_id, binding_id?, order_item_id?, state, reserved_until, lease_version)
supply_units(id, allocation_id?, product_id, state, capability_snapshot_json, expires_at, sellable_at)
capacity_snapshots(id, hub_id?, workspace_id?, observed_at, metrics_json, confidence, source_job_id)
```

- `member_resources` 是授权资源身份的抽象，不以“账号 JSON”作为业务模型。
- `allocations` 是唯一分配闸门：从可用资源到订单 item 的转换必须行锁。
- 资源凭据只保存 `secret_ref`；实际密文存秘密服务或受限加密存储。

### 4.4 作业、审批与审计

```text
jobs(id, kind, aggregate_type, aggregate_id, state, idempotency_key, input_snapshot_json, checkpoint_json, attempt, max_attempts, run_after, lease_until)
job_events(id, job_id, sequence, level, event_type, payload_redacted_json, occurred_at)
outbox_events(id, aggregate_type, aggregate_id, type, payload_json, published_at, retry_count)
approvals(id, action_type, aggregate_type, aggregate_id, requested_by, approved_by, state, reason, expires_at)
audit_events(id, actor_type, actor_id, action, target_type, target_id, before_redacted_json, after_redacted_json, request_id, occurred_at)
```

---

## 5. 状态机：必须在后端集中实现

### 5.1 取货订单与结算

```text
quoted
  → hold_created
  → waiting_inventory ───────────────────────────────┐
  → ready → taking → completed                         │
  └→ cancelled / expired                               │
                                                        │
waiting_inventory → allocating → ready ────────────────┘
                     └→ partial → completed
                     └→ blocked_balance | blocked_inventory | blocked_hub | uncertain
```

规则：

1. `quote` 是只读建议，绝不锁库存或余额。
2. 创建订单时，事务内写 `pickup_orders + holds + ledger(hold) + outbox`。不足额返回业务错误且零副作用。
3. `ready` 表示保留的可交付 item 已确定；`take` 只读取/解封已有 artifact 或推进可恢复的 finalize 作业。
4. `completed` 只在 artifact 持久化成功、逐 item 捕获已记账、剩余冻结已释放后到达。
5. `uncertain` 由人工/对账流程处理；不得自动扣款或假装取消。
6. 外部文档中“同一订单 take 可重试”的优点保留；但**创建订单也必须有 idempotency key**，不能仅要求客户端“超时不要重试”。

### 5.2 资源状态

```text
imported → verifying → ready → reserved → bound → provisioned → deliverable
                              └→ quarantined → retired
bound / provisioned / deliverable → releasing → released
```

- 检查失败、上游未知或凭据问题进入 `quarantined`；只有明确修复和审计事件才能回到 `verifying`。
- `released` 只释放本系统的 allocation/Binding，不自动假设下游交付凭据被撤销。

### 5.3 控制器（母号）轮换

```text
available → active → cooldown → available
                 └→ unhealthy → quarantined → retired
```

切换协议：

1. 根据授权范围、健康、冷却、Workspace 归属和负载选候选控制器；
2. 创建审批（若策略要求）和带 fencing token 的 `controller_handover` 作业；
3. 对 Workspace 加独占锁，读取当前 token，再原子更新 `active_controller_id + fencing_token`；
4. 新控制器完成健康验证才标记接管成功；旧控制器进入冷却；
5. 失败时保留旧事实、记录未知状态并停止自动切换，交由人工处理。

不采用“固定间隔先踢再补”的无损假设：新绑定失败时会造成容量缺口。系统默认先规划并预留替代能力，只有在策略和 Provider 允许时才执行释放旧绑定。

---

## 6. Hub Adapter 与 Provider Adapter

### 6.1 Hub Adapter

所有客户交付端实现同一受限接口；接口返回标准化结果，不泄露密钥。

```text
ValidateConfiguration(ctx, connectionRef) -> ValidationResult
GetHealth(ctx, hubID) -> HubHealth
SnapshotCapacity(ctx, hubID) -> CapacitySnapshot
PrepareDelivery(ctx, deliveryID, items) -> PreparedDelivery
CommitDelivery(ctx, deliveryID) -> DeliveryReceipt
GetDelivery(ctx, deliveryID) -> DeliveryReceipt
CancelUndelivered(ctx, deliveryID) -> CancelResult
```

- 每次下游写调用传内部 `delivery_id` 作为幂等键。
- Adapter 按 Hub 限速、熔断、指数退避；不让 Worker 无限重试。
- 配置验证只允许运营或客户所有者在受控流程触发，密钥留空意味着“保持现有值”，不是清空。
- 先做只读健康/容量 adapter；再做受控投递；最后才开放自动补池。

### 6.2 Provider / Workspace Adapter

```text
VerifyController(ctx, controllerID) -> Health
ListBindings(ctx, workspaceID) -> BindingSnapshot
PlanBinding(ctx, workspaceID, resourceID) -> Plan
ExecuteBinding(ctx, planID) -> BindingResult
Provision(ctx, bindingID, requestedCapability) -> ProvisionResult
ReleaseBinding(ctx, bindingID) -> ReleaseResult
```

所有实现仅可处理已授权的 Provider 和组织资源。禁止把邮箱读取凭据误当作 Workspace 身份凭据；邮箱凭据只能作为获得明确授权的 OTP 辅助能力，并与主体凭据分库存放。

---

## 7. 自动补池：从 UI 概念到可靠的后端策略

外部客户 UI 的公开代码显示了以下产品概念：多商品优先级、ETA、并发利用率、空 Hub、定时补货、速率置信度、单次上限、稳定窗口。可复用的是**控制逻辑**，不是其未验证后端实现。

### 7.1 策略输入

| 输入 | 来源 | 可信度要求 |
|---|---|---|
| Hub 健康和可用资源 | `HubAdapter.SnapshotCapacity` | 新鲜度、adapter 状态、采样成功率。 |
| 消耗速率 | 时间序列聚合 | 有最小有效样本数；冷启动不可伪造 ETA。 |
| 有效供给 | 资源寿命、额度、并发、Hub capacity | 必须剔除过期、隔离、已分配资源。 |
| 客户预算 | Wallet、未结算 holds、客户信用限制 | 事务读取。 |
| 商品策略 | 客户允许的 SKU、优先级、单次下限/上限 | 版本化配置。 |
| 运行约束 | Hub/客户/产品锁、冷却、稳定窗口、审批策略 | 持久化状态。 |

### 7.2 推荐触发决策

```text
monitor sample
  → validate freshness and confidence
  → evaluate enabled triggers:
       empty_hub / unhealthy supply
       concurrency over threshold
       ETA below lead window
       scheduled due
  → acquire customer+hub policy lock
  → reject if running / stabilizing / cooldown / blocked
  → compute need, bounded by min/max and product policy
  → re-read wallet and capacity in transaction
  → create idempotent fulfillment order + hold + outbox
  → dispatch fulfillment job
  → after confirmed delivery, require health stable window
  → cooldown; only then accept next trigger
```

必须实现：

- `policy_state`：`monitoring`、`triggered`、`ordering`、`delivering`、`stabilizing`、`cooldown`、`blocked_*`、`manual_review`。
- 触发快照哈希：`customer + hub + policy_version + observation_window + trigger`，用于去重。
- 30D/7D 等 SKU 降级必须是客户已授权的显式优先级；发生降级要写入订单、事件和客户通知。
- 成功交付后再计时 schedule；不能因轮询本身刷新定时器。
- 监控快不等于可以频繁下单。每个 Hub 的最小采样间隔和每个策略的最小动作间隔分别配置。
- 不因低置信度产生 ETA 型自动订单；低置信度只能发告警或使用客户明确开启的容量/空 Hub 策略。
- 有余额/库存/Hub 问题时转 `blocked_*`，通知客户/运营，避免高频创建失败订单。

### 7.3 明确不可采用的做法

- 不因定时器触发而绕过订单上限或拆单；
- 不从前端的 `auto_replenish=true` 直接执行生产；
- 不让多个触发器并发创建同一客户/Hub 的订单；
- 不把预测 ETA 当作交付保证；
- 不用“移除一个资源后再补一个”作为默认轮换策略。

---

## 8. 客户取货 API：目标正式契约（尚未全部部署）

> **本节是目标契约，不是生产路由表。**  
> 已部署行为以 `docs/customer-api-and-state-machine.md` 为准（前缀 `/api/customer/*`，无 `/api/v1` 别名；幂等尚未做 payload 冲突 409；take 返回订单 scope JSON，非 R2 预签名）。  
> Phase 4 验收门要求逐步收敛到本节强度。

外部样例的 `inventory → create → status → take` 顺序正确，但自有 API 必须更强：独立 API 凭据、创建幂等、明确请求/响应 schema、错误码和审计。

### 8.1 认证与通用规则（目标）

- Base path：`/api/v1`（目标；当前生产为 `/api/customer`）；HTTPS only。
- 服务端凭据：`Authorization: Bearer <customer-api-key>`；Key 只展示一次，数据库只存哈希。（**已部分部署**：`cfk_` + `X-Customer-Token` / Bearer。）
- 每个写请求要求 `Idempotency-Key`（ASCII、长度限制）；相同 key + 相同 payload 返回原响应；相同 key + 不同 payload 返回 `409 idempotency_conflict`。（**已部分部署**：同 key 返回原订单；**尚未**比较 payload。）
- `X-Request-ID` 由服务端生成或接受可信调用方的格式化 ID，回传给响应与审计。（**未部署**）
- 所有金额为 `*_fen` 整数；所有期限用秒或 RFC3339。

### 8.2 接口（目标路径）

| 方法 | 目标路径 | 当前生产对应 | 语义 |
|---|---|---|---|
| `GET` | `/v1/inventory?product=&quantity=` | `GET /api/customer/inventory` | 只读可售/缺口；不锁资源。 |
| `POST` | `/v1/pickup-orders` | `POST /api/customer/pickup/orders` | 创建订单和资金冻结；必带 `Idempotency-Key`。 |
| `GET` | `/v1/pickup-orders/{id}` | `GET /api/customer/pickup/orders/{id}` | 订单状态；不返回内部供给 id。 |
| `POST` | `/v1/pickup-orders/{id}/take` | `POST /api/customer/pickup/orders/{id}/take` | 幂等 take；目标为加密 artifact/短时 URL。 |
| `POST` | `/v1/pickup-orders/{id}/cancel` | `POST /api/customer/pickup/orders/{id}/cancel` | 取消未交付部分并释放 hold。 |
| `GET` | `/v1/balance` | `GET /api/customer/balance` | 总余额、冻结、可用、币种。 |
| `GET/POST/DELETE` | `/v1/api-credentials` | `/api/customer/api-credentials` | 管理 API Key；创建只展示原文一次。 |

另已部署但未列入早期 v1 草案：`/register` `/login` `/logout` `/me` `/dashboard` `/products` `/orders` `/ledger` `/settings`。运营面见 `docs/admin-operations-api.md`。

`POST /v1/pickup-orders` 请求：

```json
{"product":"oauth_30d","quantity":10,"delivery_mode":"artifact","client_reference":"optional-business-ref"}
```

响应至少包含：`order.id`、`status`、`held_fen`、`status_url`、`take_url`、`request_id`。`delivery_mode=hub` 则还需要已验证的 `hub_id`，但响应不回显 Hub Key。

### 8.3 取货与 artifact

- `ready` 前 `take` 返回 `202`、状态、`retry_after_seconds`；客户端采用抖动退避而不是固定 3 秒风暴轮询。
- `completed` 的重复 `take` 返回相同 artifact 版本及同一 content hash；不创建新资源、不再次结算。
- artifact 下载使用短时、单订单、单客户、审计绑定的 URL 或由 API 流式返回；不使用可猜路径或公共静态文件。
- 对极敏感交付物，可要求客户上传其公钥并只交付客户端加密密文；服务端仍保留哈希和审计，不保存可直接公开下载的明文。

---

## 9. UI、RBAC 与审批

### 9.1 客户门户页面

1. 概览：余额、冻结、Hub 健康、库存、ETA、置信度、活动订单、告警。
2. 自动补池：Hub 绑定、商品策略、阈值、上限、只读策略状态、最后触发原因；保存不直接产生订单。
3. 手动提货：报价、订单创建、状态、取货、取消。
4. API 接入：只展示通用示例，不展示密码；管理独立 API 凭据和调用日志摘要。
5. 账单：不可篡改账本投影、订单结算和释放明细。

### 9.2 运营总控台页面

- 客户/组织、角色、商品和价格策略；
- 钱包加款/调账（双人审批、不可改历史）；
- 订单队列和例外处理；
- Hub 健康、容量采样、adapter 失败；
- 库存、供应池摘要和隔离资源；
- 审批收件箱、作业时间线、审计检索。

### 9.3 资源编排台页面

- Workspace、控制器、成员资源、Binding、Allocation 的状态图；
- 轮换计划/审批/执行进度；
- 资源隔离、恢复、释放（高风险动作必须理由和双人批准）；
- 仅显示不可逆摘要：邮箱/主体可部分遮罩，凭据永不显示。

### 9.4 权限矩阵

| 权限 | 客户 Owner | 客户 Operator | Ops | Finance | Resource Operator | Auditor |
|---|---:|---:|---:|---:|---:|---:|
| 自家订单/取货 | 是 | 是 | 可代查 | 否 | 否 | 只读 |
| API Key 轮换 | 是 | 策略允许 | 否 | 否 | 否 | 只读 |
| 余额调整 | 否 | 否 | 申请 | 执行/审批 | 否 | 只读 |
| Hub 配置 | 是 | 策略允许 | 可协助 | 否 | 否 | 只读 |
| 母号/子号/Workspace | 否 | 否 | 只读摘要 | 否 | 最小必要写 | 只读 |
| 原始凭据读取 | 否 | 否 | 否 | 否 | 默认否 | 否 |

---

## 10. 安全、合规与运行治理

### 10.1 上线前硬门槛

- 现有 `codexflow` 的 API 在无认证状态下不得暴露到公网；部署上先限制 loopback/private network，随后加认证、RBAC、CSRF（Cookie 写请求）、速率限制与审计。
- 生产秘密从当前本地 AES-GCM key 文件迁出至 KMS/Vault 或等价的密钥管理服务：数据密钥 envelope encryption、版本字段、轮换任务、访问审计。
- API Key、Session、Hub Key、上游凭据、邮箱凭据、artifact 在日志、异常、指标 label、导出和浏览器存储中全部禁止出现。
- 管理员强制 MFA；高风险权限短会话、IP/设备策略、审批、原因和告警。
- 数据保留期：原始 artifact、敏感事件、作业日志、审计日志分别定义最短需要期和删除/加密销毁流程。

### 10.2 运营控制

- 每个 Provider/Hub/Workspace 有并发、速率、失败预算和熔断器。
- 生产作业有全局 kill switch、客户级 pause、Hub 级 pause、Provider 级 pause。
- 自动动作有日预算、单次上限、客户信用上限；任一异常转人工复核。
- 以授权清单记录每个 Provider/Workspace/资源允许的操作域；未经授权的对象不进入调度池。

---

## 11. 对现有 `codexflow` 的演进路径

### 11.1 可保留的能力

- Go 标准库服务和现有 JobManager 的执行经验；
- Redis 连接、AES-GCM 加密原语、帐号/父主体/代理/作业结果的基础模型；
- Workspace 操作封装、join 批处理/barrier、席位设置、Team OAuth Python worker；
- `team-sub2.json` 的既有导出导入工作流，作为内部兼容迁移输入而非客户公开 API。

### 11.2 必须重构或替换的边界

| 当前情况 | 目标状态 | 原因 |
|---|---|---|
| 内部高权限 API 已挂在 `/admin/*` 并受 HTTP Basic Auth 保护；旧根路径运营 `/api/*` 为 `404`（全表见 `docs/admin-operations-api.md`） | 在 Basic Auth 之上补齐 RBAC、审批、AuditEvent、分角色运营台 | Basic Auth 只是运维门禁，不是多角色权限与审计模型。 |
| Redis 仍保存 join 账号池/作业；客户钱包订单已在 PostgreSQL | 作业事实与 outbox 也逐步进入 PostgreSQL；Redis 仅运行时协调 | 余额/冻结已事务化；崩溃恢复与作业 lease 仍不足。 |
| 内存 `active` cancel map 管部分作业 | 数据库 lease + worker claim + checkpoint + outbox | 进程重启后可恢复且可审计。 |
| 客户 take 返回订单 scope JSON；R2 smoke 独立通过 | 订单绑定的加密对象存储 + 短时授权下载 | 避免猜测路径、磁盘残留与跨订单泄露。 |
| `Account`、`ParentAccount` 仍直接承载内部 token 作业概念 | `Controller`、`MemberResource`、`Binding`、`Allocation` 领域模型 | 把授权、角色、状态与分配关系显式化；客户面永不暴露这些实体。 |

迁移原则：旧 join 控制面仅经 `/admin` 内网/Basic Auth 运行；客户商业面已 PG 化；所有历史 secret 继续加密与清点；历史 artifact 未完成盘点与订单绑定前不开放公网文件下载。

---

## 12. 分阶段开发计划与验收门

### Phase 0 — 设计冻结与风险收口

**产物（目标）**：本计划评审、术语表、授权范围清单、数据分类表、威胁模型、API OpenAPI 草案、状态机测试向量。  
**必须完成（业务）**：确定 SKU、币种/税务责任、客户信用模式、可交付 artifact 格式、Hub 支持范围、数据保留期、审批人。  
**验收门**：完整商业上线前，订单/账本/资源状态机仍需产品、财务、运营共同签字（见决策登记册 D/T 项）。

**工程文档已覆盖的 Phase 0 子集（不等于业务签字完成）**：

| 目标产物 | 当前文档落点 | 状态 |
|---|---|---|
| 架构与阶段计划 | 本文 | 已写 |
| 术语表 | `docs/glossary.md` | 已写 |
| 授权范围清单 | `docs/authorization-scope-register.md` | 已写；待书面授权项仍开 |
| 数据分类 | `docs/data-classification.md` | 工程 v0.1；非正式法务包 |
| 威胁模型 | `docs/threat-model.md` | 工程 STRIDE v0.1；非渗透报告 |
| 状态机测试向量 | `docs/state-machine-test-vectors.md` | 已写；业务共同签字仍开 |
| 边界 / 未决决策 | `docs/platform-boundary-and-decision-register.md` | 已写；D/T 多项仍开 |
| 已部署 API/状态机 | `docs/customer-api-and-state-machine.md`、`docs/admin-operations-api.md` | 已写 |
| OpenAPI 草案 | `docs/openapi-customer-v0.yaml` | 已写（`/api/customer/*`；非签字对外合同） |
| Schema / 迁移 | `docs/postgresql-schema-and-migrations.md` | 已写 |
| 部署 / 密钥 / 发布 | `docs/operations-deployment-boundaries.md`、`docs/environment-and-configuration.md` | 已写 |
| 缺口与验证 | `docs/customer-portal-gap-audit.md` | 已写 |
| 外部/离线调研 | sogouedu / cpa-protocol 两文 | 已写；非授权清单 |
| 业务/财务/法务签字包、Hub 书面授权、外部安全评审 | — | **未完成**；见决策登记册 D/T |

### Phase 1 — 受保护的基础内核

**实现**：PostgreSQL schema/migrations；Identity/RBAC；Session/API credential；AuditEvent；KMS/Vault secret abstraction；请求 ID；结构化脱敏日志；基础健康检查。  
**迁移**：保留现有 Redis 数据只读；内部服务默认仅 private network。  
**验收门**：

- 没有角色无法调用任何业务 API；
- secret 既不在响应、日志、审计详情中出现，也不在数据库业务列明文出现；
- RBAC、Session 失效、API Key 轮换和审计事件的自动测试通过；
- 外部安全评审确认内部旧 API 未被反向代理暴露。

### Phase 2 — 钱包、商品、报价和手动取货订单

**实现**：Product/PricePolicy；Wallet/Ledger/Hold；库存只读快照；Quote；PickupOrder；手动订单状态机；加密 artifact；对账视图。  
**验收门**：

- 并发建单不会使可用余额为负；
- 同 idempotency key 的重复请求不重复冻结；不同 payload 重用 key 得到冲突；
- 逐 item 结算 + 释放金额精确守恒；
- 模拟 worker 崩溃后订单可恢复或进入 `uncertain`，不出现重复扣款；
- 客户只能读取自己的账本、订单和 artifact。

### Phase 3 — Hub Adapter 与受控履约

**实现**：Hub 配置加密、验证、健康采样、容量快照、单 Hub queue、投递/查询/取消接口、熔断和回执对账。初始仅支持一个明确授权的 Hub adapter。  
**验收门**：

- 重复投递调用不会产生两份下游交付；
- Hub 故障进入 `blocked_hub` / `uncertain`，不继续捕获款项；
- Adapter secret 永不回显；
- 日志可定位 order/job/hub，且不含交付内容。

### Phase 4 — 客户门户与正式取货 API

**实现**：客户概览、订单/账单、Hub 设置、API credential 管理、`/api/v1` 的 inventory/order/status/take/cancel/balance。  
**验收门**：

- 浏览器 Cookie 与服务端 API credential 彼此独立、可单独撤销；
- `take` 的重试返回同一 content hash；
- 限流、分页、错误 schema、版本兼容和 OpenAPI 契约测试通过；
- 客户 UI 不加载任何内部管理路由/字段/密钥。

### Phase 5 — 资源编排台（先人工、后策略）

**实现**：Controller、Workspace、MemberResource、Binding、Allocation；导入/验证/隔离；手工绑定和释放；控制器 handover 作业；审批与 fencing token。  
**验收门**：

- 一个资源无法被两个活动 allocation 占用；
- 轮换中断不会让旧/新控制器同时有写权；
- 所有资源操作具有授权检查、审批记录、作业 checkpoint 和审计；
- 邮箱辅助凭据与主体凭据无法在数据模型或权限层混淆。

### Phase 6 — 自动补池（影子模式 → 半自动 → 自动）

**实现顺序**：

1. 只读采样与趋势图；
2. 影子评估：只记录“如果触发会做什么”，不创建订单；
3. 告警 + 人工批准的补货订单；
4. 有额度/锁/回滞/稳定窗口的有限自动化；
5. 仅在故障注入、对账和复盘通过后扩大客户范围。

**验收门**：

- 多触发器并发只创建一个 policy window 内的订单；
- 低置信度 ETA 不自动下单；
- 补货成功后稳定窗口和冷却正确阻止重复触发；
- `blocked_balance`、`blocked_inventory`、`blocked_hub` 都有可见原因和明确恢复条件；
- 从影子结果抽样验证，触发决策可解释、可复盘。

### 实现快照 — 2026-07-30

以下是实际部署的受保护自有库存路径，不是把后续 Phase 验收门标记为完成：

| 能力 | 已实现与已验证证据 | 尚未满足的验收条件 |
|---|---|---|
| Phase 1 部分基础 | PostgreSQL migration ledger、客户组织/会话、bcrypt、digest-only session/API credential、`/admin/` Basic Auth、客户/运营路由隔离 | RBAC、AuditEvent、KMS/Vault、request ID、独立 Worker 网络边界与正式安全评审尚未完成。 |
| Phase 2 部分商业内核 | 商品、钱包、hold、append-only ledger、库存快照、订单、**全量** take/cancel、逐 item 剩余有效期结算；部分库存 take 回滚；生产 E2E 证明金额守恒、取消释放、重复 take、artifact 脱敏 | 并发建单压力、payload-aware idempotency 冲突、outbox/crash 恢复、订单专属 R2 artifact 和对账视图尚未完成。 |
| Phase 4 部分客户门户 | 注册/登录、概览、订单/账本 UI、商品/报价/建单/take/cancel、API token 管理、shadow 策略、运营商品/加款/自有库存 UI；契约文档见 `docs/customer-api-and-state-machine.md` | `/api/v1`、OpenAPI、分页、错误 schema、速率限制、正式 API 兼容策略、artifact 下载授权未完成。 |
| R2 | AES-GCM 加密 object 的上传、下载、内容校验、删除 smoke 已独立验收 | 未绑定 pickup order，不能把其 smoke 结果称为客户 artifact 交付。 |
| 部署 | BT Go Project + loopback Go/PG/Redis + `example.com` TLS；发布边界见 `docs/operations-deployment-boundaries.md` | 备份演练、密钥轮换演练、SLO/值班 Runbook 未完成。 |

生产 E2E 仅使用新建隔离客户和 `owned` 测试库存。路径包括：`product → seed → register → topup → order/hold → take → repeat take → balance/orders/ledger`、`order/hold → cancel → release`、以及 `quantity>ready → 202 waiting_inventory`（不扣款、不消耗 ready）。未调用外部 Hub/Provider。


### Phase 7 — 生产化与持续运营

**实现**：备份与恢复演练、分区/归档、指标/告警、SLO、容量压测、灾难演练、密钥轮换演练、审计导出、支持 Runbook。  
**验收门**：

- 从 PostgreSQL 备份恢复后账本 hash/余额投影一致；
- Redis 清空或 Worker 进程终止后无重复扣款/重复交付；
- KMS/Vault key rotation 不影响历史 artifact 解密的授权读取；
- 每个严重告警都有负责人、阈值、降级策略和恢复 Runbook。

---

## 13. 测试、可观测性与发布标准

### 13.1 必需测试

| 测试层 | 覆盖对象 |
|---|---|
| 单元测试 | 金额守恒、状态迁移、定价、触发计算、权限判定、掩码与错误映射。 |
| 数据库集成测试 | 事务、行锁、唯一约束、outbox、并发下单、幂等请求、租约抢占。 |
| Adapter 契约测试 | Health/Capacity/Prepare/Commit/Get/Cancel 的成功、超时、重复、部分成功和未知状态。 |
| 端到端测试 | 客户 quote → order → hold → ready → take → completed；取消；余额不足；Hub 故障；Worker 崩溃恢复。 |
| 安全测试 | RBAC 越权、对象级授权、会话/Key 撤销、CSRF、速率限制、敏感信息日志扫描。 |
| 混沌/恢复测试 | DB 暂断、Redis 丢失、Hub 超时、重复事件、时钟偏差、Worker kill、artifact 存储失败。 |

### 13.2 最低指标

- `wallet_available_fen`、`open_holds_fen`、订单按状态、订单停留时间、捕获/释放差额；
- Hub 采样新鲜度、成功率、熔断状态、交付延迟；
- 自动补池触发数、去重数、冷启动比例、稳定窗口阻止数、blocked 原因；
- Worker claim 延迟、重试数、死信数、checkpoint 恢复数；
- Controller/Workspace 健康、轮换耗时、资源隔离率；
- API 延迟、错误率、认证失败、限流、幂等重放数。

日志使用 `order_id`、`job_id`、`hub_id`、`workspace_id`、`request_id` 关联；这些标识不是 secret，仍应避免把可识别主体原文放入指标 label。

### 13.3 发布策略

- schema 迁移向前兼容；API 增加版本，不破坏旧客户端；
- feature flag 顺序：内部 staff → 单一测试客户 → 影子自动补池 → 小范围自动化；
- 每次发布有 rollback 条件；数据库不做不可逆破坏迁移；
- 生产变更必须记录版本、迁移 ID、审批和回滚 Runbook。

---

## 14. 依赖关系与优先级

```text
认证/RBAC + Postgres + Audit + Secret abstraction
  → Wallet/Ledger/Hold + Order state machine
    → Hub Adapter + Artifact store
      → Customer portal + v1 pickup API
        → Resource orchestration manual workflows
          → Capacity telemetry / shadow replenishment
            → Bounded automatic replenishment
```

以下事情**不能提前**：

- 未完成账本与幂等前，不开放客户自动提货 API；
- 未完成 Hub 回执与 artifact 保护前，不允许自动捕获货款；
- 未完成资源状态、锁、审批和授权范围前，不启用控制器轮换/成员绑定自动化；
- 未完成影子模式及故障测试前，不启用自动补池。

---

## 15. 完成定义

系统不以“页面能打开”或“能下单”视为完成。达到可上线状态至少意味着：

1. 客户、运营、资源编排三种权限边界可被测试证明；
2. 每一分钱可从 Wallet 追到不可变 Ledger，再追到订单和逐 item 结算；
3. 每个交付能追到资源 allocation、Hub 回执、artifact hash 和作业事件；
4. 网络超时、重复请求、Worker 崩溃、Hub 部分失败、资源未知状态不会产生重复扣款/重复交付/静默丢单；
5. 自动补池在影子模式、审批模式和有限自动模式下均有可解释的触发证据和停止条件；
6. 凭据、artifact 和内部资源不会穿透到客户面、浏览器存储、日志或无关角色；
7. 现有 `codexflow` 内部能力已迁移或明确隔离，旧未认证 API 没有公网暴露。
