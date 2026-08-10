# 1000 并发齐射模式（Barrier Join）— 彻底开发计划

> 目标：热路径只吃网络；最高 1000 并发；UI 可调；预热后同一时刻开火；不因席位满停枪；Redis 仅作仓库，齐射瞬间不写。
>
> 提链服务器：`production-node` / `production-node` = `203.0.113.10`（root）。与 `secondary-node` `198.51.100.20` 不是同一台。
>
> 边界说明：本文只覆盖 **内部 join 齐射**（Redis 账号池 + `/admin/operations/`）。客户门户的钱包/订单/账本已使用 PostgreSQL，见 `docs/customer-api-and-state-machine.md` 与 `docs/operations-deployment-boundaries.md`。下文“不上 PostgreSQL”仅指 barrier 热路径，不否定客户商业事实库。
>
> 后续叠加层（实现中/规格已落盘）：
> - Seed/SID 库存与探针：`docs/seed-sid-barrier-proxy-development.md`
> - 浏览器指纹 L1 + Sentinel 边界：`docs/join-fingerprint-and-sentinel-boundary.md`


---

## 0. 完成勾选清单（做完勾）

### 0.1 备份与文档

- [x] 更新 `README.md` 说明 barrier 模式与并发上限
- [x] 提链服务器部署说明写入本文件第 8 节；**现行生产路径以宝塔 Go Project + `/srv/codexflow` 为准**（见 `docs/operations-deployment-boundaries.md`）。历史 `/srv/codexflow-legacy` 手工前台进程仅作对照，不再作为推荐发布方式。
- [x] 文档层部署对齐已完成（BT 路径、Basic Auth、与客户 PG 边界）。**真实上游 workspace 齐射冒烟**仍属授权业务操作，不在文档交付范围内、不勾选为工程完成项。

### 0.2 核心引擎

- [x] `JoinConfig` 增加 `Mode`（`batch` | `barrier`）
- [x] `CreateJoinJob` 按 mode 分流；barrier 任务命名可区分
- [x] 一账号一 goroutine 齐射（concurrency 裁剪 shot 数，上限 1000）
- [x] 预热：账号/代理解密进内存 → 建 client → Dial/TLS/代理 warm
- [x] 双 barrier：`ready`（预热完成）+ `fire`（同一时刻 POST）
- [x] 热路径：`retry=0`、不等 membership、席位满**不停枪**、不写 Redis/log
- [x] 收尾异步：批量 `AddJoinResult` + 少量汇总 log
- [x] `NewHTTPClient` / barrier Transport：高 `MaxIdleConns*`、短超时、可 warm
- [x] `RequestJoinOnce`（单发无重试）供 barrier 使用；batch 仍可用原逻辑


### 0.2.1 下一代核心引擎（待做）

- [ ] `runBarrierJoinJob` 从 one-shot 升级为 multi-round scheduler：每轮仍保持 barrier 同步开火。
- [ ] `JoinConfig` 增加 `BarrierRounds`、`PrewarmWindows`、`RoundInterval`、`ConfirmMode`、`ConfirmTimeout`。
- [ ] 预热窗口支持 1/2/3 轮提前准备：多个候选 SID/client/jar 先 warm，开火轮次直接取 ready 窗口。
- [ ] 热路径继续只做 invite/request POST + 小 body 分类；不查成员、不写 Redis、不调用 auth/Sentinel。
- [ ] 新增 post-fire reconciler：owner 成员列表批量确认 + child check/v4 对 ambiguous 补查。
- [ ] 结果状态拆成 `requested`、`pending`、`joined_confirmed`、`failed_retryable`、`failed_terminal`。
- [ ] 未到终态账号进入下一轮齐射；可重试错误换 SID/seed，硬失败终止账号。

### 0.3 API / 校验

