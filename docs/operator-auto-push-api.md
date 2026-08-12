# 操作人自动推号 API 对接手册

> 日期：2026-08-12  
> 状态：以当前 `main` 代码为准（含 PR #18：供货 `updated` 后 Hub 凭据自动重推、CPA 同名覆盖、公平准入）。  
> 读者：teampro / 操作人客户端 / 外部供货员对接方。  
> 相关文档：[supplier-api.md](./supplier-api.md)、[admin-operations-api.md](./admin-operations-api.md)、[customer-hub-push-scheme.md](./customer-hub-push-scheme.md)、[knowledge/supply-identity-ttl/11-teampro-supply-contract.md](./knowledge/supply-identity-ttl/11-teampro-supply-contract.md)

---

## 0. 一页读懂：谁该调哪套接口

| 调用方 | Key | 能做什么 | 不能做什么 |
|---|---|---|---|
| **普通外部供货员** | `scope=supplier` + `role=operator` | 上传 NDJSON、查本人批次/明细/统计 | 不能 scan / PUT / propagate；不能访问 `/admin/api/*` |
| **可信操作人（teampro）** | `scope=admin` + `role=operator`，绑定固定 `operator_username` | 首供/补号 + 售后全链路（exists/health/scan/PUT/propagate） | 不需要 `role=admin`；不要用 Basic Auth 配到自动化机器 |
| **平台（客户侧自动）** | 无操作人调用 | 客户已推过的账号，在供货 `updated` 后由 `credential_repush` **异步**刷新 Hub | 操作人 **看不到** 重推 job 状态字段；靠客户 Hub / 运维观测 |

**自动推号**在本系统里分两条路径：

1. **库存入库（操作人主动）**：`POST .../uploads` → 账号进入可售库存。  
2. **推到客户 Hub**：  
   - **手动售后**：`scan → PUT → scan → propagate`（仅 admin-scope Key）。  
   - **自动刷新**：同一 `(workspace_id,email)` 再次上传且指纹变化（`updated`）→ 后台队列对**已有 delivery warranty** 做 Sub2 Apply / CPA 同名完整 POST（不经过 propagate）。

```text
首供 / 补号（操作人）
  POST /uploads (NDJSON)
       │
       ├─ inserted  → 新库存；尚未推客户 Hub（等客户购买 take/push 或后续售后）
       ├─ updated   → 换 secret；若客户已有 warranty + 门闩全开 → 后台 auto-repush
       ├─ duplicate → 指纹未变，幂等
       └─ rejected  → 本行失败，其它行可继续

401 售后（仅 teampro / admin-scope）
  health/exists → scan → PUT credentials → scan → propagate
       │
       └─ propagate：把 healthy 账号 Apply 到已交付客户的 Sub2 Hub warranty
```

---

## 1. 认证与 Key

### 1.1 Header（两套接口通用名称）

```http
X-Admin-Token: adm_<token>
```

或：

```http
Authorization: Bearer adm_<token>
```

| 接口族 | 接受的鉴权 |
|---|---|
| `/admin/api/*` | Basic Auth **或** `scope=admin` 的 Admin API Key |
| `/api/supplier/v1/*` | **仅** `scope=supplier` 的 Admin API Key（**拒绝** Basic） |

错误 audience（supplier Key 打 admin，或反过来）→ **`401`**（不是 403）。

### 1.2 由 admin 签发 Key

管理台：`/admin/` → **Admin API**（仅 `admin` 角色可创建）。

```json
{
  "key_name": "teampro-operator-a-20260812",
  "role": "operator",
  "scope": "admin",
  "operator_username": "operator_a"
}
```

| 字段 | 说明 |
|---|---|
| `key_name` | 易读名，必填，≤80 |
| `operator_username` | **调用身份与批次归属**；必须已启用运营账号 |
| `role` | Key 上限；实际权限 = `min(key.role, 绑定账号.role)` |
| `scope` | `admin` 或 `supplier`，创建后不可改；换接口族需重签 |

规则要点：

- 身份只认 Key 绑定的 `operator_username`；query/header/body 伪造无效。  
- 绑定账号停用 / Key 撤销 / 过期 → `401`。  
- teampro Key 轮换必须 **同一** `operator_username`，否则售后 PUT 会因 owner 不匹配 `403`。  
- Token 明文只在创建响应出现一次；禁止进日志、截图、URL、工单。

