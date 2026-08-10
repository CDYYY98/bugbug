# Join 指纹补全与 Sentinel 边界 — 彻底开发规格

> 日期：2026-07-30  
> 状态：**L1 指纹头已落地代码**（`browser_headers.go`）；**L2 seed/SID + csrf 探针基线已落地**；Sentinel L3 仍按规格待实现  
> 范围：`codexflow` / Team 控制台内部 join 路径（`invites/request`）、浏览器指纹协议体、Sentinel 复用边界、与 seed/SID 齐射预热的分层关系  
> 触发：用户明确要求  
>
> 1. 确认 GPT Register 的 **Sentinel 边界**（实名/接码）  
> 2. 确认当前 Go join **指纹是否补全**  
> 3. 判断 join 能否 / 应否对齐 Register **全协议体 + Sentinel**  
> 4. **全部要求写入开发文档**（本文）
>
> 参考源码：
>
> - `<reference-root>/GPT-Register/platforms/chatgpt/utils.py`（`build_browser_headers` / `generate_datadog_trace`）
> - `<reference-root>/GPT-Register/platforms/chatgpt/oauth_client.py`（auth 链 + Sentinel 注入）
> - `<reference-root>/GPT-Register/platforms/chatgpt/protocol_register.py` / `sentinel*.py`
> - `<reference-root>/GPT-Register/core/sentinel/solver.py`（统一求解入口）
> - `<project-root>/workspace.go`（`setWorkspaceHeaders` / `RequestJoin` / `RequestJoinOnce` / `WarmHTTPClient`）
> - `<project-root>/jobs.go`（`runBarrierJoinJob` / `requestJoinWithRetry`）
>
> 相关文档（必须交叉阅读）：
>
> - `docs/seed-sid-barrier-proxy-development.md` — seed 库存 / SID 旋转 / chatgpt 探针 / 齐射不整停  
> - `docs/barrier-1000-concurrency.md` — barrier 预热与开火语义  
> - `docs/team-seed-proxy-and-probe-development-spec.md` — Team 侧 seed/探针规格（合规表述更严）  
> - `docs/operations-deployment-boundaries.md` — 部署与公私面边界

---

## 0. 用户意图（硬约束，全文最高优先级）

| # | 约束 | 含义 | 落点 |
|---|---|---|---|
| U-F1 | **Sentinel 边界必须写死** | 知道 Register 里 Sentinel 用在哪、不用在哪；接码/实名可复用；join 默认不强制 | §2、§6 |
| U-F2 | **Go 指纹现状必须诚实** | 当前 join **没有**补全到 Register 级；禁止文档/口头说“已经像浏览器” | §3 |
| U-F3 | **Register 是最全面的协议体参考** | 浏览器头、Client Hints、Datadog RUM、device id、Sentinel 组装都以 Register 为权威对照 | §1、§4 |
| U-F4 | **join 能否上全协议 + Sentinel 要想清楚** | 指纹层 **应该补**；Sentinel **默认不上 join 热路径**；仅证据驱动开启 | §4、§5 |
| U-F5 | **分层，不混层** | 出口 seed/SID、浏览器指纹、Sentinel、cookie jar 四层独立；禁止“一锅炖” | §5 |
| U-F6 | **齐射热路径只吃网络** | 1000 barrier 开火瞬间禁止现场解 PoW / 拉 SDK / 重试 / 写 Redis | 与 barrier 文档一致 |
| U-F7 | **403/CF → 换 SID 再预热** | 不是停 profile、不是整 job 失败（见 seed 文档 U-2/U-10） | 与 seed 文档一致 |
| U-F8 | **单 shot 失败不杀全局** | 只有用户取消才停 | 与 seed/barrier 一致 |
| U-F9 | **接码/注册后续必须复用同一套 Sentinel** | 禁止平行再写第三套 PoW | §6、§9 Phase S |
| U-F10 | **未授权不打真上游** | 单测/集成用 `httptest`；真 chatgpt 仅用户授权账号/空间 | §10 |
| U-F11 | **文档勾选 ≠ UI 勾选** | 清单只在 docs；面板用真实控件 | 全局约定 |

---

## 1. 调研结论（事实，不是愿望）

