# 客户 Hub 配置与推送方案（Sub2 / CPA）

> 状态：配置密存 + **Sub2/CPA HTTP adapter 契约已实现**；**live 出站默认关闭**。  
> 证据：`cpa-protocol` 离线 `upload.ts`、`customer_hub_adapter.go`、`customer_hub_adapter_test.go`、`docs/supply-adapter-and-artifact-knowledge-base.md`、`docs/sogouedu-portal-ui-system-research.md`。  
> 安全：不在文档/日志/API 回显 Admin Key、Management Key、account JSON。

---

## 1. 你记得的产品形态（正确）

客户在门户填写自己的 Hub 连接，系统在履约后把账号**推送到客户的 Hub**，而不是只给下载文件。

参考产品（sogouedu 只读调研）字段：

| Hub | 客户输入 | 用途 |
|---|---|---|
| **Sub2API** | Base URL、Admin/API Key（或 Admin 邮箱+密码）、目标 `group_ids`、每账号并发 | 导入 Codex session / 账号 |
| **CPA / CLIProxy** | Base URL、Management Key | 上传 auth-file |

本仓目标同样支持两种交付：

1. **artifact 下载**（已部署）：take → 订单 JSON + R2 1h 预签名  
2. **hub_push**（方案已定，live 关闭）：take/补池成功后由 worker 调客户 Hub

---

## 2. 离线观察到的 Sub2 导入契约

来源：`cpa-protocol/src/upload.ts`（**不是**官方签字文档，仅实现参考）。

```text
POST {sub2Base}/api/v1/admin/accounts/import/codex-session
Header: Content-Type: application/json
Header: x-api-key: <admin api key>
Body:
{
  "content": "<one CPA/Codex JSON string>",
  "name": "<email-or-email-shortid>",
  "group_ids": [8],
  "concurrency": 20,
  "update_existing": false,
  "confirm_mixed_channel_risk": true
}
```

`update_existing` is retained for compatibility with older Hub clients, but
the server always sends `false` and ignores any customer-supplied `true` value.
Imports are matched by workspace identity; they never use email-based update
matching.

备选鉴权（同文件 noRT 路径）：Admin 邮箱+密码登录换 token，再调管理 API。  
**本仓默认优先 `x-api-key`；邮箱密码仅作可选密存。**

### 关键约束

- **一项一请求**：当前证据不支持“一个大 `accounts[]` 一次 bulk import”。  
  客户下载可以是 `sub2_bundle_v1` 聚合文件；**推送 Hub 必须拆成 N 个 adapter operation**。
- 幂等键：`delivery_item_id` 或 `order_id + ordinal`。  
- 超时/未知响应 → `uncertain`，禁止盲目重放。

---

## 3. CPA 导入契约（离线）

```text
POST {cpaBase}/v0/management/auth-files
Header: Authorization: Bearer <management key>
Body: multipart file = one auth-file JSON
```

同样是**单文件/单资源**粒度。

---

## 4. 本仓安全架构（已/将部署）

```text
客户门户
  └─ 保存 Hub 配置（base_url / key 密文 / group_ids）
       └─ PG customer_hub_connections
            api_key_cipher = AES-GCM(CODEXFLOW_MASTER_KEY)
            响应仅 api_key_configured=true/false

履约
  ├─ delivery_mode=artifact → 现有 take + R2
  └─ delivery_mode=hub_push → outbox → HubAdapter
         live 仅当：
           1) CODEXFLOW_HUB_LIVE_PUSH=1
           2) 书面授权/sandbox 契约（D-006 / P-001）
           3) 该连接 live_push_enabled=true
```

### 已部署 API

| 方法 | 路径 | 行为 |
|---|---|---|
| `GET` | `/api/customer/hubs` | 列表；**不回显 key**；返回 `live_push_allowed` |
| `PUT` | `/api/customer/hubs` | 创建/更新；key 留空表示保持原值 |
| `POST` | `/api/customer/hubs/{id}/validate` | 默认本地校验；`CODEXFLOW_HUB_LIVE_PUSH=1` 时调用客户 Hub 只读探测 |
| `GET` | `/api/customer/hubs/{id}/groups` | Sub2API 分组读取；live 关闭时返回 `status=disabled` 与人工填写提示；CPA 返回 `not_applicable` |

### Hub URL 安全约束

- `base_url` 必须是 `https://`。
- 禁止 `localhost`、loopback、私网、link-local、unspecified 字面 IP，避免 live gate 打开后形成 SSRF。
- 生产默认不解析/探测客户 Hub；只有 `CODEXFLOW_HUB_LIVE_PUSH=1` 时 validate/groups 才出站。

### 明确不做（直到 Ready 门）

- 浏览器直传 key 到第三方
- 把运营 Redis 账号池密钥直接暴露给客户 Hub
- 在 shadow 补池里创建订单并推送
- 在缺少 `SupplyDeliveryItem` 原文的订单元数据 artifact 上伪造 Hub 推送成功

---

## 5. 推荐客户工作流（目标）

```text
1. 客户配置 Sub2 Base URL + API Key + group_ids（密存）
2. validate → local OK
3. 手动提货 / 未来自动补池生成订单
4. take 成功后：
   - 始终可下载 artifact
   - 若 hub_push 授权开启：outbox 按 item 调 import
5. 门户展示每项 succeeded/retryable/uncertain（脱敏）
```

建单扩展（目标，未全部署）：

```json
{
  "product": "oauth_30d",
  "quantity": 10,
  "delivery_mode": "artifact",
  "hub_id": "hub_xxx"
}
```

