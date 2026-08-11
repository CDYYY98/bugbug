# 运营 API 全表（`/admin/` Commerce + `/admin/operations/` 执行）

> 日期：2026-07-31  
> 状态：**当前代码路由 / 契约清单**，来自 `server.go` 注册表；不作为生产已部署证明，生产能力必须以实际 build SHA、代理限制和联调验收为准。
> 鉴权：浏览器 HTML 使用 HTTP Basic Auth；`/admin/api/*` 也允许 `scope=admin` 的 `X-Admin-Token: adm_...` / `Authorization: Bearer adm_...`。Admin API Key 只保存 digest，列表持久展示 prefix/scope/role/绑定操作员/签发管理员/状态，不展示旧明文。  
> 前缀：浏览器与调用方使用 `/admin/...`；服务端 `StripPrefix("/admin")` 后匹配下表相对路径。  
> 相关：`docs/operations-deployment-boundaries.md`、`docs/customer-api-and-state-machine.md` §6、`docs/environment-and-configuration.md`。

---

## 1. 总规则

| 项 | 规则 |
|---|---|
| 公网路径 | `/admin/`、`/admin/api/...`、`/admin/operations/`、`/admin/customers/`、`/admin/static/...` |
| 无凭据 | `401` + `WWW-Authenticate: Basic realm="Codex Flow"` |
| 写请求 | 浏览器 Basic Auth 仍受 same-origin 门约束；只有 `scope=admin` 的显式 Admin API Token 可调用 `/admin/api/*` |
| Key scope | `admin` 只能访问 `/admin/api/*`；`supplier` 只能访问 `/api/supplier/v1/*`；scope 不匹配返回 `401` |
| 客户隔离 | 本面可触及内部账号池/作业；**绝不能**从客户会话或 `cfk_` Token 调用 |
| 旧公网 `/api/accounts` 等 | **404**（已迁入 `/admin/api`） |

HTML：

| 路径 | 模板 | 用途 |
|---|---|---|
| `GET /admin/` | `admin_customers.html` | 商业/Admin API 管理台：商品、加款、库存、客户、Admin Key、审批、审计 |
| `GET /admin/customers/` | `admin_customers.html` | `/admin/` 兼容入口 |
| `GET /admin/operations/` | `index.html`（旧控制台） | Team/join/代理/父号作业执行面 |
| `GET /admin/static/*` | embed `static/` | 旧执行控制台 CSS/JS |

---

## 2. 商业履约（PostgreSQL）

与客户门户配套；详细语义见 `docs/customer-api-and-state-machine.md` §6。

| 方法 | 公网路径 | 成功 | 作用 |
|---|---|---|---|
| `GET` | `/admin/api/products` | `200` | 全部商品（含禁用，`enabled` 为真实字段） |
| `POST` | `/admin/api/products` | `200` | upsert SKU |
| `POST` | `/admin/api/wallets/topup` | `202` | 兼容别名 → 双人审批申请（不立即入账） |
| `POST` | `/admin/api/wallets/topup/request` | `202` | 加款审批申请 |
| `POST` | `/admin/api/wallets/topup/direct` | `200` | 仅 admin 直充 + 审计 |
| `GET` | `/admin/api/finance/approvals` | `200` | 审批列表 |
| `POST` | `/admin/api/finance/approvals/{id}/decide` | `200` | 异账号 approve/reject；同一 actor 自审返回 `409` |
| `GET` | `/admin/api/redeem-codes` | `200` | 仅 admin；查看 CDK 批次、额度、数量和兑换统计，不返回完整 CDK |
| `POST` | `/admin/api/redeem-codes` | `201` | 仅 admin；自定义单张额度和数量生成 CDK，明文只在本响应返回一次 |
| `POST` | `/admin/api/operators` | `200` | 管理运营账号 |
| `GET` | `/admin/api/admin-keys` | `200` | 仅 admin；Admin API Key 持久化记录（prefix/scope/role/operator_username/created_by/状态，无明文） |
| `POST` | `/admin/api/admin-keys` | `201` | 仅 admin；为指定操作员和接口 scope 新建/轮换 `adm_` Key，明文只在本响应返回 |
| `DELETE` | `/admin/api/admin-keys/{id}` | `204` | 仅 admin；撤销 Admin API Key |
| `GET` | `/admin/api/audit` | `200` | 运营审计 |
| `POST` | `/admin/api/outbox/process` | `200` | 推进 commerce outbox |
| `POST` | `/admin/api/inventory/seed` | `410` | 已停用；`owned.invalid` 占位库存无真实凭据，不可交付 |
| `POST` | `/admin/api/supply/uploads` | `202` | 以 NDJSON 流创建异步 team-sub2 入库批次，按 `(workspace_id,email)` 去重 |
| `GET` | `/admin/api/supply/uploads` | `200` | 最近 100 个供货批次 |
| `GET` | `/admin/api/supply/uploads/{id}` | `200` | 批次与逐账号 inserted/updated/duplicate/rejected 明细 |
| `GET` | `/admin/api/supply/operators/stats` | `200` | 按认证操作员统计批次和供货数量 |
| `POST` | `/admin/api/customers` | `201` | 人工开通组织/用户/零钱包 |

