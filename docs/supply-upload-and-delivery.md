# Sub2 账号供货、去重与真实交付

> 日期：2026-08-12
> 状态：对应并行入库 `supply_parallel_*.go`、`supply_upload.go`、`supply_upload_server.go`、`supplier_api.go`、`customer_pickup_fulfillment.go`、`customer_pickup_artifact.go` 与 migrations `012`、`014`、`015`、`026`、`027`、`031`。
> 身份键、TTL 锚定、售后按邮箱及 teampro T-01～T-09 的权威规格见 [knowledge/supply-identity-ttl/](./knowledge/supply-identity-ttl/)，尤其是 [11-teampro-supply-contract.md](./knowledge/supply-identity-ttl/11-teampro-supply-contract.md)。
> 并行入库协议与压测/发布清单见 [knowledge/supply-parallel-ingest/](./knowledge/supply-parallel-ingest/)。
> 安全边界：运营上传的 access/refresh/id token 只保存到 Redis AES-GCM 密文；PostgreSQL、运营响应、审计和日志不得保存或回显 Token 原文。

---

## 1. 完整数据流

```text
运营/teampro 流式上传 NDJSON(+可选 zstd)
  -> 加权准入 / Idempotency-Key
  -> 并行解析校验 + AES-GCM + Redis 版本密文 pipeline
  -> pgx CopyFrom 写入 logged staging
  -> identity hash shard + SKIP LOCKED finaliser
  -> 集合式写入 identity / revision / TTL / unit / upload items
  -> 批次 completed(+rejections) 后账号 ready 可售
  -> 客户 take 使用 FOR UPDATE SKIP LOCKED 原子分配
  -> 按 secret_ref 批量解密并校验真实 Sub2 凭据
  -> 按 Team 剩余服务时间阶梯结算
  -> ready -> reserved -> delivered
```

Redis 是真实凭据仓；PostgreSQL 是批次、身份、库存、分配、订单和账本的事务真相源。二者不能互相替代。

---

## 2. 运营上传 API

### 2.1 管理后台路由与权限

| 方法 | 路径 | 成功 | 用途 |
|---|---|---|---|
| `POST` | `/admin/api/supply/uploads` | `202` | NDJSON 流式接单并异步入库 |
| `GET` | `/admin/api/supply/uploads` | `200` | 最近 100 个上传批次 |
| `GET` | `/admin/api/supply/uploads/{id}` | `200` | 批次进度/状态 |
| `GET` | `/admin/api/supply/uploads/{id}/items` | `200` | 分页逐账号结果 |
| `GET` | `/admin/api/supply/operators/stats` | `200` | 按认证操作员聚合供货量 |

`/admin/api/supply/*` 是内部管理接口，只接受浏览器 Basic Auth 或 `scope=admin` 的 Key。`POST` 要求 `operator+`；三个 `GET` 接口允许 `viewer+`。只有 `admin` 拥有全量视图；operator、finance、viewer 的列表、详情和统计均按本人 `operator_username` 过滤，跨操作员详情返回不泄露归属的 `404`。只有 admin 能创建、查看和撤销 Key。

外部供货使用 `/api/supplier/v1/uploads`、本人批次/详情和 stats，只接受 `scope=supplier` 的 Key；supplier scope 只允许 viewer/operator，并始终按 `operator_username` 过滤本人数据。supplier Key 不能调用 `/admin/api/*`，admin Key 也不能调用 Supplier API；scope 不匹配返回 `401`。完整外部契约见 `docs/supplier-api.md`。

可信 teampro 同时执行首供与 `scan → PUT → scan → propagate`，因此必须使用 `scope=admin + role=operator`、绑定固定 `operator_username` 的 Key。普通外部供货员仍默认 `scope=supplier`，不得为了省事下发 admin scope。

操作员名称取服务端认证得到的 `AdminActor.Username`，响应统一写入 `operator_username`，不接受客户端自行提交的操作员名。批次同时返回去重后的 `workspace_ids`。`created_by` 只表示签发该 Key 的 admin；`key_name` 是易读 Key 名称并复用数据库 `label` 列。migration `014_admin_api_operator_binding.sql` 回填绑定操作员；migration `015_admin_api_credential_scope.sql` 增加非空 `admin|supplier` audience，并将全部历史 Key 保留为 admin scope，不会自动获得外部供货权限。

