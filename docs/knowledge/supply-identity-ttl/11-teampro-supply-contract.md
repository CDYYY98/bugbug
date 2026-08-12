# 11 — teampro 供应契约收口与上线手册

> 日期：2026-08-11
> 状态：本页描述本分支应交付的代码契约，**不是生产已部署证明**。生产版本与迁移回传仍以 [09-deploy-extract.md](09-deploy-extract.md) 和实际 build SHA 为准。
> 目标：让 teampro 一车最多 3000 个成品号的首供、补号和 401 售后都按 `(workspace_id,email)` 稳定闭环。

## 1. 锁定口径

- SKU：`team_1h`，满一小时基准价 ¥5。
- 一件库存 = 一个 `(workspace_id,email)` scoped Sub2；同 WS 新邮箱必须创建新 unit。
- 同 WS 的第一条 `inserted` 建立 TTL 锚点；后续补号继承锚点。
- 售后固定顺序：`scan → PUT credentials → scan → propagate`。
- 售后只替换同 identity / unit 的 secret，不修改 `identity_id`、`supply_unit_id` 或 `expires_at`。
- 操作员只能维护自己首次供货的账号；Key 轮换不能改变 `operator_username`。

## 2. Key 与最小权限

| 调用方 | Key | 可用接口 | 说明 |
|---|---|---|---|
| 普通外部供货员 | `scope=supplier`，`role=operator` | `/api/supplier/v1/uploads` 及本人批次查询 | 管理台默认选项；不能调用售后接口 |
| 可信 teampro 客户端 | `scope=admin`，`role=operator` | `/admin/api/supply/*` | 需要首供 + scan / PUT / propagate，必须绑定固定操作员 |

不要把 admin-role Key 或管理台 Basic Auth 交给 teampro。teampro 只需要 `admin` scope 的 `operator` role，不需要 `role=admin`。

### 2.1 零停机 Key 轮换

1. 在 `/admin/` → **Admin API** 新建 Key：`scope=admin`、`role=operator`，`operator_username` 与旧 Key **完全相同**；名称建议带版本或日期。
2. Key 明文只出现一次，立即写入受控 secret store，不写日志、工单或 shell history。
3. 新 Key 先做只读 Probe：`GET /admin/api/products` 应为 `200`；调用 Supplier API 应因 scope 不匹配返回 `401`。
4. 将新 Key 写入 teampro secret，滚动重载所有实例；旧 Key 暂时保留。
5. 用一个已授权的测试 `(ws,email)` 做 `exists` 或精确 scan，确认审计中的绑定操作员没有变化。
6. 观察所有实例已使用新 prefix，且 aftercare 队列无旧实例后，再撤销旧 Key。
7. 撤销前可随时把 teampro 切回旧 Key；撤销后不要尝试恢复旧明文，应重新签发。

若需要把账号归属从 operator A 转给 B，不能靠换 Key 偷换；这属于显式数据迁移，必须另行审计和实施。

## 3. 容量与请求限制

| 项 | 应用限制 | 上线要求 |
|---|---:|---|
| scan | 5000 账号 | 3000 targets / 单 WS 3000 号不因 limit 返回 400 |
| propagate | 5000 账号 | 同上；单账号失败可返回 `207 partial` |
| targets / workspace resolve | 5000 账号 | 上限按解析后的账号数，不按 WS 数 |
| upload accounts | 1–10000 | 单文件至少能处理 3000 账号 |
| upload body | 256 MiB | `application/x-ndjson` 原始 body 上限 |
| manual JSON body | 8 MiB | 足够 5000 个精确 targets；超限返回 413 |

反向代理不得小于应用限制。Nginx/面板建议至少配置：

```nginx
client_max_body_size 258m;
proxy_read_timeout 120s;
proxy_send_timeout 120s;
```

若前面还有 CDN/WAF/LB，需要逐层核对 body 与 timeout；只改 Go 常量不能解决上游 `413/504`。

## 4. 请求契约

以下示例省略真实 Token；Header 使用 `X-Admin-Token: adm_<redacted>`。

### 4.1 首供 / 补号

```http
POST /admin/api/supply/uploads
Content-Type: application/x-ndjson
Idempotency-Key: teampro-<stable-request-id>
X-Declared-Count: 3000
X-Declared-Bytes: <body-bytes>
X-Content-SHA256: <body-sha256>

?product_code=team_1h
&service_expires_at=2026-08-11T14:00:00+08:00
&source_filename=team-sub2.ndjson

{"credentials":{...}}
{"credentials":{...}}
```

每行必须是一个完整 account object，包含 `credentials.email`，并能从 access token JWT
解析 `chatgpt_account_id`。调用方可用 `examples/supplier_bulk_upload.py` 将标准
`{"accounts":[...]}` 导出文件转换并上传。去重键是
`(workspace_id, normalized_email)`，不是纯 workspace。创建成功为 `202`；必须轮询
`Location` 至终态。遇到 `429` 按 `Retry-After` 使用原 Idempotency-Key 重试。

当同 identity 的新指纹携带的 credential `expires_at` 早于当前 active revision 时，批次
将该行记为 `rejected`，拒绝旧令牌回放；相同指纹仍按 `duplicate` 幂等处理。此校验不改变
unit 的服务 TTL。

