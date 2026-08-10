# 03 — 领域模型与 TTL

## 1. 身份

```text
identity_key = (workspace_external_id, canonical_email_normalized)
```

| 字段 | 规则 |
|------|------|
| `workspace_external_id` | JWT `chatgpt_account_id`；缺则 `rejected` |
| `canonical_email_normalized` | `lower(trim(email))`；缺则 `rejected` |
| `provider_subject_id` | 建议改为稳定复合串，例如 `ws + ":" + email`，避免与旧「纯 WS」UQ 冲突；或保留 ws 但依赖新复合 UQ（实现时二选一写死在迁移注释：**采用 `ws + ":" + email`**） |

唯一索引（目标）：

```sql
CREATE UNIQUE INDEX supply_identities_workspace_email_uq
  ON supply_identities (workspace_external_id, canonical_email_normalized)
  WHERE workspace_external_id IS NOT NULL
    AND canonical_email_normalized IS NOT NULL
    AND status <> 'retired';
```

删除：`supply_identities_workspace_global_uq`。

`supply_units_one_sellable_identity_uq` 保持：一 identity 至多一个非 retired unit。

## 2. Redis / secret_ref

| | 旧 | 新 |
|--|----|----|
| secret_ref | `redis:sub2:workspace:<ws>` | `redis:sub2:workspace:<ws>:email:<email_normalized>` |
| Redis hash key | 与 secret_ref 对齐 | 同左 |
| 双读 | — | 读路径：新键 miss 时回落旧 `redis:sub2:workspace:<ws>`（只读）；写路径只写新键 |

常量建议：`sub2PersonSecretRefPrefix` + 拼装函数；废弃纯 WS 写入（迁移窗口结束后可删回落）。

## 3. TTL 锚点

表：

```sql
CREATE TABLE supply_workspace_ttl_anchors (
  workspace_external_id TEXT PRIMARY KEY,
  expires_at TIMESTAMPTZ NOT NULL,
  source_batch_id UUID NULL REFERENCES supply_upload_batches(id),
  source_product_code TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL
);
```

| 事件 | `supply_units.expires_at` | 锚点 |
|------|---------------------------|------|
| 该 WS **第一次**任一成品 `inserted` | = 请求 `service_expires_at`（须未来时） | INSERT 锚点 |
| 同 WS 后续新邮箱 `inserted` | = 锚点 `expires_at` | 不更新锚点；忽略「打成 now+1h」 |
| 同邮箱 `updated` / 售后 PUT | **不变** | 不变 |
| 不同 WS | 独立 | 独立行 |

`quality_snapshot`：

```json
{
  "source": "operator_upload",
  "upload_batch": "...",
  "workspace_id": "...",
  "email": "...",
  "clock_rule": "workspace_ttl_anchor"
}
```

若补号请求的 `service_expires_at` 与锚点不同：**仍继承锚点**（验收 #4）；可在 batch item 明细记 `ttl_inherited=true` 便于审计。

## 4. 补号 / 售后语义

| 场景 | 期望 |
|------|------|
| 同 WS、新邮箱 | 新 identity + 新 unit；TTL = 锚点 |
| 同 WS、同邮箱、指纹变 | update 凭据；TTL pinned |
| 同 WS、同邮箱、指纹同 | duplicate |
| 跨 WS、同邮箱 | 两个 identity |
| 售后 PUT | 只换指纹/secret；不新建 unit；不改 expires_at |

## 5. 健康行

`supply_account_health` 已以 `identity_id` 为 PK。改造后：

- 去掉 `workspace_external_id UNIQUE`（或改为 `(workspace_external_id, email_normalized)` UNIQUE）。
- scan/propagate 按 identity / (ws,email) 加载，不再假设一 WS 一行。

## 6. 货架过滤

`shelf_commerce.go` 等处 `secret_ref LIKE 'redis:sub2:workspace:%'` 在新格式下仍可匹配（新 ref 仍以此前缀开头）。解析函数必须识别 `:email:` 段；旧纯 WS ref 仅迁移窗口可读。
