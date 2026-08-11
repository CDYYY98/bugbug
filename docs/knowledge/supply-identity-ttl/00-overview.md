# 00 — 概述

> 更新：2026-08-11

## BugTeam 供给在做什么

运营 / teampro 把 Fire 产出的 **scoped Sub2 成品号** 推入 bugteam：

```text
uploads → Redis 密存凭据 → PG identity + ready unit → 客户货架 take → 按剩余时长计费
```

客户买的是 `team_1h`（基准约 ¥5）：**一件库存 = 一个成品号**，不是一整车多号打包。

## 为什么要改

Team 工厂现实：同一 `chatgpt_account_id`（Team `workspace_id`）下可同时存在成百上千个已授权成品邮箱。

改造前 teambug 用 **纯 workspace** 做供给身份唯一键 → 同车 800 成品被压成 **1** 件库存 → 商业口径错误。
改造前 unit 货架钟也使用 `now+1h`，表单 `service_expires_at` 不驱动 unit TTL → 补号易刷新时钟，与「一车一锚点」不符。现行契约已改为 `(workspace,email)` 与 WS 首传 TTL 锚点。

## 与 teampro 的关系

| | teampro（操作台） | teambug（本仓） |
|--|------------------|----------------|
| 角色 | Fire / 增量导出 / 推送 outbox / 401 aftercare | 库存真相源、计费、客户交付 |
| 本地账本 | `pushed:{ws}:{email}` | PG identity + unit |
| 出站 | `CODEXFLOW_BUGTEAM_*`；Auto/Live **默认关** | `/admin/api/supply/*` |
| 联调门 | Live 必须等本改造落地 | 提链部署后回传身份/TTL 摘要 |

**原则：供应 ≠ 本地 `mark_exported`。** teampro 不依赖导出标记决定是否推 bugteam。

## 术语（禁止漂移）

| 词 | 定义 |
|----|------|
| **Team 空间 / `workspace_id`** | 母号 Team 空间 UUID；JWT `chatgpt_account_id` |
| **成品号** | 某一邮箱在该 Team 空间下的 scoped Sub2 凭据 |
| **一件库存** | 一个成品号；客户满小时约 ¥5 买到 1 个号 |
| **首供** | 该成品号第一次成功进入可售库存（uploads → `inserted`） |
| **补号** | 同 WS 后续新邮箱再 uploads → **新 unit**，不是覆盖旧号 |
| **售后 / 补凭据** | 已供号 401 → scan→PUT→scan→propagate；**不新建库存件** |

## 非目标

- 整车打包 ¥5 卖一包
- 改 teampro 齐射 / seat / feeder 热路径
- 客户 Hub 与 supply 管理通道混用
- 旧 `team` 机出站
- 自动把历史纯 WS 库存「展开」成多邮箱 unit
