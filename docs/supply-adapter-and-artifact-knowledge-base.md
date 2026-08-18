# 货源管理、CPA / Sub2 适配与交付制品知识库

> 状态：Phase 0–3 的实现基线。  
> 证据范围：现有 `codexflow`、`codex_protocol_login.py` 与 `cpa-protocol` 源码的离线静态阅读；未使用任何管理 Key、未调用 CPA / Sub2API、未导入真实资源。  
> 安全边界：只处理已授权且可合法管理的资源。本文不记录密钥、真实 Token、账号 JSON 或真实外部响应。
> 实现状态：本文定义的 Provider/Hub artifact 与 adapter 是目标契约，不是已接入外部系统的声明。当前部署仅完成 `owned` 测试库存的手动 take/cancel；take artifact 仅含订单 scope 计费/有效期元数据（无 `unit_id`/供给 email）；R2 encryption smoke 已通过，但订单 artifact 尚未写入 R2。实时状态见 `docs/customer-portal-gap-audit.md`，客户契约见 `docs/customer-api-and-state-machine.md`，运营全路由见 `docs/admin-operations-api.md`，部署见 `docs/operations-deployment-boundaries.md`。


---

## 1. 结论：先纠正“CPA 一个、Sub2 一包”的说法

这句话对**可交付文件格式**基本成立，但对**管理 API 的写入粒度**不完整。

| 维度 | CPA auth-file | Sub2 聚合交付文件 | cpa-protocol 中的 Sub2 管理 API 导入 |
|---|---|---|---|
| 资源粒度 | 一个资源对应一个 JSON auth-file | 一个文件有 `accounts[]`，可装 N 个资源 | 静态源码显示每次请求传一个 `content` JSON，即单资源请求 |
| 一百个资源交付 | 100 个独立 JSON，应用层打成一个 ZIP + manifest | 一个 `sub2.json` 的 `accounts[]` 含 100 个对象；必要时按未知大小限制分片 | 由内部批量 Job 并发投递 N 个幂等子任务，不能假设一个大 JSON 就是对方管理 API 的批量契约 |
| 客户下载形态 | `cpa.zip`：100 个 `accounts/<opaque-id>.json` + `manifest.json` | `sub2.json` 或其 ZIP 容器；一个 `accounts[]` | 不向客户暴露；属于 Hub adapter 后台履约 |
| 合并规则 | **不能**把 100 个 CPA auth-file 变成一个“多账号 CPA JSON” | 可以把 N 个规范化的 Sub2 account 投影合并为 `accounts[]` | 取决于正式 Hub 文档；当前来源只证明单项 import 路径 |

因此，客户要 100 个时，正确答案不是“前端循环上传 100 次”也不是“硬塞一个不支持的 CPA 大 JSON”，而是：

```text
一个 BulkDelivery（请求 100）
  └─ 100 个 DeliveryItem（每个有资源、校验、状态、账务和幂等记录）
      ├─ CPA：渲染 100 个独立 auth-file → 加密 ZIP + manifest
      └─ Sub2：渲染 100 个 Sub2 account object → 一个 accounts[] artifact

若需直接推送 Hub：
  └─ 一个 Delivery Job → N 个受限、可恢复、可幂等的 Adapter 子操作
```

**“合并”是客户交付物的格式投影；“批量导入”是后台 Job 编排。两者必须分离。**

---

## 2. 术语与数据层级

```text
Identity                一个可识别的授权主体；不可用“某份 JSON”代替。
IdentityEmail           Identity 的邮件地址记录，存标准化邮箱和显示邮箱。
MailboxCredential       只用于邮件读取/OTP 的凭据；不是 Provider 主体凭据。
CredentialRevision      某一身份的密钥材料版本；秘密只存 secret_ref。
SupplyUnit              一次可售/可交付能力单元；带有效期和状态。
Allocation              将 SupplyUnit 独占保留给一个 DeliveryItem 的租约。
DeliveryItem            一个订单中的一个交付单元；一百个订单即一百条。
Artifact                面向客户或 Hub 的格式投影，不是内部事实来源。
ArtifactItem            Artifact 中对应一个 DeliveryItem 的清单行和 content hash。
HubAdapter              面向 Sub2 / CPA / 其他受控交付目标的 provider adapter。
```

