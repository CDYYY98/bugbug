# 旧包自动授权能力合并彻底方案

> 日期：2026-07-31  
> 状态：开发计划 / 合并规格，尚未实现。  
> 目标：保留当前 `barrier fire` 齐射热路径，同时吸收 `<reference-root>\team-package.zip` 旧包中值得学习的自动授权、Go Team OAuth、OTP、授权代理池、批次与运维工具能力。  
> 边界：公开版本仅保留脱敏后的结构与设计结论；所有新增功能不得把密码、OTP、Token、account JSON 原文写入日志或客户面。  
> 证据来源：旧包解压副本 `.analysis/team1-zip-extracted`，当前源码 `<project-root>`。
>
> 相关：`docs/barrier-1000-concurrency.md`、`docs/seed-sid-barrier-proxy-development.md`、`docs/join-fingerprint-and-sentinel-boundary.md`、`docs/admin-operations-api.md`、`docs/operations-deployment-boundaries.md`、`docs/customer-api-and-state-machine.md`、`docs/customer-hub-push-scheme.md`。

---

## 0. 核心判断

当前源码不要回退。

必须保留当前已经完成的：

```text
Seed/SID → probe → warm → barrier fire → hot path 不写 Redis → sink 结果
```

旧包真正值得吸收的是：

```text
fire / batch join 完成后
  → 筛选成功账号
  → 跳过已授权 / 未匹配接码
  → 自动创建 Team Auth job
  → 通过 Go 或 Python 授权引擎拿 Team OAuth token
  → 生成 sub2 account
  → 写 Redis 授权池
  → 可导出 sub2 / ZIP / 推送客户 Hub（后续授权门）
```

结论：

```text
旧包 join 执行模型：不拿。
旧包 auto-auth 后处理链：必拿。
旧包 Go Team OAuth / OTP 引擎：作为第二授权引擎拿。
当前 barrier/fire：保留为唯一齐射实现。
```

---

## 1. 总优先级表

| 优先级 | 旧包能力 | 值不值得拿 | 原因 | 合并方式 |
|---|---|---|---|---|
| P0 | `queueAutoTeamAuth` 自动授权编排 | 必拿 | 正好补当前 fire 后处理短板 | 复用设计，代码按当前 `JoinConfig`/Seed 模型重写 |
| P0 | 授权前筛选：已授权/未匹配跳过 | 必拿 | 避免无效授权任务 | 可复用旧包 `autoAuthEligibleAccountIDs` 思路 |
| P1 | Go Team OAuth 授权引擎 | 值得拿 | 当前依赖 Python，旧包可做 Go engine | 可整包复制旧 `team_auth_go.go` 后适配当前类型 |
| P1 | 授权代理池 | 值得拿 | 当前 Team auth 没完整 Seed/SID 路由 | 不能照搬旧 proxy URL；必须按当前 Seed/SID 体系重写 |
| P1 | TOTP / Outlook OTP / IMAP fallback | 值得拿 | 提高授权成功率 | 可复制旧 `totp.go`、`outlook_otp.go` 后适配存储 |
| P2 | 批次号 | 可以拿 | 运维排查方便 | 恢复 Redis 字段 + UI filter，不影响 fire |
| P2 | 状态重置 / 开通查询 | 可以拿 | 运维工具，不影响核心 | 恢复 admin-only routes；不进客户面 |
| 禁止 | 旧包 batch join 执行模型 | 不拿 | 当前 fire/barrier 更强 | 仅保留当前 batch/barrier |
| 禁止 | 旧包 UI 整体覆盖 | 不拿 | 会破坏客户门户和 `/admin` 结构 | 只迁移控件/功能块 |

---

## 2. 运行分工：Team 操作台服务器 vs 提链服务器

现有部署分工必须保留并强化。

```text
Team 操作台服务器
  角色：内部生产作业台，专门搓号 / join / fire / auth / seed / 任务监控
  数据：Redis 账号池、Seed 池、job、log、join result、授权 sub2
  入口：/admin/operations/ 或独立 team ops 部署
  目标：高并发、低阻塞、批量作业效率

提链服务器 / production node / example.com
  角色：客户门户、用户管理、钱包、订单、提货、客户 API、运营商业后台
  数据：PostgreSQL 商业事实 + Redis 内部作业 + R2 artifact
  入口：/、/api/customer/*、/admin/、/admin/customers/
  目标：客户可访问、账本可靠、订单与交付闭环
```

### 2.1 不能混淆的边界

- Team 操作台可以创建 join/auth job；客户门户不能直接触发搓号。
- 提链服务器保留客户管理、商品、钱包、订单、API Token、Hub 设置。
- Fire 热路径不写 PostgreSQL，不打客户订单系统。
- 授权成功后的 sub2 可以作为内部 Redis 授权池，也可以经后续 outbox/adapter 投递到客户 Hub；客户 Hub live 仍必须有业务授权门。

### 2.2 最终生产架构