### 1.3 角色门槛

| 动作 | 最低角色 |
|---|---|
| 上传 uploads | `operator` |
| 只读批次/明细/health/exists/stats | `viewer` |
| scan / PUT / propagate | `operator`（mutate） |
| 签发/撤销 Admin API Key | `admin` |

角色序：`viewer < operator < finance < admin`。

### 1.4 Probe（联调第一步）

```http
GET /admin/api/products
X-Admin-Token: adm_...
```

- admin-scope Key → `200`  
- supplier-scope Key 打此路径 → `401`

---

## 2. 统一错误包

大多数 JSON API：

```json
{
  "error": "人类可读说明",
  "code": "machine_code",
  "status": 400,
  "fields": [],
  "field": "optional",
  "retry_after": 2
}
```

说明：

- `/admin/api/*` 中间件鉴权失败时，可能返回纯文本 `authentication required`（非 JSON）。  
- `429` / `5xx`：按 `Retry-After` 或指数退避，**同一 Idempotency-Key** 重试。  
- `400/401/403/404/413`：先改请求或权限，勿盲重试。

---

## 3. NDJSON 账号对象（上传正文）

`Content-Type: application/x-ndjson`  
**一行一个**完整 team-sub2 account JSON，**不是** `{"accounts":[...]}`。  
可用仓库脚本转换：`examples/supplier_bulk_upload.py`。

### 3.1 最低必填（避免整行 `rejected`）

```json
{
  "credentials": {
    "access_token": "<JWT>",
    "email": "user@example.com",
    "refresh_token": "<optional for upload; required for PUT>",
    "id_token": "<optional>",
    "expires_at": "<optional RFC3339 credential expiry>",
    "plan_type": "<optional>"
  }
}
```

| 字段 | 规则 |
|---|---|
| `credentials.access_token` | 必填；可带 `Bearer `；须为 JWT |
| workspace | **只**从 JWT payload 声明 `https://api.openai.com/auth.chatgpt_account_id` 提取；`organization_id` **不能**代替 |
| `credentials.email` | 建议必填；`lower(trim)`；若 JWT 含 email 必须一致 |
| 身份键 | `(workspace_id, email_normalized)` |
| 指纹 | `SHA-256(access\0refresh\0id)` |

### 3.2 上传结果行状态

| `status` | 含义 |
|---|---|
| `inserted` | 新 `(ws,email)`：新 identity + ready unit；可能创建 WS TTL 锚点 |
| `updated` | 同键、指纹变、且 credential `expires_at` 不早于当前 active → 换 secret，**TTL 不刷新**；可触发 auto-repush |
| `duplicate` | 同键且指纹未变 → 幂等 |
| `rejected` | 缺字段 / JWT 无效 / 邮箱不一致 / **旧令牌回放**（credential 过期早于当前 active）等 |

部分行 `rejected` **不会**拖垮整批合法行。

---

## 4. 接口族 A：Admin 供货与售后（teampro / 操作人）

Base：`https://<host>/admin/api/supply`  
Auth：`scope=admin` Key 或 Basic。

### 4.1 路由总表

| 方法 | 路径 | 角色 | 成功 | 作用 |
|---|---|---|---|---|
| `POST` | `/uploads` | operator+ | `202` | 异步 NDJSON 入库 |
| `GET` | `/uploads` | viewer+ | `200` | 最近批次（handler 固定最多 100） |
| `GET` | `/uploads/{batch_id}` | viewer+ | `200` | 批次进度（**无** items） |
| `GET` | `/uploads/{batch_id}/items` | viewer+ | `200` | 分页逐条结果 |
| `GET` | `/operators/stats` | viewer+ | `200` | 按操作员统计（非 admin 仅本人） |
| `GET` | `/accounts/health` | viewer+ | `200` | 读缓存健康，不打上游 |
| `GET`/`POST` | `/accounts/exists` | viewer+ | `200` | 无副作用存在性探测 |
| `POST` | `/accounts/scan` | operator+ | `200`/`207` | 精确探测上游（上限 5000） |
| `PUT` | `/accounts/{workspace_id}/credentials` | operator+ | `200` | 401 后换 secret |
| `POST` | `/accounts/propagate` | operator+ | `200`/`207` | 将 healthy 账号推到客户 Sub2 Hub warranty |