邮箱是重要索引，但不是唯一真相：邮箱可变更、同一邮箱可能有多种认证材料，Provider 也可能以内部 subject/account/workspace ID 为主键。因此必须同时保留规范化邮箱与 Provider 标识。

---

## 3. 推荐的规范化数据库模型

所有秘密字段只存 `secret_ref`，由密钥服务返回短时、受审计的解封访问；下列字段均不得存明文 Token、密码或完整 JSON。

### 3.1 身份与邮箱索引

```text
identities(
  id UUID PK,
  provider_code TEXT,
  provider_subject_id TEXT NULL,
  provider_account_id TEXT NULL,
  status TEXT,
  canonical_email_normalized TEXT NULL,
  plan_type TEXT NULL,
  workspace_id UUID NULL,
  created_at, updated_at, version
)

identity_emails(
  id UUID PK,
  identity_id UUID FK,
  email_normalized CITEXT,
  email_display TEXT,
  verified_at TIMESTAMPTZ NULL,
  is_primary BOOLEAN,
  valid_from, valid_to
)
-- UNIQUE(provider_code, email_normalized) WHERE valid_to IS NULL
-- 若 Provider 允许共享邮箱，改为在身份策略层解决，不能无意识覆盖。

mailboxes(
  id UUID PK,
  email_normalized CITEXT UNIQUE,
  provider_code TEXT,
  status TEXT,
  credential_secret_ref TEXT NULL,
  credential_fingerprint TEXT NULL,
  last_verified_at TIMESTAMPTZ NULL
)

identity_mailbox_links(
  identity_id UUID FK,
  mailbox_id UUID FK,
  purpose TEXT,            -- otp_read / recovery / notification
  status TEXT,
  verified_at TIMESTAMPTZ NULL,
  PRIMARY KEY(identity_id, mailbox_id, purpose)
)
```

### 3.2 凭据、资源与交付

```text
credential_revisions(
  id UUID PK,
  identity_id UUID FK,
  kind TEXT,               -- provider_access / provider_refresh / session / id_token
  secret_ref TEXT,
  fingerprint TEXT,
  expires_at TIMESTAMPTZ NULL,
  observed_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ NULL,
  source_job_id UUID NULL
)

supply_units(
  id UUID PK,
  identity_id UUID FK,
  capability_code TEXT,
  status TEXT,             -- verifying / ready / reserved / delivered / expired / quarantined
  effective_from TIMESTAMPTZ,
  expires_at TIMESTAMPTZ,
  quality_snapshot JSONB,
  source_job_id UUID NULL,
  version BIGINT
)

allocations(
  id UUID PK,
  supply_unit_id UUID FK,
  delivery_item_id UUID UNIQUE NULL,
  state TEXT,              -- active / released / uncertain
  lease_until TIMESTAMPTZ,
  version BIGINT
)

delivery_items(
  id UUID PK,
  order_id UUID FK,
  ordinal INT,
  supply_unit_id UUID UNIQUE NULL,
  status TEXT,             -- planned / allocated / rendered / delivered / failed / cancelled / uncertain
  charged_fen BIGINT NOT NULL DEFAULT 0,
  effective_seconds INT NULL,
  artifact_item_id UUID NULL,
  UNIQUE(order_id, ordinal)
)
```

### 3.3 格式投影与投递

```text
artifacts(
  id UUID PK,
  order_id UUID FK,
  target_kind TEXT,        -- customer_download / hub_push
  format TEXT,             -- cpa_zip_v1 / sub2_bundle_v1 / hub_receipt_v1
  version INT,
  storage_ref TEXT,
  content_sha256 TEXT,
  encryption_key_ref TEXT,
  state TEXT,
  created_at, expires_at,
  UNIQUE(order_id, target_kind, format, version)
)

artifact_items(
  id UUID PK,
  artifact_id UUID FK,
  delivery_item_id UUID FK,
  ordinal INT,
  logical_name TEXT,       -- opaque; not raw email
  content_sha256 TEXT,
  render_schema_version TEXT,
  UNIQUE(artifact_id, ordinal),
  UNIQUE(artifact_id, delivery_item_id)
)

adapter_operations(
  id UUID PK,
  hub_id UUID NULL,
  delivery_item_id UUID FK,
  operation TEXT,          -- prepare / import / get / cancel
  idempotency_key TEXT,
  request_digest TEXT,
  external_reference TEXT NULL,
  status TEXT,
  attempt INT,
  result_redacted JSONB,
  UNIQUE(hub_id, operation, idempotency_key)
)
```

