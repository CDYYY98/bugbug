# 客户订单实时队列与稳定分页实施方案

> 状态：代码实现完成；本地定向验证通过，PostgreSQL 实跑、迁移计时与 10k 数据 `EXPLAIN` 待测试环境
> 日期：2026-08-16
> 基线：`main@3189966`（PR #98 已合并）
> 范围：客户台「预定提货」订单卡片、「订单与余额」订单历史、订单列表 API、PostgreSQL 排序锚点与定向验证

## 1. 结论

本次不继续使用「加载更多后不断向下追加」的模型，也不采用只有上一页/下一页的游标 UI。

锁定方案如下：

1. 「预定提货」只展示实时待处理队列，默认每页 5 笔，支持页码直接跳转；完成且不再需要处理的订单自动退出该队列。
2. 「订单与余额」展示全部订单历史，默认每页 20 笔，支持数字页码、首尾页、输入页码跳转和每页 10/20/50 条。
3. 历史分页使用组织内单调递增的 `order_sequence` 和列表 `snapshot`，保证翻页期间并发新增订单不会造成重复、漏单或页码漂移。
4. 历史快照只冻结列表成员和顺序，不冻结订单状态；当前页内仍在变化的订单可以实时更新。
5. 3 秒刷新不再重新执行完整 dashboard 并调用全量 `render()`，改为一个订单刷新协调器。它只刷新当前可见且仍可能变化的订单，保持页码、快照、滚动位置和输入焦点。
6. 实时待处理队列的判定不能只看订单主状态，还要覆盖 Hub 推送和 401 售后状态。
7. 现有 `/api/customer/orders?limit=&cursor=` 保留兼容；新页面使用独立的 history/attention/statuses 契约。

## 2. 用户问题

### 2.1 当前行为

- Dashboard 只取最近 20 笔订单。
- 「预定提货」和「订单与余额」共用同一份前端订单数组。
- 点击「加载更多」会把结果持续追加到数组和 DOM，页面不断变长。
- 3 秒订单刷新会重新拉取 dashboard，再把数组重置回最近 20 笔。
- 因此用户加载到旧订单后，后台刷新可能把旧订单从页面移除，并把分页状态归零。
- 当前 cursor 适合顺序向后读取，不支持直接跳到第 N 页。

### 2.2 目标体验

- 第 1 笔订单不会因为总订单数超过 20 而失去访问入口。
- 用户可以直接跳到任意有效页，不必连续点击上一页/下一页。
- 自动刷新不会把用户从第 N 页拉回第 1 页。
- 新订单到达时提示「有新订单」，不强行打断用户正在查看的历史页。
- 预定提货区高度有上限，不随历史订单总量无限增长。
- 已过期、超时取消和已完成订单都能在「订单与余额」中长期查看。

## 3. 当前代码证据

| 结论 | 证据 |
|---|---|
| Dashboard 固定读取最近 20 笔订单 | `customer_repository.go:410` |
| 订单列表按 `created_at, public_id` 游标读取 | `customer_pickup_fulfillment.go:43-98` |
| 非法 limit 会被 repository 静默改成默认值 | `customer_pickup_fulfillment.go:47-49` |
| 非法 cursor 被当作「无 cursor」 | `customer_pickup_fulfillment.go:148-168` |
| HTTP handler 对非法 limit 不返回 400 | `customer_server.go:513-529` |
| 同一 `renderOrders` 同时渲染历史表和预定卡片 | `templates/customer.html:913-927` |
| dashboard render 会重置订单数组和 cursor | `templates/customer.html:967` |
| 「加载更多」把订单追加到已有数组 | `templates/customer.html:1378` |
| 每 3 秒完整拉 dashboard 并重新 render | `templates/customer.html:1382` |
| Hub 推送状态由订单、Hub、operation 和 push job 聚合 | `customer_order_status.go:46-87,104-217` |
| 401 售后状态另由 credential repush 聚合 | `customer_order_status.go:219-306` |
| 新建订单事务已锁住组织唯一钱包行 | `customer_shelf_order.go:208-217`、`migrations/002_customer_portal.sql:40-48` |
| 所有迁移在同一事务中执行 | `supply_postgres.go:219-259` |