管理台位置：`/admin/` → **账号供货 / 记录**；左侧上传 team-sub2，右侧查看当前身份允许的操作员统计，下方“上传批次”展示供货员、workspace ID 和逐条结果。

### 2.2 POST 请求

`Content-Type: application/x-ndjson`（可选 `Content-Encoding: zstd`）。旧 multipart 同步 API 已移除，返回 `415 supply_upload_protocol_upgrade_required`。

| 位置 | 字段 | 必填 | 规则 |
|---|---|---|---|
| body | NDJSON lines | 是 | 每行一个 account JSON 对象；未压缩最大 256 MiB；账号数 1–10000 |
| header | `Idempotency-Key` | 是 | 同 key 同 payload 返回原 batch；同 key 不同 payload 返回 `409` |
| header | `X-Declared-Count` | 是 | 声明账号数，必须与实际行数一致 |
| header | `X-Declared-Bytes` | 是 | 声明原始字节数，必须与实际 body 一致 |
| query | `product_code` | 是 | 已启用且 `fulfillment_kind = sub2_bundle_v1` |
| query | `service_expires_at` | 是 | Team 实际服务到期时间，必须晚于当前时间 |
| query | `source_filename` | 否 | 来源文件名 |

成功返回 `202` + `{batch, location}`；客户端轮询 `GET .../{id}` 至 `completed` / `completed_with_rejections` / `failed`，再用 `.../items` 分页对账。

示例：

```bash
COUNT=$(wc -l < team-sub2.ndjson)
BYTES=$(wc -c < team-sub2.ndjson)
SHA256=$(sha256sum team-sub2.ndjson | cut -d' ' -f1)
curl -u '<operator>:<password>' \
  -H 'Content-Type: application/x-ndjson' \
  -H 'Idempotency-Key: operator-a-20260812-001' \
  -H "X-Declared-Count: ${COUNT}" \
  -H "X-Declared-Bytes: ${BYTES}" \
  -H "X-Content-SHA256: ${SHA256}" \
  --data-binary '@team-sub2.ndjson' \
  'https://<host>/admin/api/supply/uploads?product_code=team_1h&service_expires_at=2026-08-12T12%3A00%3A00%2B08%3A00&source_filename=team-sub2.ndjson'
```

`credentials.expires_at` 是凭据/JWT 到期时间，只进入 credential revision 元数据；它不是 Team 商品剩余服务时间。阶梯计费只使用运营人员显式提交的 `service_expires_at`。

Admin `/admin/api/supply/uploads` 与 Supplier `/api/supplier/v1/uploads` 共用同一异步
NDJSON 入库协议；`dry_run` 已移除并返回 `supply_upload_dry_run_removed`。两类接口的差别
只在 scope、操作员隔离和 Supplier 详情的字段脱敏。

### 2.3 workspace_id 解析和去重

每个账号的必填唯一键只能来自：

```text
credentials.access_token
  -> JWT payload
  -> https://api.openai.com/auth
  -> chatgpt_account_id
```

该值写入 `supply_identities.workspace_external_id`；邮箱取 `credentials.email` 并执行 `lower(trim)`。`credentials.organization_id` 与 workspace 不是同一概念，**禁止**用它代替 `chatgpt_account_id`；即使上传 JSON 有 `organization_id`，Token 中缺少合法 `chatgpt_account_id` 时该账号仍必须 `rejected`。

唯一身份和文件内去重键是 `(workspace_id,email)`：同邮箱、不同 workspace 可分别入库；同 workspace、不同邮箱是两个独立供给身份与两个 unit。

当前解析只读取受信运营上传 JWT 的 payload，并不在线调用 Provider 验证 Token 有效性。上传权限、凭据来源和后续可用性检查仍是运营边界的一部分。

### 2.4 单账号结果

| 状态 | 含义 |
|---|---|
| `inserted` | 新 `(workspace_id,email)`；创建 identity、active revision 和一个 `ready` unit；TTL 使用该 WS 首传锚点 |
| `duplicate` | 同复合键且 access/refresh/id token 指纹未变化；不创建第二个库存单元 |
| `updated` | 同复合键但凭据指纹变化；旧 active revision 被撤销，新 revision 生效；unit 与 `expires_at` 均保持不变 |
| `rejected` | 单条 JSON、Token、workspace、邮箱或入库失败；原因写入批次明细，Token 原文不写入原因 |