### 1.1 GPT Register：两套“协议完整度”不要混谈

Register 里其实是 **两条链**：

```text
A. 浏览器指纹协议体（几乎所有 XHR/fetch）
   build_browser_headers(...)
   ± generate_datadog_trace()
   ± oai-device-id / cookie oai-did 同步

B. Sentinel enforcement（仅特定 auth/注册 flow）
   POST sentinel.openai.com/backend-api/sentinel/req
   → PoW / QuickJS SDK / Turnstile
   → openai-sentinel-token [+ so-token]
   注入到 authorize_continue / register / create_account / OTP 等
```

**A 是“像浏览器”；B 是“过 auth 门禁”。**  
用户说的“最全面的协议体”= **A +（在需要时的）B**。  
对 join 而言，默认目标是 **先把 A 补齐**；B 是否进入 join 由证据决定。

### 1.2 GPT Register：`build_browser_headers` 权威字段

源：`platforms/chatgpt/utils.py::build_browser_headers`

| 类别 | 头 | 说明 |
|---|---|---|
| 身份 | `User-Agent` | 与 sec-ch-ua 版本必须一致 |
| 语言 | `Accept-Language` | 如 `en-US,en;q=0.9` 或业务语言 |
| Client Hints | `sec-ch-ua` | 品牌列表 |
| | `sec-ch-ua-mobile` | `?0` |
| | `sec-ch-ua-platform` | `"Windows"` 等 |
| | `sec-ch-ua-arch` | `"x86"` |
| | `sec-ch-ua-bitness` | `"64"` |
| | `sec-ch-ua-full-version` | 与 UA Chrome 全版本一致 |
| | `sec-ch-ua-platform-version` | 如 `"15.0.0"` |
| | `sec-ch-ua-full-version-list` | 完整列表 |
| Fetch 元数据 | `Sec-Fetch-Dest` | XHR 默认 `empty` |
| | `Sec-Fetch-Mode` | 默认 `cors` |
| | `Sec-Fetch-Site` | 由 url/referer 推断；同站 `same-origin` |
| | `Sec-Fetch-User` | 仅 navigation |
| 导航专用 | `Upgrade-Insecure-Requests` / `Cache-Control` | 仅 `navigation=True` |
| 可选 headed | `Priority` / `DNT` / `Sec-GPC` | headed 模式 |
| 调用方 extra | `oai-device-id`、`Content-Type`、`Origin`、`Referer`、`openai-sentinel-token`… | 按接口叠加 |

Datadog RUM（`generate_datadog_trace`），auth 链常见：

```text
traceparent
tracestate=dd=s:1;o:rum
x-datadog-origin=rum
x-datadog-parent-id
x-datadog-sampling-priority=1
x-datadog-trace-id
```

设备一致性：

```text
header: oai-device-id
cookie:  oai-did  （seed_oai_device_cookie 同步到 chatgpt.com / openai.com 域）
```

TLS/JA3 层（Register 常用 `curl_cffi` / 浏览器运行时）：**不属于 HTTP 头**，但是“全协议体”的一部分；Go 标准 `net/http` **默认不具备**浏览器 JA3。本文 L1 先补头；JA3/HTTP2 指纹单列 L1.5（可选）。

### 1.3 GPT Register：Sentinel 实名边界

#### 1.3.1 它是什么

```text
POST https://sentinel.openai.com/backend-api/sentinel/req
Content-Type: text/plain;charset=UTF-8
Origin/Referer: sentinel.openai.com frame
Body: {"p": <requirements_token>, "id": <device_id>, "flow": <flow_name>}

→ JSON challenge
→ 若 proofofwork.required：解 PoW（FNV-1a）或跑 SDK
→ 可选 Turnstile dx
→ 组装 enforcement header 值（JSON 字符串）：
   openai-sentinel-token  ≈ { p, t?, c, id, flow, ... }
   可选 openai-sentinel-so-token
```

统一入口（应复用，禁止分叉）：

```text
core/sentinel/solver.py
  SentinelSolver.solve(device_id, flow, user_agent, proxy=…)
策略顺序（完整度降序）：
  1) Turnstile 本地服务（localhost:8889 一类）
  2) QuickJS / Node 跑 SDK
  3) 纯 Python FNV-1a PoW
```

