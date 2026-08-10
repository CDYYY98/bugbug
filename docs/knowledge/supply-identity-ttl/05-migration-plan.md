# 05 — 迁移计划（026）

文件：`migrations/026_supply_identity_email_ttl.sql`（名称可微调，序号必须 `026`）。

## 1. Schema 变更清单

1. 创建 `supply_workspace_ttl_anchors`（见 `03-domain-and-ttl.md`）。
2. 创建 `supply_identities_workspace_email_uq`（ws + email，非 retired）。
3. 调整 `provider_subject_id`：新写入使用 `ws + ":" + email`；旧行迁写时一并更新。
4. 放宽/替换 `supply_identities_provider_subject_active_uq` 与旧纯 WS subject 的冲突（迁写顺序见下）。
5. **删除** `supply_identities_workspace_global_uq`（在迁写完成且双读窗口验证后；可同迁移末尾或 `026b`——一期同文件末尾 DROP，依赖迁写成功）。
6. `supply_account_health`：`DROP` `workspace_external_id` 单列 UNIQUE；加 `(workspace_external_id, email_normalized)` UNIQUE。
7. 可选：`supply_upload_batch_items` 增加 `ttl_inherited BOOLEAN`（无则仅 JSON 明细）。

## 2. 双读窗口（应用层）

```text
读 secret：
  1) 尝试 redis:sub2:workspace:<ws>:email:<email>
  2) miss → 尝试 redis:sub2:workspace:<ws>（legacy）
  3) 仍 miss → 缺失

写 secret：
  只写新键；成功后可 DEL legacy 键（若确认该 WS 已无纯 WS identity）
```

PG 查找：始终按 `(ws, email)`；迁移完成前若仅有旧「email 已填的纯 WS 行」，靠迁写对齐。

## 3. 数据迁写步骤

1. **盘点**：列出每个 `workspace_external_id` 当前 active secret / identity 的 `canonical_email_normalized`。  
2. **迁写 identity**：旧行保留同一 `id`；确保 `canonical_email_normalized` 来自 Redis hash `email` 或列已有值；`provider_subject_id = ws + ":" + email`。  
3. **迁写 secret_ref**：credential revisions 与 Redis：复制密文到新 key，更新 `secret_ref` 列。  
4. **无法解析邮箱**：`status = 'retired'` 或打 `manual_review`；不臆造邮箱。  
5. **锚点回填**：对每个仍有 ready/非 retired unit 的 WS，取 **最早** `supply_units.expires_at`（或 `first_seen_at + 1h` 历史）写入 `supply_workspace_ttl_anchors`；注明 `source_product_code`。历史 now+1h 钟不完美，但避免补号再漂。  
6. **作废**：确认无订单引用异常后 DROP 纯 WS UQ。  
7. **禁止**：自动把同 WS「传说中的」多成品展开成 N 个 unit。新供应由 teampro 增量首供填齐。

## 4. 回滚

- 二进制回滚到写旧 key 的版本前，须保留 legacy Redis 键未删。  
- Schema：锚点表可留；UQ 回滚需运维评估（一般向前修，不回退 DROP INDEX）。  
- 提链：保留 `codex-flow-linux.bak.*`；PG 发布前按 checklist 备份。

## 5. 健康 / propagate 表

- `supply_account_health` 已 FK `identity_id`：迁写 identity 主键不变则行保留。  
- `workspace_external_id` / `email_normalized` 列与 identity 对齐 UPDATE。  
- `supply_account_propagations` 无 WS UNIQUE 问题；新 propagate 按 identity 写入即可。