`inventory/seed` 已停用；migration 013 会把历史 `provider_code='owned'` ready 占位库存转为 `quarantined`。真实库存只能通过 `supply/uploads` 进入。加款默认双人审批；`direct` 仅应急。

### 2.1 余额 CDK

后台位置：`/admin/` → **CDK**。创建请求：

```json
{
  "amount_fen": 1234,
  "quantity": 20,
  "label": "channel-a",
  "expires_at": "2026-12-31T16:00:00Z"
}
```

- `amount_fen`：1–100000000；`quantity`：1–1000；`expires_at` 可省略，省略即长期有效。
- PostgreSQL 只保存 CDK 的 SHA-256 与安全前缀，完整明文只在创建响应展示一次，可从页面复制或下载 TXT。
- 生成、查看均要求 `admin`；`viewer/operator/finance` 返回 `403`。
- 客户通过 `POST /api/customer/redeem` 兑换。事务同时锁定 CDK 行和钱包行，写 `kind=redeem` 账本并标记已兑换；重复或并发兑换只有第一次成功。

### 2.2 Admin API Key 的 scope 与操作员绑定

`GET`、`POST`、`DELETE /admin/api/admin-keys...` 均为 **admin only**；`operator`、`finance`、`viewer` 不能创建、查看或撤销 Key。创建请求使用易读且必填的 `key_name` 区分渠道/供货员，同时绑定 `operator_username` 并显式选择 `scope`：

```json
{
  "key_name": "华东供货组-A",
  "role": "operator",
  "scope": "supplier",
  "operator_username": "operator_a"
}
```

字段语义：

| 字段 | 含义 |
|---|---|
| `key_name` | Key 的易读名称，必填、最多 80 个字符；列表和审计持续展示。旧客户端仍可发送 `label`，但新接口以 `key_name` 为准 |
| `operator_username` | Key 实际绑定并代表的已启用运营账号；使用该 Key 调用时解析为 `AdminActor.Username`，供货批次和审计归属该账号 |
| `created_by` | 创建/签发该 Key 的 admin；只表示签发者，不是 Key 调用身份 |
| `role` | Key 的权限上限；不能高于绑定运营账号本身的角色 |
| `scope` | Token 的唯一接口 audience：`admin` 或 `supplier`；不是展示标签，不能跨接口族使用 |

Scope 规则：

- `scope=admin`：只能访问 `/admin/api/*`，role 可为 `viewer/operator/finance/admin`，但不能高于绑定操作员角色；
- `scope=supplier`：只能访问 `/api/supplier/v1/*`，role 只允许 `viewer` 或 `operator`；外部供货员必须使用此 scope；
- 管理台默认创建 `supplier + operator`，遵循最小权限；只有可信 teampro 因需调用 scan / PUT / propagate，才手工选择 `scope=admin + role=operator`；
- teampro Key 的 `operator_username` 必须与首供操作员一致；Key 轮换也必须保持该绑定，否则售后 PUT 会因 owner 不匹配返回 `403`；
- supplier Key 调用 `/admin/api/*` 返回 `401`；admin Key 调用 `/api/supplier/v1/*` 同样返回 `401`；
- Header 名称不因 scope 改变，仍是 `X-Admin-Token` 或 Bearer；服务端从数据库中的 scope 判定 audience；
- 不得把内部 admin scope Key 下发到供货员机器。