```text
                         ┌────────────────────────────┐
                         │        提链服务器           │
                         │  example.com / 客户门户    │
                         │  PG 钱包/订单/R2/Hub 设置   │
                         └─────────────┬──────────────┘
                                       │
                         outbox / adapter / artifact
                                       │
┌────────────────────────────┐         │
│      Team 操作台服务器      │◀────────┘
│ Redis 账号池 / Seed 池      │
│ barrier fire / auto-auth    │
│ Go/Python Team Auth engines │
└────────────────────────────┘
```

---

## 3. 旧包能力盘点与代码位置

### 3.1 自动授权编排

| 项 | 旧包位置 | 当前状态 | 合并方式 |
|---|---|---|---|
| `JoinConfig.AutoAuth` | `.analysis/team1-zip-extracted/jobs.go:17-29` | 当前无 | 加回，但只控制 fire 后异步授权 |
| `AuthConcurrency` / `AuthRetries` | `.analysis/team1-zip-extracted/jobs.go:17-29` | 当前无 | 加回 |
| `AuthProxyIDs` | `.analysis/team1-zip-extracted/jobs.go:17-29` | 当前无 | 改名/语义改为 `AuthSeedIDs` |
| `autoAuthEligibleAccountIDs` | `.analysis/team1-zip-extracted/jobs.go:147-173` | 当前无 | 复用逻辑，适配当前 `AccountDetail` |
| `queueAutoTeamAuth` | `.analysis/team1-zip-extracted/jobs.go:175-202` | 当前无 | 复用设计，改成支持 batch + barrier |

旧包核心逻辑：

```text
if !AutoAuth: return
successIDs 去重
ListAccountDetails
跳过 Authorized
跳过 !MailMatched
CreateTeamAuthJob(eligible)
写 join job log
```

当前应扩展成：

```text
if !AutoAuth: return
successIDs 去重
按 workspaceID 二次确认结果属于目标空间
跳过 Authorized
跳过 !MailMatched
按 AuthEngine / AuthSeedIDs / AuthConcurrency 创建 TeamAuthJob
关联 parent_job_id = joinJobID
```

---

### 3.2 Go Team OAuth 授权引擎

| 项 | 旧包位置 | 当前状态 | 合并方式 |
|---|---|---|---|
| `goTeamAuthenticator` | `.analysis/team1-zip-extracted/team_auth_go.go:53-61` | 当前无 | 可整包复制后改类型/headers |
| `Login` | `.analysis/team1-zip-extracted/team_auth_go.go:121-181` | 当前无 | 作为 `TeamAuthEngineGo.Login` |
| `initializeOAuth` | `.analysis/team1-zip-extracted/team_auth_go.go:183-207` | 当前无 | 复制 |
| `authorizeContinue` | `.analysis/team1-zip-extracted/team_auth_go.go:209-230` | 当前无 | 复制 |
| `sendEmailOTP` | `.analysis/team1-zip-extracted/team_auth_go.go:232-249` | 当前无 | 复制 |
| `validateEmailOTP` | `.analysis/team1-zip-extracted/team_auth_go.go:251-282` | 当前无 | 复制 |
| `followRedirects` | `.analysis/team1-zip-extracted/team_auth_go.go:284-342` | 当前无 | 复制，增加观测字段 |
| `selectWorkspace` | `.analysis/team1-zip-extracted/team_auth_go.go:343-369` | 当前无 | 复制 |
| `selectUnifiedSession` | `.analysis/team1-zip-extracted/team_auth_go.go:371-399` | 当前无 | 复制 |
| `exchangeCodexToken` | `.analysis/team1-zip-extracted/team_auth_go.go:401-447` | 当前无 | 复制 |
| `buildSub2Account` | `.analysis/team1-zip-extracted/team_auth_go.go:521-553` | 当前已有 Python 生成路径 | 复用输出格式 |

旧包 OAuth 链：

```text
PKCE state/verifier/challenge
  → authorize URL
  → initializeOAuth
  → authorizeContinue
  → email OTP if needed
  → follow redirects until callback code
  → /oauth/token exchange
  → tokenContainsWorkspace
  → buildSub2Account
```

当前合并要求：

- Go 是 Team 搓号台默认授权引擎；Python 不再作为新架构中心。
- Python 只保留为显式 `engine=python` 或 `engine=auto` 的临时 fallback / debug / legacy 对拍。
- 同一 `TeamAuthJob` 可以配置 `engine=go|python|auto`，但生产默认必须是 `go`。
- `auto` 推荐顺序：Go → 只有 route bug / 临时兼容类错误才 fallback Python；Sentinel drift、invalid_grant、workspace mismatch、edge/proxy 类错误不 fallback Python。
- 授权并发先靠更多 Seed/SID/region/style 扩容，再提升 worker；禁止单 seed 硬拉。
- 每个账号的授权输出必须仍写入 `UpsertAuthorizedSub2Account`。

