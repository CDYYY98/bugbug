# GPT Register 可复用 Go 引擎能力合并彻底方案

> 日期：2026-07-31  
> 状态：开发计划 / 合并规格，尚未实现。  
> 目标：在不破坏当前 `Seed/SID → probe → warm → barrier fire → sink` 的前提下，系统性吸收 `<dependency-root>/go-email-protocol` 中更成熟的 Go 引擎、资源座位、SID、邮箱 provider、Sentinel、指纹、传输与失败分类能力。  
> 结论：`<reference-root>\team-package.zip` 是 **Team 授权业务流** 参考；`GPT Register` 是 **底层引擎与可靠性治理** 参考。两者分层合并，不整包替换。  
> 证据来源：当前仓库 `<project-root>`、旧包解压副本 `.analysis/team1-zip-extracted`、外部只读源码 `<dependency-root>/go-email-protocol`。

相关文档：

- `docs/team-auto-auth-old-package-integration-plan.md` — 旧包 Team auto-auth 业务流合并主计划。
- `docs/barrier-1000-concurrency.md` — 当前 barrier fire 语义。
- `docs/seed-sid-barrier-proxy-development.md` — 当前 Seed/SID/probe 语义。
- `docs/join-fingerprint-and-sentinel-boundary.md` — Sentinel 边界：auth/注册 enforcement，不是 join 通用头。
- `docs/operations-deployment-boundaries.md` — Team 操作台 vs 提链服务器边界。

---

## 0. 总结论

### 0.1 取舍一句话

```text
旧包 team (1).zip：拿 Team 授权业务链。
GPT Register：拿 Go 引擎底座、资源治理、SID/seat、邮箱 provider、Sentinel 强化、指纹/transport 参考。
当前 bugteam：保留 barrier fire / Seed/SID / 客户门户 / PG 账本。
```

### 0.1.1 用户最新决策：Go-first + seed breadth-first

硬决策：Team 搓号台后续 **能用 Go 就用 Go**。Python 不再作为新架构中心，只保留临时 fallback / debug / legacy 对拍。

并发效率的正确提升顺序不是单 seed 硬拉 worker，而是：

```text
更多 seed / 多 region / 多 style
  → 每账号独立 SID
  → admission seat 控 MaxPerSID/MaxPerMailbox
  → 再提升 AuthConcurrency
```

默认策略：

```text
AuthEngine 默认 go。
Python 只在明确配置 engine=python 或 engine=auto 且错误可 fallback 时使用。
扩容优先补 seed breadth；同一个 seed/SID 不靠高并发硬冲。
```

这条决策覆盖本文后续所有 `auto` / `python` 表述：凡未特别说明，生产默认按 Go-first 执行。


### 0.2 最终拼装形态

```text
当前 barrier fire
  → sink 成功账号
  → 旧包 autoAuthEligible / queueAutoTeamAuth 思路
  → TeamAuthJob
  → GPT Register admission/resource seat
  → GPT Register mailbox provider / Graph cache / cooldown
  → 旧包 Go Team OAuth 业务流
  → GPT Register Sentinel pin/drift/SO/Turnstile 能力
  → sub2 export + Redis authorized inventory
```

### 0.3 禁止项

- [ ] 不拿 GPT Register 的注册 FSM 替换 Team 授权业务流。
- [ ] 不拿旧包 join 执行模型替换当前 barrier fire。
- [ ] 不让客户门户或提链服务器直接触发实时搓号/fire/auth。
- [ ] 不在 `RequestJoinOnce` / barrier hot path 现场跑 Sentinel、Graph、OTP、Redis 写入或 SDK 下载。
- [ ] 不把 lab/mailat 当 Team 授权主 provider。
- [ ] 不把 `icloud_api` 默认用于 Team 授权，除非库存实际是 HME/code_url 型邮箱。
- [ ] 不把 Python 作为 Team 搓号台默认生产引擎；默认必须是 Go。
- [ ] 不用单 seed / 少 seed 硬拉并发；先扩 seed 数、region 数、style 多样性，再升 worker。


---

## 1. 决策矩阵：哪些拿，怎么拿