同 `(workspace_id,email)` 的并发上传通过 PostgreSQL advisory transaction lock 串行化，并由复合唯一索引兜底。`supply_units` 对同一 identity 只允许一个 `status <> 'retired'` 的单元，因此重复上传不会生成可被重复购买的库存。

批次在一个 PostgreSQL 事务内处理，每项使用 savepoint，使坏账号进入 `rejected` 而不阻断其他合法账号。Redis 与 PostgreSQL 不是分布式事务；异常恢复以同一文件重新上传为准，复合身份去重会把状态收敛，而不是产生第二份库存。

### 2.5 响应

创建响应：

```json
{
  "batch": {
    "batch_id": "upl_...",
    "operator_username": "operator_a",
    "workspace_ids": ["workspace-..."],
    "product_code": "team_1h",
    "source_filename": "team-sub2.json",
    "source_sha256": "<64-hex>",
    "service_expires_at": "2026-08-01T04:00:00Z",
    "total": 10,
    "inserted": 7,
    "updated": 1,
    "duplicates": 1,
    "rejected": 1,
    "created_at": "...",
    "updated_at": "..."
  }
}
```

批次列表返回 `{"batches":[<batch>...]}`。详情直接返回：

```json
{
  "batch": {
    "batch_id": "upl_...",
    "operator_username": "operator_a",
    "workspace_ids": ["workspace-..."],
    "product_code": "team_1h",
    "total": 1,
    "inserted": 1,
    "updated": 0,
    "duplicates": 0,
    "rejected": 0
  },
  "items": [
    {
      "index": 1,
      "workspace_id": "workspace-...",
      "email": "account@example.com",
      "identity_id": "<internal-uuid>",
      "supply_unit_id": "<internal-uuid>",
      "status": "inserted",
      "credential_fingerprint": "<64-hex>",
      "created_at": "..."
    }
  ]
}
```

被拒条目可含 `reject_reason`。详情是运营内部接口，仍不得包含 access token、refresh token、id token 或原始 account JSON。

操作员统计返回：

```json
{
  "operators": [
    {
      "operator_username": "operator_a",
      "batches": 3,
      "total": 120,
      "inserted": 100,
      "updated": 5,
      "duplicates": 10,
      "rejected": 5,
      "last_upload_at": "..."
    }
  ]
}
```

---

## 3. 凭据和库存落点

### Redis：真实凭据

逻辑 key：

```text
<CODEXFLOW_REDIS_PREFIX>:sub2:workspace:<workspace_id>:email:<email_normalized>
```

原始 Sub2 account object 存为 AES-GCM 加密的 `account_cipher`，密钥来自 `CODEXFLOW_MASTER_KEY`。服务端引用格式固定为：

```text
redis:sub2:workspace:<workspace_id>:email:<email_normalized>
```

### PostgreSQL：引用与事务状态

- `supply_identities.workspace_external_id`：全局唯一 workspace。
- `supply_credential_revisions(kind='session')`：保存 `secret_ref`、SHA-256 credential fingerprint、凭据过期时间和撤销时间；不保存 Token 原文。
- `supply_units`：按 `product_code` 建立可售单元，`expires_at = service_expires_at`。
- `supply_upload_batches`：文件、操作员、商品、总量和各状态计数。
- `supply_upload_items`：逐条 workspace、内部 identity/unit、状态、拒绝原因和指纹。

`source_sha256` 是上传文件摘要；`credential_fingerprint` 是 access/refresh/id token 的单向组合摘要。二者都用于审计和判重，不能当作凭据使用。

---

## 4. 客户并发购买与真实交付

### 4.1 原子分配

客户执行：

```http
POST /api/customer/pickup/orders/{id}/take
```

库存按最早到期优先选择：

```sql
SELECT ...
FROM supply_units
WHERE capability_code = $product
  AND status = 'ready'
  AND expires_at > $take_time
ORDER BY expires_at, id
FOR UPDATE SKIP LOCKED
LIMIT 1;
```

每个被选单元依次 `ready -> reserved -> delivered`，同时创建 active allocation。数据库唯一索引保证一个 unit 和一个 delivery item 各自至多有一个 active allocation。多个客户同时购买时，锁定中的账号会被其他事务跳过，因此同一 workspace 不会交付给两个客户。

