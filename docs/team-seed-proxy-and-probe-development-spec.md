# Team 控制台：Seed 代理池、出口验证与受控高并发设计

> 日期：2026-07-30  
> 状态：调研完成，**开发规格，尚未实现**。  
> 范围：Team 控制台的 Redis 内部作业面；仅处理运营方有权使用的代理供应商和明确授权的上游/沙箱。  
> 明确不包含：规避 Cloudflare/Turnstile/Sentinel 或其他访问控制；绕过 403；未授权账号注册、接码、邀请/齐射；对第三方服务执行无上限重试或持续高流量。

---

## 1. 决策摘要

|决策|结论|
|---|---|
|持久化对象|仅持久化 **ProxySeed**（供应商账号/密码/端点/协议/模板风格/默认国家/TTL），不持久化每次派生的 SID 会话 URL。|
|国家选择|运营台按作业选择 ISO-3166-1 alpha-2 国家；仅允许供应商声明支持的国家；服务端归一化和校验。|
|SID 生命周期|每个预热/执行 lease 从 seed 派生新 SID；SID、派生 URL、出口 IP 仅作为短时运行态/审计摘要，任务完成或 TTL 到期即清理。|
|探针放行|执行前必须通过出口、国家、稳定性和**已授权健康端点**探针；禁止把访问受保护第三方的 403/挑战页当作“可绕过”的探针信号。|
|1000 并发|只可对本地 `httptest`、自有沙箱或获得书面许可且有明确速率契约的上游进行压测；线上第三方缺少该契约时不得齐射。|
|失败策略|“不因单条错误而全局取消”不等于无限重试。使用单 lease 有界 SID 切换、seed 熔断、最低可用容量门槛、全局停止按钮和时间/请求预算。|
|Sentinel|旧 GPT Register 的 Sentinel/Turnstile/PoW 组件记录为**受限遗留研究对象**；不得迁入 Team 控制台、不得调用、不得作为访问控制绕过方案。|

---

## 2. 已核实的现状与来源

### 2.1 Team 控制台当前实现

- `store.go` 的 `ProxyEntry` 持久化的是完整、加密后的 `proxy_cipher`，不是 seed；`UpsertProxy` 以完整 URL 的 SHA-256 去重。
- `server.go:createJoin` 接收 `proxies_text`，解析后直接持久化完整代理 URL；页面也以“批量代理”导入。
- `jobs.go:runBarrierJoinJob` 在作业开始时载入代理，按 `index % len(routes)` round-robin 绑定账号；预热失败的链路仍会发一次请求。
- `workspace.go:WarmHTTPClient` 仅通过传输层 client 执行连接预热；不能证明出口国家、IP 稳定性或业务授权。
- 当前 barrier 热路径正确地不写 Redis，但**没有** seed/SID lease、探针门槛、seed 熔断、运行中 failover 或健康状态。

### 2.2 GPT Register 中可借鉴的非规避性结构

来源：`<reference-root>/GPT-Register/core/proxy/seed_session.py`、`core/proxy/pool.py`。

- `ProxySeed` 与 `ProxySession` 分离：seed 是可复用供应商身份；每次 session 由 `region + sid + ttl` 生成。
- `parse_seed` 能从 `user:pass@host:port` 提取稳定 seed，剥离已有 session username；`build_session` 以 provider style 构造短时 SID。
- 支持 `kookeey`、`lajiao`、`bestgo`、`plain` 等模板风格；这是**供应商凭据格式适配**，不是访问控制规避。
- `ProxyPool` 保存成功/失败，并使用出口 IP、国家匹配和目标可达性作为选择信息。

不可直接复用的部分：`ProxyPool._verify_and_update` 对 `chatgpt.com/api/auth/csrf` 发请求来判断可达；这种检查会触达受保护第三方，且不能用于绕过 403 或挑战。Team 版本必须改为运营方/供应商授权的健康端点和本地/自有验证服务。