| 模块 | GPT Register 位置 | 当前 / 旧包状态 | 是否拿 | 合并方式 |
|---|---|---|---|---|
| admission seat | `<dependency-root>/go-email-protocol/internal/admission/admission.go:44-170` | 当前 Team Auth 只有并发数；旧包 proxy round-robin | **必拿** | 抽象成内部 `AuthAdmissionController`，按 account/mailbox/proxy/SID/domain 限流 |
| proxy resource lease | `internal/proxy/pool.go:14-151` | 当前有 Redis proxy/seed，但 Team Auth 未资源化 | **拿思想** | 不复制 DB 表，映射到当前 Redis/Seed 存储；保留 lease/cooldown/success 状态 |
| proxy_seed sticky SID | `internal/proxy/seed.go:16-25`, `180-220`, `334-405` in runner | 当前已有 Seed/SID；旧包无 | **必拿设计** | 当前 `proxy_seed.go` 已有基础，补 region/style rotation、resource key、SID attempt budget |
| mailbox lease/cooldown | `internal/mailbox/outlook_token.go:252-390`, `icloud_api.go:40-97` | 旧包只按 Redis credential 取；无 provider pool 状态 | **必拿** | 新增 Team Auth mailbox resource 状态：available/reserved/cooldown/disabled/used |
| outlook_token provider | `internal/mailbox/outlook_token.go:23-37`, `483-520`, `598-698` | 旧包已有 Outlook/Graph/IMAP，但少缓存和状态 | **Team Auth 默认** | 合并旧包格式 + GPT Graph cache/cooldown/junk scan |
| icloud_api provider | `internal/mailbox/icloud_api.go:17-29`, `128-183`, `536-592` | 当前无 provider 池 | **实验 / 备用** | 仅作为 lab/provider 选项；不默认给 Team Auth |
| Graph token/client cache | `internal/mailbox/outlook_token.go:40-62`, `97-157`, `700-786` | 旧包每轮换 token/HTTP client，效率低 | **必拿** | 抽到 `mailbox_graph_cache.go`；按 clientID+refresh/proxy 缓存 |
| OTP inbox+junk scan | `internal/mailbox/outlook_token.go:35-37`, `625-672`; old `.analysis/.../outlook_otp.go:64-145` | 旧包有 Graph/Outlook/IMAP | **必拿** | 以 GPT 实现为主，保留旧包 IMAP fallback |
| email re-lease policy | `docs/EMAIL_RELEASE_OTP_HARDENING_2026-07-24.md:41-53` | Team Auth 当前未资源化 | **必拿思想** | 失败分类驱动 used/cooldown/disabled/retry，不整 job 死亡 |
| FingerprintBundle | `internal/fingerprint/bundle.go:39-187` | 当前 join L1 headers 已有；Team Auth 没 bundle | **部分拿** | Team Auth/Sentinel 只拿稳定 profile/env；不导入整注册 catalog |
| transport factory / TLS | `internal/transport/factory.go:9-82`, `internal/transport/tls_client.go` | 当前 Go Team Auth `net/http` + proxy | **可选 P2** | 先保持 `NewHTTPClient`；后续可接 tls-client behind build tag |
| Sentinel engine | `internal/sentinel/*`, `sdk_pin.go:13-84`, `session_observer.go:12-25`, `engine.go:260-326` | 旧包只 QuickJS p/t/c；当前 Python/QuickJS 无 SO | **必拿 P1/P2** | 先 pin/drift/SO，再 native VM；不进 fire hot path |
| protocol failure classification | `internal/protocol/live.go`, `cmd/pure-go-register/main.go:321-368` | 当前 Team Auth 错误多为字符串日志 | **拿思想** | typed failure：edge/proxy/mailbox/sentinel/workspace/token |
| bulk manager | `internal/job/bulk.go:22-43`, `285-358` | 当前 Team Auth job 简单 worker | **拿调度思想** | 不复制 bulk API；复用 retry/release/counter/state 设计 |
| mailat runner | `internal/job/mailat_runner.go:21-32`, README `50-100` | 外部实验/兼容路径 | **不做主线** | 保留为 lab reference；不作为 Team Auth provider |

---

## 2. 当前业务边界：旧包 vs GPT Register vs bugteam

### 2.1 `team (1).zip`：业务链更合理

旧包已经有 Team 授权端到端业务：

| 能力 | 代码位置 | 复用方式 |
|---|---|---|
| 自动授权筛选 | `.analysis/team1-zip-extracted/jobs.go:147-173` | 复用逻辑，适配当前 AccountDetail |
| fire/join 后自动创建授权任务 | `.analysis/team1-zip-extracted/jobs.go:175-202` | 复用编排，不进 fire 热路径 |
| TeamAuth job | `.analysis/team1-zip-extracted/jobs.go:97-145` | 复用 job 概念，扩展 engine/seed/provider |
| Go Team OAuth 登录 | `.analysis/team1-zip-extracted/team_auth_go.go:121-181` | 作为 `engine=go` 业务流基础 |
| Sentinel wrapper | `.analysis/team1-zip-extracted/sentinel_go.go:59-126` | 先复用，后被 GPT Register Sentinel 强化 |
| Outlook/TOTP/IMAP | `.analysis/team1-zip-extracted/outlook_otp.go:64-145`, `313-548`; `totp.go` | 合并 parser + fallback |
| sub2 输出 | `.analysis/team1-zip-extracted/jobs.go:447-469` | 保留输出格式和 Redis 写入 |

