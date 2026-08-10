# 状态机测试向量（工程）

> 日期：2026-07-30  
> 状态：与**已部署**客户提货/钱包行为对齐的测试向量与判定表。  
> 用途：实现回归、评审对照、E2E 清单；**不是**已由财务/产品共同签字的业务规格终稿。  
> 权威叙述：`docs/customer-api-and-state-machine.md`。  
> 代码锚点：`customer_pickup_repository.go`、`customer_pickup_fulfillment.go`、`customer_admin_commerce.go`、集成测试与生产 E2E。

---

## 1. 符号

| 符号 | 含义 |
|---|---|
| `B` | `posted_balance_fen` |
| `H` | 开放 hold 占用额 ∑(original−captured−released) |
| `A` | available = B − H |
| `Q` | `quoted_total_fen` = unit_price × quantity |
| `C` | `charged_fen` |
| `R` | `released_fen` |
| 守恒 | 终态订单满足 `C + R = Q`（completed）；cancel 未 capture 时 `R = Q`（释放侧） |

金额单位：分（fen）。时间：UTC。

---

## 2. 订单状态迁移表

| # | 从 | 事件 | 到 | 资金 | HTTP（若 API） | 不变量 |
|---|---|---|---|---|---|---|
| T01 | — | `CreatePickupOrder` 成功 | `waiting_inventory` | H += Q；ledger `hold` −Q | 201 | A' = A − Q ≥ 0；幂等 key 入库 |
| T02 | — | 创建但 A < Q | （无订单） | 无 | 402 | 零副作用 |
| T03 | — | 商品禁用/不存在/参数非法 | （无订单） | 无 | 400/404 | |
| T04 | `waiting_inventory` | `Take` 且 ready 单元数 ≥ quantity | `completed` | B −= C；hold capture/release；ledger capture/release | 200 | C+R=Q；单元 → delivered；全量分配 |
| T05 | `waiting_inventory` | `Take` 且 ready < quantity | `waiting_inventory` | **不变** | 202 | 事务回滚；ready 计数不变；可 `retry_after_seconds=5` |
| T06 | `completed` | `Take` 重复 | `completed` | 不变 | 200 | 同 artifact 字节/语义；message 可含 idempotent |
| T07 | `waiting_inventory` 或 `ready` | `Cancel` | `cancelled` | 释放未捕获 hold；ledger `release` note=`cancel_release` | 200 | H 回落；B 不变 |
| T08 | `completed` | `Cancel` | `completed`（拒绝或幂等保持） | 不变 | 400 或 200 保持 | 不退已 capture |
| T09 | `cancelled` | `Take` | 错误 | 不变 | 400 | |
| T10 | 他组织 `order_id` | Get/Take/Cancel | 错误 | 不变 | 404 | 对象级隔离 |

> 实现注：当前主路径常在单次 take 事务内从 `waiting_inventory` 直接完成分配+结算到 `completed`；若中途只标 `ready` 仍适用 T04/T07。

---

## 3. 计费向量

单价 `P` 分，标称有效期窗口 `W = 3600` 秒。

```text
remaining = min(max(expires_at - now, 0), W)
item_C    = P * remaining / W          # 整数除法（Go int64）
C         = min(Σ item_C, Q)
R         = Q - C
```

| # | 场景 | 期望 |
|---|---|---|
| C01 | quantity=1，remaining=W | C≈P，R≈0（整除） |
| C02 | quantity=1，remaining=0 | C=0，R=Q |
| C03 | quantity=1，remaining=W/2 | C = P/2（向下取整），R = Q−C |
| C04 | 多 item | C = Σ item_C（封顶 Q），R = Q−C |
| C05 | 生产样本 | P=1000，实测 C=961，R=39，C+R=1000 |

**禁止向量：** 部分 item 交付却按全量 Q capture 且订单 completed（已修：T05 全量或回滚）。

---

## 4. 钱包 / Ledger 向量

| # | 动作 | ledger kinds（有序意图） | B | H |
|---|---|---|---|---|
| W01 | AdminTopup +X | `adjustment` +X | B+X | H |
| W02 | Create order Q | `hold` −Q | B | H+Q |
| W03 | Take success | `capture` −C，`release` +R（若 R>0） | B−C | H−Q |
| W04 | Cancel before take | `release` +Q（note cancel_release） | B | H−Q |
| W05 | Take 后 Cancel | 不增加退款 capture | B 保持 take 后 | H=0 |