### 3.4 必须建立的索引和约束

- `identities(provider_code, provider_subject_id)`：Provider 主体去重；不以 email 取代。
- `identity_emails(email_normalized)`：邮箱查找、邮件凭据关联、导入去重。
- `supply_units(status, expires_at)`：库存和即将过期筛选。
- `delivery_items(order_id, ordinal)`：每一项可审计、可重试。
- `allocations(supply_unit_id)`：活动 allocation 的部分唯一索引，阻止一份资源被两个订单占用。
- `artifact_items(delivery_item_id)`：保证同一版本交付物没有重复项。
- `adapter_operations(hub_id, idempotency_key)`：网络超时重试不会重复导入。

---

## 4. CPA：静态源码观察到的格式与 API 适配

### 4.1 单资源 CPA auth-file

来源项目的 `CpaJson` 包含以下常见字段：

```text
type, account_id, chatgpt_account_id,
email, name,
plan_type, chatgpt_plan_type,
id_token, access_token, refresh_token, session_token,
last_refresh, expired, disabled
```

对其内建校验而言，`access_token` 与 `account_id` 是最低必要字段；`plan_type` 会参与“是否为目标 Workspace 上下文”的策略校验。字段集合是**来源项目的兼容格式**，不是通用 CPA 官方标准。

一个 CPA auth-file 表示一个资源。正确客户交付容器为：

```text
cpa-delivery-<order-public-id>.zip
  manifest.json                 # 不含秘密；有 artifact/version/count/hashes
  accounts/
    item-0001.json              # 1 个 DeliveryItem → 1 个 CPA auth-file
    item-0002.json
    ...
    item-0100.json
```

`manifest.json` 只记录：artifact ID、订单公开 ID、格式版本、生成时间、item ordinal、内容 hash、有效期、总数。不得包含 access token、refresh token、session token 或邮箱明文。文件名使用 `item-0001.json` 或不透明 ID，避免在压缩包索引暴露邮箱。

### 4.2 静态源码观察到的 CPA 管理 API

以下仅记录来源项目的请求形态，**不能代替目标 CPA 服务的正式文档或授权测试**：

| 目的 | 来源项目使用的请求形态 | 应如何在本系统实现 |
|---|---|---|
| 获取授权 URL | `GET {base}/v0/management/codex-auth-url?is_webui=true`，来源同时发送 `Authorization: Bearer` 与 `X-Management-Key` | 封装在内部 Provider adapter；管理 Key 只从 Secret Store 读取；不要将 URL/回调写进客户日志。 |
| 提交 OAuth 回调 | `POST {base}/v0/management/oauth-callback`，JSON 为 provider + redirect URL | 仅在明确授权的受控作业中使用；把 redirect URL 视为秘密，作业日志只记录 hash/状态。 |
| 上传 auth-file | `POST {base}/v0/management/auth-files`，multipart `file`，来源发送 Bearer 管理 Key | 一个 `DeliveryItem` 对应一个 adapter operation；本系统按受限并发调度，不能将 100 个 JSON 拼成未定义的大文件。 |

来源代码存在 `rejectUnauthorized: false` 的 HTTP dispatcher 配置；**本系统禁止复制该行为**。生产 Adapter 必须校验证书、限制出站目标、设超时、记录 request digest、拥有熔断器和 idempotency 策略。

### 4.3 CPA 批量上传策略

CPA 静态上传路径没有展示批量 endpoint，也没有展示可查询的外部 item ID。因此 V1 的保守实现是：

```text
BulkDelivery(100)
  → 创建 100 个 DeliveryItem
  → 每项独立渲染 CPA auth-file（内存短时解封）
  → 每项创建 import operation（item-stable idempotency key）
  → Worker 在 Hub / CPA 限额内并发上传
  → 将结果标记为 succeeded / retryable / uncertain
  → 只有所有要求项达到确定状态才完成订单；部分成功走 partial/人工复核
```

不能因为网络超时就重传一份 auth-file：若目标端没有确认的幂等能力，状态必须先标为 `uncertain`，等待适配器的查询/对账能力或人工确认。

---

## 5. Sub2：聚合 artifact 与管理导入是不同接口

### 5.1 本项目已有的 Sub2 聚合格式