当前文档与代码没有发现互相冲突的主入口。旧 UI 规格仍写着 cursor + 加载更多，实施时必须同步更新。

## 4. 范围与非范围

### 4.1 本次范围

- 订单组织内稳定序号和迁移。
- 全部订单历史的页码分页。
- 实时待处理订单队列。
- 可见订单批量状态刷新。
- 预定提货和订单历史拆分渲染状态。
- Dashboard 刷新与订单刷新解耦。
- OpenAPI、客户 API 文档、UI 规格和定向测试。

### 4.2 本次不做

- 不修改自动补池的触发、水位、采购数量和多 Hub 推送语义。
- 不修改 401 重授权、凭据复用和补推算法。
- 不新增订单删除、归档或数据保留策略。
- 不把账本流水一起改成随机页码分页。账本保留现有 cursor 契约；它需要独立的 `ledger_sequence` 设计，不能借用订单快照凑实现。
- 不冻结历史页内订单的动态状态。快照只解决列表成员和排序稳定性。
- 不引入 WebSocket、SSE、Redis 新依赖或前端框架。

## 5. 信息架构与交互

### 5.1 预定提货

标题从「提货订单」调整为「待处理订单」。

展示范围：

- 订单主状态仍未终结。
- 订单已完成，但 Hub 推送仍在执行、核实、重试或部分完成。
- 订单已完成，但 401 售后仍在处理或需要人工介入。

布局：

- 每页 5 张现有订单详情卡。
- 区块高度由当前页 5 张卡决定，不再累计历史订单。
- 底部显示 `共 N 笔待处理`、数字页码和页码跳转。
- 提供「查看全部订单」命令，切换到「订单与余额」并打开历史第 1 页。
- 队列为空时保留现有空态，不显示无效分页器。

刷新行为：

- 当前页每 3 秒刷新一次，页面不可见时暂停。
- 用户正在操作按钮时，不替换该按钮节点；请求完成后再合并最新订单数据。
- 当前页因订单结束而超出总页数时，移动到新的最后一页，并显示一次非阻断提示。
- 新订单进入队列时更新总数；用户不在第 1 页时不强制跳页。

### 5.2 订单与余额

订单历史改为固定页数据，不再追加：

- 默认第 1 页，每页 20 条。
- 每页选项：10、20、50。
- 页码窗口示例：`1 … 4 5 6 … 18`。
- 同时提供首尾页图标和「跳至 [数字] 页」。上一页/下一页可以作为辅助图标保留，但不能成为唯一导航方式。
- 页码、跳转框和每页条数控件有稳定宽度，加载状态不能造成布局跳动。
- 切换每页条数会创建新快照并回到第 1 页。
- 显式点击「刷新订单」或「有 N 笔新订单」会创建新快照并回到第 1 页。
- 普通 3 秒状态刷新保留当前 `page/page_size/snapshot`。

历史范围包含：

- 等待库存、交付中、部分交付、结果不确定。
- 已完成。
- 用户取消。
- 预定超时自动取消，也就是用户口中的过期订单。

### 5.3 状态和计数

- `order-count`：全部历史订单总数，不再使用当前数组长度。
- `pickup-badge`：实时待处理订单总数。
- `wallet-badge`：实时待处理订单总数。
- `manual-count`：实时待处理订单总数。
- 当前页数量只用于页面说明，不能冒充总订单数。

## 6. 待处理订单的唯一判定

后端建立一个唯一语义 `orderNeedsAttention`，UI 不自行重复推导。

### 6.1 必须进入队列

1. 订单主状态为：
   - `waiting_inventory`
   - `ready`
   - `partial`
   - `uncertain`
2. 任一 Hub 推送汇总状态为：
   - `pushing`
   - `verifying`
   - `retryable`
   - `partial`
3. 售后汇总状态为：
   - `pending`
   - `manual`

### 6.2 不因以下情况进入队列

