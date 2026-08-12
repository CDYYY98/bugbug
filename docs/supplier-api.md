# 供货员专用 API（Supplier API v1）

> 日期：2026-08-11
> 用途：供货员用绑定到本人账号、且 `scope=supplier` 的 Admin API Key 上传 team-sub2 文件，并且只查看自己的上传批次、明细和统计。  
> 边界：这是 `/api/supplier/v1/*` 外部供货接口，不是 `/admin/api/supply/*` 内部管理接口；两者都执行本人隔离，只有 admin 身份拥有全量视图。
> teampro 例外：需要 scan / PUT / propagate 售后链的可信 teampro 不是“只上传供货员”，应使用绑定固定 operator 的 `scope=admin + role=operator` Key；不要把 supplier Key 当售后 Key。

---

## 1. 认证与身份

每个 Key 必须由 `admin` 在 `/admin/` → **Admin API** 创建，填写易读且必填的 `key_name`，绑定一个已启用的 `operator_username`，并明确选择 `scope=supplier`。外部供货不得发放 `admin` scope Key。

创建请求示例：

```json
{
  "key_name": "supplier-a-upload",
  "role": "operator",
  "scope": "supplier",
  "operator_username": "supplier_a"
}
```

`supplier` scope 只允许 `viewer` 或 `operator` role。`viewer` 只能查询自己的批次和统计；`operator` 可以查询并上传。

请求支持：

```http
X-Admin-Token: adm_<redacted>
```

也支持：

```http
Authorization: Bearer adm_<redacted>
```

Supplier API **不接受 Basic Auth**。Token 不得放在 URL、文件名、日志、截图或错误工单中。

服务端身份完全来自 Key 绑定的 `operator_username`：

- query、header 或 NDJSON 中即使伪造 `operator` 或 `operator_username` 也不会改变批次归属；
- Key 的有效权限是 Key role 与绑定运营账号 role 的较低者；
- 绑定账号被停用，或 Key 失效、过期、撤销后，接口返回 `401`；
- `POST` 上传要求 `operator` 或更高角色；三个只读接口允许 `viewer` 或更高角色。

Scope 是强制的 token audience，不是普通标签：

- `supplier` scope 只能访问 `/api/supplier/v1/*`，调用 `/admin/api/*` 返回 `401`；
- `admin` scope 只能访问 `/admin/api/*`，调用 `/api/supplier/v1/*` 返回 `401`；
- migration `015_admin_api_credential_scope.sql` 将历史 Key 统一保留为 `scope=admin`，历史 Key 不会自动获得外部供货权限；必须另行签发 supplier scope Key；
- Scope 创建后不能通过请求参数切换；需要换接口族时应撤销旧 Key 并签发正确 scope 的新 Key。

Supplier Key 轮换也采用先新后旧：为同一个 `operator_username` 签发新 supplier Key → 新 Key 在隔离库存上传一个测试批次并查询本人记录 → 切换调用方 → 确认新 prefix 已使用 → 最后撤销旧 Key。绑定操作员变化会改变批次归属，不属于普通 Key 轮换。

Supplier API 始终按当前 `operator_username` 隔离数据。

---

## 2. 五个路由

| 方法 | 路径 | 权限 | 成功 | 作用 |
|---|---|---|---|---|
| `POST` | `/api/supplier/v1/uploads` | `operator+` | `202` | 接收 NDJSON 流并创建异步入库批次 |
| `GET` | `/api/supplier/v1/uploads?limit=50` | `viewer+` | `200` | 查看自己的最近上传批次；`limit` 默认 50，范围 1–200 |
| `GET` | `/api/supplier/v1/uploads/{batch_id}` | `viewer+` | `200` | 查看自己的指定批次和进度 |
| `GET` | `/api/supplier/v1/uploads/{batch_id}/items` | `viewer+` | `200` | 分页查看逐条结果；`limit` 1–1000 |
| `GET` | `/api/supplier/v1/stats` | `viewer+` | `200` | 查看自己的累计供货统计 |

数据隔离规则：

- 列表、详情和统计的 SQL 都强制带当前 `operator_username`；
- 查询别人的 `batch_id` 返回不泄露归属信息的 `404`；
- Supplier API 不提供跨操作员筛选参数；
- supplier scope Key 调用旧的全量供货查询接口会返回 `401`，不能通过更换 URL 绕过本人隔离；
- 管理员后台 `/admin/` → **账号供货 / 记录** 中，只有 admin 账号或 admin-role 的内部管理 Key 可查看全量批次和各操作员统计；非 admin 的内部账号同样只看本人。对应接口是 `/admin/api/supply/uploads`、`/admin/api/supply/uploads/{id}` 和 `/admin/api/supply/operators/stats`。