数据隔离：非 `admin` 角色只能看自己的 `operator_username`；猜别人 `batch_id` → **`404`**（不泄露归属）。

---

### 4.2 `POST /admin/api/supply/uploads` — 首供 / 补号

#### Query / 等价 Header

| 参数 | 必填 | 说明 |
|---|---|---|
| `product_code` | 是 | 或 `X-Product-Code`；已启用且 `fulfillment_kind=sub2_bundle_v1`（如 `team_1h`） |
| `service_expires_at` | 是 | 或 `X-Service-Expires-At`；Team **服务**到期；RFC3339 / `YYYY-MM-DDTHH:mm`；必须晚于现在；首传定 TTL 锚点，补号不刷新锚点 |
| `source_filename` | 否 | 或 `X-Source-Filename`；审计用，默认 `team-sub2.ndjson` |
| `dry_run` | — | **已移除**；传 `1`/`true` → `400` `supply_upload_dry_run_removed` |

#### Headers

| Header | 必填 | 规则 |
|---|---|---|
| `Content-Type` | 是 | 必须 `application/x-ndjson`（否则 `415`） |
| `Idempotency-Key` | 是 | ≤200；同 key+同 payload → 原批次；同 key+不同请求 → `409` |
| `X-Declared-Count` | 是 | 1–10000，须等于实际行数 |
| `X-Declared-Bytes` | 是* | ≥1；缺省时可回落 `Content-Length` |
| `X-Content-SHA256` | 强烈建议 | 64 位小写 hex；若提供必须与 body 一致（代码中可选校验） |
| `Content-Encoding` | 否 | 允许空 / `identity` / `none` / `zstd` |

#### 限制

| 项 | 值 |
|---|---|
| Body | ≤ **256 MiB** |
| 账号行 | 1–**10000**（单车常见 3000） |
| 并发满 | `429` `supply_upload_admission_rejected`，`Retry-After: 2` |
| 并行入库关闭 | `503` `supply_upload_disabled`（`CODEXFLOW_SUPPLY_PARALLEL_INGEST=0`） |

#### 成功 `202`

```http
HTTP/1.1 202 Accepted
Location: /admin/api/supply/uploads/upl_...
Content-Type: application/json
```

```json
{
  "batch": {
    "batch_id": "upl_...",
    "state": "receiving",
    "operator": "operator_a",
    "workspace_ids": [],
    "product_code": "team_1h",
    "source_filename": "team-sub2.ndjson",
    "source_sha256": "",
    "service_expires_at": "2026-08-12T04:00:00Z",
    "total": 0,
    "inserted": 0,
    "updated": 0,
    "duplicates": 0,
    "rejected": 0,
    "declared_count": 3000,
    "received_count": 0,
    "staged_count": 0,
    "processed_count": 0,
    "ready_count": 0,
    "source_bytes": 0,
    "error_code": "",
    "error_message": "",
    "created_at": "2026-08-12T10:00:00Z",
    "updated_at": "2026-08-12T10:00:00Z"
  },
  "location": "/admin/api/supply/uploads/upl_..."
}
```

注意：Admin 批次字段名是 **`operator`**（不是 `operator_username`）。

#### 批次 `state`

`receiving` → `staging` → `processing` → 终态：

- `completed`
- `completed_with_rejections`
- `failed`

**必须**轮询 `GET .../uploads/{batch_id}` 至终态，再拉 `.../items` 写本地账本。

#### curl 示例

```bash
# 假设已生成 team-sub2.ndjson（每行一个 account）
COUNT=$(wc -l < team-sub2.ndjson)
BYTES=$(wc -c < team-sub2.ndjson)
SHA=$(sha256sum team-sub2.ndjson | cut -d' ' -f1)

curl --fail-with-body -X POST \
  -H "X-Admin-Token: ${CODEXFLOW_OPERATOR_TOKEN}" \
  -H 'Content-Type: application/x-ndjson' \
  -H "Idempotency-Key: teampro-20260812-batch-001" \
  -H "X-Declared-Count: ${COUNT}" \
  -H "X-Declared-Bytes: ${BYTES}" \
  -H "X-Content-SHA256: ${SHA}" \
  --data-binary '@team-sub2.ndjson' \
  'https://<host>/admin/api/supply/uploads?product_code=team_1h&service_expires_at=2026-08-12T14%3A00%3A00%2B08%3A00&source_filename=team-sub2.ndjson'
```