---

### 3.3 OTP / TOTP / Outlook / IMAP

| 项 | 旧包位置 | 当前状态 | 合并方式 |
|---|---|---|---|
| `MailCredential.TotpSecret` | `.analysis/team1-zip-extracted/store.go:64-72` | 当前无 | 加回 Redis 加密字段 `totp_cipher` |
| `MailCredential.AccessToken` | `.analysis/team1-zip-extracted/store.go:64-72` | 当前无 | 可选；用于 `email----password----2fa_secret----AT` 绑定 |
| `ParseMailCredentials` 新格式 | `.analysis/team1-zip-extracted/mail_credentials.go:12-80` | 当前仅旧 refresh token 格式 | 合并 parser |
| `currentTOTPCode` | `.analysis/team1-zip-extracted/totp.go:51-57` | 当前无 | 可整文件复制 |
| `waitForOutlookOTP` | `.analysis/team1-zip-extracted/outlook_otp.go:64-144` | 当前无 | 可整文件复制 |
| IMAP fallback | `.analysis/team1-zip-extracted/outlook_otp.go:313-548` | 当前无 | 复制，保留超时/重试 |

需要支持两种导入格式：

```text
email----password----2fa_secret----AT
email----password----client_id----mail_refresh_token
```

设计要求：

- 2FA secret 走 `totp_cipher` 加密存 Redis。
- refresh token 继续走 `refresh_cipher`。
- AT 只用于导入时校验邮箱/绑定账号，不必须长期保存。
- 如果 `TotpSecret` 存在，OTP 获取优先本地 TOTP。
- 如果没有 TOTP，则走 Microsoft message HTTP。
- HTTP 失败再走 IMAP XOAUTH2 fallback。
- OTP 等待时间默认 180s，可配置。

---

### 3.4 Sentinel Go 包装

| 项 | 旧包位置 | 当前状态 | 合并方式 |
|---|---|---|---|
| `sentinel_go.go` | `.analysis/team1-zip-extracted/sentinel_go.go` | 当前无 | 可复制为 Go engine 私有依赖 |
| `openai_sentinel_quickjs.js` | 根目录已有同名 JS | 当前仍存在 | 复用现有文件，校验版本 |
| `sentinelToken` | `.analysis/team1-zip-extracted/sentinel_go.go:59-126` | 当前 Go auth 无 | 仅 Team Auth 使用，不进 fire |
| `ensureSentinelAssets` | `.analysis/team1-zip-extracted/sentinel_go.go:128-164` | 当前无 | 复制，缓存到 `runs/go/sentinel` |

规则：

- Sentinel 只属于 Team Auth / OAuth 阶段。
- 禁止在 barrier fire 热路径调用 Sentinel。
- Node/JS 执行失败必须作为账号级失败，不拖垮整批。
- Sentinel SDK 版本变化必须可观测：job log 写版本号，不写 token。

---

### 3.5 授权代理池 / Seed 路由

旧包有 `AuthProxyIDs`，但它是旧 proxy URL 语义。
当前必须改成 Seed/SID 语义。

当前可复用位置：

| 当前能力 | 位置 | 用途 |
|---|---|---|
| `ParseProxySeedEntry` | `proxy_seed.go` | Redis seed → seed struct |
| `BuildProxySession` | `proxy_seed.go` | seed → SID session URL |
| `NewHTTPClient` | `workspace.go` | batch/普通授权 HTTP client |
| `NewBarrierHTTPClient` | `workspace.go` | fire/warm client，不直接用于 auth unless needed |
| `ProbeChatGPTSurface` | `probe.go` | auth 前可选轻探针 |

Team Auth 应新增：

```go
type TeamAuthConfig struct {
    WorkspaceID    string
    Concurrency    int
    Retries        int
    Engine         string // python | go | auto
    SeedIDs        []int64
    Country        string
    MaxSIDAttempts int
    ParentJobID    string
}
```

授权 worker 路由：

```text
for each account:
  route = direct if no seed
  else seed[index % len(seeds)]
  for sidAttempt <= MaxSIDAttempts:
      session = BuildProxySession(seed, Country, ttl=10)
      optional probe auth surface
      run engine through session.URL
```

不能做：

- 不允许把 canonical seed URL 直接当 proxy 会话打授权。
- 不允许授权失败后无限换 SID。
- 不允许一个账号授权失败取消整 job。

---

### 3.6 批次号 / 状态重置 / 开通查询

旧包实用但非核心。

| 能力 | 旧包位置 | 当前状态 | 合并方式 |
|---|---|---|---|
| 批次号字段 | `.analysis/team1-zip-extracted/store.go` `SetAccountBatch` | 当前无 | Redis account hash 恢复 `batch_no` |
| UI 批次号过滤 | 旧 `templates/index.html` + `static/app.js` | 当前无 | 放 `/admin/operations/` 账号池 |
| 状态重置 | 旧 route `POST /api/accounts/reset-state` | 当前无 | 新 route `POST /admin/api/accounts/reset-state` |
| 开通状态查询 | 旧 route `POST /api/accounts/status-check` | 当前无 | 新 route `POST /admin/api/accounts/status-check` |

