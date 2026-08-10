# cpa-protocol 账号池自动化调研

> 状态：来源代码的离线静态调研记录；未引入、未执行来源项目的网络操作。
>
> 来源：`<reference-root>/cpa-protocol-source.zip`
>
> SHA-256：`de35be825f4a01772a3032088513784ab8a68fb78b5471da016b28e3c37816f9`
>
> 调研日期：2026-07-30
>
> 与本仓库实现的关系：本文是离线风险与模型调研。不得整包合并 cpa-protocol。自有库存履约见 `docs/customer-api-and-state-machine.md`；内部作业面见 `docs/admin-operations-api.md`；部署见 `docs/operations-deployment-boundaries.md`；adapter 目标见 `docs/supply-adapter-and-artifact-knowledge-base.md`；索引见 `docs/README.md`。


---

## 1. 结论

`cpa-protocol` 的自动化部分不是单纯的账号列表管理，而是一个持续维持 Team Workspace 普通成员数量的账号池控制器。

它维护三类实体：

```text
母号（Master）
  └─ 有目标 Workspace 管理权限；负责查成员、同意请求、移除成员、检测订阅和执行管理动作。

子号 / 养号（Farmed account）
  └─ 已加入 Workspace 的普通成员；其凭据可后续导出或上传。

Free 积压池（Free-local backlog）
  └─ 尚未推进到 Team 的个人 OpenAI/ChatGPT 账号；用于补充 Workspace 成员。
```

其中 Free 积压池的账号是 OpenAI/ChatGPT 身份，不是单独的邮箱凭据。邮箱的 Microsoft Graph / IMAP 凭据仅用于接收 OTP，从而完成登录或 OAuth。

```text
OpenAI Free 账号
  = ChatGPT/OpenAI access token、session token、refresh token 或可登录态

Microsoft Graph refresh token
  = 对账号绑定邮箱的读取权限；用于接收 OpenAI/Codex OTP
```

Graph 凭据本身不能作为 ChatGPT 身份加入 Team；完整推进一个账号需要两者配合，或需要其他可完成登录/收 OTP 的等价材料。

---

## 2. 自动检查（Auto Check）

自动检查是自动维护的输入层。它按配置的秒/分钟间隔查询下游账号状态和配额。

- 浅检查：读取账号状态。
- 深检查：逐账号测活；来源代码注释明确提示会消耗额度。
- 检查结果用于识别满额、无可用 token 或连续异常的普通成员。

相关配置：

```text
autoCheckEnabled
autoCheckIntervalMinutes / autoCheckIntervalSeconds
autoCheckDeep
```

来源位置：`src/config.ts`、`src/server.ts` 的 `runAutoCheck` / `startAutoCheckScheduler`。

---

## 3. 自动踢号 / 回收（Auto Maintain / Recycle）

自动踢号的含义是把不适合继续留在 Team Workspace 的普通成员移出空间，以腾出席位或清除异常成员。

判定信号包括：

```text
- 5 小时或 7 天额度达到阈值
- 无可匹配的 token/凭据
- 连续检查异常
- Workspace 停用、欠费等健康异常
```

逻辑会排除 `owner` 和 `admin`，只处理普通成员：

```text
查询 Workspace 成员
  → 查询成员额度/状态
  → 找出应回收的普通成员
  → 调用成员删除接口
```

重要实现事实：配置注释提到“移出空间 + 删号”，但实际函数 `recycleFullQuotaWorkspaceMembers()` 的日志和行为是“仅移出母号空间（不删 sub2api）”。也就是说，移出 Team 不等于清理下游的 Sub2API/CPA 凭据，需要独立的失效和删除策略。

来源位置：`src/server.ts` 的 `recycleFullQuotaWorkspaceMembers`。

---

## 4. 自动补号（Auto Replenish）

自动补号的目标是使 Workspace 中的普通成员数达到设定数量。

默认目标公式：

```text
目标子号数 = Team 席位数 × farmedSeatsMultiplier + farmedSeatsExtra
默认：席位 × 2 + 5
```

例如订阅为 25 席时，默认目标为 55 个普通成员。若订阅席位不可读取，也可回退到手工设置的 `autoReplenishTarget`。

补号流程：

```text
当前普通成员数 < 目标
  → 优先领取 Free 积压池中的可用账号
  → join Workspace
  → 母号同意加入
  → 登录 / OAuth 并选中目标 Team Workspace
  → 导出或上传凭据
  → 成为新的 Team 子号
```

实现采用流式 worker：每个 worker 完成一个账号的完整“加入 → 同意 → 登录上传”链路后，立即继续领取下一个账号，直到达标、超时、失败过多或被手动暂停。

### Free 积压不足时

来源项目不仅会消耗已有 Free 积压池，还会在库存不足时启动其内部注册引擎：

```text
Free 积压不足
  → registerOnly 注册新的账号
  → 新账号写入 Free-local backlog
  → worker 继续领取并推进到 Team
```