#### 错误码（上传）

| HTTP | `code` | 场景 |
|---|---|---|
| 400 | `supply_upload_product_invalid` | 商品无效 |
| 400 | `supply_upload_expiry_invalid` | 到期时间无效/已过 |
| 400 | `supply_upload_idempotency_invalid` | Idempotency-Key 非法 |
| 400 | `supply_upload_file_invalid` | NDJSON/声明数/编码/SHA 不一致等 |
| 400 | `supply_upload_account_limit_exceeded` | >10000 |
| 400 | `supply_upload_dry_run_removed` | 传了 dry_run |
| 403 | `supply_role_required` | 角色不足 |
| 409 | `supply_upload_idempotency_conflict` | 同 key 不同 payload |
| 413 | `supply_upload_payload_too_large` | >256MiB |
| 415 | `supply_upload_protocol_upgrade_required` | 非 ndjson（旧 multipart 已删） |
| 429 | `supply_upload_admission_rejected` | 入库准入满 |
| 503 | `supply_upload_disabled` / `supply_upload_unavailable` | 功能关/基础设施 |

---

### 4.3 `GET /admin/api/supply/uploads`

```http
GET /admin/api/supply/uploads
X-Admin-Token: adm_...
```

```json
{ "batches": [ /* SupplyUploadBatch... 最多 100 */ ] }
```

### 4.4 `GET /admin/api/supply/uploads/{batch_id}`

```json
{ "batch": { /* 进度与计数；不含 items */ } }
```

### 4.5 `GET /admin/api/supply/uploads/{batch_id}/items`

| Query | 默认 | 范围 |
|---|---|---|
| `limit` | 500 | 1–1000 |
| `cursor` | 空 | 上一页 `next_cursor`（item index 十进制字符串） |

```json
{
  "items": [
    {
      "index": 1,
      "workspace_id": "ws_xxx",
      "email": "a@example.com",
      "identity_id": "uuid",
      "supply_unit_id": "uuid",
      "status": "inserted",
      "reject_reason": "",
      "credential_fingerprint": "hex...",
      "ttl_inherited": false,
      "created_at": "2026-08-12T10:00:01Z"
    }
  ],
  "next_cursor": "500"
}
```

teampro 应用 `items` 维护本地 `pushed:{ws}:{email}` 账本。  
**永不**返回 access/refresh/id token 或原始 account JSON。

### 4.6 `GET /admin/api/supply/operators/stats`

```json
{
  "operators": [
    {
      "operator": "operator_a",
      "batches": 3,
      "total": 120,
      "inserted": 100,
      "updated": 5,
      "duplicates": 10,
      "rejected": 5,
      "last_upload_at": "2026-08-12T10:00:00Z"
    }
  ]
}
```

---

### 4.7 `GET /admin/api/supply/accounts/health`

读缓存，**不**探测 ChatGPT。

| Query | 说明 |
|---|---|
| `workspace_id`（可重复） | 过滤；空则最多返回本人拥有的 **5000** 条（新→旧） |

```json
{
  "accounts": [
    {
      "workspace_id": "ws_xxx",
      "email": "a@example.com",
      "state": "healthy",
      "latest_supplier": "operator_a",
      "last_http_status": 200,
      "last_error": "",
      "last_checked_at": "...",
      "last_checked_by": "...",
      "credentials_updated_at": "...",
      "credentials_updated_by": "...",
      "last_propagated_at": "...",
      "updated_at": "..."
    }
  ]
}
```

常见 `state`：`unknown` / `healthy` / `unauthorized` / `manual_review` / `transient` 等。

---

### 4.8 `GET|POST /admin/api/supply/accounts/exists`

无副作用探测库存是否已有该身份。

**GET**

```http
GET /admin/api/supply/accounts/exists?workspace_id=ws_xxx&email=a%40example.com
```

