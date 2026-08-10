# PostgreSQL Schema 与迁移（已部署）

> 日期：2026-07-31  
> 状态：描述当前 `migrations/*.sql` 与 `ApplyMigrations` 行为。  
> 相关：`docs/production-deployment-migration-checklist.md`、`docs/customer-api-and-state-machine.md`、`docs/operations-deployment-boundaries.md`、`docs/supply-adapter-and-artifact-knowledge-base.md`。

---

## 1. 迁移机制

- 源文件目录：`migrations/`（按文件名排序应用）
- 运行条件：`CODEXFLOW_DATABASE_URL` 已配置，且
  - 启动时 `CODEXFLOW_APPLY_MIGRATIONS=1`，或
  - 命令行 `-migrate-only`
- 账本表：`supply_schema_migrations(name PRIMARY KEY, applied_at)`
- 每个 migration 在同一事务内执行 SQL + 写入账本行；已应用则跳过
- **不依赖** PostgreSQL 扩展（无 `uuid-ossp` / `pgcrypto`）；UUID 由应用生成

当前文件：

| 顺序 | 文件 | 作用 |
|---|---|---|
| 1 | `001_supply_core.sql` | 供给身份、单元、分配、交付批次、artifact、adapter 作业骨架 |
| 2 | `002_customer_portal.sql` | 组织、用户、会话、钱包、hold、商品 |
| 3 | `003_customer_login_name.sql` | `login_normalized` 账号主键 |
| 4 | `004_customer_pickup_orders.sql` | 提货订单、账本、take 记录 |
| 5 | `005_customer_api_and_settings.sql` | API Token、自动补池策略 |
| 6 | `006_pickup_settlement.sql` | 结算字段、take artifact JSON、ledger note |
| 7 | `007_pickup_idempotency_request_hash.sql` | 建单 `request_hash_sha256`（payload 感知幂等） |
| 8 | `008_outbox_rbac_artifacts.sql` | outbox、运营角色/审批/审计、take 存储字段、`order_meta_v1` |
| 9 | `009_customer_hub_connections.sql` | 客户 Hub 密存配置与 adapter 状态 |
| 10 | `010_admin_api_credentials.sql` | 运营 Admin API Token |
| 11 | `011_remaining_time_billing.sql` | 商品与订单的完整计费周期秒数快照 |
| 12 | `012_supply_uploads.sql` | 操作员供货批次/明细、workspace 全局唯一、同 identity 单份未 retired 库存 |
| 13 | `013_quarantine_legacy_test_inventory.sql` | 将旧 `provider_code='owned'` 的 ready 占位库存隔离为 quarantined，并写不可交付标记 |

---

## 2. 客户商业域

### 2.1 租户与身份

```text
customer_organizations
  id, public_id(UNIQUE), display_name, status∈{active,suspended}, timestamps

customer_users
  id, organization_id → organizations
  email_normalized(UNIQUE, lower)
  login_normalized(UNIQUE, NOT NULL)          -- 003 引入；公开注册主键
  display_name, password_hash(bcrypt)
  role_code∈{customer_owner, customer_operator, customer_viewer}
  status∈{active,suspended}

customer_sessions
  id, user_id → users
  token_sha256(UNIQUE, len=64)                -- 仅摘要
  expires_at, idle_expires_at ≤ expires_at
  last_seen_at, revoked_at
```

公开注册：

- `login_normalized = account`
- `email_normalized = <account>@customer.invalid`（合成，兼容旧列）
- 自动 `customer_owner` + 零余额钱包

### 2.2 钱包

```text
customer_wallets
  organization_id UNIQUE
  currency = 'CNY'
  posted_balance_fen ≥ 0
  version

customer_wallet_holds
  wallet_id, commerce_order_id
  original_fen > 0
  captured_fen, released_fen ≥ 0
  captured + released ≤ original
  state∈{held, captured, released, uncertain}
  expires_at

customer_wallet_ledger
  wallet_id, pickup_order_id?
  kind∈{hold, capture, release, adjustment}
  amount_fen ≠ 0
  note (006)                                  -- 如 admin_topup / take_capture / cancel_release
  created_at
```

可用余额（应用层，非列）：

```text
available_fen = posted_balance_fen
              - Σ(open holds: original - captured - released)
```

open hold：`state ∈ {held, uncertain}` 且未过期。

### 2.3 商品

```text
customer_products
  code UNIQUE
  name
  fulfillment_kind∈{cpa_zip_v1, sub2_bundle_v1}
  price_fen ≥ 0                              -- 应用层要求 > 0
  billing_base_seconds 60..86400 DEFAULT 3600
  enabled BOOL DEFAULT false
```

客户目录只读 `enabled = true`。运营 `ListAllProducts` 对禁用商品在 name 后附加 ` [disabled]`（过渡 DTO，非独立 enabled 字段）。

### 2.4 提货订单