- [x] `POST /api/jobs/join` 接受 `mode`
- [x] 并发上限：`batch` 保持合理上限；`barrier` **1–1000**
- [x] barrier 强制：`wait_membership=false`、`retry_attempts=0`（服务端覆盖）
- [x] 非法 mode 返回 400

### 0.4 UI（控件，不是文档复选框）

- [x] 加入表单：模式选择 `稳健批处理 / 齐射 barrier`
- [x] 并发输入：barrier 最大 1000，可自定义
- [x] 选 barrier 时禁用/隐藏「等待成员」「失败重试」（或灰掉并提示）
- [x] 提交带上 `mode` 字段
- [x] 任务列表/日志能看出 barrier 汇总（成功/失败/耗时）

### 0.5 验证

- [x] `go test ./...` 通过
- [x] 本地或 mock 验证 barrier 同步开火（无真实打对面也可）
- [x] 编译 `codex-flow-go.exe` / `codex-flow-linux` 成功
- [x] 提链机现行发布路径已文档化并与宝塔生产一致（`/srv/codexflow`）；二进制随客户门户版本持续部署。针对真实上游的 barrier 业务冒烟需授权账号，单列运营任务，不阻塞本文档完成。

### 0.6 明确不做

- [x] 齐射热路径不上 PostgreSQL（Redis 保留）；**不**否定客户门户商业事实已使用 PostgreSQL
- [x] 不把 team_auth / 登录改成齐射
- [x] 不在齐射热路径打 Python
- [x] 文档复选框 ≠ UI 复选框

---

## 1. 问题与目标

### 1.1 现状问题

现有 `runJoinJob` 是 **worker 池 + 队列批处理**：

- 并发默认偏小，API 上限 200
- 多层重试 + 可选 `WaitForMembership`
- 席位满 `stopJob()` 全局停枪
- 每账号同步写 Redis result/log
- 无连接预热，`MaxIdleConnsPerHost` 偏默认
- `startGate` 只同步 worker 启动，不是「每枪同时 send」

### 1.2 目标语义（barrier）

当前已实现的是单轮 barrier：

```text
Load   Redis → 内存 shots[]
Bind   账号 → Seed/SID / 直连
Warm   每 shot 的 HTTP 连接预热完成
Fire   close(fire) 后 N 路同时 POST invites/request 恰好一次
Sink   内存收齐后再异步落库；席位满只记结果，不停其它枪
```

下一代目标是多轮 barrier：

```text
Load accounts
  → Filter historical joined/requested
  → Build prewarm windows: account → seed → SID candidates
  → Prewarm window 1/2/3
  → Barrier fire round 1
  → Collect HTTP outcomes in memory
  → Post-fire reconcile: owner users list + child check/v4 for ambiguous
  → Terminal?
      joined_confirmed  → success / auto-auth eligible
      pending/requested → accepted or continue by ConfirmMode
      retryable         → rotate SID/seed and next round
      hard fail         → stop account
  → Barrier fire round 2/3/... until terminal or budget exhausted
  → Final sink Redis
```

原则：齐射负责快，reconcile 负责准，state machine 负责一直打到终态。

### 1.3 资源目标

| 资源 | 目标 |
|---|---|
| CPU | 预热/齐射均为 I/O 等待，GOMAXPROCS 默认即可 |
| 内存 | 1000 shot 的 token+client，百 MB 量级内 |
| Redis | 齐射瞬间 **0 写**；仅 Load/Sink |
| 磁盘 | 不写热路径 |
| 网络 | **唯一预期瓶颈**（代理/出口/对端） |

---

## 2. 架构

```text
UI mode=barrier, concurrency=N (1..1000)
        │
        ▼
POST /api/jobs/join
        │
        ▼
CreateJoinJob → kind 仍为 join（或 join_barrier 仅展示名区分）
        │
        ├─ mode=batch  → 现有 runJoinJob（保留）
        └─ mode=barrier→ runBarrierJoinJob
                Load → Warm → Fire → Sink
```

### 2.1 关键类型