Available 始终 `A = B − H`（应用层计算）。

---

## 5. 幂等向量

| # | 条件 | 期望 | 现状 |
|---|---|---|---|
| I01 | 同 org + 同 Idempotency-Key + 同 body 重放 Create | 同一 `order_id`，不双 hold | **已实现** |
| I02 | 同 key + **不同** product/quantity | 409 idempotency_conflict | **已实现**（`request_hash_sha256` / migration 007） |
| I03 | 同 order 重复 Take | 同 artifact / 同 C、R | **已实现** |
| I04 | 重复 Cancel | 保持 cancelled，不负 release | **已实现**（幂等保持） |

---

## 6. 库存分配向量

| # | 前置 ready | quantity | Take | ready 之后 | 订单 |
|---|---|---|---|---|---|
| S01 | 0 | 1 | 202 | 0 | waiting_inventory |
| S02 | 1 | 1 | 200 completed | 0 delivered | completed |
| S03 | 1 | 2 | 202 | **仍 1** | waiting_inventory |
| S04 | 3 | 2 | 200 | 1 ready 剩 | completed |
| S05 | 过期 unit | 1 | 202 或不可选 | 过期不计入 | waiting |

分配使用 `FOR UPDATE SKIP LOCKED`；失败路径不得留下 reserved 脏单元（T05 整事务回滚）。

---

## 7. 鉴权 / 隔离向量

| # | 调用 | 期望 |
|---|---|---|
| A01 | 无会话 Get balance | 401 |
| A02 | 撤销/过期 `cfk_` | 401 |
| A03 | 跨站 Origin POST 无 Token | 403 |
| A04 | 有效 Token 服务端 POST | 允许（无 CORS 放行） |
| A05 | 组织 U1 取 U2 order | 404 |
| A06 | 注册限流第 6 次/15min | 429 + Retry-After |
| A07 | 无 Admin 访 `/admin/api/products` | 401 |
| A08 | take artifact JSON | 无 `unit_id`、无供给 `email` 字段 |

---

## 8. 自动补池（shadow）向量

| # | 动作 | 期望 |
|---|---|---|
| R01 | PUT settings enabled=true + 合法商品 + 触发条件 | 200；`execution_mode=shadow`；**零**订单 |
| R02 | enabled=true 但无商品 | 400 |
| R03 | enabled=true 但无任何触发开关 | 400 |
| R04 | 等待任意时间 | 无自动 CreatePickupOrder |

---

## 9. 建议自动化映射

| 向量组 | 优先测试位置 |
|---|---|
| T/C/W/S/I 主路径 | `customer_pickup_fulfillment_integration_test.go`、生产 E2E 脚本 |
| A 鉴权 | `customer_server_integration_test.go`、`server_auth_test.go` |
| R shadow | API settings 单测/手工 |
| I02 409 | **待实现**后补测 |

本地：`CODEXFLOW_TEST_DATABASE_URL` 指向隔离库后 `go test ./...`。

---

## 10. 已验证生产轨迹（摘要）

```text
V-PROD-1: product → seed → register → topup → inventory
        → create(hold) → take → repeat take → balance/orders/ledger
        判定: T01,T04,T06,C05,W01-W03,I01,I03,A08

V-PROD-2: create(hold) → cancel → balance
        判定: T07,W04

V-PROD-3: quantity=2, ready=1 → take 202 → ready 仍 1 → balance 不变 → cancel
        判定: T05,S03

V-PROD-4: 390px 浏览器注册 → 工作区/订单表/账本表
        判定: 门户壳 + 会话
```

---

## 11. 业务签字状态

| 项 | 状态 |
|---|---|
| 工程向量与代码/E2E 对齐 | 是（本文） |
| 产品/财务/运营共同签字 | **否**（决策登记册 Ready 门仍开） |
| 作为对外计费合同 | **否** |

签字后应发布带版本号的「状态机规格」并冻结 C 组取整规则；本文可降级为附录。