```text
customer_pickup_orders
  public_id UNIQUE                              -- API order_id
  organization_id, product_id
  quantity 1..100
  unit_price_fen, billing_base_seconds        -- 建单时商业条款快照
  quoted_total_fen
  state∈{waiting_inventory, ready, completed, cancelled, uncertain}
  hold_id → customer_wallet_holds?
  idempotency_key_sha256
  request_hash_sha256                           -- 007; product+quantity digest
  UNIQUE (organization_id, idempotency_key_sha256)
  charged_fen, released_fen, artifact_version   -- 006
  completed_at?

customer_pickup_takes
  pickup_order_id UNIQUE                        -- 一单一 take 记录
  user_id, taken_at
  artifact_json, charged_fen, released_fen      -- 006
  content_sha256                                -- 幂等内容指纹
```

状态机与计费见 `docs/customer-api-and-state-machine.md`。

### 2.5 API 凭据与补池策略

```text
customer_api_credentials
  organization_id, label
  token_prefix, token_sha256(UNIQUE, len=64)    -- 明文只创建时返回
  created_by_user_id
  last_used_at, revoked_at, expires_at

customer_auto_replenish_settings
  organization_id PRIMARY KEY
  enabled, product_code
  low_watermark 0..1000
  replenish_limit 1..500
  replenish_on_eta / replenish_on_schedule
  forecast_lead_minutes 1..1440
  schedule_interval_minutes 5..10080
  schedule_quantity 1..500
  poll_interval_seconds 5..3600
  policy_state∈{
    monitoring, triggered, ordering, delivering, stabilizing, cooldown,
    blocked_balance, blocked_inventory, blocked_hub, manual_review, disabled
  }
  last_trigger_reason, last_evaluated_at, version
```

**执行**：应用层 `execution_mode` 恒为 `shadow`；本表可持久化策略，**没有** worker 读表下单。

---

## 3. 供给 / 交付域（001 + 012）

运营上传的真实 Sub2 账号已接入供给身份、凭据引用、可售单元和客户 take；外部 Provider/Hub live adapter 仍未默认启用。

| 表 | 用途 | 当前生产用法 |
|---|---|---|
| `supply_identities` | Provider 主体 | 上传时 `provider_code='openai'`，`workspace_external_id` 为全局唯一去重键 |
| `supply_identity_emails` | 身份邮箱历史 | 骨架；seed 写 canonical email |
| `supply_mailboxes` | 邮箱 OTP 凭据引用 | 未接客户门户 |
| `supply_identity_mailbox_links` | 身份↔邮箱用途 | 未接客户门户 |
| `supply_credential_revisions` | 密钥版本 `secret_ref` | 上传写 active `kind='session'`；take 根据引用从 Redis 解密真实 Sub2 |
| `supply_units` | 可售单元 | 上传/seed → `ready`；take → `reserved`/`delivered` |
| `supply_delivery_batches` | 一批交付 | take 创建 |
| `supply_delivery_items` | 批内序号项 | 全量分配后 delivered |
| `supply_allocations` | 单元独占租约 | 一 unit / 一 item 至多一个 active |
| `supply_artifacts` | 加密对象元数据 | 配置 R2 后，Sub2 take outbox 上传成功时写 `sub2_bundle_v1` |
| `supply_artifact_items` | artifact 内条目 | 仍为骨架；真实账号正文在 take artifact/R2 加密对象中 |
| `supply_adapter_operations` | Hub 作业幂等 | live adapter 关闭 |
| `supply_upload_batches` | 操作员上传批次 | 文件摘要、商品、服务到期时间、insert/update/duplicate/reject 计数 |
| `supply_upload_items` | 上传逐条结果 | workspace、内部 identity/unit、状态、拒绝原因、credential fingerprint |

`supply_units` 关键状态：

```text
verifying | ready | reserved | delivered | expired | quarantined | retired
```

可售索引：`(capability_code, expires_at, id) WHERE status = 'ready'`。

分配不变量（DB）：

- `supply_identities.workspace_external_id` 非空时全局唯一；邮箱不参与供货去重
- 同一 identity 至多一个 `supply_units.status <> 'retired'` 单元，防止同 workspace 重复上架
- 同一 `supply_unit_id` 至多一个 `allocations.state = 'active'`
- 同一 `delivery_item_id` 至多一个 active allocation

### 3.1 012 上传批次表

```text
supply_upload_batches
  id UUID PRIMARY KEY
  public_id TEXT UNIQUE                         -- upl_...
  operator_username TEXT lower                 -- 来自认证 AdminActor
  product_code → customer_products(code)
  source_filename, source_sha256(64 hex)
  service_expires_at                           -- Team 实际服务到期时间
  total_count
  inserted_count, updated_count, duplicate_count, rejected_count
  CHECK total = inserted + updated + duplicate + rejected
  created_at, updated_at

supply_upload_items
  id UUID PRIMARY KEY
  batch_id → supply_upload_batches ON DELETE CASCADE
  item_index > 0, UNIQUE(batch_id, item_index)
  workspace_id?, email_normalized?
  identity_id?, supply_unit_id?
  status∈{inserted,updated,duplicate,rejected}
  reject_reason?, credential_fingerprint?(64 hex)
  created_at
```