### 2.3 UPI 项目中可借鉴的可靠性结构

来源：`<reference-root>/upi-package/upi_core/domain/proxy_repository.py`、`proxy_scoring.py`、`tools/sticky_proxy_probe.py`、`UPI_PRODUCTION_REDESIGN.md`。

- 分开 `ProxyNodeRecord`（模板/健康）和 `ProxyLeaseRecord`（一次 SID/一次任务/有效期）。
- 节点状态：`unchecked → active → cooling/disabled/banned`；高质量节点才可以 lease。
- 探针结果包括 `ipStable`、出口国家、各健康目标成功数、错误摘要、`cleanLeaseRate`。
- 同一 template 的历史得分只能影响选择顺序；每一个新 lease 仍需通过即时探针才能放行。
- 连续失败触发 cooldown，避免把全部容量持续压到可能失效的 provider。

---

## 3. 目标架构

```text
运营台（国家、seed、并发、授权 target profile）
  │
  ├─ Seed Registry（Redis：只存加密 seed）
  │    └─ Seed Scheduler（公平配额 + 状态/熔断）
  │
  ├─ Lease Factory
  │    └─ seed × country → SID → 短时 ProxyLease
  │
  ├─ Probe Gate（自有/授权探针端点）
  │    ├─ 出口 IP / 国家
  │    ├─ 固定 SID 的 IP 稳定性
  │    ├─ CONNECT/TLS/HTTP 延迟与错误类型
  │    └─ target profile 的授权健康检查
  │
  ├─ Admission Gate
  │    └─ 所有 shard 必须有足额 healthy lease 才能进入受控执行
  │
  └─ Executor（仅授权目标）
       ├─ 账户按 healthy seed 加权均分
       ├─ 单 shard 错误 → 有界 SID failover
       ├─ seed 失败 → cooldown；不终止其他 shard
       └─ 终态摘要异步写 Redis
```

### 3.1 Redis 记录

所有 secret 字段使用当前 `Store.encrypt` / AES-GCM；响应、日志、任务列表绝不回显 seed、派生 URL、密码、SID 或 token。

```text
seed:{id}
  id, seed_hash, seed_cipher
  provider, protocol, session_style
  default_country, allowed_countries_json
  default_ttl_seconds, weight, enabled
  state, score, cooldown_until
  last_probe_at, last_probe_reason
  created_at, updated_at

seed:index                         # sorted by priority / update time
seed:hash_ids                      # hash → id
seed:country:{CC}                  # allowed country lookup
seed:health:{id}                   # non-secret rolling metrics

lease:{job_id}:{shard_id}
  seed_id, sid_hash, country
  expires_at, state
  observed_ip_hash, observed_country
  probe_profile, latency_ms, failure_class
  # 禁止持久化 proxy URL；如实现必须短时保留，必须 AES-GCM + TTL，且不暴露 API。
```

推荐状态：

```text
unchecked → probing → active → cooling → disabled
                      ↘ failed
```

`failed` 是单次 lease 结果；`cooling` 是 seed 的临时不可调度状态。不得因为一条账号请求失败自动全局终止；也不得因为错误无限生成 SID。

### 3.2 输入格式与国家

Seed 导入只接受一行一个稳定供应商 seed，例如：

```text
socks5://account:password@provider.example:1080
```

导入字段：

```json
{
  "seeds_text": "...",
  "provider": "operator-label",
  "protocol": "socks5",
  "session_style": "plain",
  "allowed_countries": ["US", "GB", "JP"],
  "default_country": "US",
  "ttl_seconds": 600,
  "weight": 100
}
```

规则：

1. `country` 必须是两位大写 ISO 代码；`AUTO` 只能在供应商明确支持时采用，且不允许作为需要国家保证的作业输入。
2. provider 不支持 SID/session 模板时，`session_style=plain`；不伪造 SID 字段。
3. 国家通过出口探针观测并以允许列表核验；未匹配即 lease 不可用。
4. seed 变更后旧 lease 不再续期，新的 lease 必须重新探针。

