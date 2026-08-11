# 08 · teampro 原文归档（只读）

> 原名：`14-teambug-api-adaptation-request.md`（chatgpt-team-console / teampro 侧）  
> 日期：2026-08-11  
> 状态：**已迁入本目录** — 权威实现规格以同目录 `00`–`07` 为准；本文仅作交接原文归档，勿再当施工清单。  
> teampro 出站分支：`feat/bugteam-auto-supply`（Ops 面板 + outbox + ticker + aftercare；**Auto/Live 默认关**）
> 最新批量/兼容收口要求与上线手册见 [11-teampro-supply-contract.md](11-teampro-supply-contract.md)；本文中的 20/50 等限制只表示历史基线。

---

## 1. 背景与商业口径

| 项 | 锁定含义 |
|---|---|
| SKU | `team_1h`，基准价 **¥5** |
| **一件库存** | **一个成品号**（某一邮箱在某 Team 空间下的 scoped Sub2） |
| 非目标 | ¥5 卖「一整车多号打包」 |
| Team 工厂现实 | 同一 `chatgpt_account_id`（Team `workspace_id`）下可同时存在 **成百上千** 个已授权成品邮箱 |

操作台（teampro）已实现：Fire 后增量 `uploads`、手动推送、401 售后 `scan→PUT→scan→propagate`、本地 `pushed:{ws}:{email}` 账本。  
**真连 Live 联调必须等本 MD 的身份/TTL 改造落地**，否则同 WS 多成品会被压成 1 件库存，商业口径错误。

---

## 2. 操作台已定义的术语 / TTL / 首供 / 补号 / 售后

（与 plan「操作台侧定义」一致，禁止漂移）

| 词 | 定义 |
|---|---|
| **Team 空间 / `workspace_id`** | 母号 Team 空间 UUID；与 JWT `chatgpt_account_id`、齐射/成品导出口径一致 |
| **成品号** | 某一邮箱在该 Team 空间下的 scoped Sub2 凭据 |
| **一件库存（商业）** | 一个成品号；客户满小时约 ¥5（`team_1h`）买到 **1 个号** |
| **首供** | 该成品号第一次成功进入 bugteam 可售库存（uploads → `inserted`） |
| **补号 / 增量首供** | 同一 Team 空间后续又产出新成品号，再 uploads；**新 unit**，不是覆盖旧号 |
| **售后 / 补凭据** | 已供号 401 → 本地 reauth → scan→PUT→scan→propagate；**不新建库存件** |
| **供应 ≠ 本地导出** | `mark_exported` 与是否推 bugteam **解耦** |

### TTL / 货架时钟（对端必须遵守）

```text
锚点 = 某 Team workspace 在 bugteam「第一次成功入库」时记录的 service_expires_at
      （或等价 Team 服务到期）

规则：
1. 该空间下之后的「补号」新成品：expires_at / 计费剩余时间必须沿用该锚点，
   不得因二次上传把时钟刷新成 now+1h
2. 售后 PUT 只换凭据指纹，不得延长/缩短该 unit 的货架 expires_at（pinned）
3. 不同 Team 空间各自独立锚点
4. teampro 上传时：若本地已知该 ws 已有锚点，传同一 service_expires_at；
   若未知，传「本车首次推」的 Team 到期估计，并依赖对端「首传定锚、补号继承」
```

---

## 3. 现状 API 审计（teambug 当前实现）

依据：`docs/supply-upload-and-delivery.md`、`supply_upload.go`、`supply_account_manual_server.go`（2026-08 代码事实）。

### 3.1 首供 / 补号：`POST /admin/api/supply/uploads`

| 项 | 现状 |
|---|---|
| 鉴权 | Basic 或 `X-Admin-Token`（`scope=admin`，operator+） |
| 表单 | `file`（team-sub2 JSON）、`product_code`、`service_expires_at`（必填、须晚于 now） |
| 身份键 | JWT `chatgpt_account_id` → `supply_identities.workspace_external_id` **唯一** |
| 邮箱 | **不是**去重键；同 WS 不同邮箱仍视为同一供给身份 |
| 单账号结果 | `inserted` / `duplicate` / `updated` / `rejected` |
| 批次字段 `service_expires_at` | 写入 batch 行并回显 |
| **unit 货架 `expires_at`** | 代码路径为 **`now+1h`（`first_seen_plus_1h`）**，**不**采用表单 `service_expires_at` |
| `updated` | 换指纹；注释称不刷新已交付；与「首传定锚」商业语义仍不对齐 |

