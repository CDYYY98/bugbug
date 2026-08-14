# 2026-08-14：PR #51 / #53 综合更新与交接

> 适用版本：合并 PR #51 与 PR #53 后的 `main`。<br>
> 目标：记录 CPA workspace 下线持久化、自动补池恢复与并发防护，方便后续开发、测试和生产发布。<br>
> 安全说明：本文不包含数据库口令、Hub API Key、客户账号 JSON 或服务器私钥。

## 1. 更新摘要

本次综合改动处理了两条互相关联的链路：

1. PR #51：在既有通用/Sub2 workspace kill 机制上，安全接入 CPA workspace 下线持久化与推送阻断。
2. PR #53：自动补池在余额不足、库存不足、配置变化、Hub 推送不确定、mixed order 和 schedule 跨周期场景下的恢复。

核心原则是：客户钱包和订单不能重复创建，失效账号不能继续推送，不确定的远端结果不能盲目重放，旧任务也不能覆盖客户刚保存的新设置。

## 2. PR #51：CPA workspace 下线修复

### 2.1 短 ID 与完整 ID 的边界

- CPA 文件名可能只暴露 workspace 的短 ID。短 ID 仅保存在当前 CPA adapter 的内存视图中，用于匹配当前 Hub 的文件名。
- PostgreSQL 和全局 workspace kill 缓存只持久化、匹配完整 workspace UUID。
- 禁止把 CPA 文件名中的短 ID 写入全局黑名单，否则不同 workspace 可能因短前缀相同而被误杀。
- Hub 类型以数据库中的 `customer_hub_connections.hub_type` 为准，不信任调用方传入的类型。
- workspace kill 的 PostgreSQL advisory lock key 必须使用 Hub UUID 查询出的数据库权威 `public_id`，不能使用调用方传入的 `HubPublicID`。事务内还会 `FOR UPDATE` 复核该 identity；若锁等待期间发生漂移，则在写入 kill 记录前 fail closed。
- workspace advisory lock 会覆盖 push 的 prepare、远端 POST 和本地 operation finalize，kill 不能在远端副作用与本地落账之间插入。为避免慢 Hub 请求长期占用两条数据库连接，order advisory lock 只覆盖 prepare/claim；有 workspace 的正常 push 在网络阶段只保留一条 workspace-lock 连接。
- CPA 402 在 push 已持有同一个 workspace lock 时允许按精确 lock name 安全重入 kill 持久化；不同 workspace 仍必须按全局排序重新取锁，不能借重入绕过锁序。

### 2.2 stale pushing fencing

- 自动补池 `pushing` worker 使用 `run_version` 作为 fencing token。
- healer 或 workspace kill 重新唤醒任务时会递增 `run_version`。
- 老 worker 即使稍后返回，也无法更新新一代任务状态，避免重复推送和旧结果覆盖。

## 3. PR #53：自动补池恢复与一致性

### 3.1 下单事务保护

自动补池创建订单时，在同一 PostgreSQL 事务中锁定 run 和当前 settings，并重新检查：

- run 仍为当前 `run_version` 且处于 `ordering`；
- 尚未绑定 pickup order；
- settings 仍启用，`execution_mode=live`；
- settings `version` 仍等于 run 保存的 generation；
- Product、Hub、auto push 配置未漂移；
- Hub 仍允许 live push；
- 当前 SKU 价格与代理 rate 重新计算后的总价不超过 run 与当前 settings 两者中更小的预算。

幂等查询必须先于配置检查。如果订单已经提交、但 run 尚未绑定，重复请求会返回原订单，以便 worker 完成 attach；不能把已经锁款的订单遗留成孤儿。

配置发生变化时，只把未开始采购的旧 run 标记为 `cancelled`，不再更新 `customer_auto_replenish_settings`。这样客户刚保存的 `disabled`、新 Hub 或新 Product 不会被旧 worker 覆盖成 `blocked_inventory`。