实现优先级低于 auto-auth。

---

## 4. 彻底目标架构

### 4.1 作业流

```text
Admin / Team 操作台
  POST /admin/api/jobs/join
      mode=barrier
      auto_auth=true
      auth_engine=go|python|auto
      auth_seed_ids=...
      auth_concurrency=...

JobManager.CreateJoinJob
  ├─ mode=batch   → runJoinJob
  └─ mode=barrier → runBarrierJoinJob

runBarrierJoinJob
  Load accounts/seeds
  Warm/probe sessions
  Fire RequestJoinOnce
  Sink Redis results
  Collect successAccountIDs
  QueueAutoTeamAuth(successAccountIDs)

QueueAutoTeamAuth
  Filter authorized/unmatched
  CreateTeamAuthJob(parent_job_id=joinJobID)

runTeamAuthJob
  Resolve engine
  Resolve seed/SID route per account
  Run Go or Python auth engine
  Store authorized sub2
  Update counters/results
  Optional export/Hub/outbox later
```

### 4.2 数据流

```text
Redis accounts
  ├─ access_token_cipher
  ├─ latest_workspace/result
  ├─ mail matched state
  └─ authorized sub2 json

Redis mail credentials
  ├─ password_cipher
  ├─ refresh_cipher
  ├─ totp_cipher
  └─ client_id

Redis seeds
  └─ canonical seed URL only

Job result
  ├─ join result: requested/joined/failed
  └─ auth result: authorized/failed/skipped
```

### 4.3 跨服务器职责

```text
Team 操作台服务器：
  - 接收 AT / Seed / 邮箱凭据
  - 跑 join barrier
  - 跑 Team Auth
  - 产出 sub2
  - 维护 Redis 授权池

提链服务器：
  - 客户登录/订单/钱包/API
  - 客户 Hub 配置
  - 从内部授权池或 artifact 流拿货
  - R2 加密交付
  - 不直接执行 barrier fire
```

---

## 5. API 设计

### 5.1 Join 创建接口扩展

当前：`POST /admin/api/jobs/join`

新增 form fields：

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `auto_auth` | bool | false | join 成功后自动授权 |
| `auth_engine` | enum | `python` | `python` / `go` / `auto` |
| `auth_concurrency` | int | 5 | 1–50，建议独立于 fire concurrency |
| `auth_retries` | int | 2 | 0–5 |
| `auth_use_stored_seeds` | bool | false | 授权走 Redis Seed 池 |
| `auth_seed_ids` | csv | empty | 指定授权 Seed |
| `auth_country` | string | join country | 授权 SID 国家 |
| `auth_max_sid_attempts` | int | 5 | 每账号授权最多 SID 尝试 |

约束：

- `mode=barrier` 时，`auto_auth` 只在 sink 后生效。
- `auto_auth=true` 时，不改变 fire 的 wait/retry 语义。
- `auth_concurrency` 不得等于 fire concurrency；默认小很多，保护邮箱/Microsoft/OpenAI auth 端。

### 5.2 Team Auth 创建接口扩展

当前：`POST /admin/api/jobs/team-auth`

新增 form fields：

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `engine` | enum | `python` | `python` / `go` / `auto` |
| `seed_ids` | csv | empty | 授权 seed |
| `use_stored_seeds` | bool | false | 用全部 Redis seed |
| `country` | string | `JP` | SID 国家 |
| `max_sid_attempts` | int | 5 | 1–20 |
| `parent_job_id` | string | empty | auto-auth 来源 job |

响应仍返回 `Job`。

### 5.3 Job detail 扩展

`GET /admin/api/jobs/{id}` 增加可选字段：

```json
{
  "parent_job_id": "join-...",
  "engine": "go",
  "route_summary": "seed 12 / country JP / sid attempts 5",
  "skipped_unmatched": 3,
  "skipped_authorized": 8,
  "queued_auth": 92
}
```

---

## 6. Go 类型设计

### 6.1 JoinConfig

```go
type JoinConfig struct {
    WorkspaceID      string
    ProxyIDs         []int64
    Concurrency      int
    Mode             string
    WaitMember       bool
    MemberTimeout    time.Duration
    RetryAttempts    int
    AssignmentOffset int
    Country          string
    MaxSIDAttempts   int

    AutoAuth          bool
    AuthEngine        string
    AuthConcurrency   int
    AuthRetries       int
    AuthSeedIDs       []int64
    AuthCountry       string
    AuthMaxSIDAttempts int
}
```

### 6.2 TeamAuthConfig

```go
type TeamAuthConfig struct {
    WorkspaceID     string
    Concurrency     int
    Retries         int
    Engine          string // python | go | auto
    SeedIDs         []int64
    Country         string
    MaxSIDAttempts  int
    ParentJobID     string
}
```

