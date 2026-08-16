# 01 — 已锁定产品决策

不可在实现过程中 internally 摇摆。变更须修订本文件并同步验收矩阵。

| ID | 决策 | 说明 |
|----|------|------|
| **1A** | 费率差充值 | 下级到账面额 **M**（fen）；上级实扣 `debit = round(M × parent.rate / child.rate)`；上级利润 ≈ `M − debit`。面额语义与 wk 一致。 |
| **2A** | 全站封闭注册 | 任何人 OTP 注册必须填有效邀请码；无码不能自开根组织。 |
| **3B** | 买货乘费率 | 对外单价 = `catalog_price_fen × org.rate`，再叠现有剩余时长折算。 |
| **4A** | 树深不限 | `parent_organization_id` 链可任意深；代码强制 `child.rate >= parent.rate`（允许相等，禁止倒挂）。公共档严格为 `1.0,1.2,...,3.0`，顶级固定 `1.0`。 |
| **5B** | 造码 + 手动加款 | 代理可用自身可用余额「进货」生成 CDK；上级也可手动给直属下级费率差充值。持 `allow_cross_topup` 或前台站长可按 **uid** 给全站任意组织费率差充值（跨户）。 |
| **6B** | 双通道开下级 | ① 邀请码注册 ② 上级面板手动开户（可扣开户费 + 初值充值）。 |
| **7** | 平台 CDK 仅顶级 | 仅 `is_top_agent=true` 可兑平台码。`is_top_agent` 必须 `rate=1.0`，**可以挂在唯一树根下**。树根（`parent IS NULL`）与兑平台码资格拆开：全站树根是前台站长 uid=1001；平台种子码挂到树根且仍标 `is_top_agent`。二级及以下（非顶级）不可兑平台码；代理自产码通兑，到账按购买力折算。 |
| **8** | 人类可读 uid | 组织对外主身份是 `uid`（从 1001 起）。`public_id`（`cus_…`）只留内部/运维。上级绑定、充值、查询看 uid。 |
| **9** | 前台站长 | `is_site_admin` 死钻 `35844493@qq.com`（uid=1001），不外授。只能授 `allow_cross_topup` 与 `allow_order_lookup`（按具体 UID）。货架/CPA/`/admin` 加款不迁到前台。 |
| **10** | 代理售后查单 | 客户订单 API 仍只返回本组织。代理台按订单号一查一单：仅 `is_site_admin`（1001）默认可查全站提货单。**直属顶级 `is_top_agent` 默认不能查。** 站长可按 UID 授予 `allow_order_lookup`。账号字段显示下单邮箱；已交付可下载 Sub2 JSON；未交付锁款可退回下单人钱包（等同客户取消，已交付账号不收回）。不能替别人推送或检查 401。`allow_cross_topup` 不授查单权。实施 plan：`docs/agent-aftercare-order-lookup-plan-2026-08-16.md`。 |

## 已拍板的实现默认（原 Plan 补丁确认）

1. **M = 下级到账 fen**（不是「上级扣多少」）。
2. **代理自产 CDK**：持码者登录即可兑到**兑入者**钱包，不限是否下级；到账 `credit = halfUp(票面 × 兑入费率 / 发行快照费率)`，同费率才是票面 1:1。平台码仍仅顶级可兑。
3. **现有 verified 用户**：保留；`is_top_agent` 仅运营脚本/admin 指定；**新**注册强制邀请码。
4. **充值/开户作用域**：开户、改价、重置密码、**余额扣除**仅直属下级。直属充值始终允许；跨户充值需 `allow_cross_topup` 或前台站长，请求体只认 uid。跨户权不能用来扣别人的钱。
5. **舍入**：商业 half-up 到整数 fen（与 `proratedChargeFen` 同风格）；样例钉死在 `R-TOPUP-ROUND`。
6. **邀请次数**：平台种子码和组织邀请码均不设兑换次数；迁移到无限语义时撤销旧平台码，避免旧单次码静默扩权。
7. **改费率**：上调数值费率不改余额；下调时 `new_available=floor(available×new_rate/old_rate)`，差额销毁。残余 hold、未用自产 CDK、树倒挂或 24h 冷却期均阻止提交。
8. **唯一树根**：生产回填后仅 uid=1001 的 `parent IS NULL`；其它原根挂到 1001 下并保留原 `is_top_agent`。
9. **跨户预览**：必须回显目标 uid、登录账号、双方费率和实扣。禁止给自己或树根充值。
10. **下线列表范围**：站长（`is_site_admin`）看全站 `status=active`（不含自己）；普通代理看自己整条下线（直属+孙级），不看旁支。看见孙级不等于能改孙级费率/密码。
11. **列表分页**：`GET /api/customer/agent/children` 用 `page` + `page_size`（1–100，默认 10），不是 cursor。页面提供 10/20/50/100；查询与换每页条数回到第 1 页。
12. **总充值口径**：列表「总充值」= 该组织钱包 `SUM(agent_topup_credit)`（直属充 + 跨户充的到账 M）。不含平台 CDK、代理自产 CDK、`/admin` 加款、余额扣除。
13. **余额扣除**：仅直属上级可从下级 `available` 扣 `D`；上级入账 `refund = halfUp(D × parent.rate / child.rate)`（与充值同一购买力映射，方向相反）。预览 + `expected_refund_fen` + 幂等键。不开放跨户扣除。扣的是当前可用余额，不追溯这笔钱当初是充值、兑码还是加款。
14. **代理售后查单**：`GET /api/customer/agent/orders`。授权 = 站长 **或** `allow_order_lookup`。查询键：`order_id`（`cus_…`）与可选下单 `uid`。UI 按单号一查一单、卡片展示；空条件分页仍保留在 API。非法订单号 400；不存在 404。`owner_account` 为下单邮箱。有权角色可 `GET /api/customer/agent/orders/{id}/download` 取 Sub2 JSON，可 `POST .../refund` 退未交付锁款。客户 `PickupOrder` / history / statuses 组织隔离不变。不移植无登录 `chadan`，不代推、不检查 401，已交付账号不收回。`is_top_agent` 不自动授查单权。

## 否决项

| 否决 | 原因 |
|------|------|
| 订单抽成分润 | 利润在充值差价 + 卖货费率差 |
| 无邀请码公开自注册 | 与 2A 冲突 |
| 二级对平台直充/兑平台 CDK | 与 7 冲突 |
| 移植 wk PHP | 业务域不同 |
| MVP 密价 per-SKU | 复杂度高，附录后续 |
| 无登录按订单号查单 | 国王 `chadan` 无鉴权；本站禁止 |
| 代理代推 / 代检查 401 | 推送和 401 刷新仍属下单组织自己的客户接口 |
| 已交付整单退货删号 | 退款只释放未交付锁款；已交付 JSON 可下载，账号不收回 |

## 经济口径

- **真钱入口**：顶级对平台 CDK / admin 加款。
- **体系内余额**：上级→下级划转不进平台银行账户。
- **目录购买力**：`余额 ÷ 费率` 在费率差充值下近似守恒。
- **硬约束**：树边 `child.rate >= parent.rate`（允许相等）；组织和 active tier 命中 `1.0..3.0`、步长 `0.2`。`is_top_agent` 必须 `rate=1.0`；前台站长必须是无 parent 的 `1.0`。