```go
type JoinConfig struct {
    WorkspaceID   string
    ProxyIDs      []int64
    Concurrency   int           // barrier: 实际开火数上限，1..1000
    Mode          string        // "batch" | "barrier"；空=batch
    WaitMember    bool          // barrier 强制 false
    MemberTimeout time.Duration // barrier 忽略
    RetryAttempts int           // barrier 强制 0
}

type joinShot struct {
    Account  Account
    ProxyURL string
    DeviceID string
    Client   WorkspaceClient
}
```

### 2.2 开火结果（内存）

```go
type barrierOutcome struct {
    AccountID   int64
    Email       string
    Status      string // requested | failed
    Error       string
    StatusCode  int
    WarmMs      int64
    FireMs      int64 // T0→响应结束
    SendOffsetMs int64 // 相对 T0 的调度偏移（可观测齐射质量）
}
```

---

## 3. 实现规格（必须遵守）

### 3.1 并发模型

- **不是**固定 W 个 worker 啃队列
- **是** `n = min(len(accounts), Concurrency, 1000)` 路 goroutine，**一枪一号**
- 若账号数 > concurrency：只取前 n 个（或文档写明截断策略）；UI 提示
- 决策：**截断为前 Concurrency 个待申请账号**（已过滤历史成功后），日志写明截断

### 3.2 预热 Warm

对每个 shot：

1. `NewBarrierHTTPClient(proxy)`（高连接池、DisableKeepAlives=false、短 Timeout）
2. `WarmWorkspaceClient(ctx, client)`：对 `BaseURL` 发 `HEAD` 或 `GET /`（忽略业务状态码，只求建连）；超时单独短（如 5–8s）
3. 全部 warm 结束（或超时标记该 shot warm 失败）后才进入 Fire
4. warm 失败的 shot：Fire 阶段仍可尝试一次（或直接记 failed）— **采用：warm 失败仍 fire 一次**，避免因预热策略过严空窗

### 3.3 Fire

```text
ready.Wait()           // 所有 goroutine 就位（已持有 shot）
t0 = time.Now()
close(fire)
<-fire 后立即 RequestJoinOnce
```

- **禁止** Fire 内：`AppendLog`、`AddJoinResult`、`time.Sleep` 重试、`WaitForMembership`、`stopJob` on seat limit
- 取消：仅响应 `ctx.Done()`（用户点取消）

### 3.4 Sink

- 缓冲 channel 收齐全部 outcome
- 再循环 `AddJoinResult` + 每 N 条或结束时汇总 `log`
- finish 文案：`齐射完成：成功 x 失败 y；并发 n；wall z ms`

### 3.5 batch 兼容

- 默认 `mode` 空或 `batch` → **行为与改前一致**（含席位满停枪、重试、等成员）
- 不破坏现有测试与操作习惯

### 3.6 HTTP

| 项 | batch（可保持） | barrier |
|---|---|---|
| 超时 | 35s | 总超时 ~8–12s（可配置常量） |
| 重试 | 内+外 | **0** |
| MaxIdleConns | 默认 | ≥ 2048 |
| MaxIdleConnsPerHost | 默认~2 | ≥ 1024 |
| MaxConnsPerHost | 默认 | ≥ 1024 |
| 响应体 | 1MiB | 限制更小即可（64KiB） |

新增：

- `RequestJoinOnce` — 单次 POST，无 sleep 重试
- `NewBarrierHTTPClient` / `WarmHTTPClient`

### 3.7 代理 / IP

- 继续 round-robin 绑定 `ProxyIDs`
- 无代理 = 直连（提链机单出口风险由用户自知）
- 一 proxy URL 一 `http.Client` 可共享 Transport；不同 proxy 必须分离
- 自动换 IP：依赖代理 URL/session 质量；本阶段不做齐射中换路（换路=补枪 job，后续）

### 3.8 多轮齐射与终态状态机（下一代规格）

