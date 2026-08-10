# Seed / SID 代理池与齐射预热开发计划

> 日期：2026-07-30  
> 状态：**L2 基线已落地代码**（seed canonical 存储、SID 派生、csrf 探针、barrier warm gate、`/api/seeds` CRUD/Probe）；Sentinel L3 仍按规格待实现  
> 范围：`codexflow` 内部 barrier 齐射控制面（`/admin/operations/`）  
> 参考：
>
> - `<reference-root>/GPT-Register`（seed→SID、出口/OpenAI 预检、Sentinel）
> - `<reference-root>/upi-package`（阶段内换 SID、软失败不烧有效预算、高并发分层）
> - 当前 `bugteam`：`jobs.go` / `workspace.go` / `store.go` barrier 路径
>
> 相关：`docs/barrier-1000-concurrency.md`、`docs/join-fingerprint-and-sentinel-boundary.md`、`docs/admin-operations-api.md`、`docs/operations-deployment-boundaries.md`

---

## 0. 用户意图（硬约束）

| # | 约束 | 含义 |
|---|---|---|
| U-1 | **只持久化 seed** | Redis/面板不再把“带 sticky SID 的完整会话 URL”当权威库存；权威是 seed |
| U-2 | **403 / 跳 CF → 换 SID 再预热** | 不是停 profile、不是整任务失败；单链路换出口会话 |
| U-3 | **预热前必须跑探针** | 参考 GPT Register：出口 IP +（可选）国家 + chatgpt.com 面可达 |
| U-4 | **伊斯佳 = 任意可过预检的 chatgpt.com 域名面** | 预检通过即可；不要求业务 join 成功才算预热成功 |
| U-5 | **N 条 seed 均分 1000 齐射** | 例：5 seed → 每 seed 约 200 条产能；避免单 provider 死掉拖垮全部 |
| U-6 | **预热失败可换 seed / 换 SID，直到该 shot 预热成功** | 目标：**开火前所有 shot 预热成功** |
| U-7 | **单 shot 报错不终止全局** | 不因个别 403/CF/网络错误 cancel 整 job；打满直到用户主动停止/取消 |
| U-8 | **Sentinel 要标出可复用边界** | 接码/注册后续会用；本阶段 barrier join 可不强制带 Sentinel，但模块边界要定死 |
| U-9 | **面板可选国家** | seed 展开 session 时带 region/country |
| U-10 | **忽略“不允许；停止该目标 profile”类停机语义** | 用户明确：尽量换 SID，不要因为某 profile 策略文案就停目标 |

---

## 1. 调研结论（事实）

### 1.1 GPT Register：seed ≠ session

权威实现：`GPT Register/core/proxy/seed_session.py`

```text
ProxySeed   = 可复用身份（account/password/host/port/style/protocol）
ProxySession = 一次 sticky 出口（seed + region + sid + ttl → 完整 URL）
```

支持的 seed 风格（用户名模板）：

| style | session username 形态 |
|---|---|
| `kookeey`（默认） | `{account}_custom_zone_{REGION}_sid_{SID}_time_{TTL}` |
| `lajiao` | `{account}-region-{REGION}-sid-{SID}-t-{TTL}` |
| `bestgo` | `{account}-zone-custom-region-{REGION}-session-{SID}-sessTime-{TTL}` |
| `plain` | 原样 account（无 SID 旋转能力） |

关键 API：

- `parse_seed` / `seed_from_payload`：从完整 URL 或结构化 payload 抽回 **base seed**
- `new_sid(style=…)`：按厂商风格生成新 SID
- `build_session(seed, region, sid?, ttl?)`：展开为当次会话 URL
- `refresh_session(...)`：**换新 SID**（同 seed / 同 region）
- `is_proxy_network_error`：区分“该换 SID 的网络/风控” vs “全局 admission 背压不该换”

**持久化原则（Register）：** seed 是库存；SID 是运行时一次性会话。

### 1.2 GPT Register：预检探针

两套相关实现：

1. `core/proxy/pool.py::_verify_and_update`（轻量三重）  
   - `api.ipify.org` 取出口 IP  
   - 可选 `ipinfo.io/{ip}` 国家匹配  
   - `GET https://chatgpt.com/api/auth/csrf` 必须 200

