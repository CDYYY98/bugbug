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
| R-PRICE-06 | 货架矩阵 | 不破坏 bucket；未钉档由组织份额池切开，不再保证跨组织 FIFO |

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

## D-ALLOC / R-ALLOC（组织份额调度池）

`CODEXFLOW_ALLOCATION_POOL=1` 时生效。R-PRI-01..03（自动车先于手动）作废。R-DELIV-16 在开池后改为单租约开火 + 份额守恒。

| ID | 场景 | 期望 |
|----|------|------|
| D-ALLOC-01 | 开火 ∥ 选档 take | 开火持共享商品锁；选档等排他锁；无环；登录仍 200 |
| D-ALLOC-02 | 开火 ∥ 入库 finalize | 双方共享商品锁，workspace 排序一致 |
| D-ALLOC-03 | 开火 ∥ 隔离 | 开火只锁候选 workspace；无 40P01 |
| D-ALLOC-04 | 开火 ∥ 用户取消 | 两边都以 pickup 为闸；号挂上新 batch 或回 ready |
| D-ALLOC-05 | 开火 ∥ finalise | workspace → pickup → batch/hold 或 units；同序 |
| D-ALLOC-06 | 开火 ∥ 过期取消 | 过期取消在已锁 pickup 之后、重切之前 |
| D-ALLOC-07 | 两实例开火 | 租约 SKIP LOCKED；batch 座位数之和 = `S'` |
| D-ALLOC-08 | 禁止整商品排他 | 开火不调用 `lockProductSupplyWorkspaces` / `lockSupplyProductsTx` |
| D-ALLOC-09 | 多 pickup 锁序 | 目标订单 `id ASC` |
| D-ALLOC-10 | 钱包 | 开火不 `FOR UPDATE` `customer_wallets` |
| R-ALLOC-01 | 先数后锁 | 禁止；只对锁到的 `S'` 切开 |
| R-ALLOC-02 | 两波权重 | 第二波用当时剩余需求 |
| R-ALLOC-03 | 同组织自动+预定 | 一份权重；先填更早到期的单 |
| R-ALLOC-04 | 未钉档 take 抢货 | 202 或只收尾自己的 batch |
| R-ALLOC-05 | 选档加塞 | 窗内买走后按剩余 `S'` 切；选档全有或全无 |
| R-ALLOC-06 | 过期不占权 | 重读后过期单取消，不进分母 |
| R-ALLOC-07 | 活跃 batch | reserved/preparing/retryable 不重复分配 |
| R-ALLOC-08 | 隔离中途回收 | 放回 ready 只开新窗 |
| R-ALLOC-09 | 取消 ∥ finalise | 沿用 R-DELIV-10 |
| R-ALLOC-10 | 过期 ∥ reserve | 沿用 R-DELIV-09 |
| R-ALLOC-11 | 空波 | `S'=0` 清 `due_at`，不空转 |
| R-ALLOC-12 | 下一窗 | 仍有货和需求则 `due_at=now+T`；每 tick 最多 1 个商品 |
| R-ALLOC-13 | 混跑 | 新旧履约同时跑视为缺陷 |
| R-ALLOC-14 | 间隔账本 | 手动预定/选档开火后 settings 时钟不变 |
| R-ALLOC-15 | 新鲜窗 | 自动车不能跨组织抽走别人份额里的更新鲜号 |
| R-ALLOC-16 | 余数到期优先 | 同分余数给更早 `reservation_expires_at` |
| R-ALLOC-17 | 工人池 | 开火走 Worker；OLTP 饱和时登录/货架仍 200 |
| R-ALLOC-18 | Hub 门闩 | prepare 仍受每仓 32 / 全局 160 |
| R-ALLOC-19 | 整数 | `S'=3000` 不溢出，份额 ≤ outstanding |
| R-ALLOC-20 | 多商品 | A 开火不阻塞 B 的租约、入库、选档 |

## 合并门禁

- Phase2：L0+L1 全绿；R-TOPUP-04/10、R-DEDUCT-04/10 L2 在 staging/CI（有库时）绿
- Phase4：R-CDK-01/05/09 L2 绿