### 6.3 TeamAuthEngine

```go
type TeamAuthEngine interface {
    Name() string
    Login(ctx context.Context, input TeamAuthLoginInput) (json.RawMessage, error)
}

type TeamAuthLoginInput struct {
    Account     Account
    Credential  MailCredential
    WorkspaceID string
    ProxyURL    string
    Logf        func(string)
}
```

实现：

```text
PythonTeamAuthEngine
GoTeamAuthEngine
AutoTeamAuthEngine
```

`AutoTeamAuthEngine` 策略：

```text
try Go
  if deterministic unsupported account type (SSO / phone required / missing OTP capability): fallback Python if configured
  if transient network/proxy: retry same engine with new SID
  if credential invalid: no fallback storm
```

---

## 7. 文件级开发清单

### 7.1 必改文件

- [ ] `jobs.go`
  - [ ] 扩展 `JoinConfig`
  - [ ] 扩展 `TeamAuthConfig`
  - [ ] 恢复/重写 `autoAuthEligibleAccountIDs`
  - [ ] 恢复/重写 `queueAutoTeamAuth`
  - [ ] `runBarrierJoinJob` 收集 successIDs 并 sink 后 queue auth
  - [ ] `runJoinJob` batch 成功后也 queue auth
  - [ ] `runTeamAuthJob` 支持 engine + Seed/SID route
  - [ ] job counters 区分 skipped/authorized/failed

- [ ] `server.go`
  - [ ] `createJoin` 解析 auto-auth fields
  - [ ] `createTeamAuth` 解析 engine/seed fields
  - [ ] 新增/恢复 `accounts reset-state` route
  - [ ] 新增/恢复 `accounts status-check` route
  - [ ] `jobDetail`/`jobResults` 输出 auth metadata

- [ ] `store.go`
  - [ ] `MailCredential` 加 `TotpSecret` / 可选 `AccessToken`
  - [ ] `UpsertMailCredential` 存 `totp_cipher`
  - [ ] `GetMailCredential` 读 `totp_cipher`
  - [ ] `mailCredentialReady`
  - [ ] `ListMailCredentialSummaries` 若 UI 需要
  - [ ] `SetAccountBatch`
  - [ ] `ResetAccountStates`
  - [ ] job hash 增加 parent/engine/skipped counters（或 result 层统计）

- [ ] `mail_credentials.go`
  - [ ] 合并旧包 parser
  - [ ] 支持 `email----password----2fa_secret----AT`
  - [ ] 支持 `email----password----client_id----mail_refresh_token`
  - [ ] AT 邮箱一致性校验

- [ ] `workspace.go`
  - [ ] 确认 Team Auth 可复用 `NewHTTPClient(proxyURL)`
  - [ ] 不把 `NewBarrierHTTPClient` 强塞授权流程，除非明确需要

- [ ] `static/app.js`
  - [ ] 请求空间页增加 `auto_auth`
  - [ ] 增加 auth engine 选择
  - [ ] 增加 auth concurrency / retries
  - [ ] 增加 auth seed 选项
  - [ ] Team 授权页增加 engine + seed controls
  - [ ] Job 监控显示 auto-auth 子任务跳转

- [ ] `templates/index.html`
  - [ ] 请求空间表单加自动授权区块
  - [ ] Team 授权区块加授权引擎 / Seed 池
  - [ ] 账号池恢复批次号筛选 / 状态 reset / 开通查询按钮

- [ ] `docs/admin-operations-api.md`
  - [ ] 更新 join/team-auth 参数表
  - [ ] 更新新增路由

- [ ] `docs/barrier-1000-concurrency.md`
  - [ ] 补充 auto-auth 后处理不属于热路径

### 7.2 可整包复制后适配的旧包文件

- [ ] `.analysis/team1-zip-extracted/team_auth_go.go` → `team_auth_go.go`
  - [ ] 先复制到当前根目录
  - [ ] 解决与现有函数重名
  - [ ] 接入 `TeamAuthEngine` 接口
  - [ ] 替换硬编码 log 为 job logger

- [ ] `.analysis/team1-zip-extracted/outlook_otp.go` → `outlook_otp.go`
  - [ ] 复制
  - [ ] 接入 current `MailCredential`
  - [ ] 复用 `sleepContext`，避免重复定义冲突

- [ ] `.analysis/team1-zip-extracted/totp.go` → `totp.go`
  - [ ] 复制
  - [ ] 加测试

- [ ] `.analysis/team1-zip-extracted/sentinel_go.go` → `sentinel_go.go`
  - [ ] 复制
  - [ ] 确认 `openai_sentinel_quickjs.js` embed 路径
  - [ ] Sentinel asset 缓存目录改为 `runs/go/sentinel`
  - [ ] 不进 fire 热路径

### 7.3 不复制，只借鉴的旧包代码