2. `core/proxy/credential_runtime.py`（更严 OpenAI 面）  
   - 出口 IP：ipify / ipinfo / icanhazip / ifconfig.me  
   - 可选国家校验 + 已用 IP 去重  
   - OpenAI surface：
     - `https://chatgpt.com/`
     - `https://chatgpt.com/api/auth/csrf`（body 需含 `csrfToken`）
     - `https://auth.openai.com/`
     - authorize 探测 URL（signup/login hint）  
   - 风险词：`cloudflare` / `cf-` / `attention required` / `just a moment` / `access denied` / `403` 等 → 判定预检失败

**对齐用户“伊斯佳”：** 预检目标是 **chatgpt.com 相关面能过**，不是 join API 本身。

### 1.3 GPT Register：Sentinel（接码/注册复用点）

| 路径 | 角色 |
|---|---|
| `core/sentinel/solver.py` | 统一入口 `SentinelSolver.solve(device_id, flow, ua, proxy)` |
| 策略顺序 | Turnstile 本地服务 → QuickJS/Node → 纯 Python FNV-1a PoW |
| `platforms/chatgpt/sentinel_token.py` | PoW / challenge 拉取 |
| `platforms/chatgpt/sentinel_browser.py` | 浏览器/SDK 路径 |
| 归档 | `_archive/refactor_2026/sentinel*.py`（历史，不进主线 import） |

**本阶段 barrier join：** 热路径 `invites/request` 当前不强制 Sentinel。  
**下阶段接码/注册：** 必须复用 `SentinelSolver` 边界，禁止再复制第三套 PoW。

### 1.4 upi_bt：换 SID 分层（可抄语义，不抄支付）

来自 `docs/ideal_b_upgrade_plan_20260723.md` / `ideal_rust_migration_20260711.md` 等：

```text
外层 rebuild（换 seed/出口/整链）
  └─ 中层 stage SID（同任务内换 SID，不换业务会话语义）
       └─ 内层 approve blocked（同 cs 换设备/SID）
```

关键语义：

- **软失败**（代理/TLS/timeout/WAF/403 可恢复）：**换 SID / 换 seed**，不烧“账号终态”
- **硬失败**（token 废、账号终态）：停该账号，不惩罚全局
- **禁止**“一次失败就停整个 profile/整 job”
- rotating template：每次 rebuild 生成 **fresh SID**

对 barrier 的映射：

| upi 概念 | barrier 映射 |
|---|---|
| stage SID | 预热失败 → `refresh_session` 换 SID 再探针 |
| outer rebuild | 单 seed 连续失败 → 换另一 seed 继续服务该 shot |
| soft budget | 每 shot 有限 SID 尝试；耗尽记该 shot warm 失败，**不 cancel 全局** |
| 成功 hard stop | 该 shot 预热成功后锁定 session，进入 barrier 开火 |

### 1.5 当前 codexflow barrier 缺口

| 点 | 现状 | 问题 |
|---|---|---|
| 代理存储 | `Store.UpsertProxy` 加密完整 URL | 把 sticky session 当库存；无法“只存 seed” |
| 绑定 | `index % len(routes)` round-robin 完整 URL | 无 seed 均分、无 SID 旋转 |
| 预热 | `WarmHTTPClient`：对 baseURL 做 HEAD/GET `/` | **不检查状态码**；不探针 csrf；不识别 CF/403 |
| 预热失败 | 记 `warmErrs`，**仍开火** | 与用户“必须全部预热成功”冲突 |
| 代理无效 | `NewBarrierHTTPClient` 失败 → **整 job `finish(failed)`** | 与“不因报错终止”冲突 |
| 国家 | 无 | 面板/API 无 region |
| Sentinel | 未接入 barrier | 接码阶段需要明确复用点 |
| 403/CF | 热路径一次 POST，失败记结果 | 无“换 SID 重预热”闭环 |

`WarmHTTPClient` 关键行为（必须改）：

```go
// 现状：只要 TCP/TLS/HTTP 有响应就 return nil，即使 403/CF HTML
io.Copy(...); resp.Body.Close(); return nil
```

---

## 2. 目标架构

