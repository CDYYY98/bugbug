# 03 — BugTeam 改造前基线

## 已有能力

| 能力 | 位置 |
|------|------|
| 一客户一组织一钱包 | `migrations/002_customer_portal.sql`，`customer_repository.go` |
| Soft hold / capture / release | `customer_shelf_order.go`，`customer_pickup_take.go` |
| 时长折算 | `customer_billing.go` `proratedChargeFen` |
| 平台 CDK | `migrations/017`，`customer_redeem_codes.go` |
| OTP 注册 | `customer_email_otp.go` `RegisterWithEmailOTP`（创建**独立根** org） |
| Admin 加款 | `customer_admin_commerce.go` `AdminTopup` → ledger `adjustment` |

## 金钱不变式（必须保留）

- Hold **不**减少 `posted_balance_fen`。
- Capture / 入账才改 posted。
- `available = posted − Σ open hold residual`（`held|uncertain` 且未过期）。
- 账本 kinds 现状：`hold|capture|release|adjustment|redeem`。

## 代理缺口

| 缺口 | 影响 |
|------|------|
| 无 `parent_organization_id` / `rate` / `is_top_agent` | 无法建树与费率差 |
| 无邀请码表/字段 | 无法封闭注册 |
| 注册总是建根 org | 与 2A 冲突 |
| 单价 = 目录 `price_fen` | 未乘组织费率（3B） |
| CDK 无发行方、人人可兑平台码 | 与决策 7 冲突 |
| 无上级→下级双分录充值 | 无 1A |
| available 计算多处内联 SQL | 代理扣款易漂移，需抽公共查询 |

## 关键改造文件

- `customer_registration.go` / `customer_email_otp.go`
- `customer_billing.go` / `customer_shelf_order.go` / `customer_pickup_take.go`
- `customer_redeem_codes.go`
- `customer_admin_commerce.go` / `server.go` 路由
- `templates/customer.html` 注册与代理页
- 新：`customer_agent_*.go`、`migrations/024_agent_system.sql`