版本会漂，必须可配置：

| 常量 | Register 现状（调研日） | 说明 |
|---|---|---|
| `SENTINEL_BASE` | `https://sentinel.openai.com` | 可 env 覆盖 |
| `SENTINEL_SDK_VERSION` / frame | 如 `20260124ceb8` / `20260219f9f6` | **会变**；写死即腐 |
| `SENTINEL_REQ_URL` | `{BASE}/backend-api/sentinel/req` | challenge 入口 |
| `SENTINEL_FRAME_URL` | `.../frame.html?sv=...` | Referer |

#### 1.3.2 它用在哪些 flow（Register 实名）

| flow（示例名） | 典型接口 | Sentinel |
|---|---|---|
| `authorize_continue` | `auth.../api/accounts/authorize/continue` | **强制** |
| `username_password_create` | `.../api/accounts/user/register` | **强制** |
| `oauth_create_account` | `.../api/accounts/create_account` | **强制** |
| phone/email OTP 相关 | validate / send 等 | **常强制** |
| checkout / 部分支付 HAR | 视页面 | **按实测** |
| **`POST .../backend-api/accounts/{id}/invites/request`** | workspace join | **Register 主线未把它登记为 Sentinel flow** |

#### 1.3.3 边界一句话

> **Sentinel = auth/注册 enforcement token 工厂。**  
> **不是**“所有 chatgpt.com 请求的通用装饰头”。  
> **接码/实名：必须复用。**  
> **barrier join 热路径：默认不调用；仅当真实浏览器 join 或线上错误证明需要时，才预热注入。**

### 1.4 当前 codexflow Go join：事实缺口

#### 1.4.1 现有头（`workspace.go::setWorkspaceHeaders`）

```text
Accept: */*
Authorization: Bearer <access_token>
Content-Type: application/json
oai-language: zh-CN
Origin: <base>                 # 默认 https://chatgpt.com
Referer: <base>/
User-Agent: 固定 Chrome/131 字符串
oai-device-id: <random UUID>    # 非空才设
```

#### 1.4.2 现有行为

| 符号 | 行为 | 问题 |
|---|---|---|
| `RequestJoin` | POST `.../invites/request`，空 body，最多 2 次（429 退避） | batch 用；头薄 |
| `RequestJoinOnce` | 同上，**零重试** | barrier 热路径正确；头仍薄 |
| `WarmHTTPClient` | HEAD/GET `/`，有响应即成功 | **不判 403/CF/csrf**；与 seed 探针规格冲突 |
| `randomDeviceID` | UUIDv4 | 无 cookie `oai-did` 同步 |
| HTTP 栈 | 标准 `net/http` + 可选 proxy URL | 无浏览器 JA3；无 CH 头 |
| Sentinel | **代码中不存在** | 接码未接；join 也未接 |

#### 1.4.3 对照表（诚实）

| 能力 | GPT Register | 当前 Go join | 结论 |
|---|---|---|---|
| 完整 `sec-ch-ua*` | 有 | **无** | 未补全 |
| `Sec-Fetch-*` | 有 | **无** | 未补全 |
| `Accept-Language` | 有 | 仅 `oai-language` | 半残 |
| Datadog RUM | auth 链有 | **无** | 未补全 |
| `openai-sentinel-token` | auth 强制 | **无** | join 默认不应假装需要 |
| Cookie / `oai-did` | 有域同步 | **无** | 未补全 |
| UA ↔ CH 版本一致 | 有 | UA 写死、无 CH | 未补全 |
| `chatgpt-account-id` | 大量 backend 调用有 | join **未设**；席位/成员 API 有 | join 待评估 |
| TLS/JA3 浏览器态 | curl_cffi / 浏览器 | 标准库 | 未补全（L1.5） |
| 空 body POST invites/request | — | 是 | 保持，除非 HAR 证明要 body |

**结论（必须写进任何对外说明）：**  
当前 Go join **不是** Register 同级全指纹协议体；是 **薄 AT 业务请求**。

---

## 2. Sentinel 边界规格（实现必须遵守）

