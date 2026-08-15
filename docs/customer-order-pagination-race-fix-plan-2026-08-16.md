# 客户订单分页竞态修复方案

日期：2026-08-16

目标分支：`codex/customer-order-stable-pagination`

关联 PR：`#100`

## 1. 目标

修复订单分页实现中的浏览器异步逻辑竞态，同时保持现有数据库分页、订单写操作和多 Hub 执行语义不变。

本次处理四类问题：

1. 用户翻页请求尚未完成时，后台轮询可能读取旧页并以更高 generation 覆盖用户结果。
2. 已被新请求取代的旧请求失败后仍会传播错误，污染新页面或轮询状态。
3. 同一订单多个并发动作共用普通 `Set`，任一动作结束都会提前释放订单级渲染保护。
4. Sub2 重复下载使用请求时刻作为 `exported_at`，并发请求跨秒后内容 SHA 不稳定。

## 2. 已审计结论

### 2.1 数据库链路

- migration 056 使用 `customer_wallets` 组织钱包行作为序号分配串行点。
- `last_order_sequence + 1` 与订单插入位于同一事务，事务失败时序号一并回滚。
- 历史分页使用组织内唯一 `order_sequence`、固定 `snapshot` 和确定性降序排序。
- 本次不增加应用级全局锁，不修改数据库分页模型。

### 2.2 浏览器链路

- JavaScript 单线程不能避免异步完成顺序竞态。
- `AbortController` 只能减少无效工作，不能作为正确性的唯一保证。
- 正确性必须由视图令牌控制：旧请求无论成功、失败或被取消，都不得写入当前状态。

## 3. 核心不变量

### INV-01 请求写权限

只有同时匹配当前以下字段的请求，才有权写列表数据、分页元数据、loading 和错误状态：

```text
list + viewRevision + requestedPage + pageSize + snapshot
```

attention 没有 snapshot，但仍须匹配其余字段。

### INV-02 用户意图同步生效

用户点击页码、提交跳页、切换页大小或显式刷新时，必须在发出网络请求前同步增加 `viewRevision`。这样无论定时器回调在点击前还是点击后执行，都无法用旧视图结果覆盖用户意图。

### INV-03 请求页与已展示页分离

- `requestedPage`：当前有效前台请求的目标页。
- `page`：最后一次成功提交并展示的页。
- 请求成功后才能提交 `page`。
- 请求失败时保留原页面、原 snapshot 和原数据。

### INV-04 旧错误静默失效

当请求令牌已过期或请求因视图变化被 abort：

- 不显示错误；
- 不清除新请求的 loading；
- 不增加轮询失败次数；
- 不停止轮询；
- 不安排属于旧视图的新定时器。

### INV-05 后台刷新不得控制历史分页

历史页后台刷新只允许批量读取当前可见订单的状态。它不得修改 history 的 `page`、`pageSize` 或 `snapshot`，也不得重新调用历史分页加载器。

状态请求启动时捕获 history 视图令牌；令牌变化后整包响应丢弃，包括 `orders`、`attention_total` 和 `latest_order_sequence`，不能只按仍可见的订单 ID 部分合并。

### INV-06 attention 动态越界例外

attention 是动态工作队列。当前页因订单完成而越界时，只有当前有效请求可以依据服务端 `total_pages` 自动跳转到最后一个有效页，并且最多重试一次。

该例外不适用于历史页。

### INV-07 写操作与读取取消隔离

推送、取消订单、检查 401、创建订单等写操作使用独立请求生命周期，不能被列表的 AbortController 取消。

写操作完成后：

- 使用返回订单定向合并可见状态；
- 刷新当前 attention 页；
- 历史页只通过批量 statuses 更新当前视图；
- 不隐式重置历史 page/pageSize/snapshot。

只有用户点击“刷新”或“新订单”提示等显式控件时，才能建立新的历史 snapshot 并回到第 1 页。

### INV-08 唯一调度拥有者