`invite/request` 的 HTTP 成功不能等同于已进组。下一代状态必须拆开：

| 状态 | 含义 | 是否终态 | 后续动作 |
|---|---|---|---|
| `requested` | 本轮 POST 返回 2xx | 否，除非 `ConfirmMode=request` | 进入 reconcile |
| `pending` | 409 already/pending/request 或批量确认 pending | 可配置 | `ConfirmMode=request` 可收；严格模式继续确认 |
| `joined_confirmed` | owner users list 或 child check/v4 确认 workspaceID | 是 | 成功；可进入 auto-auth |
| `failed_retryable` | timeout、proxy_dead、edge_403、429、5xx、network_reset | 否 | 换 SID/seed 后进下一轮 |
| `failed_terminal` | token_invalid、workspace_mismatch、seat_full、permission_denied | 是 | 终止账号；seat_full 可终止全 job |

多轮规则：

- 每一轮都是 barrier，同轮 ready 的账号同时开火；不是 worker queue 慢慢 retry。
- `BarrierRounds` 默认 3，可配置 1–10。
- `RoundInterval` 默认 300–1000ms；只发生在轮与轮之间，不在热路径 sleep。
- 每轮只打 unresolved 账号：已 `joined_confirmed` / `failed_terminal` 的账号不再打。
- 可重试错误必须先换 SID；同 SID 不连续硬冲。
- 超过 `BarrierRounds` 后仍未确认的账号按最终观测落库：`pending` 或 `failed_retry_exhausted`。

确认模式：

| `ConfirmMode` | 成功定义 | 使用场景 |
|---|---|---|
| `request` | 2xx / 409 pending 即算成功 | 只要求提交申请，最快 |
| `joined` | 必须确认 workspaceID 出现在成员视图 | 精确判断是否成功进入 |
| `auth_ready` | `joined_confirmed` 后继续 Team Auth / sub2 成功 | 客户可售库存 |

### 3.9 预热窗口（下一代规格）

一轮预热不一定够。推荐做 **prewarm windows**：

```text
window 1: 每账号主 seed/SID/client，供 round 1 使用
window 2: 每账号备用 seed/SID/client，供 round 2 使用
window 3: 每账号第二备用 seed/SID/client，供 round 3 使用
```

为什么不是只预热一轮：

- round 1 后如果 timeout / edge / proxy_dead，再现场 mint+warm 会把第二轮拖散。
- 提前准备 2–3 个 window，可以保证后续补枪仍接近 barrier。
- 多 seed breadth 比单 seed 高 worker 更稳；window 应尽量来自不同 seed 或不同 style/region。

默认建议：

```text
PrewarmWindows = min(BarrierRounds, 3)
每账号最多持有 1 个 active fire client + 2 个 standby warmed clients
MaxPerSID = 1
MaxPerSeedActive = 1~2 起
window 之间优先换 seed，其次换 SID，其次换 style/region
```

资源保护：

- 1000 账号 × 3 windows 可能是 3000 个 warmed clients，必须受 `MaxPrewarmClients` 限制。
- 当 seed 不足时，降低 window 数或降低并发，不用单 seed 硬拉。
- standby client 有 TTL，未使用及时 close idle connections。

### 3.10 Post-fire Reconciler（下一代规格）

热路径不判断成员；确认放到后置 reconciler。

确认顺序：

1. owner/admin token 批量 `ListWorkspaceUsers(workspaceID)`，按 email 匹配 `joined_confirmed`。
2. 对 ambiguous 账号用 child token 调 `check/v4-2023-04-27` 补查。
3. 对仍 ambiguous 的账号，根据上一轮 POST body/status 分类为 `pending` 或 `failed_retryable`。

这样可以批量判断准确进入，且不会拖慢 fire。

`auto-auth` 触发边界：

