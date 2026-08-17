# 2,000 子号 / 100 并发订单并行出库计划

## 结论与锁定范围

当前系统已经能把一个订单的 20 个子号严格合并为一个 team-sub2 JSON：

```json
{
  "accounts": [],
  "exported_at": "RFC3339",
  "proxies": []
}
```

`RenderSub2Bundle` 生成单波次文件，`loadPickupSub2Delivery` 按 `wave_ordinal`
合并多波次后重新编码为一个 JSON。手动下载与 Hub 推送读取同一份合并结果。
本次不发明第二种格式，不增加 billing/order 包装字段，不把单账号拆成 20 个下载文件。

真正缺口是出库执行模型：

- 现有 take 在持有订单、钱包、库存行锁时访问 Redis、解密和校验账号；
- 每个子号执行多次单行 SQL，100 个并发订单会放大 PG 往返和锁持有时间；
- 自动履约：未钉档订单在 `CODEXFLOW_ALLOCATION_POOL=1` 时按组织剩余需求比例切开已锁到的 `S'`；开关关闭时仍按产品 FIFO。
- Hub 推送缺少全局加权准入，多个订单可同时各自启动账号级 goroutine；
- 没有与 `R-INGEST-*` 同等级的出库竞态矩阵及真实服务器吞吐门禁。

本计划覆盖四条唯一出库链路：

1. 手动下单后 take / 下载；
2. 货架桶即时购买；
3. 自动补货订单的自动 take；
4. 自动补货完成后的 Hub 推送。

兑换码只增加余额，不分配库存，不属于本次出库热路径。

## 硬目标

- 标准负载：100 个并发订单，每单 20 个子号，共 2,000 个账号。
- 每单最终只产生一个严格 team-sub2 JSON，恰好 20 个唯一账号。
- 2,000 个账号全部从 `ready` 收敛到 `delivered`，不能重复售卖、丢失或跨订单泄露。
- 100 单 burst 从准入到全部可下载 p95 ≤ 30 秒、p99 ≤ 60 秒。
- 单个 20 账号订单 take p95 ≤ 5 秒、p99 ≤ 10 秒。
- PG pool acquire p95 < 50 ms；PG CPU p95 < 70%；Redis p95 < 20 ms。
- 同时运行 quote/dashboard/download 基线探针，p95 劣化不得超过 20%。
- 每个库存分配事务内不得进行 Redis、Hub HTTP、R2 或文件 I/O。
- 订单/钱包/库存锁持有 p95 ≤ 250 ms，p99 ≤ 1 秒。
- 一个 20 账号波次的热路径 PG 往返目标 ≤ 12 次，不按账号线性增长。
- Hub 外部 SLA 单独统计；本地 claim/排队 p95 ≤ 2 秒，外部慢不得占用 PG 事务或无限 goroutine。

这些指标只能在 extract 服务器的隔离测试库与隔离 Redis prefix 上验收。
本地 PostgreSQL 不作为性能或竞态证据。

## 不变量

### 库存与钱

- `supply_units.status='ready'` 才可被锁定；同一 unit 最多一个 active allocation。
- reservation commit 后 unit 为 `reserved`；只有 artifact 已成功生成且结算事务提交后才为 `delivered`。
- Redis 缺失、格式错误或身份不匹配时不得扣款、不得 delivered、不得返回 artifact。
- 每个 wave 只结算一次；钱包 capture/release、take、artifact 和订单进度在同一 finalise 事务中提交。
- 重试、进程崩溃、lease 过期均不能重复扣款。
- 桶单必须全量 20/20，否则不创建可见订单结果；普通/自动 reserve 可按现有规则多波次完成。

### team-sub2 格式

- 顶层只允许 `accounts`、`exported_at`、`proxies`。
- `accounts` 为非空数组；元素必须是合法 JSON 对象并含规范化 `credentials.email`。
- 下载时 `len(accounts) == delivered_quantity`。
- 完成订单必须 `len(accounts) == quantity`。
- 每个账号 workspace/email 与被分配 identity 一致。
- 多波次按 wave ordinal、item ordinal 稳定合并；重复 identity、workspace/email、delivery item 均 fail closed。
- 下载、Hub 推送和 R2 artifact 必须基于同一 canonical payload SHA-256。