业务链应继续以旧包为蓝本：

```text
CreateTeamAuthJob
  → runTeamAuthJob workers
  → goTeamAuthenticator.Login
  → verify target Workspace
  → buildSub2Account
  → ImportSub2File / UpsertAuthorizedSub2Account
```

### 2.2 GPT Register：引擎底座更合理

GPT Register 不直接解决 Team 授权业务，但它解决了批量协议执行最难的底层问题：

```text
资源 seat
邮箱 lease / cooldown
proxy lease / seed SID
fingerprint bundle
transport factory
Sentinel pin/drift/SO
typed retry / re-lease
```

这些应作为 Team Auth v2 的底座。

### 2.3 bugteam 当前：保留核心优势

当前仓库已有优势必须保留：

| 能力 | 当前位置 | 规则 |
|---|---|---|
| barrier fire | `jobs.go:478-758` | 唯一齐射实现，不被旧包/GPT 替换 |
| batch join | `jobs.go:760-1003` | 可触发 auto-auth，但不改成旧 join |
| Seed/SID parsing/build | `proxy_seed.go` | 是 Team Auth SID 改造基础 |
| probe/warm | `probe.go`, `workspace.go` | fire 前继续服务 join；auth 可复用轻探针思想 |
| browser headers L1 | `browser_headers.go:84-181` | join 不默认带 Sentinel |
| 客户平台 | `customer_*.go`, `admin_governance.go` | 不参与实时搓号 |

---

## 3. 可复用模块详解与开发清单

### 3.1 Resource Admission Seat（P0）

GPT Register 代码位置：

- `<dependency-root>/go-email-protocol/internal/admission/admission.go:44-60` — `Seat` / `Config`。
- `admission.go:128-160` — `TryAdmit`。
- `admission.go:163-190` — `Release`。
- `internal/job/runtime.go:113-170` — `waitForAdmissionSeat` / `acquireRuntimeSeat`。

要复用的不是文件路径，而是模型：

```go
type AuthSeat struct {
    JobID     string // team-auth:<accountID>
    AccountID int64
    EmailKey  string // lower(email)
    ProxyKey  string // seed resource key + sid hash, or proxy ID
    Domain    string // hotmail.com/outlook.com/icloud.com
}
```

Team Auth 配置建议：

```go
type TeamAuthAdmissionConfig struct {
    MaxActive     int // default 10
    MaxPerProxy   int // default 1 or 2
    MaxPerMailbox int // always 1
    MaxPerDomain  int // default 0 disabled; large batches可开
    MaxQueued     int
}
```

开发清单：

- [ ] 新增 `auth_admission.go`，实现 `TryAdmit` / `Release` / `Snapshot`。
- [ ] `runTeamAuthJob` worker 执行前必须拿 `AuthSeat`。
- [ ] 同一邮箱任何时刻只能有一个授权任务。
- [ ] 同一 SID/proxy 默认只能有一个授权任务；需要放宽时显式配置。
- [ ] 队列等待是调度状态，不算账号失败。
- [ ] 取消 job 时释放所有 seat。
- [ ] `/admin/api/jobs/{id}` 展示 admission snapshot：active/queued/max，不展示 token/proxy 密码。

验收：

- [ ] 单测：两个账号同邮箱，第二个等待或拒绝，不并发执行。
- [ ] 单测：同 proxy/SID 超过 `MaxPerProxy` 被 admission 阻挡。
- [ ] 单测：job cancel 后 seat 全释放。

---

### 3.2 Seed/SID 授权路由（P0）

GPT Register 代码位置：

- `internal/proxy/seed.go:16-25` — `SeedSession`。
- `seed.go:47-75` — 默认 region 与解析。
- `seed.go:77-141` — region/style rotation。
- `seed.go:180-220` — `MintSeedSession` / `MintSeedSessionPrefer`。
- `internal/job/protocol_engine_runner.go:334-405` — edge challenge 后 rotate runtime proxy。

当前可复用位置：

- `proxy_seed.go` — 当前 Seed/SID 解析与会话构造。
- `probe.go` — probe 结果分类。
- `workspace.go` — `NewHTTPClient`。

Team Auth 不应复制 GPT 的 DB 表；应把 GPT 的策略套到当前 Redis seed：

```text
AuthSeedIDs
  → load seed rows
  → 每个账号 mint SID session
  → AuthSeat.ProxyKey = seedID + sid 或 hash(session URL without password)
  → Go/Python engine 使用 session proxy URL
  → edge/proxy 类失败按预算 remint
```

开发清单：

