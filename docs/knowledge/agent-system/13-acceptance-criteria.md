# 13 — 验收标准

## Phase 0

- [x] 本目录文件齐（含 13/14）
- [x] 决策 1A–7 与不变式、矩阵无矛盾
- [x] M=下级到账 fen；代理码任意登录可兑；half-up 舍入写死
- [ ] 产品方书面确认后开 Phase1（本实现轮次以「Implement the plan」视为确认）

## Phase 1 出门

- R-REG-01..05、07 L0/L1
- 无码注册失败；有码注册 parent/rate/is_top_agent 正确
- 等级表可配；倒挂开户拒绝
- `go test ./... -short` 绿

## Phase 2 出门

- R-TOPUP-01..09、R-TREE-01..05 L0/L1
- R-TOPUP-04 L2（有 `CODEXFLOW_TEST_DATABASE_URL` 时）
- 手工：1.0/1.2 充 120 → 扣 100 / +120，双 ledger
- 对账 SQL 一致

## Phase 3 出门

- R-PRICE-01..06
- rate 比价；在途单不受改价影响
- 货架原矩阵回归

## Phase 4 出门

- R-CDK-01..07；R-CDK-05 L2
- 二级兑平台码失败；造码+第三人兑成功
- R-CDK-08：1.4 造票面 1000，1.2 兑入成功到账 857（钱包与 ledger 同为 857）

## Phase 5 / 总出门

端到端：

1. Admin 种子码 + 等级
2. 顶级注册 → 兑平台 CDK
3. 开二级 → 费率差充值
4. 二级邀三级注册
5. 二级造码 → 三级兑 → 三级提货（价=标价×三级费率）
6. 二级兑平台码失败

另：R-AUTH；`CODEXFLOW_AGENT_V1=0` 可关代理 API。

## Phase UID / 跨户 / 前台站长

- R-UID-01：锚点 `35844493@qq.com` → uid=1001；其余按 `created_at, id` 赋 1002+
- 客户面主身份只认 uid；运营概览 `uid：10xx`；代理表第一列 UID
- R-KHCZ-01..03：无跨户权拒非直属；有权按精确 uid 充全站；禁止给自己或树根
- R-REPARENT-01：仅站长按 `{child_uid, parent_uid}` 改绑；查环、不倒挂、不能摘 1001
- R-SITEADMIN-01：非站长不能授跨户权或查单权；站长权不外授
- 原顶级挂在 1001 下仍能兑平台码；1.2 仍兑不了；代理自产码通兑折算不变
- 列表：1001 能看到孙级；普通代理看不到旁支；`page_size` 为 1–100（页面常用 10/20/50/100）；越界 page_size → 400
- 总充值只累加 `agent_topup_credit`；充值记录仅对可见下线开放
- R-DEDUCT-01..10：直属按费率返还；非直属/自己/跨户拒绝；available/hold/并发/幂等/预期返还冲突与充值对称
- R-AGENT-ORDER-01..14：仅 1001 默认可按订单号查全站详情（账号显示邮箱）；直属顶级/二级/跨户权未授权均 403；站长按 UID 授 `allow_order_lookup` 后 200；非法 `order_id` 400；客户订单 API 仍组织隔离；GET 响应无 token / `job_error`；未登录 `/orders` 为 401 不是 404；有权角色可下载 JSON、可退未交付锁款，无权 403
