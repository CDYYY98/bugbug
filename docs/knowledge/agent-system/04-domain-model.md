# 04 — 领域模型

## 组织

`customer_organizations` 增量：

| 列 | 类型语义 |
|----|----------|
| `uid` | BIGINT UNIQUE，从 1001 起；客户面主身份 |
| `parent_organization_id` | NULL=唯一树根（前台站长）；新注册必有上级 |
| `rate` | NUMERIC，严格命中 `1.0,1.2,...,3.0`；对应售价乘数 |
| `is_top_agent` | BOOL；能兑平台码；必须 `rate=1.0`，允许挂在树根下 |
| `is_site_admin` | BOOL；前台站长，不外授 |
| `allow_cross_topup` | BOOL；可按 uid 跨户费率差充值 |
| `invite_code` | TEXT UNIQUE NULL；开通后可填 |
| `invite_default_rate` | NUMERIC NULL；邀请注册写入新户 rate；未设置则码不可用于注册 |
| `invite_code_active` | BOOL；轮换时旧码失效 |

存量 verified：保留；`parent`/`rate` 默认 `NULL`/`1.0`（或运营指定）；新路径强制邀请。

## 费率档 `agent_rate_tiers`

| 列 | 说明 |
|----|------|
| `name` | 展示名 |
| `rate` | 档位费率 |
| `open_fee_fen` | 手动开户费（扣上级 available） |
| `allow_open_child` | 持有该档的组织能否开下级 |
| `allow_change_rate` | 能否改下级费率 |
| `status` | `active` / `disabled` |
| `sort_order` | 排序 |

active 公共档必须恰为 `1.0..3.0`、步长 `0.2`。开户所选 rate 必须命中 active 档，且 `>= parent.rate`（允许相等）。

## 邀请与审计

- **平台种子邀请**：`agent_platform_invite_codes`：code、固定 default_rate=1.0、active、created_by；无限使用，旧的次数上限字段已移除。
- **代理邀请**：用组织自己的 `invite_code` + `invite_default_rate`。
- **审计** `customer_invite_redemptions`：invite 来源、新 org、新 user、IP、时间。

## CDK 发行方

- `customer_redeem_batches.issuer_organization_id` NULL = 平台码。
- 非 NULL = 代理自产；造码时扣发行人 available，ledger `agent_cdk_mint`，并写 `issuer_rate_snapshot`。快照用于兑入购买力折算，不是拒兑门槛。

## 账本 kind 扩展

`agent_topup_debit` | `agent_topup_credit` | `agent_open_fee` | `agent_cdk_mint` | `agent_cdk_mint_refund` | `agent_rate_revaluation_burn` | `agent_deduct_debit` | `agent_deduct_credit`（及既有 kinds）。

可选：`idempotency_key` 表或 ledger note + 唯一索引防重放。扣除用 `agent_deduct_idempotency`，键为 `(操作组织, key)`。

## 订单快照

提货订单增加：

- `catalog_unit_price_fen`
- `rate_snapshot`
- `unit_price_fen` = 成交单价（已有则语义改为「已乘费率」）

## 功能旗标

`CODEXFLOW_AGENT_V1`（默认开启于迁移后）；`=0` 时代理 API 关闭，注册策略按运维约定回退需文档化（生产应以开为准）。