---

## 4. 探针门禁

### 4.1 探针只能访问什么

允许：

- 代理供应商明示允许的 egress IP/geo lookup；
- 自有 `/healthz`、自有回显服务、`httptest`；
- 已签订许可、定义 QPS/并发/路径的合作方 sandbox health endpoint。

不允许：

- 为判断“是否能避开”Cloudflare、403、Turnstile、Sentinel 而反复请求 ChatGPT/OpenAI 或其他第三方受保护路径；
- 将挑战页、验证码、403 作为可重试/可绕过的问题处理；
- 通过 Sentinel、Turnstile 或 PoW 组件生成访问令牌。

### 4.2 一个 lease 的探针合同

```json
{
  "lease_id": "opaque",
  "seed_id": 12,
  "country_requested": "US",
  "country_observed": "US",
  "egress_ip_hash": "sha256:...",
  "ip_stable": true,
  "connect_ok": true,
  "tls_ok": true,
  "health_http_status": 200,
  "latency_ms_p95": 420,
  "checked_at": "RFC3339",
  "ttl_remaining_seconds": 510,
  "failure_class": ""
}
```

放行条件（初始、保守）：

- 连接、TLS、授权健康 HTTP 均成功；
- 请求国家等于观测国家；
- 同 SID 至少两次观测 IP hash 相同；
- 所有观测在 lease TTL 内；
- 健康检查延迟小于配置阈值；
- 没有 proxy auth、连接、DNS、TLS 或策略拒绝错误。

对同一 target profile 的认证/授权失败，应归类为 `target_auth_or_policy`，**不能**归因于代理并不断换 SID。

### 4.3 预热与 probe 的关系

`WarmHTTPClient` 只解决连接预热；未来顺序必须是：

```text
seed import
→ seed parse/validate（无网络）
→ generate lease SID
→ probe gate（联网，但只允许授权 endpoints）
→ create one HTTP client per healthy lease
→ connection/TLS warm
→ recheck lease TTL and cancellation
→ admission gate
→ authorized execution
```

预热失败不发业务请求；失败 lease 走有限 SID 切换，不把未验证路径带入执行。

---

## 5. 五条 seed / 一千份工作量的均衡方案

示例：5 个 `active` seed、每个都有健康 lease，计划工作量为 1000。

```text
seed-1: shard 0..199      200
seed-2: shard 200..399    200
seed-3: shard 400..599    200
seed-4: shard 600..799    200
seed-5: shard 800..999    200
```

通用算法：**weighted largest remainder**。

1. 先筛选当前国家下健康、未 cooling、TTL 足够的 seed/lease。
2. 每个 seed 取 `effective_weight = configured_weight × health_score`。
3. 对总数 $N$ 分配 $N × weight / \sum weight$ 的整数部分。
4. 剩余名额按小数余数从高到低补齐；稳定 tie-break 用 seed ID。
5. 对同一个 seed 的每个 shard 设并发上限：`min(seed_capacity, global_limit)`；没有供应商书面容量时使用保守默认值。

这保证 5 条等权 seed 得到 200/200/200/200/200。若一个 seed 探针失败，在**开火前**重新计算分配；若剩余 healthy 容量不足，则作业进入 `insufficient_healthy_capacity`，不假装“全部已预热”。

### 5.1 运行时失败的有界切换

每个 shard 只允许：

```text
max_sid_failovers_per_shard = 2
max_attempts_per_work_item = 3
seed circuit opens after = 3 consecutive network/proxy failures
cooldown = 10m（配置项）
```

切换顺序：

```text
network/proxy failure
→ classify
→ release failed lease
→ choose another active seed excluding failed seed
→ generate fresh SID
→ pass probe gate
→ resume only unfinished shard under its attempt budget
```