`codex_protocol_login.py` 和 Go 的 `Sub2Document` 均使用：

```json
{
  "accounts": [
    {
      "name": "<display-only>",
      "type": "oauth",
      "platform": "openai",
      "concurrency": 10,
      "credentials": {
        "email": "<identity-email>",
        "access_token": "<secret>",
        "id_token": "<secret-or-empty>",
        "refresh_token": "<secret-or-empty>",
        "organization_id": "<provider-account-or-workspace-id>",
        "plan_type": "team",
        "expires_at": 0
      }
    }
  ],
  "exported_at": "RFC3339 UTC",
  "proxies": []
}
```

这是一种**封装格式**：一个文件内 `accounts[]` 可合并 N 个对象。Python 导出时以小写 email 去重；Go 导入时也以 `credentials.email`（回退 `name`）作为索引，并用 AES-GCM 加密保存原始单个 account JSON。

当前 Go 导出 API 已支持选择多条账户，重新组成一个 `Sub2Document`。因此“客户要 100 个 Sub2”应该生成一个包含 100 个 account object 的 document，而不是让客户下载 100 个独立 Sub2 文件。

### 5.2 来源项目观察到的 Sub2 管理导入

`cpa-protocol/src/upload.ts` 的静态代码向：

```text
POST {sub2Base}/api/v1/admin/accounts/import/codex-session
headers: x-api-key + application/json
body: {
  content: "<one CPA/Codex JSON serialized as string>",
  name: "<email-short-id>",
  group_ids: [...],
  concurrency: 20,
  update_existing: false,
  confirm_mixed_channel_risk: true
}
```

平台侧固定发送 `update_existing: false`。该字段仅为兼容旧版 Hub 契约保留，
客户不能通过 Hub 配置或 API 开启按邮箱覆盖；下载 JSON 后在客户自有 Sub2
中的导入策略不受本平台控制。

该静态实现每次把一个 `cpaJson` 放入 `content`。所以要严格区分：

- **客户拿到 Sub2 artifact**：一个 `accounts[]` 文件，可有 100 条。
- **系统直推一个 Sub2 Hub**：当前证据只支持一项一请求的 adapter operation；由服务端批处理队列负责 100 项，不由浏览器循环。
- **是否存在真正 bulk import API**：未知，必须以对应 Hub 的官方资料和 sandbox 契约测试确认后才能优化。

### 5.3 Sub2 合并规范

合并前每个 DeliveryItem 必须通过：

1. `allocated` 且属于同一订单、同一客户、同一交付版本；
2. `supply_unit.expires_at > now`；临时基线为交付时最多 1h 有效，不可把已过期项并入；
3. 帐号身份唯一：优先 `(provider_code, provider_subject_id)`，其次规范化 email；不能只靠 `name` 去重；
4. 通过格式 renderer 校验，输出对象无未知的明文扩展字段；
5. 按 `delivery_item.ordinal` 稳定排序，避免相同订单的重试输出顺序变化。

合并输出必须有隐式/外部 manifest 对账：`requested_count`、`rendered_count`、每项 item ID、对象 hash、总 artifact hash。不要在 `sub2.json` 根层随意加私有敏感字段；将内部 manifest 独立加密保存，或以 ZIP 包内的独立非秘密文件提供。

---

## 6. 100 个资源的拆分、合并与交付算法

### 6.1 分配阶段：不按文件分配，按 item 分配

```text
创建订单(quantity=100)
  → 事务内创建 100 个 DeliveryItem(planned, ordinal=1..100)
  → 选择 100 个 ready 且未过期的 SupplyUnit
  → FOR UPDATE SKIP LOCKED / 条件更新取得 Allocation
  → 每项绑定一份 SupplyUnit；无法满足时订单进入 waiting_inventory 或 partial
```

禁止“先解密 100 份 JSON，再尝试寻找可用资源”。分配必须先做数据库状态转换，渲染在随后受控 Job 中进行。

### 6.2 CPA 渲染：拆分

```text
for each allocated DeliveryItem in ordinal order:
  short-lived decrypt required credential revisions
  validate canonical identity + account/workspace context + expiry
  render exactly one CPA auth-file
  write encrypted artifact item and SHA-256
  immediately clear plaintext buffers where runtime allows
package all item files + non-secret manifest into encrypted CPA ZIP
```

