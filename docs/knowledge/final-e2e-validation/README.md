# 最终供货—购买—重新授权兜底验收

> 开始时间：2026-08-12  
> 工作分支：`fix/final-e2e-validation`  
> 工作树：`E:\project\teambug-wt-final-validation`  
> 测试边界：应用、PostgreSQL、Redis 与压测均在提链服务器；本机 PostgreSQL 不参与。

## 目标

1. 将 `finished-sub2-81a180e5-551.json` 作为首供数据，验证上传、异步入库、去重、TTL 锚点、十分钟货架分桶、到期不可售和客户购买/下载。
2. 将 `finished-sub2-81a180e5-553.json` 作为同 workspace、同 email 重新授权后的最新全量数据，验证 credential revision 更新、历史 unit/TTL 不变、客户重新获取和 Hub/自动补池传播。
3. 验证全量与非全量重推、幂等重试、并发上传和逐条失败隔离。
4. 在受控递增负载下监控 HTTP、批次、PostgreSQL、Redis、客户购买延迟和错误率。
5. 每个结论必须区分：代码推断、隔离远程实测、生产 canary；不得把跳过的集成测试写成通过。

## 安全与数据处理

- 两份原始 JSON 是只读敏感输入，不复制到仓库、不提交 Git。
- 运行日志只记录文件 SHA-256、条数、批次 ID、状态计数、耗时、HTTP 状态和脱敏 identity 摘要。
- 禁止记录 access token、refresh token、id token、API Key、密码、Cookie 或完整 account JSON。
- 原始数据已过期，不能直接进入生产 `team_1h` 可售库存；先在提链服务器隔离数据库、隔离 Redis 前缀和独立端口验证。生产只允许不会把过期凭据交付给真实客户的 canary。
- 测试完成后保留脱敏证据，删除远端原始文件、临时凭据和临时 Redis 前缀；隔离数据库按最终审计需要决定快照或删除。

## 环境拓扑

```text
本机只读原始 JSON
  -> SCP 到提链服务器受限临时目录（0600）
  -> 隔离 Codex Flow 进程（127.0.0.1:独立端口）
       -> 提链 PostgreSQL 容器中的独立测试数据库
       -> 提链 Redis 的独立 key prefix
  -> 远端 HTTP/API/UI/压测
  -> 脱敏结果回写本知识库
```

## 验收不变量

- identity：唯一键为 `(workspace_id, lower(trim(email)))`。
- 首供：每个新 identity 只有一个未 retired unit；同 WS 多邮箱共享首传 TTL 锚点。
- 重授权：凭据指纹变化产生 `updated`，active revision 切换；identity、unit、`expires_at` 不变。
- 幂等：同 Idempotency-Key + 同 payload 返回原批次；同 key + 不同 payload 返回 `409`。
- 分桶：客户仅看到剩余不少于 10 分钟的 10 分钟墙钟桶；选桶购买不能跨桶或超卖。
- 到期：`expires_at <= now()` 不可报价、不可分配；worker 不得交付过期 unit。
- 购买：同一 unit 不可交付给两个客户；扣款、释放和交付守恒。
- 令牌：历史 artifact 是否更新必须由实测证明；不得把 active revision 更新误写成历史订单已刷新。
- 自动补池：只有全局 gate、客户 Hub gate、策略 live gate 同时开启才允许外部推送；重试不得重复购买或重复扣款。
- 凭据重推：供货 `updated` 后刷新已有 warranty——Sub2 **Apply**；CPA **同名完整 POST**（CLIProxy 官方覆盖）；与补池买新货解耦；见 `docs/customer-hub-push-scheme.md` §6.1。

## 文档索引

- `development-fix-plan.md`：**详细开发 / 修复 / 合入 / canary 执行计划**（Agent 模式主计划；含全量知识库审计索引）。
- `run-log.md`：逐步时间线、命令目的、结果与证据。
- `findings.md`：问题、严重度、复现、根因、修复和回归状态（F-001…F-006）。
- `acceptance-matrix.md`：551/553、UI、TTL、分桶、压测、售后和自动补池逐项结论。
- 本地忽略文件 `cases/final-e2e-validation/assessment.state.json`：当前权威状态，不包含秘密。

## 关联知识库（审计快捷入口）

完整路径表见 [development-fix-plan.md §0](development-fix-plan.md)。摘要：

| 主题 | 入口 |
|---|---|
| 身份 / TTL / teampro | `docs/knowledge/supply-identity-ttl/` |
| 并行 NDJSON 入库 | `docs/knowledge/supply-parallel-ingest/` |
| Admin / Supplier / 履约契约 | `docs/admin-operations-api.md`、`docs/supplier-api.md`、`docs/supply-upload-and-delivery.md` |
| Hub 推送 | `docs/customer-hub-push-scheme.md` |
| 客户状态机 | `docs/customer-api-and-state-machine.md` |

## 当前分支状态

- 功能修复：`690d8f7`；清理：`c6c8987`；race/审计：`ab16ed6`；已 merge `origin/main`（含 parallel-delivery）。
- Phase D：已合入 `main`（PR #14 / `a7cc2d7`）。
- Phase E/F（生产 canary、F-006 观测性、teampro 长尾）**未完工**。