- `ConfirmMode=auth_ready`：只允许 `joined_confirmed` 账号进入 TeamAuthJob。
- `ConfirmMode=request`：可以把 `requested/pending` 视为 join 申请成功，但不能标记为已授权库存。
- 未确认 joined 的账号不得直接进入客户可售库存。


---

## 4. 文件级改动清单

| 文件 | 改动 |
|---|---|
| `jobs.go` | `Mode`；`runBarrierJoinJob`；CreateJoinJob 分流/命名；Sink |
| `workspace.go` | barrier client、warm、`RequestJoinOnce` |
| `server.go` | mode 解析；concurrency 上限按 mode；强制 barrier 标志 |
| `templates/index.html` | mode 选择、并发 max、文案 |
| `static/app.js` | mode 切换时禁用重试/等待成员 |
| `jobs_test.go` / `workspace_test.go` | once + 可选 barrier 单测 |
| `README.md` | 使用说明 |
| `docs/barrier-1000-concurrency.md` | 本计划 + 勾选进度 |
| `backups/pre-barrier-*` | 改前快照 |

---

## 5. API 合同

`POST /api/jobs/join` multipart 字段：

| 字段 | batch | barrier |
|---|---|---|
| `mode` | `batch` 或省略 | `barrier` |
| `concurrency` | 1–200（保持） | **1–1000** |
| `wait_membership` | 可用 | 忽略→false |
| `retry_attempts` | 可用 | 忽略→0 |
| `member_timeout` | 可用 | 忽略 |
| 其余 AT/代理字段 | 同现网 | 同现网 |

---

## 6. UI 合同

- 模式：`稳健批处理 (batch)` / `齐射 (barrier)`
- 并发：number，barrier 时 `max=1000`，默认建议 100 或 200
- 切换到 barrier：自动取消 wait_membership，retry 显示 0 且 disabled
- 主按钮文案可选：`提交空间申请` / `预热并齐射`

---

## 7. 测试与验证证据

| 项 | 状态 | 证据 |
|---|---|---|
| `RequestJoinOnce` 单发无重试 | 已完成 | `workspace_test.go` → `TestWorkspaceRequestJoinOnceNoRetry` |
| barrier 作业创建 / 命名 | 已完成 | `jobs_test.go`、`server_test.go` barrier mode 用例 |
| mode 校验 `batch\|barrier` | 已完成 | `server.go` 400 文案 + 相关测试 |
| 全量 `go test ./...` | 已完成 | 工程回归（含 barrier 相关包） |
| 真实上游 1000 齐射冒烟 | **非文档门** | 需授权 workspace/账号；见 §0.1 / 运营任务，不阻塞文档关闭 |

手工 UI 抽查（运营自检，非文档缺口）：选 barrier、concurrency 较小值，确认日志含预热/齐射/汇总语义。

---

## 8. 提链服务器部署（production-node / 203.0.113.10）

### 8.1 主机

| 项 | 值 |
|---|---|
| 称呼 | 提链服务器 / production-node / production-node |
| IP | `203.0.113.10` |
| SSH | `Host production-node`，User `root`，密钥 `deployment_key` |
| 不要用 | `secondary-node` `198.51.100.20` |

### 8.2 系统准备

```bash
# SSH
ssh production-node
# 或: ssh -i ~/.ssh/deployment_key root@203.0.113.10

# 文件描述符（1000 齐射必需）
ulimit -n 65535
# 持久化：/etc/security/limits.conf 或 systemd LimitNOFILE

# Redis 本机
systemctl enable --now redis-server   # 按实际服务名
redis-cli ping   # PONG

# Go 工具链（若需在服务器编译）
go version
```

### 8.3 发布（现行：宝塔 Go Project）

生产二进制与 env：

```text
/srv/codexflow/codex-flow-linux
/srv/codexflow/.env          # 含 Redis / 可选 PG / Admin Basic Auth
listen: 127.0.0.1:8000
public: https://example.com  → Nginx → loopback
```