### 2.1 模块边界

```text
允许：
  - 独立包/文件：sentinel 求解（Go 移植或进程外调用 Python solver）
  - 配置：SDK/frame 版本、策略开关、超时、代理
  - 调用方：注册、OTP、create_account、未来显式开启的 join 预热钩子

禁止：
  - 在 RequestJoinOnce 热路径里同步 POST sentinel/req + 解 PoW
  - 为 join 瞎编 flow 名（如直接复用 oauth_create_account）
  - 平行再写第三套 FNV/SDK（必须单一实现）
  - 把“带了 sentinel 头”当成 join 成功的充分条件
  - 把供应商文案“不允许；停止该目标 profile”映射成 Sentinel 失败停机
```

### 2.2 接口草图（Go，占位级）

```go
// 包名建议：与主模块同包或 internal/sentinel（实现阶段二选一，禁止两套）
type SentinelConfig struct {
    BaseURL       string // default https://sentinel.openai.com
    SDKVersion    string
    FrameVersion  string
    Strategy      string // auto | turnstile | quickjs | pow
    Timeout       time.Duration
}

type SentinelToken struct {
    HeaderValue string // openai-sentinel-token 的完整 JSON 字符串
    SOToken     string // 可选 openai-sentinel-so-token
    Flow        string
    DeviceID    string
    ExpiresAt   time.Time // 若未知可零值；预热缓存用
}

type SentinelSolver interface {
    Solve(ctx context.Context, deviceID, flow, userAgent string, proxyURL string) (SentinelToken, error)
}
```

### 2.3 Flow 注册表（文档级，代码用常量）

| Flow 常量 | 用途 | join 默认 |
|---|---|---|
| `authorize_continue` | 登录/继续 | 否 |
| `username_password_create` | 注册 | 否 |
| `oauth_create_account` | 建档 | 否 |
| `join_invite_request`（**仅当实测确认**） | 预留名；**未证实前禁止启用** | 关 |

> 未拿到真实浏览器 HAR / 线上 mandatory 错误码前，**不得**把任何 flow 默认绑到 `invites/request`。

### 2.4 与接码的关系

```text
接码/OTP/注册 PR 验收门槛：
  [ ] 引用本文 §2 与 seed 文档 §6
  [ ] 只调用统一 SentinelSolver
  [ ] 版本可配置
  [ ] 失败分类：soft（可换 SID/重试有界）vs hard（账号/流程终态）
  [ ] 不把 Sentinel 失败升级为“停止整个 profile/job”
```

---

## 3. 指纹补全规格（L1：join 与通用 backend 请求）

### 3.1 目标

把 Register 的 **A 链（浏览器指纹协议体）** 迁到 Go，替换/扩展 `setWorkspaceHeaders`，使：

- `RequestJoin` / `RequestJoinOnce`
- 成员/席位/auto-auth 等已有 `setWorkspaceHeaders` 调用点  
在 **头层面** 接近真实 Chrome XHR。

### 3.2 目标头集合（join XHR 默认 profile）

```text
# 必选（L1 完成定义）
Accept: */* 或 application/json（与现网一致处保持；join 现状 */* 可保留）
Accept-Language: <可配，默认 zh-CN,zh;q=0.9,en;q=0.8>
Authorization: Bearer <token>
Content-Type: application/json
Origin: https://chatgpt.com
Referer: https://chatgpt.com/
User-Agent: <Chrome UA，与 CH 同源生成>
oai-device-id: <稳定 UUID>
oai-language: <可配，默认 zh-CN>

sec-ch-ua: ...
sec-ch-ua-mobile: ?0
sec-ch-ua-platform: "Windows"
sec-ch-ua-arch: "x86"
sec-ch-ua-bitness: "64"
sec-ch-ua-full-version: "..."
sec-ch-ua-platform-version: "15.0.0"
sec-ch-ua-full-version-list: ...

Sec-Fetch-Dest: empty
Sec-Fetch-Mode: cors
Sec-Fetch-Site: same-origin

# 可选（L1 开关，默认建议开轻量 datadog）
traceparent / tracestate / x-datadog-*

# 条件
chatgpt-account-id: <仅当该调用需要账号上下文；join 默认策略见 §3.4>
Cookie: oai-did=...  <L1.1；若无 jar 至少尝试与 header 一致>

# 默认不加
openai-sentinel-token     # 除非 §5 L3 开启且预热已 mint
openai-sentinel-so-token
```

