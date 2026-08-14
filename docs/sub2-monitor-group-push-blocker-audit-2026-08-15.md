# Sub2 监控分组阻断推送审计

> 日期：2026-08-15
>
> 范围：仅静态代码审计；未访问线上 Hub、数据库或日志，未修改生产代码。
>
> 关联变更：PR #64，功能提交 `661ab06`（`feat(hub): isolate Sub2 watermark in a dedicated monitor group`）。

## 结论

存在阻断风险。PR #64 将 Sub2 监控分组的创建/校验置于账号导入和水位读取的前置路径。目标 Hub 在创建分组时返回 HTTP 500 后，代码不会发起账号导入请求，并将该账号的推送操作记录为 `retryable`。

“建组请求未携带 `rate_multiplier`，目标 Sub2 将其按零值处理并返回 HTTP 500”是高概率外部根因，但不是本仓库能够独立证明的事实。仓库可直接证明的是：建组 body 确实未携带该字段，且不存在对 500 的补查/兼容处理。

## 已证实的执行链

```text
客户订单推送至 Sub2
  -> PushPickupOrderToHub
  -> RunSupplyImportBatch（同一 adapter 并发处理多个账号）
  -> CustomerHubHTTPAdapter.importSub2
  -> EnsureMonitorGroup
     -> GET /api/v1/admin/groups/all
     -> POST /api/v1/admin/groups（无已持久化的监控组时）
  -> POST /api/v1/admin/accounts/import/codex-session
```

`importSub2` 在构造并发送账号导入请求前调用 `EnsureMonitorGroup`。因此监控组创建失败会直接中断导入；账号 JSON 尚未发往 Sub2。

证据：

- `customer_hub_adapter.go:467-481`：校验/扁平化账号后，先执行 `EnsureMonitorGroup`，成功后才构造并发送导入请求。
- `customer_pickup_delivery.go:1159-1193`：订单推送使用 `RunSupplyImportBatch` 批量执行导入。
- `supply_adapter.go:92-120`：批量以多个 goroutine 并发调用同一个 adapter 的 `Import`。

CPA 不走 `importSub2` 分支，也不会调用 `EnsureMonitorGroup`，因此“CPA 仍可推送、Sub2 大面积停滞”与当前代码行为一致。

## 建组请求体与倍率缺口

当前建组请求固定发送：

```json
{
  "name": "【爆炸车】专用监控分组，不可删！后果自负！",
  "description": "...",
  "platform": "openai",
  "is_exclusive": false
}
```

证据：`customer_hub_monitor_group.go:200-207`。

该 body 没有 `rate_multiplier`。仓库中检索到的 `rate_multiplier: 1` 出现在账号对象的导出样例和协议登录脚本中，而非监控组创建契约。因此不能仅以这些账号对象样例推断分组字段的类型、默认值或合法范围；但它说明项目中已有“倍率应为 1”的已知数据形状。

需要由以下任一证据确认外部根因：

1. 目标 Sub2 的 groups 创建 API Schema 或服务端实现。
2. 一次成功创建监控组的脱敏请求/响应样本。
3. 对同一兼容环境分别携带和省略 `rate_multiplier` 的受控复验。

## HTTP 500 的处理缺口

`resolveMonitorGroup` 在创建请求后，只在 HTTP 409 或 HTTP 400 时重新拉取分组并按名称/marker 查找已存在的组。HTTP 500 不会触发补查，直接以 `sub2 create monitor group http_500 ...` 返回。

证据：`customer_hub_monitor_group.go:121-146`。

返回的错误不是 `ErrSupplyOperationUncertain`。批处理框架对所有其他导入错误统一标记为 `retryable`。

证据：`supply_adapter.go:103-118`。

这符合当前现象：失败账号持续重试，但不会进入账号导入请求，也不会因“结果未知”进入 `uncertain` 的远端对象核对流程。

## 并发放大风险

首次创建监控组时，同一个订单的多个账号可并发调用 `EnsureMonitorGroup`：

- 每个账号都会在 `importSub2` 内调用一次。
- 批处理 goroutine 共享同一个 `CustomerHubHTTPAdapter`。
- `EnsureMonitorGroup` 会读写共享的 `adapter.config.MonitorGroupID` 和 `MonitorGroupName`，但没有互斥或 singleflight 保护。

证据：

- `customer_hub_adapter.go:476-480`。
- `supply_adapter.go:92-120`。
- `customer_hub_monitor_group.go:71-89`。

影响：当 Hub 尚无 `monitor_group_id` 时，多个 goroutine 可能同时完成列表读取后并发 POST 同名分组。这会放大目标 Hub 的 500/冲突概率，并存在共享配置读写的数据竞争风险。即使单一请求的倍率兼容问题被修复，首批建组的并发控制仍应作为独立修复项处理。

## 水位路径的额外阻断

Sub2 水位快照同样会先调用 `EnsureMonitorGroup`。因此建组失败不仅阻断已有订单的账号导入，也会使依赖水位的自动补池判定为 `hub_capacity_unavailable`。

证据：

- `customer_hub_adapter.go:208-216`。
- `customer_auto_replenish_executor.go:120-123`。

## 测试覆盖缺口

现有测试覆盖了成功创建、复用带 marker 的组、名称冲突和缺少监控组时水位失败关闭，但没有覆盖：

1. POST 建组 body 包含非零 `rate_multiplier` 的契约。
2. POST 建组返回 HTTP 500 后的补查语义。
3. 多账号并发首次建组时只发起一次建组请求。
4. 监控组创建失败时，账号导入是否按预期降级或暂停。

证据：`customer_hub_monitor_group_test.go:49-154` 仅断言当前成功路径 body 的部分字段；未模拟 HTTP 500 或并发首建。

## 建议的最小修复与验收边界

本审计不实施修复。后续变更至少应明确并验证：

1. 分组创建的正式 Schema，尤其是 `rate_multiplier` 的字段类型和允许值；不得依据账号对象样例盲设。
2. 监控组确保逻辑的并发归并，保证每个 adapter/Hub 在首次初始化期间最多一个创建请求。
3. 500 的失败策略：是补查确认“已创建但响应失败”，还是让监控能力延后并避免阻断账号导入，必须有稳定错误语义与回滚策略。
4. 自动补池的水位失败策略，避免因监控组初始化失败造成无界重试或业务停摆。
5. 回归测试：成功建组、409、400、500 后已存在、500 后不存在、缺少倍率、并发首建、Sub2 导入继续/暂停的明确策略，以及 CPA 不回归。

## 审计边界

- 未读取生产数据库，因此未独立验证“59 个开启推送的 Sub2 Hub 中仅 1 个已持久化 `monitor_group_id`”。
- 未访问 `hubway.cc`、`sub.apipaths.com`、`www.linjsonapi.me`，未重放任何携带凭据的请求。
- 未运行测试；本次目标是静态审计与文档整理，且不对现有未提交工作区改动做验证或修改。
