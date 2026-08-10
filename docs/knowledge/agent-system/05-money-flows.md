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
2. 校验直属、`child.rate >= parent.rate`、幂等键
3. `available(parent) >= debit`
4. parent `posted -= debit`，ledger `agent_topup_debit`（amount 负）
5. child `posted += M`，ledger `agent_topup_credit`（amount 正）
6. 可选关联 `agent_topup_id` / note 含双方 public_id

购买力：`debit/parent.rate ≈ M/child.rate`（允许 1 fen ε）。

## 手动开户

1. 创建 child org/user/wallet（rate 选自档）
2. 若 `open_fee_fen>0`：扣上级，`agent_open_fee`
3. 若初值 M>0：同上费率差充值
4. 任一步失败全滚

## 买货

Hold/Capture 使用成交单价 `catalog × rate`（见 06）；ledger 仍为 `hold|capture|release`。

## 代理造码

1. 校验 `amount * qty` ≤ available
2. 扣 issuer posted，`agent_cdk_mint`
3. 写 batch（issuer=org）+ codes
4. 兑入者任意登录用户：`redeem` 入账兑入者；**不**再扣发行人

平台码：issuer NULL；兑入者必须 `is_top_agent`。

## 禁止

- 无 ledger 改余额
- 只看 posted 无视 hold 扣款
- 二级 `AdminTopup` 自助入口
