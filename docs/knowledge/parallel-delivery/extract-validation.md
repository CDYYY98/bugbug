# extract 并行出库验证报告

验证时间：2026-08-12  
验证节点：extract（8 vCPU、8 GiB RAM、PostgreSQL 16.9、Redis 7.0.15）  
隔离环境：`codexflow_delivery_test`；真实 Redis DB 14 + 每轮唯一 prefix；mock Hub；无生产业务行或客户 Hub 请求。

## 最终选择

- `CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT=4`
- `CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT=1`
- Hub 全局账号权重默认 20
- delivery lease 45 秒，prepare timeout 30 秒，最多 8 次有界重试

选择 4/1 是为了同时满足交付 SLA 与客户路径门禁。更高 admission 可达到
800–960 accounts/s，但 Dashboard/download 在低毫秒基线下出现明显尖峰。4/1 的
100×20 连续十轮为 270–322 accounts/s，仍高于 200 accounts/s 目标；大订单 weight
封顶为全容量，因此 quantity=100/1000 不会因容量较小而被拒绝。

## 最终生产格连续十轮

4 workers / weight 1，100 订单 × 20 子号：

- wall：6.218–7.408 秒
- p95：5.979–7.169 秒
- p99：6.174–7.364 秒
- 吞吐：269.96–321.67 accounts/s
- 每轮 2,000 个账号全局唯一，100 个严格三字段 team-sub2 JSON
- Dashboard burst p95：7.88–14.29 ms
- quote burst p95：15.45–19.67 ms
- download burst p95：3.21–6.94 ms
- 十轮全部通过 20% + 低毫秒基线 5 ms 计时抖动门禁

连续十轮报告：
`/opt/teambug-delivery-test/.delivery-reports/matrix-20260812T010446Z.log`

## 30 格扫描

固定 100×20；workers 为 1/2/4/8/12，weight 为 1/2/4/8/16/24。全部 30 格通过
库存、钱包、artifact 和 SLA 断言。

- workers=1：239–302 accounts/s
- workers=2：265–530 accounts/s
- workers=4：265–908 accounts/s
- workers=8：283–965 accounts/s
- workers=12：256–960 accounts/s
- 单轮最高：workers=8 / weight=4，965.38 accounts/s
- 最终格 workers=4 / weight=1：264.56 accounts/s；Dashboard 9.50→12.34 ms，
  quote 43.22→41.91 ms，download 3.19→4.97 ms，均通过带 5 ms 低基线抖动预算的门禁

完整 30 格和最终全矩阵报告：
`/opt/teambug-delivery-test/.delivery-reports/matrix-20260812T011618Z.log`

## 正确性、恢复与兼容

- race detector：通过（75.878 秒）。
- R-DELIV-01..20 关键矩阵连续 20 轮：通过（841.753 秒）。
- delivery/shelf/auto-replenish/Hub 相关套件：通过。
- 全仓 `go test ./...`：通过。
- quantity=1/20/100、库存恰好/短缺 1%/5%/50%：通过。
- SQLSTATE 40001 注入后完整阶段重试：通过。
- 过期 order/hold 在 finalise 重新读取数据库时钟并取消释放：通过。
- 旧 worker 不能用旧 version 误杀新 lease：通过。
- 两个自动 worker 实例保持 FIFO，单订单仅一个 take：通过。
- parallel-ingest `redis:sub2:v1:` 凭据可售；旧 ref 也强制指纹一致。
- reserve 后凭据旋转 fail closed；不扣款、不 delivered，unit/allocation 释放。
- 进程式 repository + Redis client 重连后 reserved batch 收敛。
- 多波次及 legacy/parallel 混合 wave 使用持久化 ordinal，下载顺序稳定。
- Hub 只聚合当前 idempotency generation；running 过期转 uncertain，不盲重试。
- PostgreSQL 测试 URL 强制本机、固定库名，拒绝 DSN routing override。

Redis 当前为 RDB（`save 3600 1 300 100 60 10000`），AOF 未开启；验证范围是 client
重连和 RDB 配置核验，不宣称做过 Redis 服务重启。

## 最终不变量与资源

- `active_unit_duplicates=0`
- `negative_wallets=0`
- `stuck_batches=0`
- `completed_count_mismatch=0`
- PostgreSQL 测试后 CPU：0.67%
- PostgreSQL RSS：425.1 MiB
- Redis used memory：1.59 MiB

完整矩阵从 migration 032、race、20 轮竞态、相关套件、全仓套件、30 格 benchmark
到 SQL 不变量均以 exit code 0 完成。

## 生产发布

- PR：[35844493/teambug#12](https://github.com/35844493/teambug/pull/12)
- merge SHA：`991114c93ddb756ce170428ead8686304fcc2fb3`
- 发布前 PG custom dump、`pg_restore --list`、Redis RDB、旧二进制与 `.env` 均已备份
- 备份目录：`/www/wwwroot/codexflow/backups/pre-parallel-delivery-20260812T014815Z`
- 先以 `CODEXFLOW_PARALLEL_DELIVERY=0` 应用 migration 032 并完成旧路径健康检查
- 切换后参数：worker 4、weight 1；发布前 waiting orders=0、active batches=0
- migration 032 ledger：存在
- 本机健康：200；公网 `https://bugteam.team/`：200；未认证客户路由：401
- 发布后 active batches=0、duplicate active units=0，常驻进程 SHA 与 merge SHA 一致