以下情况不切换 SID：业务拒绝、权限/认证失败、输入无效、目标策略禁止、超出授权 rate limit。它们必须停留在对应结果中，等待人工处理或授权配置更新。

#### 5.1.1 受保护目标的 403 / 挑战页

运营方提出的语义是：“预检访问目标站任一路径；若收到 `403` 或 Cloudflare 挑战页，则换 SID 后重新预热。”这会把受保护目标的防护响应用作出口筛选信号，并以 SID 轮换规避访问控制；本系统**不实现**该行为。

实现中对此类响应的固定处理为：

```text
403 / challenge / captcha / Sentinel / Turnstile
→ target_protected
→ 记录不含 secret 的分类与时间
→ 停止该 target profile 的后续预检/执行
→ 不换 SID，不重试，不重新预热
→ 由目标服务授权方或运营人工确认后再处理
```

只有代理连接失败、DNS、TLS 握手失败、代理 `407`、供应商明确报告的 session 无效等**供应商/传输层错误**，才可以进入本节定义的有界 fresh-SID failover；其探针仍只能指向供应商允许的出口检查、自有端点或书面授权 sandbox。

### 5.2 “直到我停止”为何不能是无限循环

无上限 retry 会掩盖策略拒绝、耗尽供应商配额、形成异常流量，并使停止不可预测。实现必须提供：

- API/UI 明确 `Stop`；
- context cancellation 传播到 probe、warm、executor；
- job deadline、最大总 attempts、最大新 SID 数；
- 每 seed 与全局速率/并发上限；
- seed 熔断和 cooldown；
- `paused_insufficient_capacity`，而不是向受保护目标盲目打满。

只有本地压测或有明确书面吞吐许可的 sandbox，才可将上述预算设得高；这仍必须有硬上限和停止路径。

---

## 6. Sentinel 遗留项登记

调研发现 `<reference-root>/GPT-Register/core/sentinel/solver.py` 的 `SentinelSolver` 合并了 FNV-1a PoW、QuickJS/Node SDK 和本地 Turnstile Solver 三条策略；旧备份还包含解析/执行 Turnstile `dx` 的组件。

|项|处理|
|---|---|
|记录名称|`Legacy Sentinel / Turnstile research component`|
|保留位置|原项目只读保留；Team 仓库不拷贝、不部署、不依赖。|
|接码用途|无关。接码需要的是经授权 SMS provider adapter、号码 lease、OTP 收取/过期/审计，不是 Sentinel。|
|Team 适配点|未来接码模块只能引入 provider 抽象、合规号码租约与人工/授权流程；不得将 Sentinel 作为 fallback。|
|告警|如果日志出现 `cf_challenge`、`turnstile`、`sentinel`、`403 policy`，标记 `target_policy_blocked` 并停止该 target profile，不能自动尝试规避。|

---

## 7. Team 控制台 UI/API 变更清单

### 7.1 UI

将“代理池”改名为“Seed 出口池”，但保留迁移提示；不显示 secret。

- Seed 导入：seed 文本、provider label、协议、SID 风格、允许国家、默认国家、TTL、权重。
- 列表：ID、provider、国家集合、默认国家、状态、健康分、最近探针、冷却结束、成功/失败计数；不显示 account、endpoint、派生 URL、SID 或密码。
- 作业页：国家 select、target profile select、运行模式、总并发、每 seed 并发上限、探针阈值、是否为 local/sandbox。
- 预热按钮：只允许创建 `probe` job；显示通过 lease 数、国家匹配、IP stability、耗时、失败分类。
- 执行按钮：只有 healthy capacity ≥ planned seed shards 时可用；否则显示精确缺口。
- 停止：始终可见；取消 job 后不再创建新 SID/新探针/新请求。

### 7.2 API（设计）