`rejected` 必须有 `reject_reason`；非 rejected 必须有 workspace 和 identity，且不得有拒绝原因。Token 原文和原始 account JSON 不进入这两张表。

### 3.2 Redis secret_ref 桥接

```text
supply_credential_revisions.secret_ref
  = redis:sub2:workspace:<workspace_id>
```

Redis 实际 key 受 `CODEXFLOW_REDIS_PREFIX` 影响，保存 AES-GCM `account_cipher`；PostgreSQL 只保存逻辑引用和单向 credential fingerprint。take 会验证 identity workspace、引用 workspace、解密 account Token 中的 `chatgpt_account_id` 三者一致后才结算。

### 3.3 013 旧测试库存隔离

旧 `POST /admin/api/inventory/seed` 创建 `provider_code='owned'`、`unit-...@owned.invalid` 的占位 identity 和 `ready` unit，但没有可交付的 session credential。013 执行：

```text
provider_code = owned AND unit.status = ready
  -> unit.status = quarantined
  -> quality_snapshot.inventory_class = legacy_test_seed
  -> quality_snapshot.deliverable = false
  -> quality_snapshot.quarantine_reason = placeholder inventory has no credential
```

该 migration 会修改生产数据，发布前必须统计影响行，并确认目标没有 active session credential、没有 active allocation、邮箱均符合旧 seeder 的 `unit-...@owned.invalid` 形态。上线步骤和回滚边界见 `docs/production-deployment-migration-checklist.md`。

应用二进制回滚时保留 quarantined 状态；这些占位库存本来不可交付，禁止为了恢复旧 UI 库存数字而重新设为 `ready`。只有在迁移后没有任何生产写入、应用已停止且确认整库时间点恢复时，才允许使用迁移前 PG 备份恢复。

---

## 4. 表关系（客户提货路径）

```text
customer_organizations
  └─ customer_users / customer_wallets / customer_api_credentials / auto_replenish_settings
       └─ customer_sessions (user)
       └─ customer_wallet_holds ← customer_pickup_orders.hold_id
       └─ customer_wallet_ledger
       └─ customer_pickup_orders → customer_products
              ├─ customer_pickup_takes (artifact_json)
              └─ supply_delivery_batches
                     └─ supply_delivery_items → supply_units → supply_identities
                            ├─ supply_allocations
                            └─ supply_credential_revisions.secret_ref → Redis AES-GCM Sub2 account

supply_upload_batches
  └─ supply_upload_items → supply_identities / supply_units
```

普通客户 DTO **不得**返回内部 UUID、`unit_id` 或 `secret_ref`。成功 `sub2_bundle_v1` take 的 `artifact.accounts` 是购买交付物，会包含该订单实际账号的 email/Token；必须保持组织隔离和 `Cache-Control: no-store`，且禁止日志记录正文。

---

## 5. 运维查询（只读示例）

在服务器经 loopback 连接；**不要**把连接串写进文档或工单。

```sql
-- 迁移是否齐全
SELECT name, applied_at FROM supply_schema_migrations ORDER BY name;

-- 启用商品
SELECT code, name, price_fen, fulfillment_kind, enabled FROM customer_products ORDER BY code;

-- 某组织钱包（用 public_id）
SELECT o.public_id, w.posted_balance_fen
FROM customer_wallets w
JOIN customer_organizations o ON o.id = w.organization_id
WHERE o.public_id = 'cus_...';

-- ready 库存按 SKU
SELECT capability_code, count(*) 
FROM supply_units
WHERE status = 'ready' AND expires_at > now()
GROUP BY 1;

-- 操作员供货统计
SELECT operator_username,
       count(*) AS batches,
       sum(inserted_count) AS inserted,
       sum(updated_count) AS updated,
       sum(duplicate_count) AS duplicates,
       sum(rejected_count) AS rejected
FROM supply_upload_batches
GROUP BY operator_username
ORDER BY operator_username;
```

禁止：手工改 `posted_balance_fen` 绕过 ledger；手工删 hold 造成 available 虚高。

---

## 6. 与目标模型的差距

`docs/capacity-platform-development-plan.md` §4 与 `supply-adapter-and-artifact-knowledge-base.md` 中的完整目标表（RBAC binding、AuditEvent、outbox、Hub 配置等）**尚未**全部落库。  
上表 = **已迁移**；目标表 = **计划**。新增表必须新 migration，禁止改写已应用 SQL 文件内容（只允许向前兼容 `ADD COLUMN IF NOT EXISTS` 类扩展，如 006）。