**POST**（`Content-Type: application/json`，未知字段拒绝，body ≤ 8 MiB）

```json
{ "workspace_id": "ws_xxx", "email": "a@example.com" }
```

**成功 `200`**

```json
{
  "exists": true,
  "identity_id": "uuid",
  "unit_id": "uuid",
  "unit_status": "ready",
  "expires_at": "2026-08-12T14:00:00Z",
  "fingerprint": "hex...",
  "secret_ref_present": true
}
```

不存在时仍是 **`200`**：`{"exists":false,"secret_ref_present":false}`（不是 404）。

---

### 4.9 `POST /admin/api/supply/accounts/scan`

精确探测上游；上限 **5000** 账号。

#### Body（三选一解析优先级）

1. 非空 `targets`  
2. `workspace_ids` + 顶层 `email`（每个 WS 展开同一邮箱）  
3. 仅 `workspace_ids`（该 WS 下当前操作员拥有的全部账号）

```json
{
  "targets": [
    { "workspace_id": "ws_001", "email": "a@example.com" },
    { "workspace_id": "ws_001", "email": "b@example.com" }
  ]
}
```

兼容：

```json
{ "workspace_ids": ["ws_001"], "email": "a@example.com" }
```

```json
{ "workspace_ids": ["ws_001"] }
```

#### 成功 `200` 或部分失败 `207`

```json
{
  "accounts": [
    {
      "workspace_id": "ws_001",
      "email": "a@example.com",
      "state": "unauthorized",
      "http_status": 401,
      "message": "...",
      "latest_supplier": "operator_a"
    }
  ],
  "partial": false
}
```

| HTTP | `code` |
|---|---|
| 400 | `supply_scan_account_limit_exceeded` / `supply_account_request_invalid` |
| 403 | `supply_account_forbidden` |

---

### 4.10 `PUT /admin/api/supply/accounts/{workspace_id}/credentials`

401 售后换 secret；**不**改 `identity_id` / `supply_unit_id` / unit `expires_at`。

```http
PUT /admin/api/supply/accounts/ws_001/credentials?email=a%40example.com
Content-Type: application/json
X-Admin-Token: adm_...

{
  "account": {
    "credentials": {
      "access_token": "...",
      "refresh_token": "...",
      "id_token": "...",
      "email": "a@example.com",
      "expires_at": "..."
    }
  },
  "email": "a@example.com"
}
```

规则：

| 规则 | 说明 |
|---|---|
| 定位 | query `email` 优先；可回落 body `email`；两处冲突 → `400` |
| 一致性 | path workspace、JWT workspace、account email 必须一致 |
| 门闩 | 目标须属当前 operator，且健康态为 **unauthorized**（同指纹幂等重试除外） |
| PUT 额外 | `refresh_token` 必填（较 uploads 更严） |
| 成功后 | 健康态 → `unknown`，需再 `scan` 变 `healthy` 才能 `propagate` |

```json
{
  "account": {
    "workspace_id": "ws_001",
    "email": "a@example.com",
    "state": "unknown",
    "updated_at": "..."
  }
}
```

| HTTP | `code` |
|---|---|
| 400 | `supply_credential_email_conflict` / `supply_credential_fields_required` / `supply_account_request_invalid` |
| 403 | `supply_account_forbidden` |
| 404 | `supply_account_not_found` |
| 409 | `supply_account_not_repairable` |
| 413 | `supply_request_too_large` |
| 415 | `unsupported_media_type` |

---

### 4.11 `POST /admin/api/supply/accounts/propagate` — 手动推 Hub

把 **已 healthy** 且完成换密后的账号，推到客户侧已存在的 **Sub2** delivery warranty（Apply OAuth）。  
Body 解析规则与 **scan 相同**；上限 **5000**。

#### 硬门闩

| 门闩 | 要求 |
|---|---|
| 全局 | `CODEXFLOW_HUB_LIVE_PUSH=1`，否则 `409` `hub_live_push_disabled` |
| 账号就绪 | `state==healthy` 且 `credentials_updated_at` 有值，且 `last_checked_at >= credentials_updated_at`，且尚未对当前凭据 propagate |
| Hub | 目标 warranty 对应 hub `live_push_enabled=true`（propagate 路径以 Sub2 为主） |