settings 的 `version` 同时承担配置 generation。policy claim 提交后，后续 evaluator 使用递增后的 generation；run 创建时保存该 generation。采购阶段每次推进 settings 内部状态时，都在同一事务中把新 `settings.version` 同步回 `run.settings_version`。采购已完成后的 detached push 只有在 generation、Product、Hub、auto push、预算、live gate 与订单归属仍全部匹配时才写 settings，并同步 run generation；CAS miss 只更新历史 run。run insert 前、余额 guard 返回后以及 blocked-balance 恢复下单前均有确定性竞态测试，验证客户在事务分界点保存新配置时，旧 evaluator/run 只能退出，不能创建旧订单、wallet hold 或覆盖新 settings。

### 3.2 余额与库存阻塞恢复

- `blocked_balance`、`blocked_inventory` 是可继续认领的结构化状态，不再依赖中文错误文本匹配。
- 下列入账路径会立即唤醒本组织未建单的 `blocked_balance` run：
  - 管理员加款；
  - 财务审批通过；
  - 上级代理给下级加款；
  - CDK 兑换；
  - 撤销代理 CDK 批次产生的退款。
- 阻塞 run 的“立即可重试时间”使用 PostgreSQL `clock_timestamp()`，表示执行 UPDATE 当下的数据库墙钟时间，避免应用服务器时间漂移；这与 3.10 中同一 SQL 内需要稳定锚点的 cooldown 计算用途不同。
- 钱包入账事务先提交，再以独立的 best-effort UPDATE 唤醒 run；这样不会形成“自动下单先锁 run、充值先锁 wallet”的反向锁序死锁。
- 恢复时复用原 run 和原幂等键，不创建第二个采购任务。

### 3.3 预算漂移释放采购槽

run 建立后若 SKU 价格或代理 rate 上涨，事务 guard 会拒绝超出预算的下单。此时旧 run 同时写入 `completed_at` 与 `procurement_completed_at`，释放一组织一个活动采购任务的唯一槽；settings 只有仍匹配该 run 的 Product、Hub、live 与 auto push 配置时才更新为 `blocked_budget`，不会覆盖客户刚保存的新配置。

### 3.4 uncertain 对账规则

`supply_adapter_operations.state='uncertain'` 表示远端请求结果未知，不能直接再次 POST：

- claim 阶段跳过 uncertain；
- CPA 通过一次 auth-file name set 快照核对；
- Sub2API 通过 `email + workspace_id` 精确匹配账号；
- 只有远端明确不存在时，才把 operation 转成 `retryable`；
- 查询失败、响应歧义或无法证明不存在时继续保持 uncertain。
- 历史上没有配置 digest 的 legacy operation 也按 fail closed 处理：所有非终态先转为 `uncertain`；只有当前 Hub verifier 明确确认目标不存在，才用 CAS 写入当前 digest 并恢复重试；目标已存在则直接标记 `succeeded`。

这条规则用于防止网络超时后远端实际已成功、系统却再次导入同一账号。

### 3.5 Hub operation 并发认领与配置代际

- 多个推送 worker 同时处理同一个 delivery item 时，先用 `INSERT ... ON CONFLICT DO NOTHING` 建立 operation，再通过 `SELECT ... FOR UPDATE` 串行认领同一行。不能依赖唯一键冲突直接决定执行者，否则高并发下会出现事务等待和错误重试。
- operation 记录保存 Hub BaseURL/API Key 等请求配置的 digest。发现当前配置与 operation digest 不一致时立即转为 `uncertain`，默认禁止向新地址重放，并保留旧 digest 作为审计证据。
- 对新配置目标完成 provider-specific 查询后，只有能够明确证明账号不存在，才允许用 CAS 条件把 digest 换成新代并转为 `retryable`；新目标已经存在则直接标记 `succeeded`。
- `succeeded` 和 `cancelled` operation 不会因 Hub 配置换代重新执行。查询失败、歧义或旧记录已被其他 worker 改动时继续 fail closed。
- legacy operation 不会被视作“兼容任意新配置”。它必须先完成当前目标对账，不能因为旧记录缺少 BaseURL/API Key digest 就直接向新 Hub 重放。
- 已完成采购的 detached push 在 retry、blocked 或 succeeded 写回时同样使用完整 generation/config CAS；客户禁用或换 Product/Hub/预算后，旧推送结果只保留在历史 run，不污染当前策略状态。
- policy 状态写回对 Hub live 开关使用三态 CAS：正常评估要求观测值为 `true`，明确发现 Hub 关闭时要求为 `false`，global/policy gate 与 Hub 开关无关时不强制该布尔值；三种路径仍绑定 settings generation、Hub identity、Product、auto push 和预算。这样 Hub 关闭可以正确显示 `blocked_hub`，并发重新开启后旧 worker 又不能覆盖新状态。