### 3.2 售后

| API | 现状 |
|---|---|
| `POST .../accounts/scan` | body `workspace_ids`；单批 ≤20 **workspace** |
| `PUT .../accounts/{id}/credentials` | `{id}` = **workspace_id**；body `{"account": ...}`；须已 401；邮箱须一致 |
| `POST .../accounts/propagate` | `workspace_ids`；禁止更新后立刻 propagate（手册） |

### 3.3 与文档/商业不一致处（必须修）

1. **身份**：纯 WS 唯一 → 同 Team 车 800 成品号 → **1 件库存** → ¥5 买到「一包」而非「一个号」。  
2. **TTL**：表单 `service_expires_at` 不驱动 unit 钟；insert 用 `now+1h`；补号易刷新。  
3. **PUT/scan/propagate**：按 workspace 维度，无法在同 WS 多邮箱场景精确定位「哪一个成品号」。  
4. **Redis secret**：按 identity（现为纯 WS）存一份，无法一人一密。  
5. 缺少 **exists / dry_run / 库存水位** 供操作台幂等探测。

### 3.4 探测

| 方法 | 路径 | 用途 |
|---|---|---|
| `GET` | `/admin/api/products` | Key 探活（teampro 面板已用） |
| `GET` | `/admin/api/supply/accounts/health` | 可选健康列表 |

---

## 4. 必需改造

### 4.1 身份键：`(workspace_id, email)`

- `supply_identities` 唯一约束改为 **`(workspace_external_id, email_normalized)`**（或等价复合键）。  
- JWT 仍须解析出 `chatgpt_account_id`；邮箱取 credentials.email / account.name。  
- 同 WS + 新邮箱 → **新 identity + 新 ready unit**（补号）。  
- 同 WS + 同邮箱 + 同指纹 → `duplicate`。  
- 同 WS + 同邮箱 + 指纹变 → `updated`（换 secret；**不** refresh TTL）。

### 4.2 Redis secret 按人

- secret_ref / AES 密文按 **identity = (ws, email)** 一人一份。  
- 禁止同 WS 多邮箱共享一份 secret。

### 4.3 PUT / scan / propagate 邮箱维度

建议（任选其一，但必须可定位到单成品号）：

**A. 路径扩展（推荐兼容）**

```http
PUT /admin/api/supply/accounts/{workspace_id}/credentials?email=user@example.com
# 或
PUT /admin/api/supply/accounts/{workspace_id}/{email}/credentials
```

Body 仍为 `{"account": <sub2 account>}`；校验 JWT ws + email 一致。

**B. scan / propagate**

```json
{
  "targets": [
    {"workspace_id": "...", "email": "a@x.com"},
    {"workspace_id": "...", "email": "b@x.com"}
  ]
}
```

兼容过渡：仅 `workspace_ids` 时表示该 WS 下**全部** owned accounts（批限制按账号数，建议 ≤50，不再按 20 WS 理解成「20 车」）。

### 4.4 TTL：workspace 首传锚定；补号继承；售后 PIN

| 事件 | `supply_units.expires_at` |
|---|---|
| 该 WS **第一次**任一成品 `inserted` | 采用请求 `service_expires_at`（校验未来时），并写入 `workspace_ttl_anchors`（或 identity 所属 WS 锚点表） |
| 同 WS 后续新邮箱 `inserted` | **继承**该 WS 锚点；忽略「把钟打成 now+1h」 |
| 同邮箱 `updated` / 售后 PUT | **pinned**：不得延长/缩短 |
| 不同 WS | 独立锚点 |

删除或废弃 `clock_rule: first_seen_plus_1h` 作为 Team SKU 默认行为（可对非 Team SKU 保留）。

---

## 5. 建议 API（操作台会用）

| API | 用途 |
|---|---|
| `GET/POST .../supply/accounts/exists` | body/query `(workspace_id, email)` → `{exists, unit_status, expires_at, fingerprint}` |
| `POST .../uploads?dry_run=1` 或 form `dry_run=true` | 不写 PG/Redis，返回将产生的 inserted/duplicate/rejected |
| `PUT` 批量凭证更新 | 可选：一次多邮箱，仍逐条校验 401 |
| `GET .../supply/inventory/levels?product_code=team_1h` | ready/reserved 水位，供 Ops 看板 |

---

## 6. 补号 / 二次上传语义

