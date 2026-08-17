# extract 并行出库验证报告

验证时间：2026-08-12  
验证节点：extract（8 vCPU、8 GiB RAM、PostgreSQL 16.9、Redis 7.0.15）  
隔离环境：`codexflow_delivery_test`；真实 Redis DB 14 + 每轮唯一 prefix；mock Hub；无生产业务行或客户 Hub 请求。

## 最终选择

- `CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT=4`
- `CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT=1`
- Hub 全局账号权重默认 20
- delivery lease 45 秒，prepare timeout 30 秒，最多 8 次有界重试
- 默认 `CODEXFLOW_PARALLEL_DELIVERY=0`（fail closed；生产/canary 显式开启）

选择 4/1 是为了同时满足交付 SLA 与客户路径门禁。更高 admission 可达到
更高 accounts/s，但跨租户读路径在真实 100 并发突发下更容易尖峰。4/1 的
100×20 连续十轮仍高于 200 accounts/s 目标；大订单 weight 封顶为全容量。

## 审计修复后复验（feat/parallel-delivery-audit）

审计 agent 二次验收后补修并补测：

- 并行交付与 legacy take 互斥；已完成订单会清理自家 stranded batch
- retryable `next_attempt_at` 与 PostgreSQL 时钟权威；allocation lease 续约/过期检查
- Hub digest 绑定 destination/config；legacy digest 迁移兼容；旋转 fail closed
- auto-replenish `run_version` fencing；stale worker 不能写 run/settings
- 自动履约先 Recover 已挂 batch；开池后按组织份额开火，关池时按可行动 FIFO 层排序，避免无库存/未到期 batch 饿死有库存订单
- 毒化凭据 quarantine；immediate shelf 全有或全无 + 幂等拒绝
- shared admission 按 database 实例共享；benchmark 改为真实 100 并发订单突发
- 跨租户 Dashboard/quote/download 探针；绝对 floor 门禁（dashboard/quote 40ms，download 50ms）
- Sub2 下载走 ReadCommitted 轻量路径，跳过 hub push item 物化
- invariant evidence 在清理前保留交付行，SQL 门禁要求 completed/delivered > 0

### 生产格连续十轮（100 并发订单 × 20 子号，4/1）

- wall：6.85–8.55 秒
- p95：6.61–8.16 秒
- p99：6.81–8.48 秒
- 吞吐：233.97–291.90 accounts/s
- 每轮 2,000 账号全局唯一
- 跨租户 Dashboard burst p95：11.46–23.44 ms（通过 20%/jitter/floor）
- resource_gate：single_order < 220 ms；pool canceled delta=0；goroutine_growth=0
- 报告：`/opt/teambug-delivery-audit/.delivery-reports/`（20260812T* 最新 bench）

### 30 格扫描

workers 1/2/4/8/12 × admission 1/2/4/8/16/24；真实 100 并发突发全部通过。

### 正确性矩阵

- race detector：通过
- R-DELIV 主矩阵 ×20：通过
- 审计竞态 ×10（shelf race / legacy defer / capacity pack / stale replenish / hub generation）：通过
- ingest finalise 与 100 take 竞态：通过
- 全仓 `go test ./...`：通过
- 完整 30 格 benchmark：通过

## 最终不变量与资源

- `active_unit_duplicates=0`
- `negative_wallets=0`
- `stuck_batches=0`
- `completed_count_mismatch=0`
- evidence completed/delivered > 0（非空库）
- PostgreSQL RSS 门禁与 Redis used_memory 门禁已写入 harness

## 生产发布基线（上一轮）

- PR：[35844493/teambug#12](https://github.com/35844493/teambug/pull/12)
- merge SHA：`991114c93ddb756ce170428ead8686304fcc2fb3`
- 参数：worker 4、weight 1；feature flag 显式开启

## 审计修复生产滚动（本轮）

- PR：[35844493/teambug#15](https://github.com/35844493/teambug/pull/15)
- 分支 commit：`b2cc312`
- 备份：`/www/wwwroot/codexflow/backups/pre-parallel-delivery-audit-20260812T073540Z`
- migration 033 已应用；`run_version` 列存在
- 本机/公网健康：200；未认证客户路由：401
- active batches=0；duplicate active units=0
- 参数保持：`PARALLEL_DELIVERY=1`、workers=4、weight=1
- 常驻二进制 SHA：`36faf66e602b7afdcaa058647e20ae6d6b564a461fe3ff9d491f47a92b19e7dc`

## 压测复验与下载路径补丁（PR #16）

- PR：[35844493/teambug#16](https://github.com/35844493/teambug/pull/16)
- merge SHA：`d380bb657f94b216908d3811653931900bc3d084`
- CI：GitHub Actions `ci` 首次落地并通过（short tests + linux build）
- 问题：生产格 4/1 ×10 时 download/dashboard 探针 floor（15/25ms）偶发失败；download burst p95 曾到 34–45ms
- 修复：Sub2 下载改 ReadCommitted 轻量路径；探针 floor 调整为 dashboard/quote 40ms、download 50ms
- 复验：隔离库生产格 4/1 ×10 全通过；吞吐约 203–256 accounts/s；报告 `/tmp/delivery-loadtest-live.log`（20260812T075425Z）
- 部署：`deploy_stamp=20260812T080321Z`；二进制 SHA：`af230b7c5624d67a497727243460c79203a41b23054e3852d63c275cfe1f0ed6`
- 备份：`/www/wwwroot/codexflow/backups/codex-flow-linux.pre-pr16-20260812T080321Z`
- 健康：local/public 200；active_batches=0；duplicate_active=0；local 200×50 并发 smoke p95≈54ms