- [ ] `TeamAuthConfig` 增加 `SeedIDs []int64`、`Country string`、`SeedStyles []string`、`MaxSIDAttempts int`。
- [ ] `AuthProxyIDs` 不再表示旧 proxy URL；迁移为 `AuthSeedIDs` 或兼容读入后转 seed。
- [ ] 每个账号授权前 `BuildProxySession(seed, country, ttl)`。
- [ ] 每次 SID session 生成 `ProxyKey`，交给 admission。
- [ ] `edge_challenge` / `cf-mitigated` / 403 HTML 类错误：账号级 remint SID，最多 `MaxSIDAttempts`。
- [ ] `invalid_grant` / mailbox auth error：不换 SID，标邮箱 disabled。
- [ ] `workspace_mismatch`：不换 SID，账号失败。
- [ ] 不能无限换 SID；超过预算后账号失败，不取消整批。

推荐默认值：

```text
AuthConcurrency = 5~10
MaxSIDAttempts = 2
Country = AUTO / JP / US 按 seed 池质量选择
SID TTL = 10~15 分钟
MaxPerProxy/SID = 1
```

---

### 3.3 Mailbox Provider 与邮箱资源状态（P0）

GPT Register 代码位置：

- `internal/mailbox/icloud_api.go:17-29` — provider account shape。
- `icloud_api.go:40-97` — `MarkUsed` / cooldown duration。
- `internal/mailbox/outlook_token.go:23-37` — provider constants / folders。
- `outlook_token.go:252-390` — concurrent-safe lease。
- `outlook_token.go:469-508` — Outlook payload parser。
- `outlook_token.go:511-533` — provider dispatch。
- `outlook_token.go:598-698` — Outlook Graph OTP wait。

旧包位置：

- `.analysis/team1-zip-extracted/mail_credentials.go:12-80` — import parser。
- `.analysis/team1-zip-extracted/outlook_otp.go:64-145` — TOTP/Graph/Outlook/IMAP selection。

Team Auth provider 选择：

| Provider | 默认性 | 使用场景 | 原因 |
|---|---|---|---|
| `outlook_token` | **默认** | Team 授权 / 已有 Hotmail/Outlook 账号 OTP | 与旧包账号格式匹配，Graph/Junk/IMAP 可补强 |
| `icloud_api` | 实验/备用 | 注册/HME/code_url 快速接码 | 不自然绑定现有 Outlook Team 账号 |
| `mailat` / lab runner | 不做主线 | 协议实验、对拍 | README 明确 default/mailat 是兼容路径，不是最终 Go engine |

邮箱状态模型：

```text
available  可租
reserved   任务持有中
used       邮箱已被注册/已确认不可再用于注册类路径
cooldown   没收到 OpenAI 邮件 / OTP timeout / 临时 Graph 抖动
 disabled  invalid_grant / refresh token 失效 / auth 永久失败
```

开发清单：

- [ ] 当前 Redis `MailCredential` 增加 provider 字段：`outlook_token|icloud_api|manual`。
- [ ] 增加 `mailbox_status`、`lease_id`、`cooldown_until`、`fail_count`。
- [ ] 导入时支持旧包两种格式：

```text
email----password----2fa_secret----AT
email----password----client_id----mail_refresh_token
```

- [ ] 如果第三段是 TOTP secret，写 `totp_cipher`。
- [ ] 如果第三段是 client_id，第四段写 `refresh_cipher`。
- [ ] `invalid_grant` / AADSTS / 401 → `disabled`。
- [ ] `graph_no_openai_code` / `otp_timeout` → `cooldown`。
- [ ] `user_already_exists` → `used`。
- [ ] 任务取消 / proxy 失败前未消耗邮箱 → `available` 或短 `cooldown`。
- [ ] cooldown 到期恢复 `available`，优先使用 fail_count 低的邮箱。

验收：

- [ ] 单测：并发 lease 同一邮箱只成功一次。
- [ ] 单测：cooldown 到期可恢复。
- [ ] 单测：invalid_grant 标 disabled，不再租出。
- [ ] 单测：OTP timeout 标 cooldown，不标 used。

---

### 3.4 Graph/Outlook OTP 高速路径（P0）

GPT Register 代码位置：

- `outlook_token.go:40-62` — Graph token/client cache 全局结构。
- `outlook_token.go:64-86` — Graph 并发 semaphore。
- `outlook_token.go:97-157` — token singleflight cache。
- `outlook_token.go:133-197` — proxy candidate fallback。
- `outlook_token.go:598-698` — waitOutlookGraphOTPProxy。
- `outlook_token.go:700-786` — graph HTTP client cache / socks/http/direct。
- `docs/EMAIL_RELEASE_OTP_HARDENING_2026-07-24.md:29-33` — inbox + junk recovery。

旧包可保留：