- [ ] 旧 `runJoinJob`
  - 原因：当前 batch/barrier 已经更强。

- [ ] 旧 `templates/index.html` 整体
  - 原因：会破坏 `/admin/operations/` 与客户门户结构。

- [ ] 旧 proxy URL round-robin
  - 原因：当前 Seed/SID 是更高层抽象。

---

## 8. 详细阶段计划

### Phase A：自动授权编排，不动授权引擎

目标：先把 fire 后自动创建授权 job 跑通，授权仍用当前 Python。

- [ ] 扩展 `JoinConfig`：`AutoAuth/AuthEngine/AuthConcurrency/AuthRetries/AuthSeedIDs/AuthCountry/AuthMaxSIDAttempts`
- [ ] `createJoin` 解析 auto-auth fields
- [ ] `queueAutoTeamAuth` 按当前代码重写
- [ ] `autoAuthEligibleAccountIDs` 按当前 `ListAccountDetails` 实现
- [ ] `runBarrierJoinJob` 收集 `requested` 成功账号
- [ ] `runBarrierJoinJob` sink 完成后调用 `queueAutoTeamAuth`
- [ ] `runJoinJob` batch 成功账号也调用 `queueAutoTeamAuth`
- [ ] Team Auth job 写 `ParentJobID`
- [ ] UI 请求空间加自动授权区块
- [ ] Job log 显示：跳过未匹配、跳过已授权、创建 auth job id

验收：

- [ ] `mode=barrier&auto_auth=false` 行为完全不变
- [ ] `mode=barrier&auto_auth=true` fire 时间不增加明显阻塞；auth job 在 sink 后创建
- [ ] 没有匹配邮箱凭据时，只写跳过日志，不创建无效授权任务
- [ ] 已授权账号不会重复授权
- [ ] batch join 也可 auto-auth

### Phase B：Team Auth Seed/SID 路由

目标：授权阶段也能使用当前 Seed 池，不再直连或固定代理。

- [ ] `TeamAuthConfig` 加 `SeedIDs/Country/MaxSIDAttempts`
- [ ] `createTeamAuth` 解析 seed fields
- [ ] `runTeamAuthJob` 读取 seeds
- [ ] 每账号派生 SID session
- [ ] SID 失败按账号重试，不停 job
- [ ] UI Team Auth 增加“使用 Redis Seed 池”
- [ ] auto-auth 的 `AuthSeedIDs` 传递给 `TeamAuthConfig`

验收：

- [ ] 无 seed 时保持直连
- [ ] 有 seed 时日志显示 seed id / country / sid attempt，不显示完整密码
- [ ] seed 无效只影响对应账号或 job 预检失败，错误清晰
- [ ] 授权代理与 fire 代理可分开配置

### Phase C：Go Team Auth 引擎并存

目标：旧包 Go OAuth 授权链接入为可选引擎。

- [ ] 复制 `team_auth_go.go`
- [ ] 封装 `GoTeamAuthEngine`
- [ ] `runTeamAuthJob` 支持 `engine=go`
- [ ] `engine=python` 保持当前行为
- [ ] `engine=auto` 先 Go，按错误分类 fallback Python
- [ ] 输出统一 `json.RawMessage` sub2 account
- [ ] 写入 `UpsertAuthorizedSub2Account`

验收：

- [ ] Python 引擎原有测试/行为不变
- [ ] Go 引擎缺凭据时返回账号级失败
- [ ] Go 引擎 token 不含目标 workspace 时失败，不入库
- [ ] Go 引擎成功 sub2 与 Python 导出结构兼容

### Phase D：OTP / TOTP / IMAP fallback

目标：提升 Go engine 授权成功率。

- [ ] `MailCredential` 加 `TotpSecret`
- [ ] Redis 加 `totp_cipher`
- [ ] parser 支持 2FA secret + AT
- [ ] 复制 `totp.go`
- [ ] 复制 `outlook_otp.go`
- [ ] `waitForOutlookOTP` 优先 TOTP
- [ ] Microsoft HTTP 失败后 IMAP fallback
- [ ] UI 文案改为支持两种接码格式

验收：

- [ ] TOTP secret 可生成 6 位码
- [ ] refresh token 格式仍可用
- [ ] 旧 Redis 里没有 `totp_cipher` 的记录仍可读
- [ ] 导入 AT 邮箱不匹配时报错

### Phase E：批次号与运维工具

目标：恢复旧包实用运维能力。

- [ ] Redis account hash 恢复 `batch_no`
- [ ] `SetAccountBatch`
- [ ] UI 请求空间页支持批次号
- [ ] 账号池显示/筛选批次号
- [ ] `POST /admin/api/accounts/reset-state`
- [ ] `POST /admin/api/accounts/status-check`
- [ ] `GET /admin/api/mail-credentials`（如需要）
- [ ] `DELETE /admin/api/mail-credentials`（如需要）

验收：