### 并发和恢复

- 同一订单同一时刻最多一个 active delivery wave。
- delivery batch 是恢复真相；进程内 channel 只负责唤醒。
- worker 使用 `FOR UPDATE SKIP LOCKED`、lease、version CAS 和有界重试。
- 40001/40P01 只重试完整阶段，不保留部分计数。
- reserved batch 超时后只能二选一：继续 finalise，或原子 release allocation + unit；不能悬挂。
- Hub operation 以 `(hub, order, delivery_item)` 幂等；running lease 过期可回收，succeeded/uncertain 不自动重复。

## 新的唯一数据流

```mermaid
flowchart LR
  Order["订单 / 货架 / 自动补货"] --> Gate["按 quantity 加权准入"]
  Gate --> Reserve["短 PG reserve 事务"]
  Reserve --> Batch["持久 delivery batch/items"]
  Batch --> Secret["事务外 Redis pipeline + AES-GCM"]
  Secret --> Render["事务外严格 Sub2 render + SHA"]
  Render --> Finalise["短 PG finalise 事务"]
  Finalise --> Download["单 JSON 下载 / R2"]
  Finalise --> HubQueue["Hub operation queue"]
  HubQueue --> HubPool["有界 Hub worker"]
```

### Reserve 事务

1. 锁订单和钱包 hold；
2. 若订单已有 active batch，返回它，不重复选货；
3. 使用一次 `FOR UPDATE SKIP LOCKED LIMIT quantity` 选库存；
4. 集合式插入 delivery items / allocations；
5. 集合式 `ready -> reserved`；
6. 在 item 上快照 identity、workspace、email、secret_ref、fingerprint、expires_at、计费秒数和单项价格；
7. batch 置 `reserved`，提交。

reserve 事务不访问 Redis，不生成 JSON，不访问 Hub/R2。

### Prepare 阶段

- 从 batch items 一次读取有序快照；
- 一次 Redis pipeline 读取版本化 secret refs 并 AES-GCM 解密；
- 逐项校验 secret ref、workspace、email、token workspace；
- `RenderSub2Bundle` 生成 canonical payload；
- 计算 SHA-256；
- 失败写入 batch retryable/error，不改变钱包和 delivered 状态。

### Finalise 事务

1. CAS claim batch 并锁订单、hold、wallet；
2. 锁 batch 的全部 items/units，验证仍为 reserved/active；
3. 校验 item 数、ordinal、identity、artifact 数和 SHA；
4. 集合式更新 unit/item/allocation；
5. 原子 capture/release 钱包并写 ledger；
6. 插入 take wave 与 canonical artifact；
7. 更新订单 delivered/outstanding/state；
8. batch completed，提交。

prepare 结果只存在调用栈内；明文账号不写 staging 表、错误或日志。现有
`customer_pickup_takes.artifact_json` 继续作为已成交下载快照，后续单独迁移到加密 R2 不在本次扩大范围。

## migration 032

新增 `032_parallel_delivery.sql`：

- 扩展 `supply_delivery_batches`：
  - `lease_until`、`next_attempt_at`、`attempt_count`、`error_code`、`error_message`；
  - `reserved_at`、`prepared_at`、`completed_at`；
  - `operator_version`/现有 `version` CAS；
  - state 允许 `reserved/preparing/retryable/dead`。
- 扩展 `supply_delivery_items`：
  - identity/workspace/email/secret_ref/fingerprint/expires 快照；
  - `account_sha256`（不存明文）；
  - state 允许 `reserved/prepared`。
- active batch 唯一索引：
  - 每个 commerce order 仅一个 `reserved/preparing/retryable` batch。
- due worker partial index：
  - `(next_attempt_at, created_at)` where state retryable/reserved/preparing。
- reservation lease / state / count CHECK。

迁移只 additive；旧 completed batch/take/download 继续可读。

## 准入、并发与连接预算