- 仅仅配置了 Hub，但该订单从未发起推送，汇总为 `not_started`。
- Hub 推送全部 `succeeded` 或 `completed_with_skips`，且没有待处理售后。
- 主订单为 `completed/cancelled`，并且没有待处理 Hub 或售后状态。

### 6.3 实现约束

- SQL 的待处理筛选和 Go 的聚合分类必须共享测试向量。
- 不能只用 `customer_pickup_orders.state` 做 SQL WHERE。
- 查询要覆盖 push job、每账号最新 import operation、每账号每 Hub 最新 credential repush。
- 任何新状态加入上述状态机时，测试必须迫使开发者明确决定是否属于待处理。

## 7. 数据模型

新增 migration：`056_customer_order_history_pagination.sql`。

### 7.1 字段

```sql
ALTER TABLE customer_wallets
    ADD COLUMN last_order_sequence BIGINT NOT NULL DEFAULT 0;

ALTER TABLE customer_pickup_orders
    ADD COLUMN order_sequence BIGINT;
```

`order_sequence` 是组织内序号，不进入客户订单 JSON，不作为订单号，也不替代 `public_id`。

### 7.2 历史回填

每个组织按以下顺序回填：

```sql
ROW_NUMBER() OVER (
    PARTITION BY organization_id
    ORDER BY created_at ASC, public_id ASC
)
```

随后把每个钱包的 `last_order_sequence` 更新为本组织最大值。

### 7.3 新订单分配

使用 PostgreSQL `BEFORE INSERT` trigger：

1. 按 `NEW.organization_id` 更新组织唯一钱包行。
2. `last_order_sequence = last_order_sequence + 1`。
3. `RETURNING last_order_sequence INTO NEW.order_sequence`。
4. 钱包不存在则抛错，整笔建单事务回滚。

采用 trigger 的原因：

- 现有建单事务已经锁钱包行，不增加新的组织级串行点。
- 旧版本进程、测试 fixture 和未来直接 SQL 写入口都不会漏写序号。
- 应用回滚到旧版本后仍可继续创建带序号的订单。
- 幂等重放不执行 INSERT，因此不会消耗新序号。
- 建单事务失败时，钱包计数和订单插入一起回滚。

### 7.4 约束与索引

```sql
ALTER TABLE customer_pickup_orders
    ALTER COLUMN order_sequence SET NOT NULL,
    ADD CONSTRAINT customer_pickup_orders_sequence_positive
        CHECK (order_sequence > 0);

CREATE UNIQUE INDEX customer_pickup_orders_org_sequence_uq
    ON customer_pickup_orders (organization_id, order_sequence);
```

B-tree 可以反向扫描，因此不重复创建一个仅 DESC 不同的索引。

待处理查询所需的 push job / credential repush 部分索引，必须先在测试数据上 `EXPLAIN (ANALYZE, BUFFERS)`。只有现有索引不能满足时才加入同一迁移，避免无证据堆索引。

### 7.5 迁移限制

当前 migration runner 把所有 migration 放在一个事务中，因此本迁移禁止使用 `CREATE INDEX CONCURRENTLY`。

上线门禁：

- 在测试库记录订单行数、迁移耗时和锁等待。
- 如果索引或回填超过既定维护窗口，停止上线并拆分迁移执行机制，不能把 `CONCURRENTLY` 直接塞进当前 runner。
- migration 任一步失败时整笔回滚，不留下半回填状态。

## 8. API 契约

### 8.1 兼容接口

保留：

```http
GET /api/customer/orders?limit=50&cursor=...
```

有效请求和响应结构保持兼容。同步修正参数门禁：

- `limit` 非整数或不在 1-100：`400 invalid_order_limit`。
- 提供了非空但无法解析的 cursor：`400 invalid_order_cursor`。
- 不再把非法值静默当默认值或第一页。

### 8.2 历史页

```http
GET /api/customer/orders/history?page=3&page_size=20&snapshot=184
```

参数：

| 参数 | 规则 |
|---|---|
| `page` | 必填或默认 1，正整数 |
| `page_size` | 必填或默认 20，1-100；UI 只提供 10/20/50 |
| `snapshot` | 首次可省略；后续必须原样回传，严格解析为大于等于 0 的十进制整数 |