- [ ] 批次号不影响 fire 排布
- [ ] reset 只清 join/auth 状态，不删 token/凭据
- [ ] status-check 有并发上限，不当作 fire 替代品

### Phase F：生产力与负荷优化

目标：提高吞吐，降低人工和服务器阻塞。

- [ ] Job parent-child linkage：join job 自动显示 auth child job
- [ ] Auth job rate class：邮箱/OTP 慢 IO 独立 worker pool
- [ ] Seed health cache：短期失败 seed 降权，不每次全量探针
- [ ] Auth result dedupe：同 workspace 已授权直接复用，不重跑 OAuth
- [ ] Export automation：auth 完成自动导出 sub2 ZIP/JSON 到 job artifact
- [ ] Retry classification：凭据错/需要手机号/SSO 不重试；网络/代理错才换 SID
- [ ] UI 一键链路：导入账号+邮箱+Seed → fire → auto-auth → export
- [ ] Team 操作台和客户提链解耦：客户订单只消费已授权库存，不等待现场搓号

验收：

- [ ] fire 任务结束后 UI 能看到 auth 子任务
- [ ] auth 子任务不阻塞客户门户
- [ ] 客户门户订单只依赖已入库 supply，不直接等待 external auth
- [ ] 队列失败能重放，不重复扣客户账本

---

## 9. 失败分类与重试策略

### 9.1 Join fire

| 错误 | 当前/目标行为 |
|---|---|
| warm failed | 不进入 fire 或记 warm_failed；不影响其他枪 |
| request network error | 当前 shot failed |
| seat full | 只记 seat_full，不停其他枪 |
| ctx cancelled | job cancelled |

### 9.2 Team Auth

| 错误 | 重试策略 |
|---|---|
| proxy dial / timeout | 换 SID 重试，最多 `MaxSIDAttempts` |
| OTP 暂未到 | 等待窗口内 poll，超时账号失败 |
| wrong OTP | 重新发 OTP，最多 2 次，旧包已有逻辑 |
| password invalid | 不重试，不 fallback |
| refresh token invalid | 不重试，标记 credential invalid |
| phone required | 不重试，标记 manual_required |
| SSO unsupported by Go | `engine=auto` 可 fallback Python；`engine=go` 失败 |
| token workspace mismatch | 不入库，不重试 |
| Sentinel failure | 可换 SID/重试一次；仍失败则账号失败 |

---

## 10. 数据与状态机

### 10.1 JoinResult 不变

继续使用当前 join result：

```text
requested / joined / failed
workspace_id
account_id
error
created_at
```

### 10.2 AuthResult 建议新增

当前授权结果多靠 sub2 授权入库和 job log。建议新增 Redis result：

```go
type TeamAuthResult struct {
    JobID       string
    ParentJobID string
    AccountID   int64
    Email       string
    WorkspaceID string
    Engine      string
    Route       string // direct | seed#N
    Status      string // authorized | skipped | failed
    SkipReason  string // unmatched | already_authorized
    Error       string
    CreatedAt   string
}
```

好处：

- UI 可显示授权进度。
- 可导出失败原因。
- 可以统计哪个 Seed/engine 成功率高。
- 自动补跑能只选失败账号。

---

## 11. UI 彻底方案

### 11.1 请求空间页

新增区块：

```text
[ ] fire 后自动 Team 授权
    授权引擎: Python / Go / Auto
    授权并发: 5
    授权重试: 2
    [ ] 授权使用 Redis Seed 池
    授权国家: JP/US/HK/SG/GB/DE/BR
    每号最大 SID 尝试: 5
```

规则：

- 选 barrier 时仍禁用 membership/retry。
- auto-auth 区块要明确显示：不会进入 fire 热路径。
- fire job 完成后显示 auth child job 链接。

### 11.2 Team 授权页

新增：

```text
Team Workspace ID
授权引擎: Python / Go / Auto
授权并发
授权重试
[ ] 使用 Redis Seed 池
Seed 国家
SID 尝试
[按钮] 开始 Team 授权
```

### 11.3 账号池

恢复：

- 批次号列
- 批次号筛选
- 已匹配/未匹配筛选
- 已授权/未授权筛选
- 重置状态
- 开通查询
- 选择全部已匹配

### 11.4 Job 监控

新增展示：

```text
Join job:
  fire 总数 / ready 数 / requested / failed / seat_full
  auto-auth: queued child job xxx / skipped unmatched / skipped authorized

Auth job:
  engine
  authorized / skipped / failed
  OTP waiting
  proxy/SID retry summary
```

---

## 12. 测试计划

### 12.1 单元测试

