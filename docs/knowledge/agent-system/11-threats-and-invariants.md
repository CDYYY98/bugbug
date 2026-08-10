# 11 — 威胁与不变式

## 全局不变式

1. **费率倒挂禁止**：任意边 `child.rate >= parent.rate`（允许相等，禁止低于上级）。
2. **购买力平移**：`debit_fen / parent.rate ≈ credit_fen / child.rate`（ε≤1 fen）。
3. **双钱包原子**：上级扣与下级入同一事务；失败全滚。
4. **可用余额**：扣款看 `available = posted - open_holds`。
5. **平台码边界**：issuer NULL 仅 `is_top_agent` 可兑。
6. **无码不注册**：缺/无效码或未设 invite_default_rate → 不建 org。
7. **账本完备**：余额变动必有 ledger；可对账重放。
8. **成本地板**：最低档 `rate * catalog * 最短可售折算 ≥ 成本地板`（配置校验）。

## 威胁模型（摘要）

| 威胁 | 缓解 |
|------|------|
| 并发充值打穿余额 | `FOR UPDATE` + available 校验（R-TOPUP-04） |
| 死锁双钱包 | 固定锁序（较小 org UUID 先锁） |
| 非顶级兑平台码 | Redeem 路径身份校验 |
| 邀请码爆破 | 限流 + 码熵 |
| 改费率掏空在途 | 订单快照费率 |
| 无 ledger 暗改余额 | Code review + 对账任务 |
| 跨分支充值 | 直属边校验 |

## 审计字段

充值、开户、造码、兑码、种子码轮换：记录操作者 user_id、org、IP、时间、金额。
