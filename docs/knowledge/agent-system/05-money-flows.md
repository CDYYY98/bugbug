# 05 — 资金流

## 真钱 vs 体系内余额

| 种类 | 来源 | 平台银行账户 |
|------|------|--------------|
| 真钱 | 顶级兑平台 CDK、admin `adjustment` 加款 | 增加（业务上视为已收） |
| 体系内 | 上级→下级费率差充值、代理造码再兑 | **不**因划转增加 |

二级提货消耗库存成本；购买力源头常是上游已付真钱的平移。

## 费率差充值（1A）

输入：`credit_fen = M`（下级到账）。

```
debit_fen = halfUp(M * parent.rate / child.rate)
```

同一事务：

1. `FOR UPDATE` 双方钱包（建议按 org id 排序锁，防死锁）
2. 直属始终允许；跨户需 `allow_cross_topup` 或前台站长，且请求只认 uid。跨户不校验树边，也不要求 `target.rate >= payer.rate`
3. `available(payer) >= debit`
4. payer `posted -= debit`，ledger `agent_topup_debit`（amount 负）
5. target `posted += M`，ledger `agent_topup_credit`（amount 正）
6. note / 审计带 uid、是否跨户、双方费率；幂等键仍是 `(付款组织, key)`

购买力：`debit/payer.rate ≈ M/target.rate`（允许 1 fen ε）。跨户不走路经，1001 不抽成。

## 余额扣除（充值镜像）

输入：`deduct_fen = D`（下级可用余额实扣）。

```
refund_fen = halfUp(D * parent.rate / child.rate)
```

同一事务：

1. `FOR UPDATE` 双方钱包（按 org id 排序锁）
2. **仅直属**；跨户权 / 站长看孙级都不能扣
3. `available(child) >= D`
4. child `posted -= D`，ledger `agent_deduct_debit`（amount 负）
5. parent `posted += refund`，ledger `agent_deduct_credit`（amount 正）
6. note 带 uid、parent_uid、deduct/refund、可选 reason；幂等键 `(操作组织, key)`
7. commit 必须带 `expected_refund_fen`

购买力：`refund/parent.rate ≈ D/child.rate`（允许 1 fen ε）。同额充再扣应回到原 posted（舍入 ε 内）。总充值列不回冲。

## 手动开户

1. 创建 child org/user/wallet（rate 选自档）
2. 若 `open_fee_fen>0`：扣上级，`agent_open_fee`
3. 若初值 M>0：同上费率差充值
4. 任一步失败全滚

## 买货

Hold/Capture 使用成交单价 `catalog × rate`（见 06）；ledger 仍为 `hold|capture|release`。

## 改费率重估

- 数值费率上调：posted/available 不变，仅写改价 audit。
- 数值费率下调：仅在没有任何 `held|uncertain` 残余 hold、没有未用自产 CDK、通过树约束且距上次改价满 24h 时允许。
- `new_available = floor(available × new_rate / old_rate)`。
- `burned = available - new_available` 从本组织 posted 扣除，ledger `agent_rate_revaluation_burn`；不返还上级。
- preview 返回钱包 version、当前 rate/available；commit 必须携带 expected state 和 Idempotency-Key。
- 同费率 commit 不改钱包/version，但仍持久化 audit/result；相同 key 重试稳定，且 no-op audit 不启动 24h 冷却。

## 代理造码

1. 校验 `amount * qty` ≤ available
2. 扣 issuer posted，`agent_cdk_mint`
3. 写 batch（issuer=org）+ codes
4. 兑入者任意登录用户：`redeem` 入账兑入者；**不**再扣发行人
5. batch 快照 `issuer_rate_snapshot`；兑入 `credit = halfUp(票面 × 兑入方费率 / 快照费率)`。钱包、账本、接口 `amount_fen` 都写 credit。缺快照或折算不足 1 分则拒绝，码保持 unused。

平台码：issuer NULL；兑入者必须 `is_top_agent`。

## 禁止

- 无 ledger 改余额
- 只看 posted 无视 hold 扣款
- 二级 `AdminTopup` 自助入口
