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
9. **严格阶梯**：active tiers 恰为 `1.0,1.2,...,3.0`；active org 必须命中。`is_top_agent` 必须 `rate=1.0`；前台站长必须是无 parent 的 `1.0`。
10. **降率不增购买力**：下调按 floor 重估并销毁差额；残余 hold 或未用自产 CDK 时禁止。
11. **CDK 购买力守恒折算**：代理码兑入 `credit = halfUp(face × recipient.rate / issuer_rate_snapshot)`；禁止票面 1:1 兑进不同费率钱包。缺快照或 credit 不足 1 分拒绝且零入账。
12. **跨户充值**：非直属必须持 `allow_cross_topup` 或 `is_site_admin`；只认 uid；禁止给自己或树根充。
13. **下线可见性**：站长可看全站名单；普通代理只能看自己子树。列表分页参数非法直接拒绝。总充值只统计 `agent_topup_credit`。
14. **唯一树根**：生产存在站长时，全站只有一个 `parent IS NULL`。
15. **余额扣除**：仅直属；看 `available`；返还用当前双方费率；禁止跨户扣。
16. **售后查单**：仅站长默认可跨组织查提货单；他人须 `allow_order_lookup`。客户订单 API 仍组织隔离。GET 列表不含 token / 下载 URL。JSON 下载与未交付退款走独立路径且同一授权。跨户权 ≠ 查单权。`is_top_agent` ≠ 查单权。

## 威胁模型（摘要）

| 威胁 | 缓解 |
|------|------|
| 并发充值打穿余额 | `FOR UPDATE` + available 校验（R-TOPUP-04） |
| 死锁双钱包 | 固定锁序（较小 org UUID 先锁） |
| 非顶级兑平台码 | Redeem 路径身份校验 |
| 邀请码爆破 | 限流 + 码熵 |
| 改费率掏空在途 | 订单快照费率；preview/expected state；残余 hold/CDK 阻断；24h 冷却 |
| 无 ledger 暗改余额 | Code review + 对账任务 |
| 跨分支充值 | 默认直属边校验；跨户需显式授权 + uid 精确命中 + 审计 |
| 跨户扣款抽下级 | 扣除不认跨户权，只认直属边 |
| 并发扣除打穿可用 | `FOR UPDATE` + available 校验（R-DEDUCT-04） |
| 名单越权 | 普通代理列表/充值记录只走自己子树；站长全站；非法分页 400 |
| 售后查单越权 | 独立 `/api/customer/agent/orders` + `can_lookup_all_orders`（站长或 `allow_order_lookup`）；旧详情仍带 `organization_id`；无权 403；GET DTO 禁止 token / 下载 URL；download/refund 同一授权 |

## 审计字段

充值、开户、造码、兑码、种子码轮换：记录操作者 user_id、org、IP、时间、金额。