- 同一时刻最多保留一个订单刷新定时器。
- 前台列表请求进行时，同列表轮询跳过本轮。
- 只有当前视图请求的结束路径可以恢复 3 秒轮询。
- 列表 GET 必须有有界超时，避免请求永久挂起导致轮询永久暂停。

### INV-09 订单动作引用计数

订单动作使用：

```text
Map<orderID, Set<actionToken>>
```

- `beginOrderAction(orderID)` 创建并返回唯一 token。
- `endOrderAction(orderID, token)` 只移除对应 token。
- 仅当该订单最后一个 token 结束，且全局没有其他订单动作时，才恢复延迟渲染和轮询。
- 同一订单不同 Hub 推送可以并行，但任一动作提前完成都不能释放其他动作的保护。

## 4. 状态模型

attention 和 history 各自维护独立视图状态，禁止共用 generation：

```text
page                 最后成功展示页
requestedPage        当前前台目标页；空表示没有前台导航
requestedSnapshot    当前前台请求使用的 snapshot；仅 history
pageSize
snapshot             仅 history
viewRevision         用户视图意图版本
requestSequence      同一视图下的请求顺序
loadingOwner         当前有权清除 loading 的请求 token
navigationLoading    是否存在前台导航
controller           仅控制该列表的只读请求
statusController     仅控制 history statuses 请求
```

请求 token 至少包含：

```text
kind                 navigation | fallback | poll | mutation | statuses
viewRevision
requestSequence
page
pageSize
snapshot
```

令牌校验必须在以下位置执行：

1. 网络成功后、解析响应前后。
2. 写入列表和分页元数据前。
3. catch 中显示或传播错误前。
4. finally 中清除 loading 和恢复轮询前。

## 5. 请求行为

### 5.1 attention 前台导航

1. 同步增加 `viewRevision` 并设置 `requestedPage`。
2. abort 旧 attention 只读请求。
3. 创建新 token，保留当前列表内容并显示局部 loading。
4. 成功且 token 当前：提交 payload、`page=requestedPage`、清除错误。
5. 当前请求返回越界：按服务端 `total_pages` 最多回退一次。
6. 失败且 token 当前：保留原页和原数据，显示区块错误。
7. 当前 token 的 finally 清理 loading，并恢复轮询。

### 5.2 attention 后台轮询

1. 若前台导航或订单写操作正在进行，跳过本轮。
2. 捕获当前已提交 page/pageSize/viewRevision。
3. 响应仅在 token 仍当前时替换当前 attention 页。
4. 过期、abort 或 stale 错误视为无操作，不进入失败退避。

### 5.3 history 前台导航

与 attention 导航使用同样的令牌规则，但：

- 普通翻页必须沿用当前 snapshot。
- 页大小变化、显式刷新和“新订单”按钮建立新 snapshot，并请求第 1 页。
- 后台代码不得触发这三类变化。

### 5.4 history statuses 轮询

1. 捕获当前 history view token 和当前页订单 ID。
2. 请求期间允许用户翻页。
3. 返回时若 view token 变化，整包丢弃。
4. token 未变化时合并订单状态，并更新该响应携带的计数元数据。

## 6. Sub2 下载稳定性

重复下载的 `exported_at` 使用订单稳定交付时刻 `delivery.TakenAt`，不能使用请求处理时的 `time.Now()`。

- 未发生凭证变化时，重复下载跨秒、并发调用的内容和 SHA 必须一致。
- 401 重授权导致凭证内容变化时，payload 和 SHA 可以变化；稳定时间戳不会掩盖真实凭证变化。

## 7. 确定性测试矩阵

禁止使用固定 sleep 猜测时序。测试使用可控 deferred promise、请求屏障或服务端测试同步点。

### UI-RACE-01 前台翻页优先

1. attention 第 2 页请求挂起。
2. 触发后台第 1 页轮询。
3. 任意顺序释放两个响应。
4. 最终必须展示第 2 页，旧轮询不得写状态或错误。

### UI-RACE-02 旧错误失效

1. 旧请求挂起。
2. 新请求成功提交。
3. 旧请求返回 400、500 或 AbortError。
4. 页面不得出现旧错误，轮询失败次数不得增加。

