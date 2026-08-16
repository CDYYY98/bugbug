# PR #102 Hub 用量与供给预测审计报告

## 1. 审计基线

- PR：`#102 feat(customer): add Hub usage and supply forecast curves`
- PR 原始提交：`9782f3f073be584cbc846a5caef3de55cff37bec`
- 最新远端 `main`：`2eac7c5`
- 合并前提：保留 PR #100 的稳定订单分页与轮询协调；保留 PR #101 的 Sub2 代理故障转移。
- 发布边界：本次只修正并更新 PR，不合并到 `main`，不直接部署生产。

## 2. 阻断结论

PR #102 原始版本不可合并。除基线冲突外，存在自动补池阻断、容量数据不完整时误购、线上策略投影缺失、多 Hub 前端聚合错误和 PostgreSQL 写放大风险。修复后必须重新运行普通测试和 PostgreSQL 集成测试。

## 3. 审计发现与修复要求

### P1-1：最新 main 冲突可能覆盖既有关键逻辑

- `customer_auto_replenish_executor.go` 同时修改了预测判断和 PR #101 的代理故障转移。
- `templates/customer.html` 同时修改了曲线展示和 PR #100 的稳定分页、后台轮询。
- 迁移编号 `059_customer_hub_forecast.sql` 与 main 已有 `059_agent_deduct.sql` 冲突。

修复要求：组合而非二选一；预测逻辑必须运行在代理健康检查之后；前端只保留稳定分页状态机；预测迁移顺延到 `060`。

### P1-2：自动补池 worker 错用只读容量采样

live worker 调用了不会补建监控组的 `snapshotSub2CapacityForStatus`，导致旧 Sub2 Hub 在没有 `monitor_group_id` 时被永久阻断。代码中已存在 `snapshotSub2CapacityForWorker`，但没有调用。

修复要求：live worker 使用 worker 专用采样；预览和状态采样继续保持只读；增加旧连接补建监控组的回归测试。

### P1-3：不完整容量数据可能触发真实购买

`customerHubCapacityDataIncomplete` 和 `customerHubCapacityRequiredForPolicy` 已定义但未接入购买前判断。缺失有效期的账号可能被排除后形成偏低水位，继而进入报价、锁款和补池运行创建。

修复要求：依赖 ETA/预计中断的策略在容量或有效期数据不完整时 fail closed；纯定时策略保持原有语义；预览与 live worker 使用同一判定。

### P1-4：线上状态未应用自动补池策略

状态采样保存的是裸供给曲线，`applyCustomerHubSupplyPolicy` 仅用于本地预览。状态 SQL 又只把设置关联到主 `hub_connection_id`，次级已选 Hub 无法得到同一组织策略。

修复要求：按组织读取一次完整设置，再按 `target_hub_ids` 判断每个 Hub 是否属于已选目标；对已选 Hub 应用低水位、目标水位、积压和提前量；未选 Hub 不继承启用状态。

### P1-5：多 Hub 前端重复聚合和函数覆盖

PR 中后声明的 `renderHubStatus` 覆盖已有实现，并把所有 Hub 容量相加。共享同一批账号的多个 Hub 会重复计数，也可能隐藏最弱的次级 Hub。

修复要求：只保留一个状态入口；组织级容量、供给和曲线均取全部已选 Hub 中的最弱有效目标；缺失、近似或过期样本时不得显示为 0；不得恢复旧订单轮询。

### P1-6：PostgreSQL JSONB 高频重写

状态 worker 默认每 5 秒运行，每轮最多 50 个 Hub。PR 新增的 `supply_json` 最多 600 点、`usage_json` 最多 168 点，并在每次状态 UPSERT 时写入。`observed_at` 也处于索引中，持续更新会产生 WAL、TOAST、索引版本和 autovacuum 压力。

修复要求：