- [ ] `ParseMailCredentials` 支持 refresh token 格式
- [ ] `ParseMailCredentials` 支持 TOTP + AT 格式
- [ ] AT 邮箱不匹配报错
- [ ] TOTP secret normalize/generate
- [ ] `autoAuthEligibleAccountIDs` 跳过已授权
- [ ] `autoAuthEligibleAccountIDs` 跳过未匹配
- [ ] `queueAutoTeamAuth` 无 eligible 不创建 job
- [ ] `queueAutoTeamAuth` 有 eligible 创建 child job
- [ ] Team Auth Seed route 派生 SID，不使用 canonical seed 直打
- [ ] `engine=python` 保持旧当前行为
- [ ] `engine=go` workspace mismatch 不入库

### 12.2 集成测试

- [ ] barrier fire 成功后自动创建 auth job
- [ ] batch join 成功后自动创建 auth job
- [ ] auto-auth 不改变 barrier hot path 日志/Redis 写入时机
- [ ] auth job 使用 Redis Seed 池
- [ ] auth job 部分失败不影响成功账号入库
- [ ] sub2 export 能包含 auto-auth 成功账号

### 12.3 生产冒烟

Team 操作台：

- [ ] 无真实上游写入的本地/mock fire
- [ ] 1 个测试账号手动 Team Auth Python
- [ ] 1 个测试账号 Go Team Auth
- [ ] barrier 低并发 fire + auto-auth child job 创建
- [ ] auth 失败分类显示正确

提链服务器：

- [ ] `/` 客户门户仍 200
- [ ] `/admin/` 未授权 401
- [ ] `/admin/operations/` auth 后可见新增控件
- [ ] 客户订单/钱包 API 不受 auto-auth 改动影响

---

## 13. 发布顺序

1. Phase A 合并 auto-auth 编排，但 engine 仅 Python。
2. 部署 Team 操作台验证 fire 不受影响。
3. Phase B 合并 auth Seed/SID。
4. 小批量授权验证。
5. Phase C/D 引入 Go engine + OTP/TOTP。
6. Go engine 先灰度，仅选中账号使用。
7. Phase E 恢复批次/状态工具。
8. Phase F 做生产力优化。

禁止顺序：

- 禁止先复制 Go OAuth 引擎再改 fire。
- 禁止把旧 UI 覆盖当前 `/admin/operations/`。
- 禁止把 auto-auth 放进 barrier fire goroutine。
- 禁止客户门户直接调用 Team 操作台实时搓号。

---

## 14. 完成定义

这个方案真正完成，必须同时满足：

- [ ] 当前 barrier fire 语义不变：热路径不写 Redis/log，不授权，不重试，不等 membership。
- [ ] fire 完成后可自动创建 Team Auth child job。
- [ ] auto-auth 会跳过已授权和未匹配接码账号。
- [ ] Team Auth 支持 Python / Go / Auto 引擎。
- [ ] Team Auth 支持 Seed/SID 路由。
- [ ] TOTP / Outlook / IMAP fallback 可用。
- [ ] 授权结果有结构化结果，不只靠日志。
- [ ] 批次号/状态重置/开通查询恢复到 `/admin/api`。
- [ ] Team 操作台和提链客户门户职责不混淆。
- [ ] 客户门户订单/钱包/提货逻辑不依赖现场 fire。
- [ ] 文档、API 表、UI 文案同步更新。

---

## 15. 最小可交付版本

如果只做最小但正确的一版：

- [ ] `JoinConfig` 加 auto-auth 字段
- [ ] `queueAutoTeamAuth` + `autoAuthEligibleAccountIDs`
- [ ] `runBarrierJoinJob` sink 后调用 auto-auth
- [ ] `runJoinJob` sink 后调用 auto-auth
- [ ] `TeamAuthJob.ParentJobID`
- [ ] UI 加“fire 后自动授权”复选框
- [ ] 授权仍用当前 Python

这个版本就能满足：

```text
不舍弃 fire 齐射逻辑，又拿到旧包最有价值的自动授权编排。
```

之后再逐步做 Go engine / TOTP / Seed auth。

---

## 16. 关键代码引用清单

### 旧包可复用

```text
.analysis/team1-zip-extracted/jobs.go:147-202        auto-auth 编排
.analysis/team1-zip-extracted/team_auth_go.go        Go Team OAuth engine
.analysis/team1-zip-extracted/outlook_otp.go         Outlook OTP + IMAP fallback
.analysis/team1-zip-extracted/totp.go                TOTP
.analysis/team1-zip-extracted/sentinel_go.go         Sentinel Go wrapper
.analysis/team1-zip-extracted/mail_credentials.go    新接码格式 parser
.analysis/team1-zip-extracted/store.go:638-746       totp_cipher / mailCredentialReady
```

### 当前必须保留/适配

```text
jobs.go:478-758          runBarrierJoinJob，不破坏 fire
jobs.go:760-1003         batch join，保留但可接 auto-auth
server.go:665-790        createJoin，扩展字段
static/app.js:642-657    当前手动 Team Auth submit
proxy_seed.go            Seed/SID 解析与派生
probe.go                 Seed 探针
workspace.go             HTTP client / RequestJoinOnce / WarmHTTPClient
customer_*.go            客户门户，不直接搓号
```