```json
{
  "accounts": [
    {
      "workspace_id": "ws_001",
      "email": "a@example.com",
      "targets": 1,
      "succeeded": 1,
      "failed": 0,
      "skipped": 0,
      "state": "healthy",
      "message": ""
    }
  ],
  "partial": false
}
```

部分账号失败时可能 **`207`** + `"partial": true`。

---

## 5. 接口族 B：Supplier v1（普通外部供货员）

Base：`https://<host>/api/supplier/v1`  
Auth：**仅** `scope=supplier` Key。

| 方法 | 路径 | 角色 | 成功 |
|---|---|---|---|
| `POST` | `/uploads` | operator+ | `202` |
| `GET` | `/uploads?limit=` | viewer+ | `200`（默认 limit=50，1–200） |
| `GET` | `/uploads/{batch_id}` | viewer+ | `200` |
| `GET` | `/uploads/{batch_id}/items?limit=&cursor=` | viewer+ | `200` |
| `GET` | `/stats` | viewer+ | `200` |

上传请求头 / query / NDJSON / 错误码与 Admin `POST /uploads` **同一套解析**；差异：

| 项 | Supplier | Admin |
|---|---|---|
| Location | `/api/supplier/v1/uploads/{id}` | `/admin/api/supply/uploads/{id}` |
| 批次归属字段 | `operator_username` | `operator` |
| 批次进度字段 | 精简投影（无 declared/received/error 等） | 完整进度 |
| items | 代码返回完整 `SupplyUploadItem`（含 fingerprint / identity_id 等） | 同左 |
| 售后 API | **无** | 有 |

```json
{
  "batch": {
    "batch_id": "upl_...",
    "state": "processing",
    "operator_username": "supplier_a",
    "workspace_ids": [],
    "product_code": "team_1h",
    "source_filename": "team-sub2.ndjson",
    "source_sha256": "...",
    "service_expires_at": "...",
    "total": 0,
    "inserted": 0,
    "updated": 0,
    "duplicates": 0,
    "rejected": 0,
    "created_at": "...",
    "updated_at": "..."
  },
  "location": "/api/supplier/v1/uploads/upl_..."
}
```

```json
{
  "stats": {
    "operator_username": "supplier_a",
    "batches": 3,
    "total": 120,
    "inserted": 100,
    "updated": 5,
    "duplicates": 10,
    "rejected": 5,
    "last_upload_at": "..."
  }
}
```

推荐客户端：`examples/supplier_bulk_upload.py`（环境变量 `CODEXFLOW_SUPPLIER_TOKEN`）。

---

## 6. 自动推号（credential auto-repush）— 操作人侧语义

操作人 **没有**单独的「查询 auto-repush 队列」HTTP API。行为由上传结果 + 平台门闩决定。

### 6.1 何时入队

供货并行入库 finalise 后：

1. 行决策为 **`updated`**（同 identity，新指纹）  
2. Redis secret 已成功持久化  
3. `CODEXFLOW_HUB_CREDENTIAL_REPUSH` 未关闭  
4. `CODEXFLOW_HUB_LIVE_PUSH=1`  
5. 存在未过期 warranty，且：  
   - hub `hub_type ∈ {sub2api, cpa}` 且 `live_push_enabled=true`  
   - 客户 `auto_push_enabled=true`  
   - `auto_repush_on_credential_update=true`  
   - `execution_mode=live`  
   - `hub_connection_id` 匹配  

入队失败只记服务端日志，**不影响**上传批次成功。

### 6.2 Hub 侧动作

| Hub | 动作 |
|---|---|
| Sub2API | `apply-oauth-credentials`（精确 Apply，不新建账号） |
| CPA / CLIProxyAPI | 同名完整 `POST /v0/management/auth-files`（官方同路径覆盖） |

客户关 LivePush / 关 auto-repush 后，未执行的 job 会在 claim 前被标为 `deferred`（gates closed），不会继续推凭据。

### 6.3 与 propagate 的边界

| | `propagate` | auto-repush |
|---|---|---|
| 触发 | 操作人显式 POST | 供货 `updated` 后后台 |
| 典型用途 | 401 售后手动推库 | 客户已买过、Hub 上已有账号的令牌刷新 |
| 操作人可见性 | 响应里逐账号 succeeded/failed | 上传 item=`updated`；无同步 Hub 结果字段 |
| CPA | 不作为 propagate 主路径 | 支持同名覆盖 |