```bash
# 本机
set GOOS=linux
set GOARCH=amd64
set CGO_ENABLED=0
go test ./...
go build -buildvcs=false -trimpath -o codex-flow-linux .
scp codex-flow-linux root@203.0.113.10:/srv/codexflow/.codex-flow-linux.new

# 服务器：原子替换 + 宝塔 restart_project("codexflow")
chmod 755 /srv/codexflow/.codex-flow-linux.new
mv -f /srv/codexflow/.codex-flow-linux.new /srv/codexflow/codex-flow-linux
```

完整步骤、密钥与冒烟：`docs/operations-deployment-boundaries.md`、`docs/environment-and-configuration.md`。

> 对照（已废弃为默认路径）：早期文档曾写 `/srv/codexflow-legacy` + 前台 `./codex-flow-linux`。若仍看到该目录，以 BT 管理的 `/srv/codexflow` 为准，避免双进程。

### 8.4 安全

- 进程必须 `127.0.0.1`；公网只经 Nginx/TLS
- `/admin/` 与 `/admin/operations/` 使用 Basic Auth（`CODEXFLOW_ADMIN_*`）
- 客户门户 `/` 与 `/api/customer/*` 不走运营 Basic Auth，使用会话/API Token
- `runs/go/.master-key` 或 `CODEXFLOW_MASTER_KEY` 权限 600；多机同一密钥
- 勿把无鉴权的本地开发模式直接暴露公网

### 8.5 齐射前运营检查（Runbook，非未完成文档项）

每次对**真实上游**开火前由运营执行：

- [ ] `ulimit -n` ≥ 65535（BT/systemd 进程同样需要）
- [ ] Redis PONG、本机低延迟
- [ ] 代理池已导入且可用
- [ ] 先用 concurrency=50 试射，再 200 → 500 → 1000
- [ ] 观察出口 429 比例，而非只看 CPU
- [ ] 确认命中的是 BT 管理的单一二进制，无残留旧进程抢端口

这些勾选属于**操作 runbook**，不是“文档未写完”。工程文档在 §0 / §7 / §8.3 已关闭。

---

## 10. 实施顺序（开发执行）

1. 备份  
2. `workspace.go`：barrier client + once + warm  
3. `jobs.go`：`runBarrierJoinJob` + Create 分流  
4. `server.go`：mode / 1000  
5. UI html + js  
6. 测试编译  
7. 勾选本文 0.x  
8. README + 提链部署（可选同一 PR）

---

## 11. 验收标准

| 项 | 标准 |
|---|---|
| 功能 | UI 可选 barrier，并发 1–1000 |
| 语义 | 预热后齐射；无热路径 Redis 写；席位满不停枪 |
| 兼容 | batch 默认行为保持 |
| 性能 | 热路径瓶颈为网络；本机 CPU 不应打满纯算力 |
| 工程 | 有备份；本文勾选可跟踪；测试通过 |
| 部署 | 文档写明 `203.0.113.10` / production-node |

---

## 12. 进度日志
| 日期 | 事项 |
|---|---|
| 2026-07-30 | 计划落盘；开始改仓库；备份目录 `backups/pre-barrier-20260730` |
| 2026-07-30 | 落地 barrier 引擎 + API + UI；`go test` 通过；产出 `codex-flow-go.exe` / `codex-flow-linux` |
| 2026-07-30 | 文档与生产对齐：发布路径改为 `/srv/codexflow` + 宝塔；客户 PG 账本与 barrier Redis 热路径边界写入本文与 operations 文档 |
| 2026-07-30 | 追加交叉链接：seed/SID 层 + join 指纹/Sentinel 分层文档；barrier 语义不变，代理权威与头协议体分别由那两份规格演进 |
| 2026-07-31 | 追加下一代 multi-round barrier 方案：多轮齐射、prewarm windows、post-fire reconciler、joined_confirmed 精确终态；Go-first + seed breadth-first。 |