订单是全量交付：请求 `quantity=N` 时必须在同一事务中取得 N 个单元。库存不足返回 `202 waiting_inventory`，整个事务回滚，临时 delivery batch、item、allocation 和 `reserved` 状态都不落库，钱包也不扣款。

### 4.2 secret_ref 校验

分配完成后，交付链读取每个 identity 最新且未撤销的 `kind='session'` revision：

```text
delivery_item
  -> supply_unit.identity_id
  -> active supply_credential_revisions.secret_ref
  -> Redis pipeline 读取并 AES-GCM 解密 account_cipher
```

在任何扣款或交付写入前，服务端逐项确认：

```text
identity.workspace_external_id
  == secret_ref 中的 workspace_id
  == 解密 account 的 access_token JWT chatgpt_account_id
```

还会拒绝缺失凭据、非法 secret_ref、批内重复 workspace 或任何错配。错误只报告 item ordinal，不在响应和日志中回显 Token。

### 4.3 阶梯计费

每个账号在 take 时按剩余 Team 服务时间计费：

```text
remaining_seconds = min(max(service_expires_at - take_time, 0), billing_base_seconds)
item_charge_fen   = round_half_up(unit_price_fen * remaining_seconds / billing_base_seconds)
charged_fen       = sum(item_charge_fen)
released_fen      = quoted_total_fen - charged_fen
```

例如完整 1 小时售价 500 分，提货时剩余 50 分钟：

```text
500 * 3000 / 3600 = 416.666... -> 417 分
```

即实扣 ¥4.17，释放原锁款中的 ¥0.83。`unit_price_fen` 与 `billing_base_seconds` 使用建单时快照，避免运营改价影响已建订单。

### 4.4 真实 Sub2 artifact

成功响应的 `artifact` 不再只是计费元数据；`accounts` 包含客户实际购买的原始 Sub2 account object。结构：

```json
{
  "order_id": "ord_...",
  "product": "team_1h",
  "quantity": 1,
  "requested": 1,
  "fulfillment_kind": "sub2_bundle_v1",
  "base_unit_price_fen": 500,
  "billing_base_seconds": 3600,
  "rounding_mode": "half_up_to_fen",
  "charged_fen": 417,
  "released_fen": 83,
  "generated_at": "...",
  "exported_at": "...",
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
      "expires_at": "...",
      "fulfillment_kind": "sub2_bundle_v1"
    }
  ]
}
```

`accounts` 是敏感交付物，只能返回给订单所属客户。响应必须保持 `Cache-Control: no-store`，前端、反向代理、APM、访问日志和错误日志不得记录 `artifact` 正文。

无 R2 时 `storage_state=inline`。配置 R2 后，take 先写 `pending` 和 outbox；对象以 AES-GCM 密文上传，成功后变为 `ready`，格式/文件名为 `sub2_bundle_v1` / `sub2.json`，下载链接有效期 1 小时。

### 4.5 幂等和回滚

- 首次成功 take 在同一 PostgreSQL 事务内完成凭据校验、钱包 capture/release、ledger、库存、delivery item、take、订单和批次状态。
- 任意一步失败都会回滚；不会出现已扣款但未交付、或已消耗账号但订单未完成。
- 已 `completed` 的订单重复 take 直接读取同一 `customer_pickup_takes.artifact_json`，不重新分配、不重复扣费，也不会换成另一个账号。
- R2 暂时不可用不改变已完成订单的 inline artifact；outbox 可重试上传同一内容。

---

## 5. 运维检查

```sql
-- 最近上传批次及操作员产量
SELECT public_id, operator_username, product_code,
       total_count, inserted_count, updated_count, duplicate_count, rejected_count,
       created_at
FROM supply_upload_batches
ORDER BY created_at DESC
LIMIT 50;

-- 同 identity 只能有一个未 retired 单元
SELECT identity_id, count(*)
FROM supply_units
WHERE status <> 'retired'
GROUP BY identity_id
HAVING count(*) > 1;

-- 可售库存
SELECT capability_code, count(*)
FROM supply_units
WHERE status = 'ready' AND expires_at > now()
GROUP BY capability_code;
```

禁止直接从 Redis、数据库日志、SQL 客户端历史或工单复制 Token。排障应使用 `batch_id`、`workspace_id`、状态、摘要和内部 UUID；确需检查密文解密链时只能在受控服务器上进行，并清理终端记录。