- 大曲线持久化频率不得高于每分钟一次，轻量状态采样可以保持原有间隔。
- 未到曲线持久化周期时复用数据库中的旧 JSON，不重新生成/重写 TOAST 值。
- 曲线持久化增加独立时间戳，目标选择查询不得依赖解析 JSON。
- 供给曲线持久化点数应限制在前端实际可用范围，并覆盖最大输入测试。
- 保留全局 sampler lease、每轮 50 个和并发 4 个的既有边界。

### P2-1：本地预览存在 DNS rebinding 边界缺口

本地预览只检查 `RemoteAddr` 是否为 loopback，没有校验请求 `Host`，也没有不可猜测的访问令牌。

修复要求：监听端只接受 loopback Host；启动时生成随机预览令牌并要求 API 请求携带；页面 bootstrap 自动带入令牌；快照继续保持脱敏。

### P2-2：Usage 新鲜度和“过去一小时”语义不准确

最后一个小时桶被直接当成当前小时，`ObservedAt` 使用请求时间，旧桶可能伪装成新数据；页面把当前自然小时的部分窗口标成过去一小时。

修复要求：根据最后桶时间判断 stale；公开明确的当前窗口开始和结束时间；UI 使用“当前小时”或实际分钟窗口，不宣称完整过去一小时。

### P2-3：OpenAPI 契约遗漏

`CustomerHubStatus` 新增 `usage`、`supply`，但 OpenAPI schema 未同步。

修复要求：补齐公开字段及嵌套结构，保持 nullable/required 语义与 Go JSON 契约一致，并增加契约测试。

## 4. PostgreSQL 容量判断

周期路径存在全局租约、并发 4、每轮 50 和 worker 独立连接池，因此没有无界连接风暴；状态表逻辑行数也保持每 Hub 一行。风险集中在大 JSONB 的重复 TOAST 写入、WAL、索引膨胀和 vacuum 延迟。

在缺少生产行数、WAL、表/TOAST 大小、autovacuum 和复制延迟指标时，不能宣称容量安全。代码侧必须先消除每 5 秒重写曲线，再以 50 Hub、最短状态间隔和最大曲线做 PostgreSQL soak 验证。

## 5. 当前验证

- Windows 本地 `go test ./... -count=1 -timeout 20m` 已通过，OpenAPI、页面 inline JavaScript 和本地只读预览 HTTP smoke 已通过。
- 本机未安装 CGO toolchain，`go test -race` 未执行。
- PostgreSQL 集成用例已补齐分钟内曲线复用、策略预览/live worker 不读取趋势等断言；本机未配置 `CODEXFLOW_TEST_DATABASE_URL`，这些用例明确跳过，等待隔离 PostgreSQL 环境执行。
- 本机 `go vet` 仍命中既有 `customer_retail_401_race_test.go` atomic noCopy 告警；该文件不在 PR #102 改动范围，普通测试和 CI 构建不受影响。

## 6. 验收清单

- [x] 本地集成分支已解决与最新 `main` 的内容冲突，PR #100、#101 行为测试继续通过。
- [x] 旧 Sub2 Hub 的 live worker 可补建监控组；只读入口不会写 Hub。
- [x] 不完整有效期数据不会触发 ETA/预计中断购买。
- [x] 同一批账号推送到多个已选 Hub 时只购买一批，容量与曲线取最弱目标。
- [x] 线上状态包含已应用策略的供给曲线，次级已选 Hub 使用同一组织策略。
- [ ] 曲线 JSON 每分钟最多持久化一次，状态高频采样不重写大 JSON。
- [x] 页面只保留一个 Hub 状态渲染入口，不恢复旧订单轮询或分页竞态。
- [x] 本地预览具备 Host 和随机令牌校验。
- [x] Usage 时间窗口文案与数据一致，并固定按北京时间判断当前小时。
- [x] OpenAPI 与公开 JSON 字段一致。
- [ ] 聚焦单测、普通测试和 PostgreSQL 集成测试全部通过。