---

## 3. 上传请求

`POST /api/supplier/v1/uploads` 使用 `application/x-ndjson`：

| 请求项 | 必填 | 规则 |
|---|---|---|
| Body | 是 | 每行一个 team-sub2 account object；1–10000 行；原始 body 最大 256 MiB |
| `Content-Type` | 是 | 固定为 `application/x-ndjson` |
| `Idempotency-Key` | 是 | 稳定请求键；同请求重试返回原批次，不同请求复用返回 `409` |
| `X-Declared-Count` | 是 | NDJSON 行数 |
| `X-Declared-Bytes` | 是 | 原始 body 字节数 |
| `X-Content-SHA256` | 是 | 原始 body 的小写十六进制 SHA-256 |
| `product_code` query | 是 | 已启用且 `fulfillment_kind=sub2_bundle_v1` 的商品代码 |
| `service_expires_at` query | 是 | Team 实际服务到期时间；必须晚于当前时间；RFC3339 或 `YYYY-MM-DDTHH:mm` |
| `source_filename` query | 否 | 安全审计文件名，不参与账号解析 |

标准导出 JSON 的 `accounts` 必须为数组，数量为 1–10000；调用方先将数组逐项编码成
NDJSON。`credentials.expires_at` 是凭据到期时间，不是 Team 商品剩余服务时间；阶梯计费
只使用调用方提交的 `service_expires_at`。异步端点不支持 `dry_run`。

### `(workspace_id,email)` 与去重

每个账号的唯一键只从以下位置提取：

```text
credentials.access_token
  -> JWT payload
  -> https://api.openai.com/auth.chatgpt_account_id
```

- `workspace_id` 或 `credentials.email` 缺失/无效时该条进入 `rejected`；
- `credentials.organization_id` 不能代替 workspace；
- 邮箱执行 `lower(trim)`，复合身份键为 `(workspace_id,email)`；
- 同邮箱、不同 workspace 可分别入库；同 workspace、不同邮箱分别创建 unit；
- 同复合键重复上传只会得到 `duplicate` 或 `updated`，不会生成可重复购买的第二份库存；
- 并发上传由复合身份事务锁和唯一索引共同兜底。

上传结果状态：`inserted`、`updated`、`duplicate`、`rejected`。部分条目被拒不会阻止合法条目进入同一批次。

---

## 4. 请求与响应示例

### 4.1 curl 上传

推荐直接使用第 6 节 Python 客户端。以下 curl 示例假设已经安全生成
`team-sub2.ndjson`，并先计算元数据：

```bash
read -rsp 'Supplier API token: ' CODEXFLOW_SUPPLIER_TOKEN
echo
export CODEXFLOW_SUPPLIER_TOKEN
COUNT=$(wc -l < team-sub2.ndjson)
BYTES=$(wc -c < team-sub2.ndjson)
SHA256=$(sha256sum team-sub2.ndjson | cut -d' ' -f1)

curl --fail-with-body \
  -H "X-Admin-Token: ${CODEXFLOW_SUPPLIER_TOKEN}" \
  -H 'Content-Type: application/x-ndjson' \
  -H 'Idempotency-Key: supplier-a-20260812-001' \
  -H "X-Declared-Count: ${COUNT}" \
  -H "X-Declared-Bytes: ${BYTES}" \
  -H "X-Content-SHA256: ${SHA256}" \
  --data-binary '@team-sub2.ndjson' \
  'https://<host>/api/supplier/v1/uploads?product_code=team_1h&service_expires_at=2026-08-12T12%3A00%3A00%2B08%3A00&source_filename=team-sub2.ndjson'

unset CODEXFLOW_SUPPLIER_TOKEN
```

成功接单返回 `202` 和 `Location`；此时批次通常仍为 `accepted` 或处理中，必须轮询至终态：

```json
{
  "batch": {
    "batch_id": "upl_...",
    "operator_username": "supplier_a",
    "product_code": "team_1h",
    "source_filename": "team-sub2.json",
    "source_sha256": "<64-hex>",
    "service_expires_at": "2026-08-01T04:00:00Z",
    "state": "accepted",
    "total": 0,
    "created_at": "...",
    "updated_at": "..."
  },
  "location": "/api/supplier/v1/uploads/upl_..."
}
```