```text
GET    /admin/api/proxy-seeds
POST   /admin/api/proxy-seeds/import
PATCH  /admin/api/proxy-seeds/{id}
DELETE /admin/api/proxy-seeds/{id}
POST   /admin/api/proxy-seeds/{id}/disable
POST   /admin/api/probe-jobs
GET    /admin/api/probe-jobs/{id}
GET    /admin/api/probe-jobs/{id}/results
POST   /admin/api/probe-jobs/{id}/cancel
POST   /admin/api/jobs/authorized-execution
POST   /admin/api/jobs/{id}/cancel
```

执行 endpoint 必须要求 `target_profile_id`。profile 必须由服务端配置，不接受前端任意 URL；每个 profile 记录授权编号、允许域名/路径、QPS、最大并发、环境类型（`local` / `sandbox` / `production-authorized`）。没有 profile 或超出授权值，一律 `403`。

---

## 8. 代码改造顺序

1. **数据层**：新增 `ProxySeed`、`ProxyLease`、状态/健康 DTO；写 Redis schema、TTL、AES-GCM、去重与删除迁移。旧 `proxy:*` 只读迁移，完成后删除完整 URL 持久化路径。
2. **纯函数**：seed parse、provider session renderer、ISO 国家验证、weighted allocation、错误分类；每个有 table-driven unit tests。
3. **探针执行器**：可注入 HTTP client 和 target profile；用 `httptest` 验证所有放行/拒绝路径；默认禁用公网 target。
4. **作业编排**：probe → warm → admission → bounded executor；取消、deadline、熔断、重新分片和 result sink。
5. **API/UI**：删掉 raw proxy 文本导入/显示；加入 seed、国家和 probe job 页面。
6. **迁移与删除**：现有 `proxy:*` 数据在备份后一次性迁到新 schema；核对后删除旧 Redis keys 和 `/admin/api/proxies` API，拒绝旧输入，不保留双路径。
7. **部署**：先 Team 服务器 local/sandbox 环境，使用独立 Redis prefix；通过全套测试与授权 smoke 后才考虑其他环境。

---

## 9. 验收矩阵

|场景|期望|
|---|---|
|导入 5 个合法 seed|只存 5 个加密 seed；列表不泄露 secret。|
|导入含 SID 的旧 URL|解析/剥离 SID，持久化为 base seed；不保存旧派生 SID。|
|国家 `US`，出口实际 `GB`|lease probe 失败，不能进入 warm/executor。|
|固定 SID 两次出口 IP 不同|`cooling`，不能被分配。|
|5 条等权、1000 local sandbox work items|allocation = 200 × 5；每个 shard 可观测。|
|一个 seed 在预热失败|在开火前重新分片；不足容量则 `paused_insufficient_capacity`。|
|执行中一条代理网络错误|仅该 shard 至多两次 fresh-SID failover；其余 shard 不取消。|
|权限/策略拒绝|分类为 target policy/auth；不换 SID、不无限 retry。|
|Stop|取消全部 in-flight context；不创建新 lease；作业终态为 cancelled。|
|1000 并发|只对 `httptest`/授权 sandbox 做压测；验证 p95 warm/fire skew、FD、内存、Redis sink 与 stop latency。|
|日志/API 导出|无 seed 密码、proxy URL、SID、token、出口明文 IP。|

---

## 10. 当前阻塞条件

在以下条件满足前，不实现或启用对外 1000 并发执行：

1. 对目标服务的书面授权、允许路径、最大并发/QPS、测试账号与停止联系人；
2. 代理供应商对 SID/国家模板、并发容量和探针 endpoint 的书面/控制台说明；
3. 专用 sandbox profile 或本地模拟服务；
4. 运营台强认证替代当前 `admin/admin`，并限制访问来源；
5. 不涉及 Sentinel/Turnstile/Cloudflare 规避的合规确认。

无上述前提时可完成的数据模型、UI、纯函数、`httptest` 和自有 health endpoint 工作；不能将其表述为真实上游已验证。