创建响应与列表项都返回 `key_name`、兼容别名 `label`、`scope`、`operator_username` 和 `created_by`；只有创建响应额外返回一次 `token` 明文。`key_name` 复用现有数据库 `label` 列，不新增 migration。migration `014_admin_api_operator_binding.sql` 新增非空 `operator_username`，将旧 Key 以 `lower(btrim(created_by))` 回填并保留 `created_by` 作为不可变签发审计字段。migration `015_admin_api_credential_scope.sql` 新增受约束的 `scope` 字段，并将全部历史 Key 保留为 `scope=admin`，不会自动赋予外部供货权限。

管理台位置：`/admin/` → **Admin API**，创建表单填写 `key_name`、`scope`、`operator_username` 和 role；列表分别展示 Key 名称、scope、绑定操作员和签发管理员。Supplier API 的路由、本人隔离和上传客户端详见 `docs/supplier-api.md`。

零停机轮换顺序：以相同 `operator_username` 签发新 Key → 用新 Key Probe `/admin/api/products` → 更新 teampro secret 并滚动切流 → 确认所有实例使用新 prefix → 最后撤销旧 Key。撤销前保留旧 Key 作为切回路径；禁止先撤旧 Key 再换配置。完整手册见 `docs/knowledge/supply-identity-ttl/11-teampro-supply-contract.md`。

### 2.3 真实 Sub2 供货

`POST /admin/api/supply/uploads` 使用 `application/x-ndjson` 流。原始
`{"accounts":[...]}` 导出文件必须由调用方逐账号转换为一行一个 JSON object；
仓库中的 `examples/supplier_bulk_upload.py` 已执行该转换。

| 请求项 | 规则 |
|---|---|
| Body | 必填 NDJSON；每行一个 team-sub2 account object；1–10000 条，最多 256 MiB |
| `Content-Type` | 必须为 `application/x-ndjson` |
| `Idempotency-Key` | 必填；同 key、同元数据和同正文返回原批次；同 key、不同请求返回 `409` |
| `X-Declared-Count` | 必填；声明行数，必须与实际行数一致 |
| `X-Declared-Bytes` | 必填；声明原始 body 字节数，必须与实际字节数一致 |
| `X-Content-SHA256` | 必填；小写十六进制 body SHA-256 |
| `product_code` query | 必填；商品必须 enabled 且 `fulfillment_kind=sub2_bundle_v1` |
| `service_expires_at` query | 必填 Team 实际到期时间；必须晚于当前时间；RFC3339 或 `YYYY-MM-DDTHH:mm` |
| `source_filename` query | 建议传入；仅作安全审计元数据 |

`workspace_id` 只从 `credentials.access_token` JWT payload 的 `https://api.openai.com/auth.chatgpt_account_id` 提取。`credentials.organization_id` **禁止**替代 workspace；邮箱取 `credentials.email` 并归一化为 `lower(trim)`。身份和文件内去重键均为 `(workspace_id,email)`。

成功创建返回 `202`、`Location` 和初始 batch。调用方必须轮询
`GET /admin/api/supply/uploads/{id}`，直到 `completed`、
`completed_with_rejections` 或 `failed`。`429` 会返回 `Retry-After`，调用方应以同一
Idempotency-Key 重试。操作员归属来自已认证 `AdminActor.Username`，响应字段统一为
`operator_username`，不读取客户端提交的姓名。批次响应含
`batch_id/operator_username/workspace_ids/product_code/source_filename/source_sha256/service_expires_at/total/inserted/updated/duplicates/rejected/timestamps`；
详情含逐条 workspace、状态、拒绝原因和单向 credential fingerprint，绝不返回 Token
或原始 account JSON。

权限：`POST /admin/api/supply/uploads` 要求 `operator` 或更高角色；`GET` 批次列表、详情和统计允许 `viewer` 或更高角色。只有 `admin` 能查看全部操作员；`operator`、`finance`、`viewer` 的列表、详情和统计都按自己的 `operator_username` 过滤，猜测他人批次 ID 返回不泄露归属的 `404`。