```text
面板导入
  └─ 只解析/保存 ProxySeed（加密）
  └─ 可选默认 country / style / protocol / ttl

齐射 CreateJoin
  └─ 选 seed IDs + country + concurrency(≤1000)
  └─ Load accounts（Redis AT）
  └─ Assign：accounts 均分到 seeds（稳定 hash 或 round-robin by seed）
  └─ 对每个 shot：
        loop until warm OK or budget exhausted or job cancelled:
          build_session(seed, country, new_sid)
          probe(exit ip? + chatgpt surface)
          if 403/CF/risk/network → refresh SID（或换 seed）continue
          WarmHTTPClient / 连接预热（成功才锁定）
  └─ Barrier：仅 warm-ready shots 进入 fire 闸门
  └─ Fire：一次 POST，不重试 join；结果异步落库
  └─ 单 shot 失败只记结果；席位满不 cancel 全局
  └─ 用户 Cancel 才是全局停止
```

### 2.1 产能均分（5 seed × 1000）

```text
seed_count = 5
shots = 1000
base = 1000 / 5 = 200
remainder 按 seed 下标分配 +1

shot[i].seed = seeds[i % seed_count]   # 简单均分
或
按 seed 切片连续块：seed0→[0,200), seed1→[200,400), ...
```

**推荐连续块**：同一 seed 的连接更易复用 HTTP 客户端池；SID 仍 per-shot 或 per-batch 可配。

默认策略（可配置）：

| 模式 | 行为 |
|---|---|
| `sid_per_shot` | 每个账号独立 SID（隔离最好，供应商会话数高） |
| `sid_per_seed_batch` | 同一 seed 下共享少量 SID 桶（省会话，串味风险） |

**默认：`sid_per_shot`。** 1000 齐射优先隔离。

### 2.2 预热成功定义（伊斯佳）

shot 标记 `warm_ready` 当且仅当：

1. 代理 TCP/TLS 可建连  
2. 探针通过（见 §3）  
3. 可选：idle conn 预热成功  

**不是：** join API 200。  
**不是：** 业务席位成功。

### 2.3 失败与停止语义

| 事件 | 行为 |
|---|---|
| 探针 403 / CF challenge / risk marker | **换 SID**，重探针；计数 soft |
| 单 seed 连续 N 次 SID 失败 | 该 shot **换下一个 seed**（仍不停 job） |
| 所有 seed 对某 shot 耗尽 | 该 shot 记 `warm_failed`；**默认不进入 fire**（保证“能开火的都是预热成功”） |
| 用户要求“尽量打满” | 配置项 `fire_unwarmed=false`（默认）/ `true`（兼容旧行为） |
| join 热路径 4xx/5xx | 只记该 shot 结果；**不 cancel** |
| 席位满 | 只记结果；**不 cancel**（已有 barrier 语义） |
| 用户点取消 / Cancel API | 唯一全局停止 |
| “停止该目标 profile” 文案 | **忽略为停机指令**；当作可换 SID 的软信号 |

---

## 3. 探针规格（移植自 Register，Go 实现）

### 3.1 探针阶梯（短 → 严）

**P0 出口（可选但推荐）**

```text
GET https://api.ipify.org?format=json
fallback: ipinfo.io/ip, icanhazip.com
成功：解析到 exit_ip
```

**P1 国家（面板选了 country 时强制）**

```text
GET https://ipinfo.io/{exit_ip}/json
actual_country == requested_country
失败 → 换 SID（同一 seed 可能粘到错误区）或换 seed
```

**P2 chatgpt.com 面（用户“伊斯佳”，强制）**

最少集（实现 v1）：

```text
GET https://chatgpt.com/api/auth/csrf
  Accept: application/json
  Referer: https://chatgpt.com/
成功：HTTP 200 且 body 含 csrfToken
失败：非 200 / 空 token / HTML challenge
```

增强集（实现 v1.1，可开关）：

```text
GET https://chatgpt.com/
GET https://auth.openai.com/
```

### 3.2 风险判定（命中任一 → 换 SID）

```text
status in {401, 403, 429, 503}
server: cloudflare
body/url 含：
  just a moment, attention required, cf-browser-verification,
  cloudflare, access denied, challenge, turnstile,
  unusual activity, suspicious
```

### 3.3 与当前 `WarmHTTPClient` 的关系

| 步骤 | 职责 |
|---|---|
| Probe | **正确性**：出口/国家/CF/csrf |
| WarmHTTPClient | **性能**：连接/TLS 复用预热 |