- 一个 account render 失败不应污染其他 item；订单状态可为 `partial`，但未确认成功项不得捕获货款。
- 不将多个对象放进一个 CPA auth-file，也不把一个 JSON 复制为多个 item。
- ZIP 只是一种**运输容器**，不是 CPA API 语义。

### 6.3 Sub2 渲染：合并

```text
load ordered allocated DeliveryItems
  → render one normalized Sub2 account object per item
  → identity-aware deduplicate
  → create {accounts, exported_at, proxies: []}
  → serialize deterministically
  → attach internal manifest/hash map
  → encrypt as one artifact version
```

一百个 account object 的交付文件可行，但必须有两项未知保护：

- 若目标客户端/Hub 对文件大小或条数有限制，依据已验证的 adapter capability 按**确定性分片**导出，例如 `sub2-part-001.json`；不得猜一个固定 100 是所有 Hub 都能接受。
- 分片属于同一 artifact version 和 manifest；客户重试必须拿到相同分片集合与相同 hash。

### 6.4 直推 Hub：内部扇出，不暴露 N 次写请求

```text
Order -> FulfillmentJob
  -> per-item AdapterOperation(import, idempotency_key=delivery-item stable key)
  -> bounded concurrency by hub policy
  -> reconcile receipts / unknown states
  -> only then capture item charge + publish delivery result
```

用户只看到一个订单和进度，例如 `37/100 delivered, 2 retrying, 1 uncertain`；不应看到 100 次底层请求、密钥或原始错误体。

---

## 7. 邮箱索引与来源关联规则

邮箱索引是正确方向，但需要升级当前 Redis 的“email → 加密 account JSON”模型：

| 当前能力 | 问题 | 新模型 |
|---|---|---|
| `mail:<email>` 保存邮件凭据 | 邮箱凭据与 Provider 身份概念容易混淆 | `mailboxes` + `identity_mailbox_links`，明确 purpose。 |
| `sub2:<email>` 保存加密原始 JSON | 无格式版本、无 item/订单来源、无法多格式并存 | `credential_revisions` + `artifacts/artifact_items`。 |
| 账号表按 email 关联 | email 变化会导致覆盖或孤儿记录 | `identity_id` 为内部稳定主键；email 仅为版本化索引。 |
| 导出时从选中账号重新拼数组 | 可用，但缺少 allocation 与 artifact version | 从 `delivery_items` 的受控快照渲染，输出可审计。 |

### 导入/关联优先级

```text
provider_subject_id + provider_code  (最强)
  → provider_account_id / workspace context
  → verified normalized email
  → 仅在人工确认后才使用 display name / fallback email
```

发现“同邮箱、不同主体”或“同主体、邮箱改变”时，不覆盖原记录：创建 `identity_conflict` 事件，隔离新材料，等待人工合并。合并 identity 是高风险后台操作，必须保留两个来源、凭据版本和审计轨迹。

---

## 8. 适配器契约与 API 使用边界

```text
HubAdapter
  ValidateConfiguration(hub) -> validation
  SnapshotCapacity(hub) -> snapshot
  PrepareDelivery(delivery) -> plan
  ImportItem(operation) -> receipt | retryable | uncertain
  GetOperation(operation) -> receipt | unknown
  CancelUndelivered(operation) -> result

ArtifactRenderer
  RenderCPA(deliveryItem) -> encrypted item file metadata
  RenderSub2(deliveryItems) -> encrypted aggregate metadata

SupplyRepository
  Allocate(order, quantity) -> deliveryItems
  ReleaseUndelivered(order) -> ledger-safe release plan
```

原则：

- 业务服务不拼 CPA/Sub2 HTTP 请求；只有 adapter 拼请求。
- renderer 不知道管理 Key；adapter 不拥有钱包写权限；账本服务不读取 Token。
- 适配器返回的外部 response 先脱敏再写 `result_redacted`；原始敏感响应按最短需要期加密留存或直接丢弃。
- API 版本和能力须存到 `hub_capabilities`，例如 `supports_bulk_import`、`max_items_per_import`、`max_payload_bytes`。未验证即为 `false/null`，不能猜测。

---

## 9. 临时 1h 基线与格式字段的关系

当前系统临时策略规定资源有效期为 1h，但不能篡改或伪造 Provider Token 的 `exp`、CPA `expired` 或 `last_refresh` 字段。

