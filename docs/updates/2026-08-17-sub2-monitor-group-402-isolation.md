# Sub2API 监控分组 402 隔离

## 目标

客户的 Sub2API 连接保存了“爆炸车专用监控分组”后，后台状态 worker 会按约一分钟一次的 projection 周期检查该分组。分组内任一账号明确报告 HTTP 402 / `payment_required` 时，系统按完整、规范化的 `workspace_id` 找到该分组内的全部同 Workspace 账号，并只移除它们与监控分组的成员关系。

该流程不会删除 Sub2API 账号实体，不会修改账号所属的其他业务分组，也不会清理客户自己的其他分组、本地库存或订单数据。

## 远端调用顺序

1. `GET /api/v1/admin/groups/{monitor_group_id}`：确认分组带有 `teambug-monitor-group` marker，并属于当前 TeamBug Hub 连接。
2. `GET /api/v1/admin/accounts?...&group={monitor_group_id}`：只读取监控分组账号；只有成功响应中的账号级 402 才能形成候选，管理 API 自身返回 402 不算账号故障。
3. `GET /api/v1/admin/accounts/{account_id}`：逐个读取当前权威 `workspace_id`、状态和 `group_ids`。详情必须仍报告账号级 402，并确认账号当前确实属于监控分组；列表中的过期 402 不会误删已恢复账号。
4. `PUT /api/v1/admin/accounts/{account_id}`：提交 `{"group_ids":[保留的其他分组 ID]}`。账号只属于监控组时提交空数组 `[]`，仍不调用 DELETE。
5. 再次 GET 详情：确认监控组 ID 已移除，且其他分组 ID 完全未变。

所有请求继续使用客户保存的 Sub2 管理员 API Key，通过 `x-api-key` 发送，不使用管理员邮箱、密码或登录 Token。

PUT 前会再次读取账号详情；如果 Hub 返回 `ETag`，请求会带 `If-Match`，并发版本冲突直接失败留给下一轮，避免用旧分组快照覆盖新配置。没有 ETag 的旧版 Hub 也会使用最新快照合并已观察到的业务组，读回校验不一致时 fail closed。

## Fail closed

以下情况不会执行 PUT：

- 未保存 `monitor_group_id`；
- 分组 marker 或当前 Hub 连接归属无法确认；
- 账号详情缺少 `group_ids` / `groups`；
- Workspace 缺失或详情与列表身份不一致；
- 分组列表、账号详情或验证请求失败；
- 402 来自管理 API 响应，而不是成功列表中的账号状态。

PUT 后读回不一致会作为不确定结果返回。后台本轮只记录脱敏错误，下一次 projection 周期重新读取并重试，不会退化成账号级 DELETE。

## 调度边界

- 自动清理只接入 `ProcessCustomerHubStatusRound` 的后台定时 worker。
- 使用已有 projection 周期限制为约每分钟一次，不随 5 秒 worker tick 重复全量扫描。
- 客户手动点击 Hub 状态刷新仍保持只读，不触发此清理。
- Sub2 workspace probe 的 after-kill 钩子也复用同一隔离动作，但必须先在监控组详情中确认账号级 402；业务分组账号的 402 不会借此删除监控组成员。
- 不依赖 `CODEXFLOW_HUB_WORKSPACE_PROBE_KILL`；该开关继续只控制原有 workspace probe kill 流程。
- 无数据库迁移、无新增环境变量。

## 回归覆盖

- 同 Workspace 的多个监控组账号全部移出；
- 其他 Workspace 不变；
- `[业务组 A, 监控组, 业务组 B]` 只更新为 `[业务组 A, 业务组 B]`；
- 只属于监控组的账号更新为 `group_ids: []`；
- 上游忽略 `group` 过滤时，业务组账号仍不会被修改；
- 缺 marker、缺 membership、管理 API 402 均 fail closed；
- 重复执行幂等；
- 测试服务拒绝并断言没有任何账号级 DELETE。

验证命令：

```powershell
go test ./... -run "TestReconcileSub2MonitorGroup402" -count=1
go test ./... -count=1
```
