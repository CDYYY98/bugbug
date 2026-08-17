# 补货缺口与 Workspace 隔离交接说明

更新时间：2026-08-16

## 1. 目标

本次改动解决两个相关问题：

1. 货架售罄后，管理员需要看到所有有效锁款订单还缺多少账号，作为继续供货的依据。
2. Hub 中已经被明确标记为 `disabled` 的 401/429 账号，不能只删除单个邮箱；同一 `workspace_id` 下的库存、履约任务和 Hub 副本都必须一起隔离，避免换邮箱后再次卖出同一失效 Workspace。

## 2. 待补货需求

管理后台供货页新增“待补货需求”面板，对应接口：

```http
GET /admin/api/supply/demand
```

接口是全平台视图，仅现有最高后台角色 `admin` 可见；匿名请求返回 `401`，`operator`、`finance`、`viewer` 返回 `403`。非 admin 的供货页不渲染该面板，也不会发起初始化请求或 5 秒轮询。PostgreSQL 不可用时返回 `503`，admin 前端保留上次画面并继续定时重试。

核心返回字段：

- `total_recommended_supply`：当前建议补货总数。
- `confirmed_outstanding`：有效订单中尚未交付的总数量。
- `auto_replenish_outstanding`：自动补池订单的尚未交付数量。
- `manual_outstanding`：手动预定订单的尚未交付数量。
- `allocated_in_flight`：已有有效 allocation、仍在履约中的数量。
- `sellable_ready`：当前符合真实可售条件的库存。组织份额池攒波未开火时这些号仍计入可售，选档也能买；第一期不改公式。
- `recommended_supply`：按商品计算的最终缺口。
- `expiring_within_10m`：锁款将在 10 分钟内失效的未覆盖需求。
- `earliest_reservation_expires_at`：仍有未覆盖缺口的订单中，订单锁款与 wallet hold 两者更早截止时间的最小值；已经被有效 allocation 完全覆盖的订单不参与该字段。

只统计同时满足以下条件的订单：

- 状态为 `waiting_inventory`、`partial` 或 `ready`；
- `outstanding_quantity > 0`；
- 订单预定时间和 wallet hold 都未过期；
- wallet hold 仍为 `held`，且仍有未捕获、未释放的锁款金额。

计算顺序：

1. 从有效订单需求中扣除仍持有有效 lease 的履约中 allocation。该 allocation 必须绑定同一商品 SKU，unit 仍为 `reserved`、有效期满足当前可售截止线，identity 仍为 `ready`，并保有未撤销的 Sub2 session credential；跨 SKU、失效或已隔离账号不能抵扣缺口。
2. 对指定到期时间桶的订单，allocation 和可售库存都必须落在同一 10 分钟到期桶内，错误时间桶的 reserved unit 不会抵扣该订单。
3. 剩余可售库存再抵扣没有指定时间桶的普通需求。
4. 被 kill、被 Workspace 隔离、过期、非 `ready` 或不满足可售截止时间的账号不计入库存。

整套统计由单条 PostgreSQL statement 完成，订单、allocation 和库存来自同一个 statement snapshot，避免多条查询之间出现并发偏差。

接口在单个服务实例内使用 3 秒缓存，并用 `singleflight` 合并同一时刻的并发请求。查询最多执行 3 秒；错误结果和过期快照不会写入缓存。鉴权在读取缓存前完成，缓存中的 slice 与时间指针在返回前会复制，避免请求之间互相修改数据。

## 3. 401/429 Workspace 隔离

只有满足以下全部条件才会触发：

- Hub 返回的是已经持久化的账号/认证文件；
- 对象明确为 `disabled`；
- 原因中有独立的 HTTP `401` 或 `429`，或结构化状态码为 401/429；
- 能解析出完整、精确的 `workspace_id`。
- 该远端账号/认证文件能通过成功交付记录绑定到当前组织、当前 Hub、当前 remote reference 和该完整 Workspace。
- 最近 15 分钟内，后台操作员对中央账号执行的健康探测在同一 Workspace 上得到相同的 401/429；探测 fingerprint 还必须与当前凭据一致。

中央证据会在持有 Workspace advisory transaction lock 后再次校验，并对命中的 health/identity 行加 share lock；凭据 PUT 在读取 health 前也获取同一 Workspace lock。即使客户信号预检后立刻发生 RT 更新、health 变为 `unknown` 或 fingerprint 改变，隔离事务也会停止，不会用过期证据删除账号。

以下情况不会触发：

- Hub 管理接口本身临时返回 401/429；
- 客户自控 Hub 单方面上报 disabled，但没有中央操作员健康探测的同期确认；
- 账号仍为 active，只是最近一次请求出现 401；
- `1401`、`4290ms` 等嵌入式数字；
- CPA 文件只能得到可能冲突的短 Workspace 前缀，且无法通过本地映射或账号 discriminator 还原完整 Workspace。

触发后的事务动作：

1. 写入 `workspace_supply_suppressions`，按完整 `workspace_id` 建立 generation tombstone。
2. 将同 Workspace 的 identity 和 unit 改为 `quarantined`，保留隔离前状态。
3. 释放 active allocation，取消未完成 delivery item/batch，并把未完成订单恢复为待库存状态。
4. 跳过尚未执行的 credential repush，禁止新的提货、自动补池和 push 使用该 Workspace。
5. 为已配置 API Key 的 Hub 建立持久化清理任务。
6. Sub2API 按账号详情中的完整 Workspace 匹配并删除全部同 Workspace 账号；CPA 按本地引用和 identity discriminator 删除对应认证文件。