```text
平台交付有效期 = SupplyUnit.expires_at / DeliveryItem.effective_seconds
Provider 凭据有效期 = CredentialRevision.expires_at（来自真实 Provider 材料）
Artifact 访问有效期 = DownloadGrant.expires_at
```

三者必须分别记录：

- DeliveryItem 依据实际可用秒数（最多 3600）结算；
- Provider 令牌更早过期时不可交付；
- artifact 访问 URL 到期只需要重新授权访问，不重新生成资源、不重复扣款；
- 控制器每 1h 是资格评估周期，默认不自动 handover。

来源项目包含兼容性 synthetic token 的代码路径；本系统不得生成或上传合成身份/令牌材料。任何格式 renderer 只能使用已授权且经验证的真实凭据版本。

---

## 10. 当前 `codexflow` 的可复用点与必须替换点

### 可复用

- `Sub2Document { accounts, exported_at, proxies }` 的聚合交付契约；
- Python `export_sub2` 的批量对象生成和 email 去重思路；
- Go 的 AES-GCM 加密保存、Sub2 导入校验、选择多个账号合并导出；
- Team auth 任务产生 `team-sub2.json` 后导入本地索引的流程。

### 必须替换

- 只以 email 作为唯一归属和去重键的逻辑；
- 将 `both` 目标视为“任一端成功即整体成功”的来源实现：新系统必须对 CPA 与 Sub2 的每项交付状态分别对账，不能混合结算；
- 内部导入/导出/作业 API 必须留在 `/admin` Basic Auth 之后（见 `docs/admin-operations-api.md`），迁移前绝不对客户公网或无认证入口开放；客户面不得出现母号、代理、账号池或作业日志。

---

## 11. 实施顺序与验收用例

### 11.1 实施顺序

1. 建 `identities`、邮箱链接、凭据版本、SupplyUnit、Allocation、DeliveryItem、Artifact、AdapterOperation schema；
2. 从现有 `sub2:<email>` 导入为只读 legacy credential revision，生成 fingerprint 和来源审计；
3. 做 `Sub2BundleRenderer`，先只在本地 fixture 输出确定性 `accounts[]` 文件；
4. 做 `CPAArchiveRenderer`，只生成加密 ZIP，不调用任何 CPA；
5. 加订单分配、artifact manifest、授权下载与幂等 take；
6. 引入一个 mock Hub adapter，测试 100 item 的扇出、重试、部分失败和恢复；
7. 只有取得首发 Hub 的正式文档、sandbox 和书面授权后，才实现真实 CPA/Sub2 adapter。

### 11.2 最低验收矩阵

| 场景 | 必须验证 |
|---|---|
| 100 个 Sub2 下载 | 输出一个确定性 `accounts[]` artifact，恰好 100 个唯一 identity；manifest hash 可复核。 |
| 100 个 CPA 下载 | ZIP 恰好 100 个独立 JSON + 一个 manifest；每个 item 对应一个 DeliveryItem；没有共享/重复 secret。 |
| 99 个可用、1 个过期 | 不把过期项合并；订单进入 partial/waiting，未交付项不捕获货款。 |
| 并发订单争抢一个资源 | 只有一个 Allocation 成功；另一个进入等待或失败，绝不双交付。 |
| Hub 请求超时 | operation 进入 uncertain；重试不会盲目再次导入。 |
| 同一 take 重试 | 返回同一 artifact version/hash；不会重新渲染、解密或扣款。 |
| 邮箱变更/冲突 | 不覆盖旧 identity；生成待复核冲突事件。 |
| 资源超过 1h | 不可再分配；已生成 artifact 不因 URL 过期而重算或重复收费。 |

---

## 12. 开发禁止项

- 不把 100 个 CPA JSON 合并成未定义单文件格式；
- 不假设 Sub2 Hub 管理 API 原生支持一个 `accounts[]` 的批量导入；
- 不在浏览器中批量调用管理 API，也不把 Management Key / Hub Key 下发给客户；
- 不用 email、文件名或 `name` 作为唯一强身份主键；
- 不把邮件读取凭据当 Provider 主体凭据；
- 不复制来源项目的禁用证书校验或合成 token 兼容路径；
- 不在网络超时时重复提交未知外部写操作；
- 不让 artifact 文件名、日志、指标或错误响应泄露秘密或未脱敏邮箱。
