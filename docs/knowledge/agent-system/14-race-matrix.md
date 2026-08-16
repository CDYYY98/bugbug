# 14 — 竞态 / 正确性矩阵

## 测试分层

| 层 | 含义 |
|----|------|
| L0 | 静态/单测：公式、校验、权限 |
| L1 | 单连接串行 PG |
| L2 | 并发 PG（`CODEXFLOW_TEST_DATABASE_URL`） |
| L3 | 提链人工烟测 |

测试文件：`customer_agent_matrix_test.go`、`customer_agent_*_test.go`；用例名含矩阵 ID。

## R-REG

| ID | 场景 | 期望 |
|----|------|------|
| R-REG-01 | 无邀请码注册 | 4xx；无新 org/user/wallet |
| R-REG-02 | 码不存在 | 4xx；无副作用 |
| R-REG-03 | 码在但无 invite_default_rate | 4xx |
| R-REG-04 | OTP 错 + 码对 | OTP 失败；码仍可用 |
| R-REG-05 | OTP+码对 | 一事务建树；admin 码 → is_top_agent |
| R-REG-06 | 同码并发 50 注册 | 成功或限流；无孤儿 |
| R-REG-07 | 非 admin 码 | is_top_agent=false |
| R-REG-08 | 注册后登录 | 可登录；费率只读 |

## R-TREE

| ID | 场景 | 期望 |
|----|------|------|
| R-TREE-01 | child.rate < parent.rate | 拒绝；相等允许 |
| R-TREE-02 | rate 不在等级表 | 拒绝 |
| R-TREE-03 | open_fee 余额不足 | 全滚 |
| R-TREE-04 | 开户+初值 | fee+差价原子；child 余额=初值 |
| R-TREE-05 | 非直属开户/充值 | 拒绝 |
| R-TREE-06 | 改价倒挂 | 拒绝 |
| R-TREE-07 | 降低数值费率 | `floor(available×new/old)`；差额销毁 |
| R-TREE-08 | rate preview/commit | expected rate/available/version + 幂等；24h 冷却 |
| R-TREE-09 | 降率时有残余 hold 或未用自产 CDK | 拒绝且无副作用 |

## R-TOPUP

| ID | 场景 | 期望 |
|----|------|------|
| R-TOPUP-01 | 公式 | debit=halfUp(M*rp/rc)；credit=M |
| R-TOPUP-02 | available < debit | 拒绝 |
| R-TOPUP-03 | posted 足但 hold 占满 | 拒绝 |
| R-TOPUP-04 | 并发打干 | 至多一成功；不负 |
| R-TOPUP-05 | 充值∥capture | 可对账 |
| R-TOPUP-06 | 自充 | 拒绝 |
| R-TOPUP-07 | 非下级 | 拒绝 |
| R-TOPUP-08 | 购买力 | \|debit/rp − M/rc\|≤ε |
| R-TOPUP-09 | Idempotency-Key | 不重复入账 |
| R-TOPUP-10 | preview 后子级费率变化或提交缺少 expected debit | 409/400；双方余额和 ledger 均不变 |
| R-TOPUP-ROUND | 舍入样例表 | 钉死 |
| R-UID-01 | 回填 | 锚点 1001，其余按注册时间 +1 |
| R-KHCZ-01 | 无跨户权给非直属 | 拒绝 |
| R-KHCZ-02 | 有跨户权按 uid 充全站 | 成功；预览含账号 |
| R-KHCZ-03 | 跨户给自己或树根 | 拒绝 |
| R-REPARENT-01 | 站长按 uid 改上级 | 查环 + 不倒挂 |
| R-SITEADMIN-01 | 非站长授跨户权 | 拒绝 |

## R-DEDUCT

| ID | 场景 | 期望 |
|----|------|------|
| R-DEDUCT-01 | 公式 | refund=halfUp(D*rp/rc)；child −D |
| R-DEDUCT-02 | available < D | 拒绝 |
| R-DEDUCT-03 | posted 足但 hold 占满 | 拒绝 |
| R-DEDUCT-04 | 并发打干 | 至多一成功；不负 |
| R-DEDUCT-06 | 自扣 | 拒绝 |
| R-DEDUCT-07 | 非直属（含跨户权） | 拒绝 |
| R-DEDUCT-08 | 购买力 | \|refund/rp − D/rc\|≤ε |
| R-DEDUCT-09 | Idempotency-Key | 不重复入账 |
| R-DEDUCT-10 | preview 后子级费率变化或提交缺少 expected refund | 409/400；双方余额和 ledger 均不变 |