顺序：**Probe 通过 → 再 Warm**。  
Probe 失败不得进入 fire 集合（默认）。

改造 `WarmHTTPClient`：至少校验 `status < 400` 或显式允许列表；禁止“有响应即成功”。

---

## 4. 数据模型变更

### 4.1 新：ProxySeed（权威）

Redis 建议 key（前缀仍 `CODEXFLOW_REDIS_PREFIX` / team 用 `teamflow`）：

```text
seed:{id} hash
  id, style, protocol, host, port,
  account_cipher, password_cipher,   # AES-GCM
  default_country, note, updated_at
seed:index  zset
seed:hash_ids  hash(seed_identity_hash → id)
```

导入接受：

```text
user:pass@host:port
socks5://user:pass@host:port
http://user:pass@host:port
已带 zone/sid 的完整 URL → strip 回 base seed 再存
```

**禁止**把带 `sid_xxx` 的会话 URL 当长期库存（可解析后 strip）。

### 4.2 运行时：ProxySession（不持久化或只记诊断）

```text
seed_id, region, sid, ttl, url, exit_ip, probe_ms, warm_ms
```

仅存在于 job 内存 / 可选 job 结果诊断字段；**不要**写回 seed 库存。

### 4.3 RequestConfig / JoinConfig 扩展

```text
country / region          # 面板选择，默认 JP 或空
seed_ids []               # 替代或并行于 proxy_ids
sid_mode                  # sid_per_shot | sid_per_seed_batch
probe_level               # csrf | full_surface
require_warm_success      # default true
max_sid_attempts_per_shot # default 5
max_seed_failover_per_shot# default 循环可用 seed 数
fire_unwarmed             # default false
```

兼容：旧 `proxy_ids` 完整 URL 导入时自动 `parse_seed` 升级为 seed。

### 4.4 面板

代理池页改为 **Seed 池**：

- 导入 seed 文本  
- 列表：id / host / style / default_country / 健康统计（成功/失败 SID 次数）  
- **国家选择**：下拉（US/JP/HK/SG/GB/DE/BR/… 可配置）  
- 齐射配置：选 seeds、country、concurrency、require_warm_success  

删除或降级“只存死 session URL”的主路径。

---

## 5. 齐射控制流（伪代码）

```text
function runBarrierJoinJob:
  accounts = load+filter
  seeds = loadSeeds(config.SeedIDs)   # 若空且允许直连 → 显式日志风险
  assign accounts → seed buckets (even)

  shots = []
  for each account in parallel_with_limit(warm_concurrency):
    attempts = 0
    ready = false
    seedOrder = rotate(startingSeed, allSeeds)  # 主 seed 优先，失败 failover
    for seed in seedOrder:
      for sidTry in 1..max_sid_attempts:
        if cancelled: return
        session = build_session(seed, country, new_sid())
        client = NewBarrierHTTPClient(session.url)
        ok, meta = ProbeChatGPTSurface(client, country)
        if !ok:
          log soft fail; continue  # 换 SID
        if err := WarmHTTPClient(client); err != nil:
          continue
        shots.append(ready shot); ready=true; break
      if ready: break
    if !ready:
      record warm_failed shot
      if !config.FireUnwarmed: exclude from fire set

  if len(fireSet)==0: finish succeeded/partial with summary; return
  // barrier fire only fireSet — 不因 partial warm 失败而 finish(failed)
  arm barrier; fire once; sink results; never global cancel on seat/403
```

### 5.1 并发预热注意（1000）

- 预热/探针阶段允许高并发，但应有 **seed 级与全局** 限制，避免把代理商 admission 打爆  
- 建议：
  - `warm_global_concurrency` 默认 `min(1000, 4*CPU)` 可配到 1000  
  - `warm_per_seed_concurrency` 默认 `ceil(N/seed_count)`  
- 开火阶段保持现有 barrier：只发一次 POST，不重试，不写 Redis

### 5.2 客户端缓存

```text
key = session.url   # 含 SID，不能跨 SID 复用错出口
```

同一 SID 才共享 `http.Client`；换 SID 必须新 client（或至少新 Transport/ProxyURL）。

---

## 6. Sentinel 复用边界（标记，本阶段不强制进 join 热路径）

> **权威细则已升级到** `docs/join-fingerprint-and-sentinel-boundary.md` **§2 / §4 / §5。**  
> 本节仅保留与 seed/齐射相关的摘要；接码 PR 必须同时引用指纹文档。