### 3.3 实现要点

1. **单一生成器**  
   `BuildBrowserHeaders(profile HeaderProfile) http.Header`  
   `setWorkspaceHeaders` 改为调用它，禁止各 API 手写分叉。

2. **UA 与 CH 同源**  
   从一个 `BrowserIdentity{UA, SecChUA, FullVersion, ...}` 生成；禁止 UA 131 + CH 145 混搭。

3. **device id 生命周期**  
   - barrier：每 shot 一个 `DeviceID`（现有 `randomDeviceID` 可保留）  
   - 同一 shot 的 warm / probe / fire **必须同一 device id**  
   - 若启用 cookie：`oai-did` 与 header 一致

4. **Datadog**  
   每次请求可新 trace（Register 也是每次生成）；成本可忽略；用开关 `fingerprint.datadog=true`。

5. **不改变 barrier 语义**  
   只改头与（可选）cookie；**不**在 `RequestJoinOnce` 加 sleep/retry/Sentinel。

### 3.4 `chatgpt-account-id` 策略

| 调用 | 现状 | L1 决策 |
|---|---|---|
| `ListWorkspaceUsers` / seat / auto-auth | 已设 workspace id | 保持 |
| `invites/request` | 未设 | **默认仍不设**；用开关 `join.send_account_id` 做 A/B；仅授权环境对照 |
| 理由 | join 是“申请加入该 workspace”，Bearer 已标识用户；乱加 account-id 可能绑错上下文 | 证据驱动 |

### 3.5 L1.5（可选，不阻塞 L1）

| 项 | 说明 |
|---|---|
| 浏览器 JA3 / HTTP2 | 评估 `utls` / 自定义 Transport；1000 连接内存与兼容性要测 |
| HTTP/2 优先 | chatgpt 边缘常见 H2；标准库可 H2 但指纹仍非 Chrome |
| 压缩 | barrier 现 `DisableCompression=true` 为热路径服务；L1 不强制改 |

**L1 完成不以 JA3 为门槛。** 头对齐即可勾 L1。

---

## 4. 核心判断：join 能否像 Register 一样“全协议 + Sentinel”？

### 4.1 拆开回答（用户原问）

| 问题 | 答案 |
|---|---|
| Sentinel 边界知道了吗？ | **知道。** auth/注册 enforcement；统一 `SentinelSolver`；接码复用；**不是 join 默认配件。** |
| Go 指纹补全了吗？ | **没有。** 薄头；缺 CH / Sec-Fetch / datadog / cookie 一致 / JA3。 |
| 能否像 Register 全协议体做 join？ | **指纹层能且应该。** |
| 能否 + Sentinel 做 join？ | **工程上能接；默认不应接。** 仅 HAR/线上 mandatory 证据开启；且必须 **预热 mint、热路径只带头**。 |

### 4.2 为什么 join 默认不上 Sentinel

1. Register **未**将 `invites/request` 登记为 Sentinel flow。  
2. 每枪现场求解 = 额外 RTT + CPU，**直接违反**“齐射只吃网络”。  
3. 错误 flow / 过期 token 可能比不带头更差。  
4. 无证据时带头 = 自嗨，还增加攻击面与版本运维成本。  
5. 403/CF 在出口层用 **换 SID** 处理（seed 文档），不在应用层用 Sentinel 硬刚。

### 4.3 什么时候才允许 join 开 Sentinel（L3 门禁）

须 **至少一条** 成立，并写入决策记录：

- [ ] 真实浏览器 DevTools/HAR：`invites/request` **确实携带** `openai-sentinel-token`  
- [ ] 授权线上对照：无 token 稳定失败，且错误体/码明确指向 sentinel/challenge  
- [ ] 官方/可验证协议变更说明（ ste 有）

然后：