首次省略 snapshot 时，服务端读取当前组织 `last_order_sequence` 作为快照。

响应：

```json
{
  "orders": [],
  "page": 3,
  "page_size": 20,
  "total_items": 347,
  "total_pages": 18,
  "snapshot": "184",
  "newer_count": 2
}
```

查询边界：

```sql
WHERE organization_id = $1
  AND order_sequence <= $snapshot
ORDER BY order_sequence DESC
LIMIT $page_size OFFSET (($page - 1) * $page_size)
```

错误：

- 非法 page：`400 invalid_order_page`。
- 非法 page_size：`400 invalid_order_page_size`。
- 非法 snapshot：`400 invalid_order_snapshot`。
- 非空数据集请求超过最后一页：`400 order_page_out_of_range`，响应附带 `total_pages`。
- 空数据集只允许 page=1，并返回 `total_pages=0`。

`newer_count` 只统计 `order_sequence > snapshot`，供 UI 提示，不自动改变当前快照。

### 8.3 实时待处理页

```http
GET /api/customer/orders/attention?page=1&page_size=5
```

响应：

```json
{
  "orders": [],
  "page": 1,
  "page_size": 5,
  "total_items": 7,
  "total_pages": 2,
  "latest_order_sequence": "184"
}
```

该列表不使用 snapshot，因为它的目标就是反映实时状态。刷新时保持请求页码；若页码因队列缩短而越界，服务端返回总页数，前端只重试一次新的最后一页。

### 8.4 可见订单批量刷新

```http
GET /api/customer/orders/statuses?ids=cus_x,cus_y
```

规则：

- 最多 50 个订单号。
- 去重后为空、格式非法或超过上限返回 400。
- 只返回当前组织拥有的订单；任一 ID 不属于当前组织时按 404 处理，不返回部分结果，避免枚举。
- 响应顺序与去重后的请求顺序一致。
- 返回完整、已 hydrate 的订单对象，以及 `attention_total`、`latest_order_sequence`。

该接口替代当前浏览器对每笔订单逐个请求详情的 N+1 轮询。

## 9. Repository 与服务端结构

新增或拆分职责：

- `ListPickupOrderHistory(...)`
- `ListAttentionPickupOrders(...)`
- `PickupOrdersByPublicIDs(...)`
- `parseOrderHistoryParams(...)`
- `orderNeedsAttention(...)` 测试语义
- 复用 `hydratePickupOrderStatus(...)`，只 hydrate 当前页或指定 ID，不 hydrate 全组织历史。

建议提取订单基础 SELECT 和 Scan，避免以下入口各复制字段：

- 单订单详情。
- legacy cursor 列表。
- 历史页。
- 待处理页。
- 批量状态刷新。

提取只服务真实重复 SQL，不改状态机、不重构无关 repository。

## 10. 前端状态模型

废弃一个数组同时承担两个页面的做法。

```js
const attentionOrders = {
  items: [], page: 1, pageSize: 5, totalItems: 0, totalPages: 0
};

const orderHistory = {
  items: [], page: 1, pageSize: 20, totalItems: 0, totalPages: 0,
  snapshot: '', newerCount: 0
};
```

渲染职责拆分：

- `renderAttentionOrders()` 只写 `#manual-order-list`。
- `renderOrderHistory()` 只写 `#order-rows`。
- `renderOrderPager()` 是纯 DOM 组件，接收 page/totalPages，不读全局订单数组。
- `renderDashboardSummary()` 只更新余额、商品、策略和时间，不重置任何订单页状态。

请求并发保护：

- 每类列表独立 `AbortController` 或 generation id。
- 后发请求获胜，旧响应不得覆盖新页。
- 翻页期间保留现有内容并显示局部 loading，不清空整个工作区。
- API 失败保留上一版数据和当前页，只在区块内显示错误与重试。

## 11. 刷新协调器

删除并合并当前两套订单轮询：

- reservation dashboard 3 秒整页刷新。
- Hub push 对每个订单逐个详情刷新。