---

## 7. 推荐对接流程（给操作人客户端）

### 7.1 首供一车（最多约 3000）

```text
1. Probe GET /admin/api/products
2. 将 {"accounts":[...]} 转为 NDJSON
3. POST /admin/api/supply/uploads + Idempotency-Key
4. 轮询 GET .../uploads/{id} 至终态
5. 分页 GET .../items 写本地账本 (ws,email,status,fingerprint)
```

### 7.2 补号（同 WS 新邮箱 / 同号换密）

```text
同 7.1；观察 items：
  - 新邮箱 → inserted（新 unit，TTL 继承 WS 锚点）
  - 同键换 token → updated（可能触发 auto-repush）
  - 同指纹 → duplicate
```

### 7.3 401 售后（固定顺序）

```text
1. GET  health 或 exists（可选）
2. POST scan          → 确认 unauthorized
3. PUT  credentials   → state=unknown
4. POST scan          → 必须 healthy 且 checked_at ≥ credentials_updated_at
5. POST propagate     → 要求 CODEXFLOW_HUB_LIVE_PUSH=1
```

禁止跳步；禁止对非 unauthorized 乱 PUT；禁止用 supplier Key 打售后。

### 7.4 容量与代理

| 项 | 限制 |
|---|---:|
| scan / propagate / resolve | 5000 账号/请求 |
| upload 行数 | 10000 |
| upload body | 256 MiB |
| exists/scan/PUT JSON body | 8 MiB |
| Nginx 建议 | `client_max_body_size 258m;` `proxy_read_timeout 120s;` |

---

## 8. 环境门闩（对接前与运维对齐）

| 变量 / 开关 | 操作人影响 |
|---|---|
| `CODEXFLOW_HUB_LIVE_PUSH=1` | propagate 与 auto-repush 总闸；关则 propagate `409`，auto-repush 不入队 |
| `CODEXFLOW_HUB_CREDENTIAL_REPUSH=0` | 关闭自动重推 worker/入队 |
| `CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH=0` | 只关 CPA 重推分支 |
| `CODEXFLOW_SUPPLY_PARALLEL_INGEST=0` | 上传 `503` disabled |
| 客户 Hub `live_push_enabled` | 单连接开关 |
| 客户 `auto_push_enabled` / `auto_repush_on_credential_update` / `execution_mode=live` | auto-repush 入队与 claim 重检 |
| `CODEXFLOW_HUB_ACTIVE_WEIGHT` / `GLOBAL` / `ADMISSION_TIMEOUT` | Hub 推送 in-flight 公平准入（导入 push 与 repush 共用） |

联调时：teampro 自身 Live 可先关；平台 Hub live 未授权时只验证明确报错，不要伪装成功。

---

## 9. 安全红线

1. Token / account JSON / NDJSON 正文禁止进日志、监控、工单、URL。  
2. 外部供货员只发 `scope=supplier`；售后只发绑定固定 operator 的 `scope=admin`+`operator`。  
3. Key 轮换：先新后旧，绑定 `operator_username` 不变。  
4. 跨操作员 `batch_id` / `(ws,email)` 一律按 **404/403** 处理，勿重试撞库。  
5. `updated` ≠ Hub 已推成功；auto-repush 是异步 best-effort。

---

## 10. 快速对照：操作人「自动推号」到底调谁

| 目标 | 调什么 |
|---|---|
| 把成品号送进平台库存 | `POST .../uploads`（Admin 或 Supplier） |
| 查有没有号 / 健康 | `exists` / `health` |
| 号 401 了要换密再推客户 Hub | `scan → PUT → scan → propagate` |
| 客户已买过，供货侧重登换 token 后自动刷 Hub | 再 `POST .../uploads` 得到 `updated`，依赖平台 auto-repush 门闩（无需再调 propagate） |
| 只要上传、不要售后 | `scope=supplier` + Supplier v1 |

更短的 Supplier 专用说明见 [supplier-api.md](./supplier-api.md)；Admin 后台其它（钱包/CDK/作业）见 [admin-operations-api.md](./admin-operations-api.md)。