- `.analysis/team1-zip-extracted/outlook_otp.go:313-548` — IMAP XOAUTH2 fallback。

合并策略：

```text
1. TOTP secret 存在 → currentTOTPCode 直接生成
2. outlook_token → Graph inbox+junk scan
3. Graph transient network → proxy candidate fallback / token refresh
4. Graph auth permanent failure → disabled
5. Graph/Outlook API 都不可用 → IMAP XOAUTH2 fallback
6. no OpenAI mail early abort → cooldown + re-lease/skip
```

开发清单：

- [ ] 新增 `mailbox_outlook.go`，合并 GPT Graph cache + 旧包 IMAP fallback。
- [ ] `GraphMaxConcurrent` 做配置，默认 32 或 64。
- [ ] 同一 refresh token 的 Graph access token 用 singleflight，避免并发刷新风暴。
- [ ] Graph HTTP client 按 proxy route 缓存，避免每轮建 TCP/TLS。
- [ ] 扫描 `inbox` 和 `junkemail`。
- [ ] 65s 左右未见 OpenAI 邮件时早停，释放 seat；不要等满 180s 硬拖。
- [ ] 如果见到 OpenAI 邮件但 code 解析滞后，继续等待，不 early abort。

---

### 3.5 Sentinel 强化（P1）

GPT Register 代码位置：

- `internal/sentinel/sdk_pin.go:13-84` — embedded SDK + SHA-256 pin + patch hook gate。
- `internal/sentinel/sdk_drift.go:69-115` — live SDK hash drift。
- `sdk_drift.go:120-213` — frame build id discovery。
- `internal/sentinel/pow.go:21-45`, `124-165` — 25 项 payload。
- `internal/sentinel/engine.go:188-326` — requirements → PoW → Turnstile → SO → header。
- `internal/sentinel/turnstile_sdk.go:16-89` — goja SDK Turnstile dx。
- `internal/sentinel/turnstile_vm.go:14-110` — native VM fallback。
- `internal/sentinel/session_observer.go:12-25`, `86-190`, `192-263` — SO token。

旧包/current 位置：

- `.analysis/team1-zip-extracted/sentinel_go.go:59-126` — Node QuickJS wrapper。
- `sentinel_quickjs.py:216-263` — current Python QuickJS p/t/c。
- `openai_sentinel_quickjs.js:348-373` — current JS patch。
- `sentinel.py:237-293` — current fallback chain。

合并原则：

```text
Team Auth auth/register/OTP：可以用 Sentinel。
Barrier join hot path：默认不用 Sentinel。
SDK/token 明文：不写日志。
QuickJS/c-empty fallback：不能当成功。
```

开发顺序：

- [ ] P1.1：给当前 QuickJS 加 SDK hash 记录、patch hook 检查、版本日志。
- [ ] P1.2：把 `c=""` fallback 改为非关键流程才允许；Team Auth 关键流程 fail closed。
- [ ] P1.3：迁移 `sdk_pin.go` / `sdk_drift.go` 思路，SDK 变化给 typed error。
- [ ] P1.4：迁移 `session_observer.go`，支持 `openai-sentinel-so-token`。
- [ ] P1.5：迁移 `engine.go` 的 `Result{HeaderValue,SOHeaderValue,TurnstileSource,SOSource}` 输出形状。
- [ ] P1.6：最后再评估 `turnstile_vm.go` native VM；先不阻塞授权上线。

验收：

- [ ] 单测：SDK hook 缺失时报 `sdk_drift_hook_missing`。
- [ ] 单测：Team Auth 关键流程不接受 `c=""` sentinel token。
- [ ] 单测：requirements 包含 `so` 时输出 `SOHeaderValue`。
- [ ] 单测：日志只出现 source/version/hash 前缀，不出现 token 原文。

---

### 3.6 FingerprintBundle / Header / Locale（P1/P2）

GPT Register 代码位置：

- `internal/fingerprint/bundle.go:39-187` — Bundle schema。
- `bundle.go:112-124` — ClientHints。
- `bundle.go:134-164` — SentinelEnv。
- `internal/fingerprint/consistency.go` — consistency checks。
- `internal/fingerprint/hints.go` — client hints generation。

当前位置：

- `browser_headers.go:11-25` — current `BrowserIdentity`。
- `browser_headers.go:84-181` — current L1 header builder。
- `docs/join-fingerprint-and-sentinel-boundary.md` — Sentinel/header boundary。

合并方式：

- Team Auth 不需要全量注册 FingerprintBundle v2。
- 但 Sentinel 和 auth HTTP headers 应共享同一 profile：UA、Accept-Language、CH、timezone、hardwareConcurrency。
- 当前 `browser_headers.go` 可继续服务 join；Team Auth 可新增 `AuthFingerprintProfile`，字段从 GPT Bundle 精简。

