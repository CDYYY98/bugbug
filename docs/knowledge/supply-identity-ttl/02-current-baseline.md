# 02 — 改造前代码基线

> 审计日期：2026-08-11  
> 依据：`supply_upload.go`、`store.go`、`supply_account_manual_*.go`、`migrations/012`/`020`/`022`/`025`。  
> 注意：[docs/supply-upload-and-delivery.md](../../supply-upload-and-delivery.md) 仍写「`expires_at = service_expires_at`」——**与代码不符**，以本文件为准。

## 1. 身份唯一约束

| 对象 | 现状 |
|------|------|
| 索引 | `supply_identities_workspace_global_uq` ON `(workspace_external_id)` WHERE NOT NULL（`012_supply_uploads.sql`） |
| 另有 | `supply_identities_provider_subject_active_uq` ON `(provider_code, provider_subject_id)`；上传时 `provider_subject_id = workspace_id`，等效再锁一层 WS |
| 上传查找 | `WHERE workspace_external_id = $1 FOR UPDATE`（`supply_upload.go`） |
| 文件内去重 | `seenWorkspaceIDs` 仅按 WS |
| 邮箱 | 写入 `canonical_email_normalized`，**不是**去重键；同 WS 不同邮箱仍视为同一 identity |

## 2. Unit TTL

| 事件 | 行为 |
|------|------|
| 新 identity `inserted` | `expires_at = now.UTC().Add(1h)`；`quality_snapshot.clock_rule = "first_seen_plus_1h"` |
| 同 identity 指纹变 `updated` | **不**改 `expires_at`（注释：Pinned clock） |
| 表单 `service_expires_at` | 校验未来时；写入 `supply_upload_batches`；**不**写入 unit |
| `first_seen_at` | migration `022`；身份首次入库时间，不是 Team 服务到期锚点 |

客户 take 计费读 **`supply_units.expires_at`**，不读 batch 的 `service_expires_at`。

## 3. Redis secret

| 层 | 方案 |
|----|------|
| 常量 | `sub2WorkspaceSecretRefPrefix = "redis:sub2:workspace:"`（`store.go`） |
| secret_ref | `redis:sub2:workspace:<workspace_id>` |
| Upsert | `UpsertAuthorizedSub2Account(ctx, workspaceID, email, ...)` — email 只进 hash 字段，主键是 WS |
| 后果 | 同 WS 后上传的邮箱会 **覆盖** 前一邮箱密文 |

## 4. 售后 / 健康 API

路由（`server.go`）：

| 方法 | 路径 | 定位键 |
|------|------|--------|
| GET | `/admin/api/supply/accounts/health` | query `workspace_id`（可选过滤） |
| POST | `/admin/api/supply/accounts/scan` | body `workspace_ids[]`；批 ≤20 **WS** |
| PUT | `/admin/api/supply/accounts/{id}/credentials` | `{id}` = **workspace_id** |
| POST | `/admin/api/supply/accounts/propagate` | body `workspace_ids[]` |

`supply_account_health.workspace_external_id TEXT NOT NULL UNIQUE` — 健康行也是一 WS 一行。

## 5. 与商业不一致处（必须修）

1. 纯 WS 唯一 → 同车多成品 = 1 件库存。  
2. `service_expires_at` 不驱动 unit 钟；insert 用 now+1h。  
3. PUT/scan/propagate 无法在同 WS 精确定位某一邮箱。  
4. Redis 同 WS 共用一份 secret。  
5. 缺少 exists / dry_run 供操作台幂等探测。

## 6. 探测（现状可用）

| 方法 | 路径 | 用途 |
|------|------|------|
| GET | `/admin/api/products` | Key 探活（teampro 已用） |
| GET | `/admin/api/supply/accounts/health` | 可选健康列表 |

## 7. 迁移水位

最新已合入：`025_agent_invite_caps.sql`。  
下一步：`026_supply_identity_email_ttl.sql`。  
**无** `workspace_ttl_anchors` / `supply_workspace_ttl_anchors` 表。