```text
模块目标名（Go 侧建议）：
  internal/sentinel 或 codexflow 包内 sentinel.go

复用源：
  GPT Register/core/sentinel/solver.py
  platforms/chatgpt/sentinel_token.py
  platforms/chatgpt/sentinel_browser.py

调用方（未来）：
  接码注册 / create_account / password_create
  非 barrier invites/request 热路径（除非实测强制要求 header）

分层（与指纹文档一致）：
  L1 浏览器头 → 应做（见 join-fingerprint 文档）
  L2 seed/SID + 探针 → 本文
  L3 Sentinel → 接码强制；join 默认关，证据门禁才开
  齐射 fire 禁止现场 Solve / 拉 sdk.js

配置：
  SENTINEL_SDK_VERSION（当前 Register 默认 20260219f9f6，需可配置）
  策略开关：service | quickjs | pow
  enabled_for_join 默认 false
```

文档要求：任何接码 PR 必须引用本文 §6 **与** `docs/join-fingerprint-and-sentinel-boundary.md`，禁止平行再写一套 PoW。

---

## 7. API / 面板变更清单

### 7.1 API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/admin/api/seeds` | 列表（无密码明文；含 style/rotatable） |
| POST | `/admin/api/seeds` | 导入 seed 文本/文件；带 SID URL 自动 strip |
| DELETE | `/admin/api/seeds/{id}` | 删除 |
| POST | `/admin/api/seeds/{id}/probe` | 单 seed 探针（country+新 SID） |
| GET/POST | `/admin/api/request-config` | 已增加 country、max_sid_attempts |
| POST | `/admin/api/jobs/join` | mode=barrier 时走 seed 分配；兼容旧 proxy_ids |

旧 `/admin/api/proxies*`：迁移期保留，内部改为 seed 解析或标记 deprecated。

### 7.2 UI（`/admin/operations/`）

- 代理池 → **Seed 池**  
- 国家选择器  
- 齐射高级项：SID 模式、必须预热成功、最大 SID 尝试  
- 监控表增加：`seed_id` / `sid` / `exit_ip` / `warm` / `probe`（注意脱敏）

---

## 8. 与现有 barrier / 指纹文档的关系

`docs/barrier-1000-concurrency.md` 仍然有效的部分：

- 预热与开火分离  
- 热路径一次 POST、不重试、不写 Redis  
- 席位满不全局 cancel  
- 并发上限 1000  

`docs/join-fingerprint-and-sentinel-boundary.md` 负责：

- L1 浏览器指纹头（Register `build_browser_headers` 对齐）  
- Sentinel 实名边界与 join 默认不上 L3  
- DeviceID 贯穿 probe/warm/fire  
- 与本文 L2 的分层裁决  

本文件 **修正/追加**（相对旧 barrier-only 描述）：

- 代理权威模型：seed-only  
- 预热前强制探针  
- 403/CF → SID 旋转  
- 预热成功门禁  
- 多 seed 均分与 failover  
- 单错误不终止 job  

冲突裁决：用户硬约束 > 指纹文档 Sentinel 细节 > 本文 seed/探针 > barrier 旧 proxy URL 描述。

---

## 9. 分阶段实现

### Phase A — 模型与解析（无齐射行为变更）

- [ ] Go 移植 `parse_seed` / `build_session` / `new_sid` / `refresh_session`（kookeey/lajiao/bestgo/plain）
- [ ] Redis seed 存储 + 加密字段
- [ ] 导入 API/UI：只存 seed；完整 URL 自动 strip
- [ ] 单测：各 style round-trip、strip sid、region 归一

### Phase B — 探针

- [ ] `ProbeExitIP` / `ProbeCountry` / `ProbeChatGPTCSRF`
- [ ] 风险词与状态码判定
- [ ] 修 `WarmHTTPClient` 状态码门禁
- [ ] httptest 单测：200 csrf / 403 CF HTML / 缺 csrfToken

### Phase C — barrier 接入

- [ ] shot 分配均分 seeds
- [ ] 预热循环：SID → probe → warm → ready
- [ ] seed failover
- [ ] `require_warm_success` 默认 true
- [ ] 去掉“单代理 URL 无效就整 job failed”的路径（改为跳过/换）
- [ ] 结果字段带 seed/sid/exit 诊断（脱敏）
- [ ] 取消仍是唯一全局停止