### UI-RACE-03 快速连续导航

依次请求第 2、3、4 页并乱序完成，只有第 4 页可以提交；只有第 4 页请求可以清除 loading 和恢复轮询。

### UI-RACE-04 statuses 视图隔离

第 1 页 statuses 请求挂起期间切换到第 2 页，旧响应中的订单和计数元数据全部不得应用。

### UI-RACE-05 动作 token

同一订单同时启动两个 Hub 推送，先完成一个后订单仍处于动作保护；第二个完成后才允许恢复渲染和轮询。

### UI-RACE-06 attention 越界

当前第 3 页缩减为 2 页时只回退一次第 2 页；回退过程中新的用户导航必须使该回退失效。

### DOWNLOAD-RACE-01 跨秒稳定 SHA

重复并发下载即使跨越系统秒边界，未旋转凭证时所有 SHA 必须一致。

## 8. 实施顺序

1. 先新增可独立测试的视图令牌和订单动作协调逻辑。
2. 替换 attention/history loader、轮询和 mutation 后刷新调用。
3. 修复下载 `exported_at`。
4. 增加确定性竞态测试和跨秒下载测试。
5. 执行定向测试、完整普通测试和 PostgreSQL 集成测试。
6. 最终按本文件逐条审计 INV-01 至 INV-09。

## 9. 非目标

- 不修改多 Hub 推送目标选择和后端逐 Hub 执行语义。
- 不修改 401 重授权、凭证复用和补池水位公式。
- 不重构订单数据库状态机。
- 不用固定延时、全局互斥锁或禁止所有并发操作掩盖竞态。

## 10. 完成门禁

- [x] INV-01 至 INV-09 均有实现或测试证据。
- [x] 用户翻页不会被轮询、mutation 刷新或旧错误覆盖。
- [x] history 后台刷新永不修改 page/pageSize/snapshot。
- [x] 同订单并发动作不会提前释放保护。
- [x] 重复 Sub2 下载使用稳定交付时间，且 R-DELIV-15 已增加时间戳与 SHA 断言。
- [x] 未改变数据库序号和多 Hub 执行链路。
- [x] 本次未产生或修改无关文件；工作区原有未跟踪 `dist/` 保持不动。

## 11. 实施结果与验证

### 11.1 最终实现

- attention/history 使用独立 `viewRevision`、请求序号、请求页和 AbortController。
- 前台导航同步使旧轮询失效；attention 旧读会被取消，history statuses 同时取消并由视图令牌兜底。
- stale 成功、错误和 `finally` 均无权写入新视图或清除新请求 loading。
- history 后台只调用 statuses，不再隐式加载历史列表或重置 snapshot。
- statuses 跨列表合并额外校验 attention 请求序号和可见订单 ID，不能覆盖更新的 attention 列表。
- 写操作开始前已发出的 poll 在返回时失去写权限；mutation 刷新全部结束后才释放动作 token。
- 订单动作使用 `Map<orderID, Set<actionToken>>`；取消、逐 Hub 推送、401 检查和下单均纳入生命周期。
- Sub2 `exported_at` 固定为 `delivery.TakenAt`，不再使用下载请求时刻。

### 11.2 已通过

```text
go test ./... -run '^TestCustomerPortal' -count=1
go test ./... -run '^TestNormalizePickupSub2ArtifactStripsOrderMetadata$' -count=1
go test -short ./... -count=1
go test ./... -count=1
git diff --check
```

其中生产 attention loader 的 Node 测试使用可控 Promise，并在 Abort 被忽略的条件下验证旧轮询、连续跳页、旧错误、动作中轮询和越界回退竞态。

### 11.3 环境限制与既有问题

- R-DELIV-15 在本机因未配置 `CODEXFLOW_TEST_DATABASE_URL` 而跳过；测试实现和稳定时间戳断言已完成，需由 PostgreSQL CI 执行真实路径。
- `go vet ./...` 报告既有文件 `customer_retail_401_race_test.go:478` 复制 `atomic.Int32`；该文件不在本次改动中，本次未顺手修改。