Hub 容量读取失败不会阻断 disabled 扫描。扫描、隔离和清理沿用现有 Hub 状态 worker，不新增第二个定时器。disabled 扫描与容量采样解耦：Sub2 只在每分钟 projection sample 执行全量管理扫描；CPA 每轮最多读取 20 个本地已知文件名，并用按 Hub 保存的游标轮转，且每个请求都带 `name=` 精确过滤；绝不会回退到 `auth-files?limit=5000` 的全量列表。

CPA 清理和 disabled 扫描的边界：系统只处理本地持久化过的 warranty、成功 import operation 或 source reference 中的精确文件名。历史上由人工直接上传到 CPA、但从未进入本系统履约/操作记录的远端文件，无法可靠按完整 Workspace 反查，因此不会被自动删除；需要先重新建立本地绑定，再由清理队列处理。

平台库存隔离按完整 Workspace 全局生效，因为同一 Workspace 换邮箱后仍是同一个失效对象；远端 Hub 清理只作用于触发信号所属组织的 Hub，不会把一个客户 Hub 的信号扩散为其他组织 Hub 的删除任务。活动 generation 中后续信号也不能任意扩大清理组织范围；只有可信的 `401 -> 429` 升级可以更新信号来源。

## 4. 并发与恢复规则

并发控制由三层组成：

- PostgreSQL advisory transaction lock 串行化同一 Workspace 的隔离/恢复。
- 提货交付同样遵守“先商品锁、后 Workspace 锁、再订单/批次/unit 行锁”的顺序。legacy 单事务提货对 SKU 取得 exclusive product lock 后再枚举候选 Workspace；上传 finalise 和 suppression 取得 shared product lock 后再写入/隔离。这样上传在枚举之后出现新 Workspace 时会等待提货临界区，不会被漏锁并进入 `reserved -> delivered`。
- Hub workspace lease 串行化 cleanup、delivery push、credential repush 和 reimport。
- suppression generation、cleanup lease token 和 `rerun_requested` 阻止旧 worker 提交过期结果，并保证运行中再次收到 disabled 信号后至少再清理一轮。

401 可以自动恢复，但必须同时满足：

- 操作员已经更新同一 identity 的凭据；
- 新 fingerprint 与 identity 当前 fingerprint 一致；
- 新凭据更新时间晚于本次 suppression 检测时间；
- 随后的健康检查结果为 `healthy`；
- 本 generation 的 Hub cleanup 已完成，并经过一个 cleanup quiet period。

恢复只解除已经被新凭据验证过的 identity；同 Workspace 的其他旧 identity 继续保持 `quarantined`。429 暂不自动解除，防止限流账号在没有明确业务策略时重新进入可售库存。

suppression 进入 `cleared` 后，当前 generation 的 tombstone 仍保留：新上传到同 Workspace 的 identity/unit 会直接进入 `quarantined`，未完成修复的 sibling 也不能通过普通状态更新回到 `ready`。只有健康恢复流程显式清除该 identity 的 generation 标记时，已验证 identity 才能恢复。相同 generation 中如果先收到 429、之后又收到 401，原因仍保持 429，不会降级为可自动恢复的 401。

## 5. 数据库迁移

- `061_agent_order_lookup.sql`：本轮基于的最新主线迁移，必须先于 Workspace 隔离迁移应用。
- `062_workspace_supply_suppression.sql`：suppression、cleanup job、identity/unit 隔离字段和数据库触发器。
- `063_workspace_supply_suppression_fencing.sql`：cleanup rerun 与过期 lease 接管索引。
- `064_workspace_supply_suppression_trigger_repair.sql`：为曾执行早期 `062` 的数据库前向重装最终 tombstone trigger，迁移账本不依赖重跑旧文件。

部署顺序固定为 `061 -> 062 -> 063 -> 064`。服务启动时的 required schema gate 会同时核对迁移 ledger 与 062/063/064 的关键表、列、触发器和索引，避免只写入迁移记录但实际 schema 漂移。

部署时必须先应用迁移，再启动新版本：

```powershell
$env:CODEXFLOW_APPLY_MIGRATIONS='1'
./codex-flow
```

迁移只新增表、列、索引、约束和触发器。回滚应用版本时不要立即删除这些对象；旧版本可以忽略新增 schema，待所有节点完成回滚且确认没有 suppression 数据后再单独评估 schema 回退。

## 6. 运维核查

查看当前总缺口：

```http
GET /admin/api/supply/demand
```

查看活动隔离：

```sql
SELECT workspace_id, reason_code, generation, detected_at, last_signal_at
FROM workspace_supply_suppressions
WHERE state = 'active'
ORDER BY last_signal_at DESC;
```

查看清理队列：

```sql
SELECT workspace_id, hub_connection_id, state, attempt_count,
       next_attempt_at, lease_until, rerun_requested, last_error, deleted_count
FROM workspace_hub_cleanup_jobs
ORDER BY updated_at DESC;
```

不要直接把 active suppression 改成 cleared。正常 401 恢复必须经过“更新 RT/凭据 -> 健康检查 -> cleanup 完成 -> quiet period”链路，429 则需要后续明确的人工解除策略。

## 7. 验证命令

```powershell
go test -count=1 ./...

# 在本机安全注入 CODEXFLOW_TEST_DATABASE_URL；不要把真实连接串写入仓库或日志。
go test -count=1 -run 'TestWorkspace|TestSupplyDemand' .
```

集成测试覆盖真实迁移、锁款缺口、时间桶库存、partial allocation、Workspace 隔离、新供货不可复活、清理 lease 接管、重复信号 rerun，以及 401 更新凭据后的受控恢复。