### 3.6 mixed order workspace kill

同一订单包含健康 workspace 和失效 workspace 时：

- 被 kill 的 delivery item 对应 import operation 标记为 `cancelled`；
- 只要还有健康 item 未推送，自动补池 run 保持开启并立即重试；
- kill 会递增 `run_version`，旧 worker 无法继续写入；
- 健康 workspace 成功推送一次后，run 正常进入 `succeeded`；
- 只有所有待推 item 都已 `succeeded/cancelled`，才允许关闭 run。

### 3.7 schedule cycle 隔离

schedule 模式用 `schedule_cycle_started_at` 标识一轮固定周期。恢复取消/kill 的数量时，只允许回写同一个 cycle：

- generation A 的旧订单在 generation B 已开始后被取消，不得增加 B 的 `schedule_remaining_quantity`；
- procurement 完成、取消推送和 workspace kill 三条 deficit 路径都需要 cycle 一致性条件；
- 订单等待完成期间若客户只修改预算、轮询间隔等不重置周期的配置，历史订单仍按 organization、order、Product、Hub 与 cycle 做独立会计 CAS，只扣减本周期剩余量，不覆盖新 settings 的状态、触发原因或预算；
- `trigger_mode=both` 的一次采购可能主要由 watermark 缺口放大。run 单独保存 `schedule_debit_quantity`，只把本轮真正占用的 schedule 配额记为 debit；取消或 workspace kill 按“debit - 当前有效交付 - 已恢复量”计算净缺口，最多恢复该 debit，重复事件不会重复增加 remaining；
- deficit 恢复 CAS 同时绑定 organization、cycle、Product、Hub 与 pickup order，旧商品、旧 Hub 或旧周期不得污染新配置；
- 跨周期测试同时覆盖普通 cancel helper 和 workspace kill 路径。

### 3.8 已完成订单的并发提货修复

已完成订单的幂等提货以前会在持有 pickup order 行锁的事务内，再通过连接池查询同一订单的下载信息。在连接池满载时，这会形成自等待，继而让 100 并发提货全部排队。现在事务内只读取幂等 artifact；释放事务锁后再附加下载元数据，保持 API 返回不变并消除连接池饥饿。

### 3.9 partial push 终态竞态

partial push 成功后，订单可能在 worker 再次读取时已经从部分交付并发变为 `completed` 或 `cancelled`。该路径现在先执行 procurement completion，持久化 `procurement_completed_at` 与实际交付数量，再结束 run。这样终态 run 不会继续命中“一组织一个活动采购”的唯一槽，后续补池仍可创建新采购任务；确定性测试同时验证 Hub 只导入一次。

取消的部分订单若已把全部实际交付账号推送完，`pending=0` 时会直接结束 run，不再每 15 秒永久回到 `waiting_inventory`。schedule 会计仍保留未交付数量作为 deficit，旧 lease 重放会被 fencing 拒绝，释放后的采购槽可以立即创建补差任务。

### 3.10 cooldown 时间锚点

PostgreSQL 的 `clock_timestamp()` 在同一条 SQL 内每次调用都可能相差数微秒。`last_execution_at` 与 `next_evaluation_at` 现在统一使用同一条语句稳定的 `statement_timestamp()` 作为锚点，保证两者差值严格等于配置的 cooldown，避免完成时间与下一次评估时间产生微秒漂移。

## 4. 数据库迁移 041

新增 `migrations/041_auto_replenish_recovery_hardening.sql`：

