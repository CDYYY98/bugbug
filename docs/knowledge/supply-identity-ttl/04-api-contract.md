# 04 — API 契约

鉴权不变：Basic 或 `X-Admin-Token`（`scope=admin`）；POST uploads 需 `operator+`。

## 1. 首供 / 补号：`POST /admin/api/supply/uploads`

| 字段 | 规则 |
|------|------|
| `file` | team-sub2 JSON；accounts 1–10000 |
| `product_code` | 已启用且 `fulfillment_kind = sub2_bundle_v1` |
| `service_expires_at` | 必填、未来时；**首传定锚**；补号不刷新锚点 |
| `dry_run` | form `dry_run=true` 或 query `dry_run=1`；不写 PG/Redis；返回将产生的 inserted/duplicate/updated/rejected |

单账号结果语义（目标）：

| 状态 | 含义 |
|------|------|
| `inserted` | 新 `(ws,email)`；新 identity + ready unit；TTL=锚点（可能本条创建锚点） |
| `duplicate` | 同键且指纹未变 |
| `updated` | 同键指纹变；换 secret；TTL pinned |
| `rejected` | 缺 ws/email/JWT 等 |

批次响应继续回显 `service_expires_at`；明细建议增加 `ttl_inherited`（bool）。

## 2. Exists：`GET|POST /admin/api/supply/accounts/exists`

```json
// POST body 或 GET query
{ "workspace_id": "...", "email": "a@x.com" }
```

响应：

```json
{
  "exists": true,
  "identity_id": "...",
  "unit_id": "...",
  "unit_status": "ready",
  "expires_at": "2026-08-11T12:00:00Z",
  "fingerprint": "hex...",
  "secret_ref_present": true
}
```

不存在：`exists=false`，其余可空；HTTP 200。

## 3. 售后 PUT

```http
PUT /admin/api/supply/accounts/{workspace_id}/credentials?email=user@example.com
Content-Type: application/json

{"account": { /* sub2 account object */ }}
```

规则：

- `email` query **必填**（改造完成后；过渡期：若 WS 下仅 1 个非 retired identity 可省略并打 deprecate 日志）。
- Body account 的 JWT ws 与 path 一致；邮箱与 query 一致。
- 须已 401（现有手册门闩保留）。
- 换指纹；**不**改 unit `expires_at`。

## 4. scan / propagate

```json
{
  "targets": [
    {"workspace_id": "...", "email": "a@x.com"},
    {"workspace_id": "...", "email": "b@x.com"}
  ]
}
```

兼容：

```json
{ "workspace_ids": ["ws-1", "ws-2"] }
```

表示各 WS 下 **全部** owned accounts。批限制：**账号数 ≤50**（不再按「20 车」理解）。

门闩（保持）：

```text
scan → 确认 401
PUT credentials?email=
scan → 确认 healthy
POST propagate
```

- 更新后禁止立刻 propagate。  
- propagate 只推 healthy；partial → 207。  
- 操作台 aftercare **一任务一邮箱**。

## 5. 二期（不挡联调）

| API | 用途 |
|-----|------|
| `GET /admin/api/supply/inventory/levels?product_code=team_1h` | ready/reserved 水位 |
| 批量 PUT credentials | 一次多邮箱，仍逐条校验 401 |

## 6. 探活（不变）

`GET /admin/api/products` — teampro Probe 继续用。