开发清单：

- [ ] 新增 `AuthFingerprintProfile`：UA、browser、locale、timezone、client hints、screen、hardwareConcurrency。
- [ ] `sentinel.Env` 与 HTTP headers 取同一个 profile，避免 UA/CH 不一致。
- [ ] 如果使用 Firefox profile，不发送 Chrome `sec-ch-ua*`。
- [ ] region/country 与 timezone/locale 做弱一致：JP→Asia/Tokyo，US→America/*，GB→Europe/London。
- [ ] 不把 GPT Register catalog 全表复制进当前仓；只拿生成/校验规则。

---

### 3.7 Transport / TLS client（P2）

GPT Register 代码位置：

- `internal/transport/factory.go:9-30` — Factory / OptionsFactory。
- `factory.go:51-82` — bridge proxy validation。
- `internal/transport/direct_socks.go` — SOCKS direct client。
- `internal/transport/tls_client.go` — tls-client build-tag path。
- `internal/transport/profile_map.go` — browser/profile mapping。

当前状态：

- Team Auth 旧包 `team_auth_go.go:63-81` 用 `NewHTTPClient(proxyURL)` + `net/http/cookiejar`。
- 当前 barrier 也基于 `workspace.go` HTTP client。

合并建议：

```text
P0/P1：保持当前 NewHTTPClient，先跑通 Team Auth。
P2：引入 transport.Factory 形状，让 Team Auth 可选 tls-client profile。
```

开发清单：

- [ ] 定义 `AuthTransportMode = nethttp|tlsclient|direct`。
- [ ] 默认 `nethttp`，不阻塞上线。
- [ ] tlsclient 必须 build tag 或运行门禁；不可静默 fallback。
- [ ] transport error 分类为 `proxy_dead` / `edge_challenge` / `timeout`。
- [ ] proxy-dead 前未消耗 OTP/mailbox 时释放 mailbox。

---

### 3.8 Protocol failure classification / retry policy（P0）

GPT Register 代码位置：

- `cmd/pure-go-register/main.go:321-368` — email/proxy failure split。
- `docs/EMAIL_RELEASE_OTP_HARDENING_2026-07-24.md:41-53` — retry/release flow。
- `internal/job/bulk_email_retry_test.go` — retryable classification tests。
- `internal/job/protocol_engine_runner.go:448-480` — OTP timeout resend/second wait。

Team Auth 错误类别：

| Code | 处理 | 说明 |
|---|---|---|
| `sentinel_drift` | 账号失败；可全局告警 | SDK/hash/hook drift，不要假 fallback |
| `sentinel_runtime` | 账号失败或换 engine | Node/goja 执行失败 |
| `mailbox_invalid_grant` | mailbox disabled | refresh token 失效 |
| `mailbox_no_openai_mail` | mailbox cooldown | 未见 OpenAI 邮件，可能延迟 |
| `mailbox_otp_timeout` | cooldown + 可重试邮箱 | 等码失败 |
| `proxy_dead` | release mailbox + rotate SID/proxy | 网络失败 |
| `edge_challenge` | rotate SID/proxy，预算内重试 | 不解 CF |
| `workspace_mismatch` | account failed | token 未绑定目标 Team |
| `token_exchange_failed` | retry engine/SID，预算内 | OAuth exchange 失败 |
| `sso_unsupported` | account failed/manual | 旧包 Go engine 暂不支持 SSO |

开发清单：

- [ ] 新增 `TeamAuthFailure` typed error。
- [ ] 所有 engine 返回 typed error，不只字符串。
- [ ] retry policy 根据 code 决定：换 SID、换 engine、邮箱 cooldown、直接失败。
- [ ] 单账号失败不取消 job。
- [ ] 只有 seat limit / 用户取消 / 配置错误可以中止全 job。

---

### 3.9 Bulk/Job 调度思想（P1）

GPT Register 代码位置：

- `internal/job/bulk.go:22-43` — bulk request/status。
- `bulk.go:285-358` — 每个 task attempt lease mailbox/proxy/run/release。
- `internal/job/runtime.go:25-63` — per-job runtime 隔离。
- `runtime.go:65-104` — Manager owns ledger/admission/crypto/factory。

不复制内容：

- 不复制 GPT Register `/v2/email-register` API。
- 不复制注册 taskstore 作为客户订单系统。
- 不复制 mailat runner。

要拿的思想：

```text
每个账号授权 = 独立 runtime
每个 runtime 持有 mailbox/proxy/SID/client/jar/profile
运行结果通过 job counter 汇总
资源释放由 runtime terminal state 决定
```

开发清单：

- [ ] `TeamAuthRuntime` 持有 account, credential, profile, proxy session, client, jar。
- [ ] `runTeamAuthJob` 不再只传 proxy string；传 runtime。
- [ ] 成功/失败都走 `defer releaseResources(runtime, result)`。
- [ ] job detail 展示每个账号状态、failure_code、attempts、engine、route summary。

---

## 4. 推荐实施阶段

### Phase A — 旧包业务流先落地（必须先完成）

- [ ] 扩展 `JoinConfig`：`AutoAuth`、`AuthEngine`、`AuthConcurrency`、`AuthRetries`、`AuthSeedIDs`、`AuthCountry`、`AuthMaxSIDAttempts`。
- [ ] 复用旧包 `autoAuthEligibleAccountIDs`。
- [ ] 复用旧包 `queueAutoTeamAuth` 编排。
- [ ] `runBarrierJoinJob` sink 后触发 auto-auth；hot path 不变。
- [ ] `runJoinJob` batch 完成后触发 auto-auth。
- [ ] `TeamAuthJob` 输出 sub2 并写 Redis authorized inventory。

### Phase B — GPT Register admission + mailbox provider

- [ ] 新增 `AuthAdmissionController`。
- [ ] Team Auth runtime 获取 seat 后才执行。
- [ ] MailCredential 增加 provider/status/lease/cooldown/fail_count。
- [ ] 引入 `outlook_token` provider 默认路径。
- [ ] 引入 Graph token cache / client cache / semaphore。
- [ ] 引入 inbox+junk scan、early abort、cooldown recovery。

### Phase C — SID/seed 授权路由

- [ ] `TeamAuthConfig` 引入 `SeedIDs/Country/MaxSIDAttempts`。
- [ ] 每账号 mint 独立 SID session。
- [ ] AuthSeat.ProxyKey 绑定 seed/SID。
- [ ] edge/proxy 分类失败后预算内 remint SID。
- [ ] 账号级失败不影响其他账号。

### Phase D — Sentinel 强化

- [ ] 当前 QuickJS 增加 hash/hook gate。
- [ ] Team Auth 禁止 `c=""` fallback。
- [ ] 加 SDK pin/drift typed error。
- [ ] 加 SO token 输出。
- [ ] 后续可选 Turnstile native VM。

### Phase E — transport/fingerprint 可选强化

- [ ] AuthFingerprintProfile 同步 UA/locale/SentinelEnv。
- [ ] 可选 tlsclient transport，默认不开。
- [ ] Runtime diagnostics 暴露 engine/mode/profile/version/hash，不暴露 secret。

---

## 5. 最终默认配置建议

```text
AutoAuth: false by default; UI checkbox enable
AuthEngine: go by default
FallbackEngine: python only when explicitly enabled by engine=auto
AuthConcurrency: start 5~10; raise only when seed breadth is enough
SeedBreadth: preferred >= AuthConcurrency / MaxPerSeedActive
AuthRetries: 1~2
AuthProvider: outlook_token
AuthSeedIDs: selected multi-seed pool, not a single seed unless low-volume
AuthCountry: AUTO or seed region; prefer multi-region when batch grows
AuthSeedStyles: bestgo,1024 or configured approved styles
AuthMaxSIDAttempts: 2
GraphMaxConcurrent: 32 or 64
Mailbox OTP timeout: 120~180s
Early abort: ~65s when no OpenAI mail observed
MaxPerMailbox: 1
MaxPerProxy/SID: 1
MaxPerSeedActive: conservative 1~2 until canary proves otherwise
MaxActive: min(AuthConcurrency, availableSeedBreadth * MaxPerSeedActive)
```

Provider 默认：

```text
Team Auth: outlook_token
Lab / registration / HME: icloud_api
Compatibility experiment: mailat, not default
```

---

## 6. 验收定义

功能验收：

- [ ] barrier fire 现有测试/行为不变。
- [ ] AutoAuth 开启后，只有成功账号进入 TeamAuthJob。
- [ ] 已授权账号跳过。
- [ ] 未匹配邮箱凭据账号跳过。
- [ ] TeamAuthJob 支持 `engine=go|python|auto`，但生产默认必须是 `go`。
- [ ] 并发提升必须绑定 seed breadth / region / style 增加，不能单 seed 硬拉。
- [ ] 默认 provider 是 `outlook_token`。
- [ ] 授权成功写 sub2 + Redis authorized inventory。

可靠性验收：

- [ ] 同邮箱不会并发授权。
- [ ] 同 SID/proxy 不超过 MaxPerProxy。
- [ ] `invalid_grant` 使 mailbox disabled。
- [ ] `otp_timeout/no_openai_mail` 使 mailbox cooldown。
- [ ] `edge_challenge/proxy_dead` 换 SID/proxy，不烧 mailbox。
- [ ] `workspace_mismatch` 不重试换邮箱。

Sentinel 验收：

- [ ] SDK hook 缺失 fail closed。
- [ ] drift/hash mismatch 有明确 code。
- [ ] Team Auth 不接受 `c=""` fallback。
- [ ] SO token 可生成或明确 typed failure。

文档/运维验收：

- [ ] `/admin` 页面展示 auto-auth provider/engine/seed/admission 配置。
- [ ] job detail 展示 per-account failure_code。
- [ ] 日志不出现 password/refresh/access token/OTP/sub2 原文。
- [ ] README 索引链接本文和旧包合并计划。

---

## 7. 代码位置速查

### bugteam 当前

| 位置 | 用途 |
|---|---|
| `jobs.go:478-758` | 当前 barrier join，不替换 |
| `jobs.go:760-1003` | 当前 batch join，可触发 auto-auth |
| `proxy_seed.go` | 当前 Seed/SID 基础 |
| `probe.go` | 当前 probe 分类基础 |
| `workspace.go` | HTTP client / join request / warm |
| `browser_headers.go:84-181` | 当前 L1 browser headers；join 不默认 Sentinel |
| `sentinel.py:237-293` | 当前 Python/QuickJS/fallback 入口，需收紧 fallback |
| `sentinel_quickjs.py:216-263` | 当前 QuickJS p/t/c 实现 |
| `openai_sentinel_quickjs.js:348-373` | 当前 SDK patch solve |

### 旧包 `team (1).zip`

| 位置 | 用途 |
|---|---|
| `.analysis/team1-zip-extracted/jobs.go:147-202` | auto-auth 筛选/排队 |
| `.analysis/team1-zip-extracted/jobs.go:326-470` | TeamAuth worker / sub2 import |
| `.analysis/team1-zip-extracted/team_auth_go.go:53-181` | Go Team OAuth engine |
| `.analysis/team1-zip-extracted/team_auth_go.go:209-282` | authorize/OTP 验证 |
| `.analysis/team1-zip-extracted/sentinel_go.go:59-126` | Go auth 内 Sentinel QuickJS wrapper |
| `.analysis/team1-zip-extracted/outlook_otp.go:64-145` | Outlook/TOTP/Graph selection |
| `.analysis/team1-zip-extracted/outlook_otp.go:313-548` | IMAP fallback |
| `.analysis/team1-zip-extracted/mail_credentials.go:12-80` | 导入格式 parser |

### GPT Register

| 位置 | 用途 |
|---|---|
| `<dependency-root>/go-email-protocol/internal/admission/admission.go:44-170` | resource seat |
| `<dependency-root>/go-email-protocol/internal/proxy/seed.go:16-25,47-75,77-141,180-220` | proxy_seed SID / region / style |
| `<dependency-root>/go-email-protocol/internal/proxy/pool.go:14-151` | resource_pool proxy lease/release |
| `<dependency-root>/go-email-protocol/internal/mailbox/outlook_token.go:23-37,97-157,252-390,483-520,598-698,700-786` | outlook_token provider, cache, lease, OTP |
| `<dependency-root>/go-email-protocol/internal/mailbox/icloud_api.go:17-29,40-97,128-183,536-592` | icloud_api provider |
| `<dependency-root>/go-email-protocol/internal/sentinel/sdk_pin.go:13-84` | SDK pin/hook gate |
| `<dependency-root>/go-email-protocol/internal/sentinel/sdk_drift.go:69-213` | SDK/frame drift |
| `<dependency-root>/go-email-protocol/internal/sentinel/engine.go:188-326` | Sentinel result assembly |
| `<dependency-root>/go-email-protocol/internal/sentinel/session_observer.go:12-263` | SO token |
| `<dependency-root>/go-email-protocol/internal/fingerprint/bundle.go:39-187` | FingerprintBundle v2 |
| `<dependency-root>/go-email-protocol/internal/transport/factory.go:9-82` | transport factory / bridge validation |
| `<dependency-root>/go-email-protocol/internal/job/runtime.go:25-170` | per-job runtime / admission wait |
| `<dependency-root>/go-email-protocol/internal/job/protocol_engine_runner.go:334-490` | SID rotate / in-worker OTP |
| `<dependency-root>/go-email-protocol/cmd/pure-go-register/main.go:42-170,321-368` | CLI lease/release/retry policy |
| `<dependency-root>/go-email-protocol/docs/CANARY_N1_2026-07-24.md:1-33` | n=1 outlook_token + SID 成功证据 |
| `<dependency-root>/go-email-protocol/docs/CANARY_N10P_2026-07-24.md:1-79` | 并发风险 / SID region 建议 |
| `<dependency-root>/go-email-protocol/docs/EMAIL_RELEASE_OTP_HARDENING_2026-07-24.md:1-65` | email re-lease / OTP hardening |