统一规则：

1. `document.hidden` 时暂停。
2. 「预定提货」可见时：每 3 秒刷新当前 attention 页，单次最多 5 笔。
3. 「订单与余额」可见时：每 3 秒通过 statuses 批量刷新当前历史页内仍可能变化的订单。
4. 其他 Tab：不做订单详情轮询；只在用户动作完成后定向刷新计数。
5. 创建、取消、推送、检查 401 完成后，立即刷新受影响订单和 attention 页，不调用完整 `load()`。
6. 同一时刻最多一个订单刷新请求；失败使用 3/6/12/24/30 秒退避。
7. 401 停止轮询并回到登录流程；429/5xx 保留页面并重试；4xx 契约错误停止自动重试。
8. 任何自动刷新都不得修改 history 的 page/pageSize/snapshot、用户跳页输入、滚动位置和焦点。

## 12. Dashboard 兼容

本次不立即删除 dashboard 响应中的最近 20 笔订单和账本，避免破坏未知消费者。

新客户页面：

- 首屏可以把 dashboard.orders 当临时 skeleton 数据，但历史和待处理接口返回后必须分别接管。
- 3 秒轮询不再请求 dashboard。
- 顶部手动「刷新数据」可以刷新 dashboard summary，但不得隐式重置订单历史快照；订单区有自己的显式刷新入口。

后续确认没有外部消费者后，才能另开兼容变更讨论 dashboard payload 缩减。

## 13. 分页正确性

### 13.1 为什么不用 `created_at + public_id`

它能提供稳定排序，但不能严格定义「第一次打开列表时已经存在的订单集合」。并发写入可能使用相同或回拨的业务时间，直接页码 OFFSET 会发生成员漂移。

### 13.2 `order_sequence + snapshot` 保证什么

- 新订单序号一定大于当前钱包 `last_order_sequence`。
- 用户第一次打开历史时记住 snapshot。
- 后续所有页只查询 `order_sequence <= snapshot`。
- 并发新增订单不会进入该快照，所以不会挤动旧页。
- 状态更新不改变 `order_sequence`，所以订单不会换页。

### 13.3 不保证什么

- 快照不保存订单字段旧值；状态、实扣、释放、Hub 和售后进度继续显示最新值。
- 数据库管理员直接删除历史订单会改变 total。产品当前没有删除入口，实施不为未定义的删除语义制造复杂补丁。

## 14. 测试计划

只做与本变更直接相关的定向测试，不执行无关全仓回归。

### 14.1 单元测试

- page/page_size/snapshot 严格解析。
- legacy cursor 合法往返与非法 400。
- 页码窗口：1 页、少量页、大量页、首尾和中间页。
- attention 状态向量，覆盖全部订单、Hub、aftercare 状态。
- statuses ID 去重、顺序、数量上限。

### 14.2 PostgreSQL 集成测试

- 迁移按组织、按创建时间正确回填 sequence。
- 多 goroutine 同组织并发建单，sequence 唯一且单调。
- 不同组织互不影响。
- 幂等重放返回原订单，不增加钱包 sequence。
- 建单事务回滚时 sequence 也回滚。
- 先取历史第 1 页 snapshot，再并发创建新订单，继续翻页无重复、无漏单，新订单只计入 newer_count。
- 过期取消订单仍在历史页。
- Hub `pushing/verifying/retryable/partial` 进入 attention。
- aftercare `pending/manual` 进入 attention。
- 全部成功且无售后待办的完成订单退出 attention，但仍在 history。
- 跨租户 history/attention/statuses 均不能读取他人订单。

### 14.3 HTTP 与 UI 契约测试

- 三个新路由、参数错误码和响应字段。
- OpenAPI 与实际 handler 对齐。
- 页面不再依赖 `orders-more` 追加模型。
- dashboard render 不再重置订单页状态。
- 预定提货和历史使用不同 DOM 渲染函数。
- 自动刷新只发一个有界订单请求，不产生逐订单 N+1。

### 14.4 性能门禁