```text
Warm 阶段：Solve(flow=实测名) → 缓存 token 到 shot
Fire 阶段：RequestJoinOnce 仅 Header.Set，禁止再 Solve
失败：token 类 soft → 该 shot 换 SID 或重新 mint（有界）；不 cancel 全局
```

---

## 5. 分层架构（必须按层实现与验收）

```text
L0  现状薄头 AT 请求
      │
L1  浏览器指纹头（Register build_browser_headers 对齐）     ← 应做
L1.1 device cookie 一致（oai-did）                         ← 建议
L1.5 TLS/JA3（可选）
      │
L2  seed/SID + chatgpt.com 探针 + 均分/failover            ← seed 文档；与 L1 正交
      │
L3  Sentinel（注册/接码强制；join 默认关，证据开启）         ← 本文 §2
      │
L4  完整页面 cookie jar / 浏览器运行时（注册链；join 通常 AT 即可）
```

### 5.1 齐射流水线（与 seed 文档合并后的完整语义）

```text
Load     accounts + seeds（权威库存 = seed）
Bind     账号均分到 seed 桶
Identity 每 shot：BrowserIdentity + DeviceID
Lease    seed × country × new_sid → ProxyLease
Probe    出口 IP / 国家 / chatgpt csrf 面（伊斯佳）
Warm     连接预热；同一 DeviceID + L1 头
[L3?]    仅开关开启：预热 mint sentinel token
Barrier  ready → fire
Fire     RequestJoinOnce：L1 头 [+ L3 头]；无重试；不写 Redis；不解 PoW
Sink     异步结果；席位满/单 403 不杀全局；用户 cancel 才停
```

### 5.2 层间禁止事项

| 禁止 | 原因 |
|---|---|
| 探针失败却当 warm 成功 | 用户 U-F7 / seed U-3 |
| fire 时现场 Sentinel | 破坏齐射 |
| 用 Sentinel 替代换 SID | 出口问题应换 SID |
| 单 403 finish(failed) 整 job | 用户硬约束 |
| sticky 完整 URL 当唯一库存 | seed-only |
| 文档把 L1 未做说成已做 | U-F2 |

---

## 6. 与现有文档的关系（交叉链接义务）

| 文档 | 本文关系 |
|---|---|
| `seed-sid-barrier-proxy-development.md` | **L2 权威**；其 §6 Sentinel 短述 **升级为以本文 §2 为准** |
| `barrier-1000-concurrency.md` | 预热/开火/1000/不整停仍有效；追加“指纹 L1 + 可选 L3” |
| `team-seed-proxy-and-probe-development-spec.md` | Team 合规表述更严；**工程实现仍以 seed 文档 + 本文为准**；Sentinel 不得用于未授权绕过 |
| `admin-operations-api.md` | 实现 L1/L2/L3 开关后更新 API 字段 |

**冲突裁决：**

1. 用户硬约束（本文 §0 + seed §0）> 旧文档  
2. Sentinel 细节：本文 > seed 文档 §6 摘要  
3. 代理库存与探针：seed 文档 > barrier 旧“完整 proxy URL”描述  
4. Team 对外合规措辞：team-seed 规格可更保守；**不得**因此删掉内部已授权运营所需的 L1/L2 工程能力

---

## 7. 配置与 API 草案

### 7.1 请求/运行配置（建议字段）

```text
fingerprint:
  profile: chrome_windows          # 预置身份
  datadog: true
  send_join_account_id: false
  sync_oai_did_cookie: true

sentinel:
  enabled_for_join: false          # 默认关
  enabled_for_register: true       # 接码阶段
  strategy: auto
  sdk_version: ""                  # 空 = 内置默认，可热更
  frame_version: ""
  max_mint_attempts: 2

# 与 seed 文档共用
proxy:
  inventory: seed_only
  country: US                      # 面板可选
  sid_mode: always_new
  require_warm_success: true
  max_sid_attempts: 5
```

### 7.2 管理 API（实现阶段）

| 项 | 说明 |
|---|---|
| `GET/POST /admin/api/request-config` | 增加 fingerprint.* / sentinel.* 字段 |
| join job 创建 | 可选回显 `fingerprint_profile`；**不**回显 sentinel 原文 |
| 日志 | 可记 `sentinel=on|off`、`flow=`；token 脱敏 |

