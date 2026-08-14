# 客户 401 账号修复与单账号领取 API

> 日期：2026-08-14
> 路径：`/api/customer/recoveries`
> 机器可读契约：`docs/openapi-customer-v0.yaml`

## 1. 目标

客户已经购买并交付的账号出现 401 后，不需要重新下载整张订单，也不会
立刻把账号放回公共库存。修复成功后，客户通过 API 只领取这个 401 账号的
新版本 Sub2 JSON。

本接口只负责“查询修复状态”和“领取新凭据”。Hub 自动重推是独立流程：
Hub 重推尚未完成或最终失败，不影响已形成的新凭据进入 `claimable`。

## 2. 鉴权与通用约束

服务端调用二选一：

```http
X-Customer-Token: cfk_...
```

```http
Authorization: Bearer cfk_...
```

通用响应头：

```http
Cache-Control: no-store
Vary: Cookie, Authorization, X-Customer-Token
```

客户 Token、恢复票据和领取到的 JSON 都是敏感数据，不得写入浏览器
LocalStorage、公开仓库、URL 查询参数、反向代理 access log 或 APM 正文。

## 3. 查询修复记录

```http
GET /api/customer/recoveries?state=claimable&before_id=<recovery_id>&limit=50
X-Customer-Token: cfk_...
```

参数：

| 参数 | 必填 | 规则 |
|---|---|---|
| `state` | 否 | `repairing` / `claimable` / `claimed` / `manual_review` / `expired` |
| `before_id` | 否 | 上一页返回的 `next_before_id` |
| `limit` | 否 | 1–100，默认 50 |

响应示例：

```json
{
  "recoveries": [
    {
      "recovery_id": "rec_01k2claimable",
      "order_id": "cus_example",
      "workspace_id": "workspace_example",
      "product": "team-sub2-1h",
      "item_ordinal": 2,
      "delivery_status": "claimable",
      "credential_version": 2,
      "detected_at": "2026-08-14T10:00:00Z",
      "claimable_at": "2026-08-14T10:02:00Z",
      "recovery_expires_at": "2026-08-14T10:50:00Z",
      "claim_url": "/api/customer/recoveries/rec_01k2claimable/claim",
      "claim_ticket": "rct_example_one_time_secret",
      "claim_expires_at": "2026-08-14T10:50:00Z"
    },
    {
      "recovery_id": "rec_01k2repairing",
      "order_id": "cus_example",
      "workspace_id": "workspace_waiting",
      "product": "team-sub2-1h",
      "item_ordinal": 4,
      "delivery_status": "repairing",
      "detected_at": "2026-08-14T10:01:00Z",
      "recovery_expires_at": "2026-08-14T10:48:00Z"
    }
  ],
  "next_before_id": null,
  "limit": 50
}
```

只有 `claimable` 记录返回 `claim_url`、`claim_ticket` 和
`claim_expires_at`。`repairing` 不得提前暴露旧凭据或票据。

## 4. 领取单账号 JSON

```http
POST /api/customer/recoveries/rec_01k2claimable/claim
X-Customer-Token: cfk_...
X-Recovery-Ticket: rct_example_one_time_secret
Idempotency-Key: 2bcc719d-8085-4d1e-a4c4-3aee06a92c19
Accept: application/json
```

请求无 body，不需要 `Content-Type`。成功返回可直接导入的标准 Sub2 JSON，
并且只含该恢复记录对应的一个账号：

```http
HTTP/1.1 200 OK
Content-Type: application/json; charset=utf-8
Content-Disposition: attachment; filename="sub2-recovery-rec_01k2claimable-v2.json"
Cache-Control: no-store, private
X-Recovery-ID: rec_01k2claimable
X-Credential-Version: 2
X-Content-SHA256: <response-body-sha256>
```

```json
{
  "accounts": [
    {
      "type": "oauth",
      "platform": "openai",
      "credentials": {
        "access_token": "<repaired-secret>",
        "refresh_token": "<repaired-secret>",
        "id_token": "<repaired-secret>",
        "email": "account@example.com"
      }
    }
  ],
  "exported_at": "2026-08-14T10:03:00Z",
  "proxies": []
}
```

`credential_version` 放在 `X-Credential-Version`，不加入 JSON 顶层，保证
Sub2 文件仍严格只有 `accounts`、`exported_at`、`proxies` 三个字段。

## 5. 一次性与幂等

- 票据最长有效 1 小时，但绝不会晚于 `recovery_expires_at`；它绑定客户组织、
  恢复记录、账号、凭据指纹和 `credential_version`。
- 每次 GET 会轮换新票据；同一恢复记录最多保留 3 张未消费票据，较旧票据会失效，
  因此拿到 `claimable` 后应立即 POST。
- 成功领取后当前票据被消费，其余未消费票据同时失效，恢复记录变为 `claimed`。
- 同一网络请求重试必须复用原 `X-Recovery-Ticket` 和同一个 `Idempotency-Key`；
  在首次成功后的 10 分钟内（且不超过 `recovery_expires_at`），服务端从加密快照返回
  字节完全相同的 JSON、`credential_version` 和 `X-Content-SHA256`，不得二次消费。
- 超过上述幂等重放窗口后，已领取记录返回 `409`，客户端不得把它当成新的领取请求。
- 同一 key 用于不同恢复记录或不同领取语义时返回 `409`。
- 票据过期、重放、凭据版本已经被更新或记录不再 `claimable` 时返回
  `409`；客户端重新 GET 获取当前状态和新票据。
- Redis/凭据存储不可用、JSON 无法校验或响应尚未生成成功时，不消费票据。

## 6. 错误码

错误体沿用客户 API 统一结构：

```json
{
  "error": "恢复记录当前不可领取",
  "code": "recovery_not_claimable",
  "status": 409,
  "fields": []
}
```

| HTTP | `code` | 处理 |
|---|---|---|
| `400` | `recovery_query_invalid` | 修正 `state`、`before_id` 或 `limit` |
| `400` | `recovery_ticket_required` | 补 `X-Recovery-Ticket` |
| `400` | `idempotency_key_required` | 补 `Idempotency-Key` |
| `400` | `idempotency_key_invalid` | `Idempotency-Key` 长度必须为 8–256 个字符 |
| `401` | `unauthorized` | Token 无效、过期或已撤销；重新鉴权 |
| `404` | `recovery_not_found` | 记录不存在或不属于当前组织 |
| `409` | `recovery_not_claimable` | 仍在修复、已领取、需人工处理或已过期 |
| `409` | `recovery_ticket_invalid` | 票据过期、重放、被替代或绑定版本不一致；重新 GET |
| `409` | `idempotency_conflict` | 同一 key 被用于不同领取语义 |
| `422` | `recovery_payload_invalid` | 当前凭据不能组成合法单账号 Sub2；票据未消费，操作员修正凭据后可重试 |
| `429` | `rate_limited` | 按 `Retry-After` 退避 |
| `503` | `recovery_store_unavailable` | 凭据存储暂不可用；票据未消费，稍后重试 |

## 7. 客户轮询建议

```text
每 30–60 秒 GET recoveries?limit=100
  ├─ repairing  → 继续等待，不调用 claim
  ├─ claimable  → 保存 ticket，立即 POST claim
  ├─ 409        → 丢弃旧 ticket，重新 GET
  └─ 429/503    → 按 Retry-After 或指数退避
```

领取接口只返回发生 401 且已经修复的单个账号，不会把订单里的其他正常
账号一起下载。原订单下载接口继续保持兼容，客户可以独立迁移到 recovery
API，不需要修改现有下单和计费流程。