- 以至少 10,000 笔单组织数据执行 history 第 1/中间/最后页 EXPLAIN。
- attention 数据覆盖 100 笔主状态待处理、Hub 待处理和售后待处理。
- page_size=20 的 history 和 page_size=5 的 attention 在测试环境 p95 目标小于 100 ms。
- 轮询不得调用完整 dashboard，也不得按订单数线性增加 HTTP 请求。

## 15. 实施 Plan

### Phase 1：数据库不变量

- [x] 新增 migration 056。
- [x] 回填 order_sequence 和 wallet last_order_sequence。
- [x] 增加 trigger、正数约束和组织唯一索引。
- [x] 把 migration 056 加入 `requiredSupplyMigrations`。
- [x] 增加 required schema 的字段、已验证约束、有效且就绪索引、启用 trigger 校验。
- [x] 编写历史回填、事务回滚、跨组织和并发序号 PostgreSQL 定向测试。
- [ ] 在配置 `CODEXFLOW_TEST_DATABASE_URL` 的 PostgreSQL 环境执行上述测试。

完成门禁：所有订单 sequence 非空、每组织唯一；旧应用代码不传 sequence 仍可建单。

### Phase 2：Repository 与 API

- [x] 提取订单基础查询与 scan helper。
- [x] 实现稳定 history 页。
- [x] 实现 attention 页及统一状态口径。
- [x] 实现 statuses 批量刷新。
- [x] 严格解析新参数和 legacy cursor/limit。
- [x] 注册路由并更新 OpenAPI、客户 API 文档。
- [x] 完成 snapshot、跨租户和状态矩阵测试代码；非数据库用例已通过。

完成门禁：并发新增时跨页无重复/漏单；所有非法参数明确 400；旧合法 cursor 客户端不受影响。

### Phase 3：客户页面

- [x] 拆分 attentionOrders 与 orderHistory 状态。
- [x] 拆分预定卡片和历史表渲染。
- [x] 实现数字分页、首尾页、页码输入跳转、每页条数。
- [x] 移除订单「加载更多」追加行为。
- [x] 实现「有 N 笔新订单」而不是自动跳回首页。
- [x] 用刷新协调器替换 dashboard 整页轮询和订单 N+1 轮询。
- [x] 创建/取消/推送/401 检查改为定向刷新。
- [x] 更新计数和 badge 口径。

完成门禁：用户停留第 N 页超过两个刷新周期后，页码、快照、焦点和滚动位置不变。

### Phase 4：审计与上线准备

- [x] 对照本文逐项需求对账。
- [x] 做代码审计，重点检查租户边界、状态遗漏、请求竞态和迁移回滚。
- [x] 执行定向单元、UI 契约、客户页 JavaScript 语法和 OpenAPI 解析验证。
- [ ] 执行 PostgreSQL 集成测试；当前因未配置 `CODEXFLOW_TEST_DATABASE_URL` 明确跳过。
- [ ] 在测试环境执行迁移计时和 EXPLAIN。
- [x] 更新 UI 规格中 cursor + 加载更多的旧描述。
- [x] 记录部署、应用回滚和遗留 schema 策略。

## 16. 验收标准

| 编号 | 验收条件 |
|---|---|
| AC-01 | 组织有 125 笔订单时，可直接输入 7 跳到第 7 页并看到对应历史订单。 |
| AC-02 | 用户停留第 4 页期间新增 3 笔订单，当前页不换页、不重复、不漏单，并出现新订单提示。 |
| AC-03 | 点击新订单提示后回到新 snapshot 的第 1 页，新订单可见。 |
| AC-04 | 预定提货默认最多渲染 5 张卡，历史总量不会继续拉长该区块。 |
| AC-05 | 超时取消订单从待处理队列退出，但仍可在全部历史中找到。 |
| AC-06 | 主订单已完成但 Hub 正在推送时，订单仍出现在待处理队列。 |
| AC-07 | 主订单已完成但 401 售后为 pending/manual 时，订单仍出现在待处理队列。 |
| AC-08 | Hub 和售后全部结束后，完成订单退出待处理队列但保留历史。 |
| AC-09 | 3 秒刷新不调用完整 dashboard，不重置历史 snapshot/page/page_size。 |
| AC-10 | 当前页 20 笔动态订单只产生 1 个批量刷新请求，不产生 20 个详情请求。 |
| AC-11 | 非法 page/page_size/snapshot/cursor 返回 400，不静默回第一页。 |
| AC-12 | 任意 history/attention/statuses 请求都不能读取其他组织订单。 |
| AC-13 | 应用回滚到旧版本后，数据库 trigger 仍为新订单生成 sequence。 |
| AC-14 | migration 失败时整笔回滚，不留下 NULL sequence 或半建索引。 |