因此，自动补号在该项目中可能包含“自动注册”的后备路径，而非仅处理外部导入的账号。

### 和自动踢号的配合

日常维护时，项目可并行：

```text
自动回收满额/异常成员  ∥  推进 Free 账号加入
```

补号过程中若遇到席位已满，它会尝试回收可踢成员、腾出席位后继续推进；踢人与补号完成后还会再次检查人数，仍不足时再补一轮。

来源位置：`src/server.ts` 的 `replenishPool`、`runAutoMaintainInner`、`computeFarmedTarget`。

---

## 5. 母号池与母号轮换（Mother Pool / Switch）

母号记录保存有：

```text
- Workspace 管理 token
- Workspace IDs
- 健康状态
- 优先级
- 是否处于活跃池
- 活跃起始时间和切换历史
```

母号轮换是把负责维护的管理身份从一个母号切换到另一个母号。主要触发条件：

```text
- 当前母号的所有目标 Workspace 停用或欠费
- 到达计划切换间隔
- 当前母号健康探测失败
```

典型路径：

```text
母号 A 的目标空间不可用
  → 标记 A 为 deactivated
  → 选择下一个健康母号 B
  → 后续同意、移除、补号都在 B 对应的空间执行
```

支持两种运行模型：

| 模型 | 行为 |
|---|---|
| 独占切换 | A 下线后 B 接管；通常只有一个活跃母号。 |
| 双母号并行 | 新母号 B 作为前台开始维护；旧母号 A 作为后台继续维护自己的空间；最多保留两个活跃母号。 |

这更接近多个独立 Team Workspace 的池化切换，并不是同一个 Workspace 中两个 owner 单纯轮流操作。

来源位置：`src/server.ts` 的 `rotateToNextMother`、`startMotherSwitchScheduler`、母号健康探测函数。

---

## 6. 分钟轮换 / 踢一补一（Minute Churn）

分钟轮换是最激进的策略，不以额度或成员缺口为条件：

```text
每 N 秒：
  1. 找出当前 Workspace 最早加入的普通成员
  2. 移除该成员
  3. 从 Free 积压池领取一个账号
  4. 执行加入 → 同意 → 登录上传
```

它和自动踢号的区别：

| 策略 | 触发条件 | 处理对象 |
|---|---|---|
| 自动踢号 | 满额、失效、无 token、异常 | 被判定为不合格的普通成员 |
| 自动补号 | 当前数量低于目标 | 不移除成员，只补缺口 |
| 分钟轮换 | 固定时间间隔 | 最早加入的普通成员，即使仍正常 |

实现先踢再补。因此，如果新账号推进失败，Workspace 会暂时少一个成员；这不是“先补成功再删除旧成员”的无损切换。

来源位置：`src/server.ts` 的 `churnOneOutOneInForMaster`、`runPoolMinuteChurnTick`。

---

## 7. 来源项目的配置语义

| 配置 | 含义 |
|---|---|
| `autoCheckEnabled` | 是否定时检查账号状态。 |
| `autoCheckDeep` | 是否逐账号深度测活；可能消耗额度。 |
| `autoMaintainEnabled` | 是否自动回收满额/异常普通成员。 |
| `autoMaintainQuotaThreshold` | 额度达到此百分比即视为需回收。 |
| `autoReplenishEnabled` | 是否自动补足 Team 子号。 |
| `autoReplenishTarget` | 无法读取订阅席位时的手工目标。 |
| `autoReplenishBatch` | 单轮补号/流水线并发相关上限。 |
| `farmedSeatsMultiplier` | 目标公式的席位倍数。 |
| `farmedSeatsExtra` | 目标公式的固定加数。 |
| `motherPoolSwitchIntervalMinutes` | 母号计划上新/切换间隔。 |
| `motherPoolWorkDurationMinutes` | 大于 0 时启用双母号并行语义。 |
| `poolMinuteChurnEnabled` | 是否启用固定间隔踢一补一。 |
| `poolMinuteChurnIntervalSeconds` | 踢一补一间隔。 |

---

## 8. 与 Codex Flow 的关系

现有 Codex Flow 已具备：

```text
- 加密 Redis 存储
- 代理池
- Workspace join（batch / barrier）
- 母号同意请求、席位操作
- Microsoft Graph 邮箱凭据导入
- Python Team OAuth worker
- team-sub2.json 导出与加密回收
```

来源项目增加的是“持续维护池”能力：自动检查、回收、补号、母号切换、踢一补一。它的后备补料逻辑还包含自动注册和接码，不应与“外部人工提供已验证 Free 账号 + Graph 收码凭据”的模式混为一谈。

若未来讨论此类能力，应拆分为独立、可审计的策略：

```text
库存统计 / 告警
回收判定
外部账号人工导入
授权与导出
```

不要默认引入来源项目的自动注册、短信接码、指纹模拟、域名池、DNS 操作或未认证 Node 管理面。