| 场景 | 期望 |
|---|---|
| 同 WS、新邮箱 | 新 unit；TTL = WS 锚点 |
| 同 WS、同邮箱、指纹变 | update 凭据；TTL pinned |
| 同 WS、同邮箱、指纹同 | duplicate |
| 跨 WS、同邮箱 | 两个独立 identity（已支持方向，保持） |

teampro 侧会：多账号可一文件 uploads；本地按邮箱记 `pushed:{ws}:{email}`；**不**依赖 `mark_exported`。

---

## 7. 售后 401 管道与 Hub propagate 门闩

官方顺序（保持）：

```text
scan → 确认 401
PUT credentials（须带 email）
scan → 确认 healthy
POST propagate
```

门闩：

- 更新后 **禁止**立刻 propagate（状态可能仍 unknown）。  
- propagate 只推已 healthy 的目标；partial → 207。  
- 操作台 aftercare **一任务一邮箱**，避免串号。

---

## 8. 迁移

旧库存「纯 WS」identity：

1. **盘点**：列出每个 `workspace_external_id` 当前 secret 对应邮箱（从 Sub2 JSON）。  
2. **双读窗口**：新键 `(ws,email)`；读路径若新键未命中则回落旧 WS 键（只读）。  
3. **迁写**：把旧 identity 改写为 `(ws, email_from_secret)`；若 secret 无法解析邮箱 → 标记 `retired` / 人工。  
4. **作废**：确认无 ready 订单引用后删除纯 WS 唯一索引。  
5. **禁止**自动把同 WS 历史多成品「展开」成 800 个 unit（本地无历史邮箱列表则无法臆造）；新供应从 teampro 增量首供填齐。

---

## 9. 验收矩阵

| # | 场景 | 期望 |
|---|---|---|
| 1 | 同 WS 上传 800 个不同邮箱 | **800** ready unit |
| 2 | 再 uploads 同 800、同指纹 | 800×`duplicate`，unit 数不变 |
| 3 | 同 WS 第 801 个新邮箱 | +1 unit；`expires_at` = 锚点（与前 800 相同） |
| 4 | 表单 `service_expires_at` 与首传不同的补号 | **不**刷新已有/新 unit 钟（继承锚点） |
| 5 | PUT 售后换 RT/AT | 指纹变；`expires_at` 不变 |
| 6 | 并发两路 uploads 同邮箱 | 串行/唯一约束；不出现两 ready unit |
| 7 | exists(ws,email) | 与 PG 一致 |
| 8 | dry_run | 无副作用 |
| 9 | scan/propagate 带 email | 只影响目标成品号 |
| 10 | teampro Live 小车联调 | 面板 Auto 开、Live 开；推送后 bugteam ready 数 = 本地首供成功数 |

---

## 10. 非目标

- 整车打包 ¥5 卖一包  
- 改 teampro 齐射 / seat / feeder 热路径  
- 客户 Hub 与 supply 管理通道混用  
- 旧 `team` 机（152.53…）出站  
- 本交接文档作者在 teambug 仓直接改代码并提链（由 **teambug agent** 执行）

---

## 11. 推荐 worktree / 分支 / PR / 部署顺序

```text
1. teambug worktree + 分支 feat/supply-identity-email-ttl
2. 迁移 + 身份/TTL/PUT email + exists/dry_run
3. 单测：上表验收 1–9
4. PR → 审过 → 合 → 提链机部署 bugteam.team
5. teampro：Ops 填 Base URL + Admin Key；先 Probe；小车 Auto+Live 联调
6. 联调绿后再谈默认策略；生产 Auto/Live 仍建议默认关、按需开
```

### teampro 已具备（只读参考）

- 模块：`bugteam_config/client/mapper/outbox/worker/hooks/api`  
- API：`GET/POST /api/bugteam/config`、`POST /api/bugteam/probe|push`、`GET /api/bugteam/status`  
- Env：`CODEXFLOW_BUGTEAM_*`（`BASE_URL`/`ADMIN_TOKEN`/`SKU`/`AUTO_ENABLED`/`LIVE`/`PUSH_INTERVAL_SEC`/`SETTLE_TICKS`）  
- Live=0 时 dry transport，不出网  

---

## 12. 联系与证据

- 操作台知识库：`docs/kb/auto-finished-production/05-bugteam-push-integration.md`（历史搁置说明；以本 MD 为准）  
- 手册：`bugteam推送手册.md`（售后顺序）  
- 生产操作台：teampro `159.195.150.158` Ops UI  

**请 teambug agent：按本 MD 开 worktree → 实现 → PR → 部署提链，完成后回传身份/TTL 变更摘要与验收记录。**