管理台入口：`/admin/` → **账号供货 / 记录**；左侧上传 team-sub2，右侧查看允许范围内的操作员统计，下方“上传批次”展示供货员、`workspace_id` 和逐账号安全明细。

真实 account object 以 AES-GCM 密文保存在 Redis；并行入库使用不可变版本引用
`redis:sub2:v1:<workspace-token>:<email-token>:<credential-fingerprint>`，读取端仍兼容历史
`redis:sub2:workspace:<workspace_id>:email:<email_normalized>` 引用。上传、库存、真实交付和
并发约束详见 `docs/supply-upload-and-delivery.md`。

### 2.4 账号健康与售后

| 方法 | 路径 | 作用 |
|---|---|---|
| `GET` | `/admin/api/supply/accounts/health` | 读取当前操作员可见的缓存状态，不触发上游检测 |
| `GET\|POST` | `/admin/api/supply/accounts/exists` | 按 `(workspace_id,email)` 做无副作用存在性探测 |
| `POST` | `/admin/api/supply/accounts/scan` | 精确检测；`targets` / resolve 上限 5000 账号 |
| `PUT` | `/admin/api/supply/accounts/{workspace_id}/credentials?email=` | 401 后替换同 identity / unit 的 secret；body email 可回落 |
| `POST` | `/admin/api/supply/accounts/propagate` | 仅将已 healthy 的目标推送到客户 Hub；上限 5000 账号 |

teampro 固定流程是 `scan → PUT → scan → propagate`。scan / propagate 既支持 `targets:[{workspace_id,email}]`，也兼容 `{"workspace_ids":["ws"],"email":"a@x.com"}`；仅 `workspace_ids` 表示该 WS 下当前操作员拥有的全部账号。PUT 与 uploads 更新都不得刷新 unit TTL。

---

## 3. 内部资源与作业（Redis 控制面）

这些路由服务 **join / team-auth / 账号池 / Seed池**，数据在 Redis（加密 token/seed），**不是**客户 PG 账本。

### 3.1 概览与账号

| 方法 | 公网路径 | 作用 |
|---|---|---|
| `GET` | `/admin/api/overview` | 控制台概览统计 |
| `GET` | `/admin/api/accounts` | 列表 Free/导入账号 |
| `POST` | `/admin/api/accounts/import` | 独立导入 AT 到 Redis 账号池，不创建 join 任务 |
| `DELETE` | `/admin/api/accounts` | 批量删除 |
| `GET` | `/admin/api/accounts/{id}` | 详情 |
| `DELETE` | `/admin/api/accounts/{id}` | 删除单账号 |
| `POST` | `/admin/api/accounts/sub2-export` | 导出选中 Sub2 JSON |
| `POST` | `/admin/api/accounts/sub2-export-zip` | 导出 ZIP |

账号唯一键是 access token 内的 `https://api.openai.com/auth.chatgpt_account_id` (`workspace_id`)，不再按邮箱去重：

- 同邮箱、不同 `workspace_id` 保留为多个账号；
- 同 `workspace_id` 重复导入时保留原 ID，更新邮箱和密文 Token；
- 同一请求里的同 `workspace_id` 以最后一条 Token 为准；
- 缺少 `workspace_id` 的 AT 返回 `400`，不入池。

`POST /admin/api/accounts/import` 支持：

```json
{
  "access_tokens": ["<access_token_1>", "<access_token_2>"]
}
```

也支持 `multipart/form-data` 的 `access_tokens` 换行文本，或 `token_file` 文件（最大 8 MiB）。`POST /admin/api/jobs/join` 中的 `access_tokens` 字段复用同一套 `workspace_id` 入池规则。

### 3.2 Seed 池与请求配置

