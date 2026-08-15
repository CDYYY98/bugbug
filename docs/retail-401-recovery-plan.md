# 散户已交付账号 401 自动补授权

> 日期：2026-08-15
> 状态：**已实现**。默认关闭，需 `CODEXFLOW_RETAIL_401_RECOVERY=1`。
> Migration：`053_retail_401_recovery_probe.sql`（生产若尚未应用 `045`/`051`/`052`，随 `CODEXFLOW_APPLY_MIGRATIONS=1` 一并补齐）。

## 范围

已交付、未过期、且该 identity **不存在**成功 Hub `import` 的号。Hub 单继续只走质保 worker。不造 Hub、不重推、不改 `artifact_json`、不延长有效期。

探测：`probeCentralSupplyAccount`（`CODEXFLOW_CHATGPT_BASE_URL`，空则 `https://chatgpt.com`）。连续 2 次 HTTP 401 才换票。换票复用 `refreshIdentitySessionCredential`。网页重下走最新 session revision；API 领取仍是 `/api/customer/recoveries`（`cfk_`）。

订单刷新：`POST /api/customer/pickup/orders/{order_id}/aftercare/refresh`（浏览器会话即可；组限流 30s）。

## 矩阵 ID

实现测试名含下列 ID。集成 / 竞态 / 压测需 `CODEXFLOW_TEST_DATABASE_URL`，上游一律 `httptest`。

### A 验收

- A01 无 Hub 已交付未过期入队 `idle`
- A02 任一成功 `import` 整号不入队
- A03 过期交付不入队 / 不 due
- A04 `chatgpt_workspace_kill` 排除
- A05 `hub_workspace_kill.state='killed'` 排除
- A06 非 `delivered` 不入队
- A07 同 identity 两单只一行 probe
- A08 / A40 开关关闭 worker 空转，refresh 返回 `retail_401_recovery_disabled`
- A10 健康不换票
- A11 一次 401 不换票
- A12 两次 401 换票，recovery `claimable`，每 item 一次 `401_detected`
- A13 SSE 体内嵌 unauthorized 计为 401
- A14 suspected 后健康回落
- A15 / A16 / A17 429 / 5xx / 超时不升格 401
- A18 429 不计入 consecutive
- A20 换票成功：新 revision、旧 revoked、`repair_count+=1`
- A21 `invalid_grant` → `manual_review`
- A22 缺 `refresh_token` → `manual_review`
- A23 email/workspace 不符 → `manual_review`，Redis 回滚
- A24 `repair_count>=3` → `manual_review`，不 refresh
- A25 换票中 fingerprint 被改 → 不覆盖供货员指纹
- A30 重下 fingerprint 变新，`artifact_json` 不变
- A31 `GET /recoveries?state=claimable` 需 `cfk_`，session 不能领
- A32 `POST .../claim` 幂等重放字节相同
- A33 `detected_401>=1`，`reauthorized>=1`，`repushed=0`
- A34 订单刷新 UI toast「可重新下载」
- A35 刷新只探本单
- A36 本单已全部 import → 探 0
- A37 过期单 refresh → `409 retail_401_order_expired`
- A41 未登录 refresh → 401「请先登录」
- A42 他组织 `order_id` → 404
- A43 / L10 同组织 30s 内第二次 refresh `429` + `Retry-After` + `retry_after`
- A44 浏览器会话可 refresh；领取仍必须 `cfk_`
- A45 / L31 `last_error` 无明文 token
- A50 已 import 的号只走质保
- A51 无新 import / 无 Hub apply
- A52 质保 wrapper 仍按 delivery item attach
- A53 钱包金额不变
- A54 `expires_at` 与 snapshot 不变

### L 压测

- L01 一轮每 identity 恰好 1 次 probe，refresh=0（健康上游）
- L02 第一轮全 401：`suspected_401`，refresh=0
- L03 / L20 双 round 不双 claim
- L04 慢探针对并发 6，不串行打满
- L10 16 路同 org refresh 恰好 1 个通过
- L11 8 个不同 org 同时 refresh 互不抢槽
- L12 全局客户 API 限流与 30s refresh 槽独立
- L21 过期 `repairing` lease 回收恰好一次
- L30 / L31 / L32 连接回落、无明文 token、活跃 revision=1 且无新 import

### C 态并发

- C01 双 worker claim 同一 identity 只成功一次
- C02 未过期 lease 不被第二 worker claim
- C03 `version` CAS 拒绝覆盖
- C04 两 identity 并行换票用不同 advisory lock
- C10 worker `repairing` 时订单刷新 → `409 retail_401_repair_in_progress`
- C11 刷新持 lease 时 worker 跳过
- C12 刷新与 worker 处理不同 identity 互不影响
- C20 与供货员换票串行，最终 1 条活跃 revision
- C21 注入成功 import 后散户不再 claim
- C22 换票中 claim 旧 `repairing` 失败
- C23 网页重下禁止新旧混搭
- C24 同 identity 两单一次换票两条 recovery
- C30 并发二次 401：`consecutive`≤2
- C31 迟到的旧 401 写回被拒
- C32 `manual_review` 不再 refresh
- C33 lease 过期的 `repairing` 可回收
- C34 aftercare `ON CONFLICT` 计数仍为 1
- C40 并发 mark 最终态合法，`consecutive`∈{0,1,2}
- C41 旧 `lease_token` mark 被拒

## 上线

1. 备份后应用 migrations（含 045、051、052、053）。
2. 测试口先关开关启动，再开 `CODEXFLOW_RETAIL_401_RECOVERY=1` 用无 Hub 号验收。
3. 确认有 Hub import 的号不进 `customer_retail_401_probes` due 集。
4. 再生产 8000 打开同一开关并重启。
