# 04 — API 契约

> 日期订正：2026-08-12  
> 状态：并行 NDJSON 异步入库为**当前权威契约**。下文若与历史 multipart/`dry_run` 叙述冲突，以本节与
> [`11-teampro-supply-contract.md`](11-teampro-supply-contract.md)、
> [`../supply-parallel-ingest/README.md`](../supply-parallel-ingest/README.md)、
> `docs/supply-upload-and-delivery.md` 为准。

鉴权不变：Basic 或 `X-Admin-Token`（`scope=admin`）；POST uploads 需 `operator+`。普通外部供货仍走 `/api/supplier/v1/*` 和 `scope=supplier`；需要完整售后链的可信 teampro 必须使用绑定固定操作员的 `scope=admin + role=operator` Key。

## 1. 首供 / 补号：`POST /admin/api/supply/uploads`

`Content-Type: application/x-ndjson`（可选 `Content-Encoding: zstd`）。旧 multipart 同步 API 已移除，返回 `415 supply_upload_protocol_upgrade_required`。

| 请求项 | 规则 |
|------|------|
| Body | 每行一个 team-sub2 account object；accounts 1–10000；原始 body 最大 **256 MiB**；至少支持 3000 账号 |
| `Idempotency-Key` | 必填；同 key 同 payload 返回原批次；同 key 不同请求 `409` |
| `X-Declared-Count` / `X-Declared-Bytes` / `X-Content-SHA256` | 必填，与实际 body 一致 |
| `product_code` query | 已启用且 `fulfillment_kind = sub2_bundle_v1` |
| `service_expires_at` query | 必填、未来时；**首传定锚**；补号不刷新锚点 |
| `source_filename` query | 建议；仅审计元数据 |
| 成功 | `202` + `{batch, location}`；必须轮询至终态 |
| `dry_run` | **已移除**；传入返回 `supply_upload_dry_run_removed` |

单账号结果语义（目标）：

| 状态 | 含义 |
|------|------|
| `inserted` | 新 `(ws,email)`；新 identity + ready unit；TTL=锚点（可能本条创建锚点） |
| `duplicate` | 同键且指纹未变 |
| `updated` | 同键指纹变且 credential `expires_at` 不早于当前 active；换 secret；TTL pinned |
| `rejected` | 缺 ws/email/JWT，或旧凭据回放（credential `expires_at` 早于当前 active）等 |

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

{"account": { /* sub2 account object */ }, "email": "user@example.com"}
```

规则：

- 定位优先使用 query `email`；query 缺失时可回落 body `email`。两处同时存在但不一致时拒绝请求。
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

以及 `workspace_ids + email`（对每个 workspace 展开同一邮箱）。账号数上限 5000。

## 5. 废弃说明

| 历史契约 | 现状 |
|---|---|
| multipart `file` + `201` 同步完成 | 已移除；用 NDJSON + `202` 轮询 |
| uploads `dry_run` | 已移除；隔离环境用真实小批次 + 唯一 Idempotency-Key |
| body / 文件 64 MiB | 现行为 **256 MiB** NDJSON body |
