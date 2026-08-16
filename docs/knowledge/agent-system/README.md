# BugTeam 代理制度知识库

本目录是 BugTeam（爆炸车 Team 补货运营台）**多级代理 / 费率差充值 / 邀请码封闭注册 / CDK 政策**的唯一权威文档。实现与评审以本目录为准；学 `wk.akkkkk.top` 的制度模型，**不移植**其 PHP/MySQL/Layui。

## 阅读顺序

| 序 | 文档 | 用途 |
|----|------|------|
| 0 | [00-overview.md](00-overview.md) | 这台是什么、与 wk / 现有客户台关系 |
| 1 | [01-decisions-locked.md](01-decisions-locked.md) | 已锁定决策 1A–10 与否决项 |
| 2 | [02-wk-reference.md](02-wk-reference.md) | wk 调研摘要（无密钥） |
| 3 | [03-bugteam-baseline.md](03-bugteam-baseline.md) | 改造前 org/钱包/计价缺口 |
| 4 | [04-domain-model.md](04-domain-model.md) | 领域模型与落库字段 |
| 5 | [05-money-flows.md](05-money-flows.md) | 真钱 vs 余额、账本 kind |
| 6 | [06-pricing.md](06-pricing.md) | 标价 × 费率 + 时长折算 |
| 7 | [07-registration-and-onboarding.md](07-registration-and-onboarding.md) | 邀请码 + OTP + 手动开户 |
| 8 | [08-cdk-policy.md](08-cdk-policy.md) | 平台码 / 代理造码 |
| 9 | [09-agent-console-ux.md](09-agent-console-ux.md) | 代理台 UX |
| 10 | [10-admin-ops.md](10-admin-ops.md) | Admin 运营 |
| 11 | [11-threats-and-invariants.md](11-threats-and-invariants.md) | 不变式与威胁 |
| 12 | [12-phased-roadmap.md](12-phased-roadmap.md) | 分期与文件清单 |
| 13 | [13-acceptance-criteria.md](13-acceptance-criteria.md) | 分期验收出门标准 |
| 14 | [14-race-matrix.md](14-race-matrix.md) | 竞态矩阵 ID 与测试映射 |
| 15 | [15-reconcile.sql](15-reconcile.sql) | 账本/树不变式对账 SQL |
| 16 | [16-http-route-verification.md](16-http-route-verification.md) | HTTP 路由注册与发布验收 |

实施 plan（知识库外）：[代理售后查单](../../agent-aftercare-order-lookup-plan-2026-08-16.md)（决策 10）。

## 工程入口（实现后）

- 迁移：`migrations/024_agent_system.sql`、`028_strict_agent_rate_ladder.sql`、`030_agent_rate_revaluation.sql`
- 核心代码：`customer_agent_*.go`、注册/计价/CDK 改造点见各分期文档
- 测试：`customer_agent_*_test.go`，矩阵 ID 写入测试名（如 `TestAgent_R_TOPUP_04`）
- 对账：`15-reconcile.sql`（ops 手工/定时）

## 变更纪律

- 产品决策变更必须先改 `01-decisions-locked.md`，再改代码。
- 资金路径禁止无 ledger 直接改 `posted_balance_fen`。
- Phase 合并门禁见 `13-acceptance-criteria.md` / `14-race-matrix.md`。
