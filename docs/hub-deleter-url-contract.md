# Hub / Fail-Deleter URL 契约与 bulk-push runbook

## URL 契约（勿混用）

| 角色 | 正确地址 | 说明 |
|---|---|---|
| extract Hub（CPA） | `http://67.21.84.82:8317` | compact-shim → 上游 `127.0.0.1:8318`；管理面 auth-files POST/PATCH 走此入口 |
| fail-deleter | `http://127.0.0.1:8318` | 必须直连 CPA；`:8317` shim 会打断 RESP `SUBSCRIBE usage` |
| 错误写法 | `…/8318/v0/...` 把端口当 path | 404；**不要**把 Hub base 改成 path 形式的 `/8318` |

## Bulk push 窗口纪律

1. 大批量 AR / 手工 push 前暂停 deleter：

```bash
curl -sS -X POST http://127.0.0.1:9109/control/disable
curl -sS http://127.0.0.1:9109/control/status
```

2. extract 健康、推送与对账完成后再恢复：

```bash
curl -sS -X POST http://127.0.0.1:9109/control/enable
curl -sS http://127.0.0.1:9108/debug/status
```

3. Deleter 配置核验：`base_url: http://127.0.0.1:8318`、`local_unlink: true`、`dry_run: false`、`status_429_strikes: 3`（单次 429 不删）、`fanout_402_workspace: true`（402 同 wsShort 扇出，TokenSHA 从各文件现读）。

extract 批量 DELETE（TTL / 塌 WS 补刀，走 Hub **8317**，不要订 usage）：

```http
DELETE /v0/management/auth-files
Authorization: Bearer <CPA管理Key>
Content-Type: application/json

{"names":["email.短id.json","email2.短id.json"]}
```

每批 names 20–50。401 只覆盖同名文件，不 DELETE。

4. 名称解析：usage 事件通常只有 `auth_index` + `source(email)`；deleter 必须能用 **source/email** 或管理面 `auth_index` map 反查文件名（本地 json 可能没有 `auth_index` 字段）。健康时 `subscribe_resolve_miss_total` 不应与 messages 同比狂涨；`/debug/status.problems` 不应长期出现 `auth_resolve_broken`。不删除 **400**。

## 验收要点（与 AR uncertain 修复配套）

- 假超时：CPA 已有文件 → op `succeeded`（核实），不得永久 uncertain latch
- 真缺失 → `retryable` 自动重试
- 多波：早期少量 uncertain **不阻止**后续波；AR 不以整单历史 uncertain 永久 `manual_review`
- 组织级：`uncertain` run **不再**占用 `one_active_org_uq` / claim `NOT EXISTS`