- `weight=max(1,ceil(quantity/20))`。
- 全局 active weight 初始 16；100×20 会在应用层排队/429，而不是占满 PG pool。
- 手动 HTTP 等待准入最多 2 秒；超时返回 429 + Retry-After。
- 自动 worker 使用相同 semaphore，但等待队列由 PG 保存，不创建 goroutine 堆积。
- PG pool max 16：delivery reserve/finalise 最多占 8，至少保留 8 给 quote/dashboard/ingest/售后。
- prepare workers 初始 8；每 worker 一批最多 100 secret refs。
- 自动履约 worker 先 Recover 已挂 batch，再开火；组织份额池每 tick 最多 1 个商品。开关关闭时同产品 FIFO claim 窗口仍可用，库存由 SKIP LOCKED 隔离。
- Hub 全局 active weight 初始 20，单 Hub 还受 `account_concurrency` 限制；全局与单 Hub取较小值。
- 所有并发值均可由环境变量配置，禁止无界 goroutine/channel。

## 手动、自动、预定与 Hub 语义

- 手动 take：同步推动 reserve→prepare→finalise；若暂时无 worker 容量，返回当前订单状态与 Retry-After。
- 下载：只读取 completed/partial 已提交 waves；多波次合并成一个 JSON。
- 货架即时购买：订单+hold 先短事务提交，再使用同一 delivery pipeline；若全量 reserve 失败，补偿事务取消订单并释放 hold。禁止在 create 事务中做 Redis。
- 自动履约：份额池按组织权重切开 `S'`；组织内最老未钉档单先填。开关关闭时仍选每产品 FIFO 候选。
- 自动推 Hub：只在订单 completed 后排队；Hub 慢/失败不能回滚已完成成交和下载。
- Hub 手动重试复用 operation 幂等键；uncertain 需人工确认，不盲重试。

## 竞态矩阵

- R-DELIV-01：同订单 20 路并发 take，只产生一个 wave/batch/capture/artifact。
- R-DELIV-02：100 订单争抢恰好 2,000 unit，每 unit/identity 恰好一个订单。
- R-DELIV-03：库存少 1 个；桶单全量失败，普通 reserve 仅产生守恒的 partial。
- R-DELIV-04：reserve commit 后进程崩溃；worker 恢复并完成，不重复扣款。
- R-DELIV-05：prepare Redis 超时/缺 key；无扣款、无 delivered、无 artifact；释放或重试后收敛。
- R-DELIV-06：prepare 后 credential PUT 更新；快照版本校验 fail closed，不混用新旧 secret。
- R-DELIV-07：finalise 40001/40P01；完整重试，batch/item/count/ledger 守恒。
- R-DELIV-08：lease 过期双 worker；version CAS 仅一个 finalise 成功。
- R-DELIV-09：订单过期与 reserve 并发；只能 completed/partial 或 cancelled，不能既退款又交付。
- R-DELIV-10：取消与 finalise 并发；钱包、hold、unit、order 单一终态。
- R-DELIV-11：新供货 finalise 与 100 单 take 并发；staging 不可售，ready 后只卖一次。
- R-DELIV-12：同组织并发下单；wallet hold/capture 不超余额，ledger 和余额守恒。
- R-DELIV-13：多波次 7+13，下载得到一个 20-account JSON，顺序稳定、无重复。
- R-DELIV-14：下载与新 wave finalise 并发；响应只能是完整旧版本或完整新版本，不出现撕裂 JSON。
- R-DELIV-15：同订单重复下载 100 次，SHA 完全一致，不改变库存/钱包。
- R-DELIV-16：自动 worker 多实例并发；份额池下同一商品只有一租约开火且份额守恒（R-ALLOC-07/13），开关关闭时 FIFO 不倒置、同订单不双 take。
- R-DELIV-17：同 Hub 同订单 20 路 push；每 item 一个 operation，外部成功不重复。
- R-DELIV-18：Hub timeout/uncertain；不自动重复导入，下载仍可用。
- R-DELIV-19：100×20 burst 与 quote/dashboard/download 并发；客户探针 p95 劣化不超过 20%，低毫秒基线另给 5 ms 计时抖动预算。
- R-DELIV-20：进程/Redis client 重启与 Redis 持久化配置核验；reserved/retryable 全量对账，无永久悬挂。