| 方法 | 公网路径 | 作用 |
|---|---|---|
| `GET` | `/admin/api/seeds` | Seed 列表（无密码明文；含 style/rotatable） |
| `POST` | `/admin/api/seeds` | 导入 Seed；带 SID URL 自动 strip 回 base seed |
| `DELETE` | `/admin/api/seeds/{id}` | 删除 Seed |
| `POST` | `/admin/api/seeds/{id}/probe` | 单 Seed 派生新 SID 后执行 csrf 探针 |
| `GET` | `/admin/api/proxies` | 兼容别名：同 `/api/seeds` |
| `POST` | `/admin/api/proxies` | 兼容别名：导入后 canonical seed 存储 |
| `DELETE` | `/admin/api/proxies/{id}` | 兼容别名：删除 Seed |
| `GET` | `/admin/api/request-config` | join 请求配置（含 country/max_sid_attempts） |
| `POST` | `/admin/api/request-config` | 保存配置（含 mode/concurrency/country/max_sid_attempts 等） |
| `POST` | `/admin/api/request-config/reshuffle` | 重排分配 |

### 3.3 邮件凭据与父号

| 方法 | 公网路径 | 作用 |
|---|---|---|
| `POST` | `/admin/api/mail-credentials/import` | 导入邮箱凭据（OTP 辅助；与主体 token 分存） |
| `GET` | `/admin/api/parents` | 父号/母号列表 |
| `POST` | `/admin/api/parents` | 创建父号 |
| `DELETE` | `/admin/api/parents/{id}` | 删除 |
| `POST` | `/admin/api/parents/{id}/enable-auto-auth` | 启用自动 team auth |
| `POST` | `/admin/api/parents/{id}/set-default-chatgpt-seat` | 默认 seat |
| `POST` | `/admin/api/parents/{id}/change-chatgpt-seats` | 批量改 seat |

### 3.4 作业

| 方法 | 公网路径 | 作用 |
|---|---|---|
| `POST` | `/admin/api/jobs/join` | 创建 join 作业；`mode=batch|barrier`，barrier 并发 1–1000 |
| `POST` | `/admin/api/jobs/team-auth` | team 授权作业（可调 Python 登录链） |
| `GET` | `/admin/api/jobs/{id}` | 作业详情 |
| `GET` | `/admin/api/jobs/{id}/results` | 结果 |
| `GET` | `/admin/api/jobs/{id}/sub2` | 下载 team sub2 |
| `POST` | `/admin/api/jobs/{id}/cancel` | 取消 |

Barrier 语义：`docs/barrier-1000-concurrency.md`。  
热路径不写 Redis；Load/Sink 才写。

---

## 4. 与客户 API 的对照

| | 客户 `/api/customer/*` | 运营 `/admin/api/*` |
|---|---|---|
| 鉴权 | 会话 Cookie 或 `cfk_` Token | HTML: Basic Auth；API: Basic Auth 或 `adm_` Admin API Key |
| 数据 | 本组织 PG 钱包/订单 | 全局商业 PG + 内部 Redis 池 |
| 可见 | 无母号/代理/作业日志 | `/admin/` 只展示商业/AdminAPI；`/admin/operations/` 可见内部资源面 |
| 齐射 | 无 | `POST .../jobs/join` mode=barrier（只在 operations 执行面） |

---

## 5. 安全注意

1. Admin API Key 不是页面登录凭据：`adm_` 只对 `/admin/api/*` 生效，不能打开 `/admin/` HTML。  
2. Key 明文只在创建/轮换响应返回一次；数据库保存 SHA-256 digest，管理台持久化展示 prefix/role/状态/last_used。  
3. Sub2/账号导出含敏感材料：仅运营通道；禁止日志打印正文。  
4. `mail-credentials` 与 Provider 身份凭据不得混用或展示给客户。  
5. 生产必须配置 Admin 用户名+bcrypt；都空时 `/admin` 在代码上可无认证——**生产禁止**（见 env 文档）。  
6. 外部 live CPA/Sub2 adapter 的平台 gate 不等于客户订单自动推送；必须有 connection/product/outbox 状态机后才能启用真实 side effect。

---

## 6. 维护

- 增删 `server.go` 里 `admin.HandleFunc` 必须改本文件。  
- 商业路由变更同时改 `customer-api-and-state-machine.md` §6。  
- Join 模式变更同时改 `barrier-1000-concurrency.md`。