- 将 `replenish_limit`、`schedule_quantity`、`target_watermark` 和 pickup order quantity 上限统一为 3000；
- 为自动补池 run 增加 `schedule_debit_quantity`、`schedule_restored_quantity` 及范围约束，用于 mixed trigger 的精确周期会计；
- 补充 Hub import operation、commerce order delivery batch 和 blocked balance run 索引；
- 加入 `requiredSupplyMigrations` 与 required schema 启动校验。

从已运行 040 的数据库升级时，041 会为当前仍相关、且下一计划时间同时晚于 settings 的最近更新时间和迁移时刻的旧 schedule cycle 重建净未偿 ledger。schedule interval/quantity、启停、Product 或 Hub 等周期敏感配置保存时，会把 `next_schedule_at` 重置为本次 `updated_at`，因此不会回挂旧周期；只修改预算、轮询参数或按原值重复保存时，未来计划时间保持不变，仍可恢复合法的 legacy debit。最终 UPDATE 会再次核对 settings version、`last_order_public_id`、cycle 仍为空以及上述时间条件，避免并发保存或新订单在 CTE 读取后换代。回填以 `schedule_quantity - schedule_remaining_quantity` 为总上限，只在同 Product、Hub、cycle 的未取消 delivered item 之间按完成顺序分配；mixed run 即使交付量大于 schedule 配额，也不会被回填成更大的 debit。旧逻辑已经恢复的 cancelled item 已反映在 remaining 中，不会再次计入；旧周期已经再次到期时也会保守跳过回挂。迁移重跑不会清除已经写入的 restored 数量。

部署时必须先备份 PostgreSQL，再通过 `-migrate-only` 或受控的 `CODEXFLOW_APPLY_MIGRATIONS=1` 应用。迁移 041 增加两个带默认值的会计列、替换约束并创建索引，不删除业务行；若现有数据超过 3000，新增约束会失败，应先停止发布并盘点异常数据。

041 由迁移器放在单个事务内执行。约束替换和普通 `CREATE INDEX` 可能等待业务事务或短时阻塞相关表写入，应在低峰发布，并在外层发布命令设置总超时、同步观察 `pg_stat_activity`。仓库当前没有独立的 `lock_timeout` 配置开关，不要把本文当成已实现该开关。required schema 启动校验会验证 041 ledger 和 3000 上限约束；三个性能索引仍需通过迁移记录和发布检查确认。

只读预检示例：

```sql
SELECT count(*) FROM customer_auto_replenish_settings
WHERE replenish_limit > 3000
   OR schedule_quantity > 3000
   OR target_watermark > 3000;

SELECT count(*) FROM customer_pickup_orders WHERE quantity > 3000;
```

## 5. CI 与本地验证

GitHub Actions 新增 PostgreSQL 16 integration job，数据库名固定为 `codexflow_delivery_test`。delivery destructive race tests 读取 `CODEXFLOW_TEST_DATABASE_URL`，不要再配置无效的第二个 DSN 变量。

本地全量验证：

```powershell
$env:CODEXFLOW_TEST_DATABASE_URL = 'postgres://USER:PASSWORD@127.0.0.1:PORT/codexflow_delivery_test?sslmode=disable'
$env:CODEXFLOW_DELIVERY_DESTRUCTIVE_TEST = '1'
$env:CODEXFLOW_MASTER_KEY = '<64 hex characters>'
$env:CODEXFLOW_HUB_LIVE_PUSH = '1'
$env:CODEXFLOW_ALLOW_PRIVATE_HUB_TEST = '1'
$env:CODEXFLOW_PARALLEL_DELIVERY = '1'

go test -count=1 -timeout 40m -parallel=1 ./...
go vet ./...
git diff --check
```

上述固定数据库凭据、测试 master key、live/private Hub 开关只适用于隔离 CI 或本地测试，不能复制到生产。integration fixture 会清理或重建全库，必须使用专用数据库并确保没有其他测试进程共用；测试里的订单、库存和 operation 计数也必须限定到当前 fixture 的 Product、Order 或 Organization，不能断言全库总数。

重点回归：