### Phase D — 面板国家与运维

- [ ] 国家选择写入 request-config
- [ ] seed 健康计数（sid 成功/失败）
- [ ] 文档与 team 服务器部署说明更新

### Phase E — Sentinel 标记与接码预留

- [ ] 目录/接口占位 + 本文件 §6 实现钩子
- [ ] 不在 barrier 热路径强制调用，除非对照实验证明需要

---

## 10. 测试验收（实现后）

### 10.1 单测（强制）

- seed 解析与 SID 刷新  
- 5 seed 均分 1000 → 每 seed 200  
- 探针：csrf 200 通过；403/CF 失败  
- 预热预算耗尽 → shot 排除；job 仍 `succeeded/partial` 而非全局 failed  
- cancel 中途停止  

### 10.2 集成（本地 httptest，禁止未授权打真 chatgpt）

- 模拟：第 1 个 SID 403，第 2 个 SID csrf 200 → 该 shot ready  
- 模拟：seedA 全失败，seedB 成功 → failover  
- barrier 仍同时开火；结果条数 = fireSet  

### 10.3 实网（仅用户授权账号/空间）

- 小并发 1–2 验证探针与 SID  
- 再抬到业务并发；观察 CF/403 是否只触发 SID 旋转而非整停  

---

## 11. 明确非目标

- 不把 upi 支付/Stripe/PIX 逻辑并进 barrier  
- 不在本文阶段实现完整接码注册  
- 不引入“停止 profile”供应商文案作为控制面状态机  
- 不把 sticky session URL 重新变成唯一库存  
- 不因单个 shot 失败自动 `finish(failed)` 整 job  

---

## 12. 决策记录

| ID | 决策 | 理由 |
|---|---|---|
| D-S1 | 权威库存 = seed | 用户硬约束；Register 已验证 |
| D-S2 | 403/CF = 换 SID | 用户硬约束；upi stage SID 同语义 |
| D-S3 | 预检最小集 = chatgpt csrf | 用户“伊斯佳”；Register 主探针 |
| D-S4 | 默认必须预热成功才开火 | 用户“必须保证所有的都预热成功” |
| D-S5 | 全局停止只来自用户取消 | 用户“不要因为报错就终止” |
| D-S6 | Sentinel 只标记复用，不进 join 热路径 v1；**细则见 join-fingerprint 文档** | 接码需要；join 未证明必需 |
| D-S7 | 面板国家作用于 build_session(region) | 用户硬约束 |
| D-S8 | 兼容期沿用 `proxy:*` Redis key 保存 canonical seed URL | 不破坏现有代理导入/API；入库前 strip sticky SID，面板显示 style/rotatable |
| D-S9 | L2 v1 探针 = `GET /api/auth/csrf` 且必须含 `csrfToken` | 对齐用户“伊斯佳”；本地测试用 `httptest`，真实上游仅授权执行 |

---

## 13. 关键代码锚点（便于开工）

| 区域 | 文件 | 符号 |
|---|---|---|
| 齐射主路径 | `jobs.go` | `runBarrierJoinJob` |
| 客户端 | `workspace.go` | `NewBarrierHTTPClient`, `WarmHTTPClient`, `RequestJoinOnce` |
| 代理存储 | `store.go` | `UpsertProxy`, `ProxiesByIDs`, `DeleteProxy` |
| 配置 | `store.go` / `server.go` | `RequestConfig`, `createJoin` |
| Register seed | `GPT Register/core/proxy/seed_session.py` | `parse_seed`, `build_session`, `refresh_session` |
| Register 探针 | `GPT Register/core/proxy/pool.py`, `credential_runtime.py` | `_verify_and_update`, `_check_openai_surface_with_requests` |
| Sentinel / 指纹 | `docs/join-fingerprint-and-sentinel-boundary.md` + `GPT Register/core/sentinel/solver.py` | L1 头 / L3 边界 / `SentinelSolver.solve` |

---

## 14. 一句话执行摘要

> **库存只存 seed；每次预热用新 SID；先过 chatgpt.com 探针再进 barrier；多 seed 均分产能；403/CF 只换 SID 不换停机；单失败不杀全局；Sentinel 留给接码复用。**