### 4.2 curl 查询本人记录

```bash
curl --fail-with-body \
  -H "X-Admin-Token: ${CODEXFLOW_SUPPLIER_TOKEN}" \
  'https://<host>/api/supplier/v1/uploads?limit=50'

curl --fail-with-body \
  -H "X-Admin-Token: ${CODEXFLOW_SUPPLIER_TOKEN}" \
  'https://<host>/api/supplier/v1/uploads/upl_<batch_id>'

curl --fail-with-body \
  -H "X-Admin-Token: ${CODEXFLOW_SUPPLIER_TOKEN}" \
  'https://<host>/api/supplier/v1/uploads/upl_<batch_id>/items?limit=500'

curl --fail-with-body \
  -H "X-Admin-Token: ${CODEXFLOW_SUPPLIER_TOKEN}" \
  'https://<host>/api/supplier/v1/stats'
```

批次响应结构为 `{"batch": {...}}`；逐条接口返回
`{"items":[...],"next_cursor":"..."}`。Supplier API 的 item 只包含：

```text
index / workspace_id / email / status / reject_reason / created_at
```

它不会返回 access/refresh/id token、原始 account JSON、`identity_id`、`supply_unit_id` 或 `credential_fingerprint`。

统计响应：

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

---

## 5. 状态码

| 状态码 | 含义 |
|---|---|
| `200` | 列表、批次、逐条结果或统计成功 |
| `202` | NDJSON 请求已接收并创建异步批次 |
| `400` | 元数据、NDJSON、商品、到期时间、行数或 `limit` 无效 |
| `401` | Token 缺失、无效、过期、撤销、绑定操作员已停用，或 Key scope 与接口族不匹配 |
| `403` | Token 有效，但 role 不满足当前动作 |
| `404` | 批次不存在，或该批次不属于当前操作员 |
| `409` | Idempotency-Key 已用于不同请求 |
| `413` | NDJSON body 超过 256 MiB，或反向代理/CDN 配置了更小上限 |
| `415` | Content-Type 不是 `application/x-ndjson`；旧 multipart 协议已移除 |
| `429` | 入库并发准入已满；按 `Retry-After` 使用相同 Idempotency-Key 重试 |
| `503` | Supplier API、PostgreSQL、Redis/Store 或查询基础设施暂时不可用；不回显内部错误 |

`429` 和 `5xx` 可按指数退避重试；`400/401/403/404/413` 应先修正请求或账号状态，不应盲目重试。

---

## 6. Python 批量上传客户端

脚本：`examples/supplier_bulk_upload.py`。它只应接收 supplier scope Key，Header 仍为 `X-Admin-Token`；不要把 admin scope Key 放入供货员机器。依赖项目现有 `requests>=2.32,<3`：

```bash
python -m pip install -r requirements.txt

read -rsp 'Supplier API token: ' CODEXFLOW_SUPPLIER_TOKEN
echo
export CODEXFLOW_SUPPLIER_TOKEN

python examples/supplier_bulk_upload.py \
  --base-url 'https://<host>' \
  --product-code team_1h \
  --service-expires-at '2026-08-01T12:00:00+08:00' \
  --retries 3 \
  --continue-on-error \
  'uploads/*.json'

unset CODEXFLOW_SUPPLIER_TOKEN
```

客户端行为：

- 支持多个文件、目录和 glob；
- 上传前检查 UTF-8 JSON 和 1–10000 条 `accounts`，在内存中编码 NDJSON 并校验 256 MiB；
- 使用 supplier scope Key 和 `X-Admin-Token`，连接/读取超时分别默认 10/180 秒；大包链路的代理读取超时应至少为 120 秒；
- 对连接错误、超时、`429/500/502/503/504` 进行指数退避重试；
- 用 product、服务到期时间和 body SHA-256 生成稳定 Idempotency-Key；
- `202` 后轮询批次至 `completed`、`completed_with_rejections` 或 `failed`；
- 默认遇错停止；`--continue-on-error` 可继续处理剩余文件，最终仍返回非零退出码；
- 只输出文件名、批次号和数量，不输出 Token、请求头、账号 JSON、workspace 或凭据内容。

脚本也提供 `--token` 参数，但该参数可能出现在 shell history 或进程列表中；生产环境应优先使用 `CODEXFLOW_SUPPLIER_TOKEN` 环境变量或受控 secret 注入。若错误传入 admin scope Key，Supplier API 会返回 `401`，客户端不会自动降级到 `/admin/api/*`。