## 17. 风险与处理

| 风险 | 处理 |
|---|---|
| migration 回填或建索引阻塞写入 | 当前 runner 不支持 concurrently；先在同规模测试库计时，超窗口则停止并拆迁移机制。 |
| attention SQL 与 Go 聚合状态漂移 | 共用状态测试向量；新增状态时测试必须失败并要求分类。 |
| 自动刷新覆盖用户翻页结果 | 独立 generation/AbortController；后发请求获胜；自动刷新不写分页状态。 |
| history OFFSET 在极深页变慢 | 组织序号索引 + 10k 数据 EXPLAIN；达到真实阈值后再考虑锚点缓存，不提前复杂化。 |
| 旧应用未写 sequence | DB trigger 兜底，应用回滚兼容。 |
| 新订单提示长期不处理 | newer_count 仅提示；显式刷新才换 snapshot，不破坏当前阅读。 |
| 待处理页动态缩短导致越界 | 返回 total_pages，前端最多重试一次最后一页，防止循环。 |

## 18. 回滚

应用回滚：

- 可以回滚到仍使用 legacy cursor/dashboard 的旧应用。
- migration 056 为增量字段、trigger 和索引，旧代码可继续运行。
- 回滚应用时不删除 sequence 数据和 trigger。

数据库回滚：

- migration 执行失败由同一事务自动回滚。
- migration 成功后不做即时 drop 回滚，因为删除 trigger 会使旧/新混跑时出现 NULL sequence。
- 如最终放弃功能，先部署停止读取新字段但仍保留 trigger 的版本，确认没有依赖后再单独提交清理 migration。

## 19. 需求对账

| 用户要求 | 方案落点 | 状态 |
|---|---|---|
| 超过 20 单后旧订单仍可查看 | 全部历史页 + total_pages + 直接跳页 | 已实现 |
| 不要只用上一页/下一页 | 数字页码 + 首尾 + 输入跳页 | 已实现 |
| 仪表盘会刷新，不能打断查看 | snapshot + 独立刷新协调器 | 已实现 |
| 页面不能一直向下延伸 | attention 每页 5，history 每页固定数量，不追加 | 已实现 |
| 过期订单可在订单与余额查看 | cancelled/timeout 保留在 history | 已实现 |
| 方案必须完整而非泛泛而谈 | DB、API、状态、UI、刷新、测试、上线和回滚均已定义 | 已实现；数据库环境门禁待执行 |

## 20. 实施后验证记录与剩余门禁

已通过：

- 分页参数、snapshot、批量 ID、状态向量和 schema/migration 契约定向测试。
- 客户页稳定分页/刷新协调器 UI 契约与内联 JavaScript 语法检查。
- OpenAPI YAML 解析：`3.0.3`，33 个 path，33 个 schema。
- `git diff --check`，无空白错误。

剩余上线门禁：

- [ ] 配置隔离的 `CODEXFLOW_TEST_DATABASE_URL`，执行 migration 056 回填、事务回滚、并发序号、attention 和 required schema 集成测试。
- [ ] 使用接近生产分布的至少 10,000 笔单组织数据执行迁移计时及 history 第 1/中间/最后页 `EXPLAIN (ANALYZE, BUFFERS)`。
- [ ] 记录测试环境锁等待、索引状态、约束验证状态、trigger 启用状态和回滚演练结果；不满足维护窗口时停止上线。

本次边界保持不变：账本流水继续使用现有 cursor，不把账本 sequence 扩入本次改动。