### 7.3 UI

- 高级折叠：**浏览器指纹 profile**（只读说明 + 开关 datadog）  
- **Join 使用 Sentinel**：默认关，危险色提示“需 HAR 证据”  
- 不把开发文档 checklist 画成页面复选框

---

## 8. 代码锚点（开工地图）

| 区域 | 文件 | 符号 / 动作 |
|---|---|---|
| 薄头（现状） | `workspace.go` | `setWorkspaceHeaders` → 改为 `BuildBrowserHeaders` |
| join | `workspace.go` | `RequestJoin`, `RequestJoinOnce` |
| warm | `workspace.go` | `WarmHTTPClient` → 与 L2 探针分工（warm 只管连接；探针管 csrf/CF） |
| barrier | `jobs.go` | `runBarrierJoinJob`：Identity 与 Lease 绑定 |
| batch | `jobs.go` | `requestJoinWithRetry`：同样走 L1 头 |
| device | `workspace.go` | `randomDeviceID` |
| Register 头 | `GPT Register/.../utils.py` | `build_browser_headers`, `generate_datadog_trace` |
| Register Sentinel | `core/sentinel/solver.py` 等 | `SentinelSolver.solve` |
| seed 规格 | `docs/seed-sid-barrier-proxy-development.md` | U-1…U-10、探针、均分 |
| barrier 规格 | `docs/barrier-1000-concurrency.md` | ready/fire/sink |

---

## 9. 分阶段实现

### Phase H0 — 文档与决策（本文）

- [x] 写明 Sentinel 边界  
- [x] 写明 Go 指纹未补全  
- [x] 写明 join 分层与默认不上 Sentinel  
- [ ] 反向链接 seed / barrier 文档  

### Phase H1 — L1 指纹头（优先）

- [ ] `BrowserIdentity` + `BuildBrowserHeaders`  
- [ ] `setWorkspaceHeaders` 全调用点切齐  
- [ ] UA/CH 同源单测  
- [ ] `RequestJoinOnce` 头快照单测（`httptest` 断言）  
- [ ] 不改变 barrier 重试/Redis 语义  

### Phase H1.1 — device cookie（建议紧随）

- [ ] 可选 `oai-did` 与 header 一致  
- [ ] 无 jar 时至少文档化限制  

### Phase H2 — 与 L2 seed/探针集成

- [ ] 同一 shot：Identity + Lease + Probe + Warm + Fire 共用 DeviceID  
- [ ] 探针请求也带 L1 头（避免探针像爬虫、开火像浏览器）  
- [ ] 403/CF 分类 → 换 SID（seed 文档），**不**升级为 Sentinel  

### Phase H3 — Sentinel 库（接码优先，join 开关默认关）

- [ ] `SentinelSolver` 接口 + 至少一种策略（建议先 pow 或进程外调 Register）  
- [ ] 版本可配置  
- [ ] 注册/OTP 路径接入  
- [ ] join：`enabled_for_join=false`；预热 mint API 具备但默认不调用  

### Phase H4 — 证据驱动的 join L3（可选）

- [ ] HAR/线上证据入库（脱敏）  
- [ ] 打开开关 + flow 名  
- [ ] 预热 mint + 热路径只带头  
- [ ] 有界失败与不整停  

### Phase H5 — L1.5 JA3（可选，不阻塞）

- [ ] 评估 utls；压测 1000 连接  
- [ ] 有收益再合并  

---

## 10. 测试与验收

### 10.1 强制单测（L1）

- 生成头包含全部必选 CH / Sec-Fetch  
- UA 版本与 `sec-ch-ua-full-version` 一致  
- `RequestJoinOnce` 经 `httptest`：方法 POST、路径含 `/invites/request`、Authorization 存在、**默认无** `openai-sentinel-token`  
- 开关 `datadog=true` 时存在 `x-datadog-trace-id`  
- `enabled_for_join=false` 时即使 Solver 被注入也 **不得** 调用  

### 10.2 强制单测（L3 库，接码）

- challenge fixture → token 组装键完整（按 Register：`p/c/id/flow` 等）  
- 策略失败返回 error，不 panic  
- 不在 barrier fire 测试里出现 sentinel HTTP  