`delivery_mode=hub` 时必须已有可验证 `hub_id`；响应**不**回显 key。

---

## 6. 与自动补池的关系

| 层 | 现状 |
|---|---|
| 策略 | 可保存；shadow 评估会写 reason |
| Hub 配置 | 可密存 |
| 执行器 | live 模式下可建单并推送（仍受全局 live gate） |
| 开启条件 | D-006 Hub 矩阵 + 书面授权 + sandbox 契约测试 + `CODEXFLOW_HUB_LIVE_PUSH=1` |

### 6.1 重授权后自动重推令牌（credential repush）

补池只管水位买新货；**已推到 Hub 的账号**在供货侧重授权（fingerprint 变化）后由独立队列 `customer_hub_credential_repush` 刷新：

| Hub | 刷新手段 | 备注 |
|---|---|---|
| **Sub2API** | `POST …/apply-oauth-credentials`（精确 Apply） | 不用启发式 Import，避免双建 |
| **CPA / CLIProxyAPI** | 同名完整 `POST /v0/management/auth-files` | 官方 `writeAuthFile`=`os.WriteFile` 同路径覆盖 + `upsertAuthRecord`；见 [CLIProxyAPI auth_files.go](https://github.com/router-for-me/CLIProxyAPI/blob/main/internal/api/handlers/management/auth_files.go) / issue [#1914](https://github.com/router-for-me/CLIProxyAPI/issues/1914) |

共用规则：

- 触发：并行入库 `updated` → 入队（`hub_type IN ('sub2api','cpa')` + warranty）
- 成功后同事务 CAS 更新 `warranty.current_credential_fingerprint`
- 过期 `applying` lease（90s）可回收；新指纹入队时旧 open job 标 `skipped`
- **再更新**：唯一键含 fingerprint → 新指纹永远 ready-to-push
- 并发默认 32（`CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY`，8–64）；按 `hub_id` 分组；无 CPA bulk
- Hub 准入（导入 push 与 credential repush **共用**）：
  - 权重 = **in-flight 并发槽**（不是订单件数）；300 单只占 `min(AccountConcurrency, per-hub)` 槽
  - 按 `hub_id` 分桶：`CODEXFLOW_HUB_ACTIVE_WEIGHT`（默认 32）
  - 全进程天花板：`CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT`（默认 160）→ 多租户不同 Hub 可并行
  - 等待：`CODEXFLOW_HUB_ADMISSION_TIMEOUT`（默认 60s）排队，避免旧版 2s 瞬时失败
- Sub2：Test 默认 10% 异步抽检；CPA：不做 SSE Test（官方无对等接口）
- 开关：`auto_push_enabled`（LivePush）+ `auto_repush_on_credential_update` + `execution_mode=live` + hub `live_push_enabled`；enqueue 与 claim 均重检；关掉后 open job 标 `deferred`；`CODEXFLOW_HUB_CREDENTIAL_REPUSH=0` 关全部 worker；`CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH=0` 只关 CPA 分支
- CPA 文件名稳定：`email.<workspace短ID>.json`（`cpaFilename`）；必须 POST **完整** auth-file，禁止残缺 body
- 与补池边界：补池走订单 Import；重推走本队列（不改 pickup `PreserveSucceeded`）

---

## 7. 验收清单

- [x] 表 `customer_hub_connections` + AES-GCM 密存  
- [x] API 列表/保存/本地 validate；响应无 key  
- [x] `POST /api/customer/pickup/orders/{id}/push` 入队 `customer_pickup_push_jobs` 后返回 202；工人重叠领取并行 job，每个 job 每波最多 100 座 import
- [x] Sub2API import adapter：`POST /api/v1/admin/accounts/import/codex-session` + `x-api-key` + `content/group_ids/concurrency/update_existing=false/confirm_mixed_channel_risk`
- [x] CPA import adapter：`POST /v0/management/auth-files` multipart `file` + `Authorization: Bearer` / `X-Management-Key`  
- [x] Sub2API groups 读取接口与 UI 按钮接线  
- [ ] outbox 事件 `hub_push_item` 与客户订单 `delivery_mode=hub_push` 持久状态 UI  
- [ ] sandbox 契约测试（真实 Hub 超时、重复、部分成功、未知状态）  

---

## 8. 运维开关

```text
# 默认不要设置。只有完成授权与契约测试后：
CODEXFLOW_HUB_LIVE_PUSH=1

# Hub 推送吞吐（导入 + 凭据重推共用）
# CODEXFLOW_PICKUP_PUSH_CLAIM_LIMIT=16             # 并行 job 数（1–64）；工人重叠领取，大单只占 1 槽
# CODEXFLOW_HUB_PUSH_CLAIM_LIMIT=100               # 每个 job 每波认领座位数
# CODEXFLOW_HUB_IMPORT_HTTP_TIMEOUT=60s            # 导入 POST
# CODEXFLOW_HUB_GROUPS_HTTP_TIMEOUT=5s             # 门户 /groups 与 validate
# CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY=32   # 8–64；每 Hub worker
# CODEXFLOW_HUB_ACTIVE_WEIGHT=32                   # 每 Hub in-flight 槽
# CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT=160           # 全进程 in-flight 天花板
# CODEXFLOW_HUB_ADMISSION_TIMEOUT=60s              # 准入排队等待
# CODEXFLOW_HUB_CREDENTIAL_REPUSH=0                # 关 worker
# CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH=0            # 只关 CPA 同名覆盖重推
```

密钥仍用现有 `CODEXFLOW_MASTER_KEY` / `runs/go/.master-key` 封装客户 Hub secret。