## R-PRICE

| ID | 场景 | 期望 |
|----|------|------|
| R-PRICE-01 | 报价 | unit=catalog*rate |
| R-PRICE-02 | hold | 快照 rate+catalog |
| R-PRICE-03 | capture | 用快照 |
| R-PRICE-04 | 下单后改 rate | 在途不受影响 |
| R-PRICE-05 | 1.0 vs 1.4 | 成交价比≈1:1.4 |
| R-PRICE-06 | 货架矩阵 | 不破坏 bucket/FIFO |

## R-CDK

| ID | 场景 | 期望 |
|----|------|------|
| R-CDK-01 | 非顶级兑平台码 | 拒绝；码 unused |
| R-CDK-02 | 顶级兑平台码 | 成功 |
| R-CDK-03 | 造码余额不足 | 拒绝 |
| R-CDK-04 | 造码成功 | 扣 issuer；任意登录可兑 |
| R-CDK-05 | 并发兑同码 | 单胜 |
| R-CDK-06 | mint∥hold | available 不负 |
| R-CDK-07 | 二级持有平台码字符串 | 仍拒 |
| R-CDK-08 | 高费率 issuer → 低费率兑入者 | 成功；1000@1.4 兑入 1.2 到账 857，码 redeemed |
| R-CDK-09 | mint ∥ issuer 改价 | 组织锁串行；发行快照等于事务串行点费率 |

## R-WAL

| ID | 期望 |
|----|------|
| R-WAL-01 | 有 hold 时 topup 只动 available |
| R-WAL-02 | 入账后可立即 pickup |
| R-WAL-03 | cancel∥topup 无双花 |
| R-WAL-04 | posted=Σledger；available=posted−holds |

## R-AGENT-ORDER

| ID | 场景 | 期望 |
|----|------|------|
| R-AGENT-ORDER-01 | 1001 查他人 `order_id` | 200 + `owner_uid` |
| R-AGENT-ORDER-02 | 1001 直属顶级未授权 | 403 |
| R-AGENT-ORDER-02b | 站长授予该 UID 后 | 200 |
| R-AGENT-ORDER-03 | 二级未授权 | 403 |
| R-AGENT-ORDER-04 | 顶级但上级不是站长、且未授权 | 403 |
| R-AGENT-ORDER-05 | 仅跨户权 | 403 |
| R-AGENT-ORDER-06 | 客户 `PickupOrder` | 他人订单仍 404 |
| R-AGENT-ORDER-07 | 不存在的单号；非法格式 | 有权 404；非法 `order_id` → 400 |
| R-AGENT-ORDER-08 | JSON 无 download/artifact/token/内部 UUID | 断言字段集 |
| R-AGENT-ORDER-09 | `uid` 过滤 | 只返回该组织 |
| R-AGENT-ORDER-10 | `order_id` + 错误 `uid` | 404 |
| R-AGENT-ORDER-11 | 空条件分页；`page_size=101` | 有权 200；101 → 400 |
| R-AGENT-ORDER-12 | 未登录 | 401，路由存在 |
| R-AGENT-ORDER-13 | 无权账号 UI | 不渲染查单面板 |
| R-AGENT-ORDER-14 | 本接口无写操作 | 无 take/cancel/push |

## R-AUTH

| ID | 期望 |
|----|------|
| R-AUTH-01 | 二级兑平台码 API → 4xx |
| R-AUTH-02 | 二级无平台自助加款 |
| R-AUTH-03 | 列表：站长全站 / 代理整条下线；改价、重置密码与余额扣除仍仅直属 |
| R-AUTH-04 | 种子码轮换；已顶级保留 |

## 合并门禁

- Phase2：L0+L1 全绿；R-TOPUP-04/10、R-DEDUCT-04/10 L2 在 staging/CI（有库时）绿
- Phase4：R-CDK-01/05/09 L2 绿