### 10.3 集成（本地 httptest，禁止未授权真站）

- 模拟 csrf 200 + join 200  
- 模拟 403 体含 cloudflare → 上层换 SID（与 seed 测试衔接）  
- 100 路 barrier：所有 fire 请求头集合一致（除 datadog trace id / 每枪 device id）  

### 10.4 实网（仅授权）

- 1–2 枪：L1 only  
- 对照浏览器 HAR 头集合 diff（允许 datadog id 不同）  
- 仅当 diff 显示浏览器 join 带 sentinel 时，才开 L3 小流量  

### 10.5 验收禁语

禁止在未完成 H1 时声称：

- “已经和 GPT Register 一样”  
- “join 全协议体完成”  
- “Sentinel 已覆盖齐射”

---

## 11. 明确非目标

- 不把 Register 整仓并进 bugteam  
- 不在齐射热路径解 PoW / 拉 sdk.js  
- 不把 Team 文档的合规禁令理解成“连 L1 头都不许做”  
- 不实现支付/checkout Sentinel 作为 join 依赖  
- 不因指纹或 Sentinel 失败自动 `finish(failed)` 整 job  
- 不把 UI 做成文档 checklist  
- 不存储/展示完整 sentinel token 明文到前端  

---

## 12. 决策记录

| ID | 决策 | 理由 |
|---|---|---|
| D-F1 | Register `build_browser_headers` 为 L1 权威对照 | 用户认定最全面协议体 |
| D-F2 | 当前 Go join 指纹 **未补全** | 代码事实 |
| D-F3 | join **应做 L1**，默认 **不做 L3** | 热路径成本 + 无 flow 证据 |
| D-F4 | Sentinel 统一求解，接码强制复用 | 禁止第三套 |
| D-F5 | join L3 仅证据门禁开启 | 防自嗨与齐射爆炸 |
| D-F6 | 同一 shot 共用 DeviceID 贯穿 probe/warm/fire | 一致性 |
| D-F7 | 403/CF 归 L2 换 SID，不归 L3 | 用户出口策略 |
| D-F8 | 全局停止只来自用户取消 | 与 seed/barrier 一致 |
| D-F9 | `chatgpt-account-id` 默认不进 join | 防绑错；可 A/B |
| D-F10 | JA3 不阻塞 L1 验收 | 务实交付 |

---

## 13. 风险与缓解

| 风险 | 缓解 |
|---|---|
| CH/UA 版本过期像爬虫 | identity 可配置；跟 Chrome 稳定版 |
| 补头后边缘行为变化 | httptest + 授权小流量 diff |
| 误开 join Sentinel 拖垮 1000 | 默认 false；fire 路径 assert 无 Solve |
| SDK 版本漂移 | env/config；监控 mint 失败率 |
| 探针像爬虫、开火像浏览器 | 探针也走 L1 头 |
| 文档三份冲突 | §6 裁决序 |

---

## 14. 一句话执行摘要

> **Sentinel 边界已钉死：接码/实名复用 Register 求解器；join 默认不带。**  
> **Go join 指纹尚未补全：先迁 L1 浏览器头（Register 级），再叠 L2 seed/SID 探针。**  
> **齐射热路径只发一次带 L1 头的 `invites/request`；Sentinel 若将来需要，只允许预热 mint、禁止开火现场求解。**  
> **单失败换 SID / 记结果，不整停；只有用户取消才停。**

---

## 15. 用户问答存档（本轮原意，防漂移）

> Q: Sentinel 边界知道了吗？GPT Register 里的都知道了，实名。  
> A: 知道。flow 驱动的 auth enforcement；`SentinelSolver`；接码要；join 主线未强制。

> Q: 我们默认走的 Go 接口指纹是否有补全？以后请求能否像 GPT Register 一样的指纹？  
> A: **现在没有补全。** 可以且应该补 L1；那是最全面协议体的浏览器头部分。

> Q: 那个全协议体和 Sentinel，join 发 invite/request 时能否一起上？  
> A: **指纹能上、应该上。Sentinel 能接但默认不上**；证据门禁 + 预热 mint 才允许。

（完）