## extract 实测矩阵

测试只能连接 extract 上隔离的：

- PostgreSQL 数据库 `codexflow_delivery_test`（从 schema 创建，不使用生产业务行）；
- Redis 独立 DB/prefix `codexflow:delivery-test:*`；
- 本地 mock Hub（绑定 loopback，不访问真实客户 Hub）；
- 与生产相同二进制、PG/Redis 参数和 CPU/磁盘。

可重复参数网格与竞态轴（不做全笛卡尔积）：

- delivery workers：1、2、4、8、12；
- active weight：1、2、4、8、16、24；
- 固定 100×20 对 workers/weight 做 30 格扫描；最终生产格 4/1 连续 10 次；
- race matrix 覆盖 order concurrency 1/20/100、quantity 1/20/100；
- inventory 覆盖恰好、短缺 1%、短缺 5%、短缺 50%；
- Hub 覆盖单路与 20 路并发、running lease 过期、uncertain；
- Redis 覆盖缺 key、client 重连和真实 Redis pipeline；
- PG 覆盖 SQLSTATE 40001、连接锁等待、lease/version CAS。

30 格扫描至少完整执行一次；最终生产格至少 10 次；关键竞态连续 20 轮并运行 `go test -race`。

记录：

- reserve/prepare/finalise/ready/download/hub 各阶段耗时；
- PG query 数、锁等待、pool acquire、CPU、WAL、dead tuples；
- Redis pipeline RTT、连接数、内存；
- goroutine、RSS；
- 订单/item/unit/allocation/take/ledger 数量恒等式；
- canonical JSON SHA 和每单 accounts 数；
- quote/dashboard/download 对照 p50/p95/p99。

## 合并与发布门禁

以下任一失败禁止合并：

- 任意双卖、重复扣款、余额为负、active allocation 重复；
- 任意 completed 单的 JSON 非严格三字段或 accounts 数不等于 quantity；
- 任意账号 workspace/email 与 identity 不一致；
- 任意 Redis 失败后仍 delivered；
- 任意 reserved/retryable 超过 lease+重试上限仍无终态；
- 100×20 连续 10 次 p95/p99 超硬目标；
- PG/Redis/客户路径超过资源门禁；
- race detector 报告数据竞争；
- worker 重启恢复或 Hub uncertain 幂等失败。

## 发布与回滚

1. extract 隔离库应用 migration 032；
2. 完成矩阵与参数报告；
3. 生产备份 PG、Redis、二进制；
4. additive migration 032；
5. 新二进制以 `CODEXFLOW_PARALLEL_DELIVERY=0` 启动并验证旧读路径；
6. 依次 canary 1×20、10×20、25×20、100×20；
7. 开启自动 worker，再开启 Hub worker；
8. 对账后固化参数。

紧急回滚：

- `CODEXFLOW_PARALLEL_DELIVERY=0` 停止新两阶段 reserve；
- drain 已 reserved/preparing batch，不能直接回旧二进制；
- 确认无 active delivery batch 后回滚应用；
- migration 032 保留，不删除数据；
- Hub live push 可独立关闭，不影响下载。

## 实施任务

- [x] migration 032 与 required-schema gate
- [x] delivery 配置、加权准入、lease/CAS/retry
- [x] 短 reserve 事务与集合式 item/allocation/unit 写入
- [x] 事务外 Redis prepare 与严格 Sub2 render
- [x] 短 finalise 事务与钱包/订单原子结算
- [x] reserved/retryable worker 与过期补偿
- [x] 自动 FIFO 多 worker（关池）与组织份额池单商品开火（开池）
- [x] Hub 全局准入与 operation 恢复
- [x] 严格 Sub2 / 多波次 merge 校验
- [x] R-DELIV-01..20 竞态矩阵
- [x] extract 参数网格与验收报告
- [x] 文档语义修正、生产 canary 与回滚验证