- 余额入账后复用同一个 blocked run；
- 涨价超过预算时不创建订单或 hold；
- 涨价阻塞后旧 run 释放采购槽，新一轮可继续建单；
- 配置关闭后旧 run 被取消且新 settings 保持 disabled；
- policy claim 后、run insert 前保存新配置时，旧 generation 不创建 run；
- 下单 guard 返回后、defer 前保存新配置时，旧 run 关闭且不覆盖新 settings；
- blocked-balance run 唤醒前切换 trigger/schedule/cycle 时，旧 generation 不创建订单或 wallet hold；
- R-DELIV-18 uncertain operation 不盲重放；
- 20 并发 Hub operation 只能认领并执行一次；
- Hub BaseURL/API Key 换代先 fail closed，确认新目标不存在后才安全恢复；
- legacy 无 digest operation 必须先对账，不能跨配置直接重放；
- detached push 的 retry/block/success 不能覆盖用户新保存的 disabled、Product、Hub 或预算；
- Hub live=false、global gate=false 与 stale Hub switch 三类状态写回均保持正确 CAS；
- 调用方传入错误或陈旧 `HubPublicID` 时，workspace kill 仍必须等待数据库权威 Hub identity 对应的 advisory lock，不能绕过正在进行的推送锁；
- 真实 Hub POST 与本地 finalize 期间 workspace kill 均被 advisory lock 阻塞，push 完成释放后 kill 才能落库；CPA 402 的同锁重入不会自死锁；
- mixed order kill 后健康 workspace 只导入一次；
- generation A 的 deficit 不污染 generation B；
- 同一 schedule cycle 内仅修改非周期配置后，已建订单完成仍只扣减一次 remaining，后续不会重复采购；
- `both` 模式的 watermark 超额交付不计入 schedule debit，取消/kill 只恢复净缺口且不重复恢复；
- partial push 后订单并发进入终态时会完成 procurement 并释放采购槽；
- cancelled partial order 已无待推账号时终止 run、保留 schedule deficit，并允许下一轮立即补差；
- pre-041 的 mixed schedule 历史数据升级后只按净未偿配额回填 debit，取消多余交付也不会超额恢复，迁移重跑保持幂等；
- 100 并发已完成订单提货不会因事务内跨连接自等待而卡死；
- cooldown 的两个时间字段严格使用同一时间锚点。

## 6. 发布检查与回滚

发布前：

1. 冻结短时的后台 schema 变更与自动补池配置编辑。
2. 对 PostgreSQL 做可恢复备份并校验备份文件。
3. 构建候选二进制，运行全量测试和 `go vet`。
4. 运行 `-migrate-only` 应用 041，确认 `supply_schema_migrations` 已记录，并抽查三个新增索引。
5. 启动服务后检查健康接口、客户登录、商品列表、钱包和自动补池 run 列表。
6. 用隔离测试组织做一次余额阻塞恢复和一次单账号 Hub 推送冒烟。

回滚原则：

- 应用回滚：停止新版本，恢复本次发布前的当前 `main` 二进制。041 新增的两个 run 会计列为非破坏性、带默认值的附加列，旧二进制可忽略；该基线应用上限已经是 3000，可继续使用迁移后的表结构。不要直接回滚到更早、上限规则不同的历史版本。
- 数据库回滚：正常情况下保留 041，不建议在线删除索引或收紧回旧上限；只有确认必须整库回退时，使用发布前备份恢复。
- 出现重复推送疑点时，先停止自动补池 worker，保留 `supply_adapter_operations` 和 Hub 日志，不要手工把 uncertain 批量改成 retryable。

## 7. 后续维护注意事项

- 所有自动补池 run 更新必须带 `run_version` fencing。
- 新增任何钱包入账路径时，都要考虑调用 blocked-balance wake helper。
- 新增 Hub 类型时，必须先实现 provider-specific uncertain verifier，再允许自动重试。
- 所有 schedule deficit 回写都必须绑定 `schedule_cycle_started_at`。
- 不要通过错误消息文本驱动状态机；使用结构化 state/reason。
- PostgreSQL integration tests 禁止在 CI 中静默 skip，PR 绿灯必须包含真实数据库 job。