上传详情必须为每个输入账号返回一条 item：`workspace_id`、`email`、`status`、`reject_reason`、`credential_fingerprint`、`identity_id`、`supply_unit_id`。teampro 依赖这些 items 写 `pushed:{ws}:{email}` 本地账本。

### 4.2 scan / propagate

首选精确 targets：

```json
{
  "targets": [
    {"workspace_id": "ws_001", "email": "a@example.com"},
    {"workspace_id": "ws_001", "email": "b@example.com"}
  ]
}
```

兼容 teampro 当前请求体：

```json
{"workspace_ids":["ws_001"],"email":"a@example.com"}
```

解析优先级：

1. 非空 `targets`；
2. `workspace_ids + email`，对每个 workspace 展开同一个 email；
3. 仅 `workspace_ids`，解析该 WS 下当前操作员拥有的全部账号。

### 4.3 401 PUT

```http
PUT /admin/api/supply/accounts/ws_001/credentials?email=a%40example.com
Content-Type: application/json

{"account":{...},"email":"a@example.com"}
```

- query email 优先；缺失时可回落 body email。
- query 与 body 同时存在但不同，返回 `400`。
- path workspace、目标 identity、JWT workspace 与 account email 必须一致。
- 目标必须属于当前 operator，且健康状态已确认 401/unauthorized。
- 同指纹重试幂等成功；不同指纹替换 secret，但 TTL pinned。

### 4.4 exists

```http
GET /admin/api/supply/accounts/exists?workspace_id=ws_001&email=a%40example.com
```

异步 NDJSON 上传端点不再支持 `dry_run`；传入 `dry_run=1` 返回
`supply_upload_dry_run_removed`。调用方应在隔离环境执行真实批次验收，并使用唯一
Idempotency-Key。

## 5. T-01～T-09 验收表

| ID | 验收动作 | 通过标准 |
|---|---|---|
| T-01 | scan、propagate、resolve 各跑 3000 账号 | 不因旧批上限 400；上限为 5000 |
| T-02 | 上传 3000 账号文件 | 256 MiB NDJSON 内成功解析；detail items 条数 = 输入账号数 |
| T-03 | 发送 `workspace_ids + email` | 只处理指定邮箱；多 WS 时逐 WS 展开 |
| T-04 | 同 WS 再传新邮箱 | 新 identity / unit；expires 继承 WS 锚点 |
| T-05 | 原 100 条重传并仅改 1 条凭据 | 99 duplicate + 1 updated；所有 TTL 不变 |
| T-06 | 制造 401 后执行完整售后链 | identity / unit / expires 不变，新 secret 生效；重复 PUT 幂等 |
| T-07 | 检查上传详情 | 每个邮箱均有一条稳定 status item |
| T-08 | 分别测试 query、body fallback、冲突 | 前两者定位成功；冲突稳定 400 |
| T-09 | exists、旧版本回放、非 401 PUT、Hub gate | 探测无副作用；旧凭据被拒；错误可分类；门闩不被绕过 |

## 6. 上线前环境门闩

- teampro 自身 `AUTO_ENABLED` / `LIVE` 先保持关闭，完成 Probe 和 dry-run 后最后开启。
- 客户 Hub 外部写入默认关闭；只有经过授权和联调时才设置 `CODEXFLOW_HUB_LIVE_PUSH=1`，并同时要求目标 Hub `live_push_enabled=true`。
- 关闭 Hub gate 时 propagate 应返回明确冲突，不得伪装成功。
- PostgreSQL migrations 026/027、Redis、`CODEXFLOW_MASTER_KEY` 必须在所有实例一致可用。
- 不在日志中记录 multipart 正文、account JSON、Authorization 或 `X-Admin-Token`。

## 7. 部署、验证与回滚

### 部署前

1. 记录当前 build SHA、二进制路径、反向代理配置和数据库迁移版本。
2. 备份 PostgreSQL；确认 Redis 持久化与 `CODEXFLOW_MASTER_KEY` 备份可用。
3. 跑 `go test ./...`、专项 T-01～T-09，以及 Node inline-JS syntax test。
4. 预先签发 teampro 新 Key，但保持 Live 关闭。

### 部署后

1. `GET /admin/api/products` Probe。
2. 在隔离数据库用小文件做真实异步批次，再做 3000 条无敏感测试 fixture 的 HTTP 验收。
3. 检查同 WS 两邮箱产生两个 unit，并共享 TTL 锚点。
4. 做精确 `workspace_ids + email` scan，确认不会扫同 WS 其他邮箱。
5. 在受控测试号上完成 `scan → PUT → scan → propagate`；Hub gate 未授权时只验证明确阻断。
6. 核对 batch detail、operator owner、审计和错误码后，最后开启 teampro Live 小流量。

### 回滚

1. 首先关闭 teampro Live；若已启用外部 Hub 写入，同时关闭 `CODEXFLOW_HUB_LIVE_PUSH`。
2. 停止新 uploads / aftercare，等待在途请求结束。
3. 回滚到已记录的旧二进制和代理配置；本契约不新增 schema migration，不要逆向删除 026/027 数据。
4. 不删除已创建的 identity、unit、TTL anchor 或 credential revision；避免把已售库存变成孤儿。
5. 若问题与新 Key 有关，先切回仍有效的旧 Key，再撤销异常 Key；不要把 Token 写入回滚日志。
6. 复测 Probe、库存读取和客户 take，再决定是否恢复 Live。
