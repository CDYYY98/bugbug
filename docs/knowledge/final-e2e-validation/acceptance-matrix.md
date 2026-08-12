# 最终验收矩阵

> 结论范围：2026-08-12 提链服务器隔离环境。不是生产部署证明。

## 供货与身份

- [通过] 551 首供：HTTP `202`，批次 `completed`，551 inserted，0 rejected。
- [通过] 553 重授权全量：179 updated、372 duplicate、2 inserted，合计 553。
- [通过] identity：553 个 `(workspace_id,normalized_email)`，553 个 active revision。
- [通过] revision 历史：179 个旧 revision 被保留为 revoked。
- [通过] 非全量最新子集：181 行可独立上传；最新状态重传为 181 duplicate。
- [通过] 旧子集保护：179 行旧凭据全部 rejected，active revision 不回滚。
- [通过] 批次计数：所有批次满足
  `total = inserted + updated + duplicates + rejected = processed`。

## TTL、分桶与到期

- [通过] 551 初始 551 个 unit 共享同一 workspace TTL anchor。
- [通过] 553 更新和后续增量重推未改变既有 unit expiry。
- [通过] 新增 2 个 identity 继承同一 anchor；最终 team_1h 为 553 个 unit、一个 expiry。
- [通过] 客户货架按十分钟墙钟形成一个 `08:10 +08:00` 桶；最终可售 523。
- [通过] 70 秒真实 TTL 探针：到期前 14 次采样均可售，到期后 2 次采样均不可售。
- [通过] 到期后客户 shelves 返回空 buckets；数据库 status 虽仍为 ready，但 sellable predicate
  正确排除。

## 客户购买与重新获取

- [通过] 客户注册、登录、加款和 UI 同源客户 API 可用。
- [通过] 实际购买 10 个 team_1h，订单 completed，交付 10，扣款/释放成功。
- [通过] 551 购买后首次下载包含 10 个账号。
- [通过] 553 更新后重复下载同一历史订单，3 个已变化账号切换到最新凭据，7 个未变化账号保持
  同指纹。
- [通过] 最终复核历史订单下载 HTTP 200，10/10 均匹配 553 最新指纹。
- [通过] 30 个 unit 已交付（10 手工 + 20 自动），523 个仍 ready；无重复 unit。

## Hub、传播与自动补池

- [通过] 隔离 HTTPS mock Hub 完成连接验证；私网测试仅在隔离环境显式开启。
- [通过] 自动补池 live gate、客户 Hub gate、策略 gate 同时开启后，20 个账号成功导入。
- [通过] mock Hub 中 20/20 指纹匹配 553 最新状态。
- [通过] 20 个 delivery warranty 均为 healthy。
- [通过] 人工将一个已变化账号模拟回 551 后触发 propagate；第二次尝试 succeeded，Hub apply
  和 SSE health test 均成功，目标恢复 553 最新指纹。
- [通过] `supply_account_propagations` 为 succeeded，最大 attempt=2。

## Hub 凭据自动重推（补池 vs Apply / CPA 同名覆盖）

> 补池：水位触发买新货并 Import。凭据重推：供货 `updated` 后刷新已有 warranty——Sub2=Apply；CPA=同名完整 POST（CLIProxyAPI 官方覆盖语义）。

- [待测] `TestCredentialRepushAppliesLatestFingerprintAndStaysReadyOnReupdate`（需测试库）。
- [待测] `TestCredentialRepushRaceMatrix`：lease 回收、指纹 supersede、stale CAS、并发 claim/process、门禁、dual verify。
- [待测] `TestCredentialRepushCPAOverwritesSameFilenameOnReauth` / `TestCredentialRepushCPAEnvGateSkipsEnqueue`。
- [实现] settings PUT `auto_repush_on_credential_update`；worker lease 90s / round 120s；`CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH=0` 可关 CPA 分支。

## 并发与压力

- [通过] 32 路突发、每路 181 行：4 个请求 `202`，28 个请求 `429`，全部 `429` 带
  `Retry-After: 2` 和 `supply_upload_admission_rejected`。
- [通过] 4 个接纳批次均 completed；724/724 均 duplicate，0 rejected。
- [通过] 突发期间进程 RSS 35,180–50,884 KiB，PostgreSQL active 最大 4。
- [通过] 16 路遵循 Retry-After 持续压测：16/16 completed，2,896/2,896 duplicate；
  总尝试 40，单任务最大 4 次，耗时 6.75 秒。
- [通过] 持续压测期间 RSS 37,176–59,380 KiB，PostgreSQL active 最大 5。
- [通过] 压测后批次计数不变量违规为 0；ready unit 及 TTL 未被 duplicate 压测改变。

## 自动化回归

- [通过] 提链服务器 `go test ./...`。
- [通过] 独立远程测试数据库执行 `TestParallelSupplyIngestRaceMatrix`。
- [通过] 新增旧凭据回放回归。
- [通过] 新增 legacy/versioned secret ref、货架 predicate、当前凭据合并单测。
- [通过] 提链服务器编译并执行 Supplier Python 客户端转换烟测。

## 本轮复验（2026-08-12 14:41 后）

- [通过] Phase B 文档订正与下载 handler 卫生清理。
- [通过] Supplier 客户端 smoke（2 用例）。
- [通过] 干净环境 `go test ./...`。
- [通过] `go test -race -run '^TestParallelSupplyIngestRaceMatrix$'`（修复 F-007 后）。
- [通过] 吞吐：500 / 2000 首插均 completed，duplicates=0。
- [通过] 并发：32×200 duplicate 突发 32/32 completed，6400 duplicate，0 rejected。
- [通过] 并发旧凭据回放 8/8 rejected-only。
- [通过] 批次计数 / active revision 不变量。

## 尚未完成

> 详细阶段、门禁与知识库索引见 [development-fix-plan.md](development-fix-plan.md)。

- [完成] 本分支已提交功能修复 `690d8f7`、清理 `c6c8987`、race/审计 `ab16ed6`。
- [完成] Phase A/B/C 复验与压测门禁（隔离环境）。
- [完成] Phase D：PR [#14](https://github.com/35844493/teambug/pull/14) 已合入 `main`（merge `a7cc2d7`）。
- [待办] Phase E：生产 canary（禁止把过期 551/553 写入真实可售库存）——另开维护窗。
- [待办] Phase F：F-006 观测性与管理台/teampro 长尾增强——不阻断，属后续。
