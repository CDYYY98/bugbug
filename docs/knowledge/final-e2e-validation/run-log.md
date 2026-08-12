# 运行日志

所有时间均为 UTC+8。日志仅保存脱敏结果；原始 HTTP 敏感响应与 account JSON 不进入本文件。

## 2026-08-12

### 07:07—07:09 工作区与公网基线

- 确认主工作区 `E:\project\teambug` 在 `main`，另有未跟踪文件，未触碰。
- 复用独立 worktree `E:\project\teambug-wt-final-validation`，分支 `fix/final-e2e-validation`。
- 该分支指向并行供货提交 `c3a1c1e`；`main` 仅多一个合并提交 `b17d81a`，代码内容基线等价。
- 公网探测：
  - `GET https://bugteam.team/api/public/status` → `200`
  - `GET https://bugteam.team/` → `200`
  - 未认证 `GET /admin/` → `401`
  - 未认证 `GET /api/customer/balance` → `401`

### 07:09 提链部署基线

- SSH alias：`extract-node`；主机身份与权限只作会话内验证，不写凭据。
- 应用目录：`/www/wwwroot/codexflow`。
- 生产二进制 SHA-256：`15fb4816552c309c16a5bbe21db9b0a2aeba0df920ffc9c0e1d63c6ee63838a0`。
- 二进制修改时间：`2026-08-12 07:06:34 +08:00`；仅一个生产进程；本机回环 status 为 `200`。
- 已应用 migration 最高为 `031_parallel_supply_ingest.sql`。
- `team_1h` 已启用，价格 500 分，计费基准 3600 秒。
- 基线库存：`team_1h ready=2, delivered=9`；这些是既有生产数据，不作为本轮测试样本。
- `CODEXFLOW_SUPPLY_PARALLEL_INGEST` 未显式设置，代码默认开启。
- Hub live 环境开关存在；具体值和秘密不写日志。

### 07:10 契约分叉确认

- 当前服务端只接受 `Content-Type: application/x-ndjson`：
  - 必填 `Idempotency-Key`
  - 必填 `X-Declared-Count`
  - 必填 `X-Declared-Bytes`
  - 成功为 `202`，随后轮询批次和分页 items
- 仓库 `examples/supplier_bulk_upload.py` 仍发送 multipart 并只接受 `201`，与当前服务端不兼容。
- `docs/admin-operations-api.md`、`docs/knowledge/supply-identity-ttl/11-teampro-supply-contract.md` 仍含 multipart/201 描述。
- 初始结论 `F-001`：提供给供货方/操作台的示例客户端和部分权威文档已经落后，直接使用会稳定失败；需修复客户端并增加协议回归。

### 07:11—07:13 隔离环境与输入清单

- 提链服务器建立 `/root/codexflow-e2e-validation`，权限仅 root。
- 应用：`127.0.0.1:18080`；PostgreSQL：独立数据库
  `codexflow_e2e_20260812`；Redis：独立前缀
  `codexflow:e2e:final:20260812`。
- 生产进程、生产数据库和生产 Redis 前缀未改动。
- 两份输入只在远端受限目录和运行目录保留，文件模式 0600；知识库不写原文和 Token。
- 安全清单确认：
  - 551 文件含 551 个 identity；
  - 553 文件含 553 个 identity；
  - 交集 551，新增 2，移除 0；
  - 交集中 179 个 credential fingerprint 变化、372 个不变；
  - 179 个变化凭据的 JWT `iat`、`exp` 均严格晚于 551。

### 07:13 551 首供

- 将标准 JSON 在远端转换为 551 行 NDJSON。
- `POST /admin/api/supply/uploads` 返回 `202`，轮询至 `completed`。
- 批次结果：551 inserted、0 updated、0 duplicate、0 rejected。
- 数据库结果：551 identity、551 active revision、551 ready unit。
- TTL：551 个 unit 只有一个 `expires_at=2026-08-12T00:13:34Z`，证明同 WS 首供锚点共享。
- 异常：客户货架返回 0，但数据库 ready=551。定位为 `F-002`。

### 07:14—07:17 versioned secret_ref 修复与部署

- 并行入库实际写 `redis:sub2:v1:*`；货架和 take 仅接受
  `redis:sub2:workspace:*`。
- 修改：
  - `store.go`：统一解析 legacy/versioned ref；
  - `customer_pickup_take.go`：take 使用统一解析；
  - `shelf_commerce.go`：sellable predicate 接受两种 ref；
  - 增加解析和 predicate 回归测试。
- 提链服务器构建候选二进制，隔离进程滚动替换。
- 修复后客户货架由 0 恢复为 551。

### 07:18 客户真实购买

- 在隔离环境创建客户、登录、加款，通过与 UI 相同的客户 API 完成购买。
- 订单：`cus_ydrqhfmckanf9x2n`；商品 `team_1h`；数量 10；状态 completed。
- 金额：报价 5000 分，实扣 4610 分，释放 390 分。
- 下载 HTTP 200，bundle 含 10 个账号；未在日志记录账号或令牌。
- unit 状态变为 delivered=10、ready=541。

### 07:18—07:20 553 全量重新授权与历史订单刷新

- 553 NDJSON 上传返回 `202`，批次终态 completed。
- 结果：2 inserted、179 updated、372 duplicate、0 rejected，总计 553。
- identity/unit 数从 551 增到 553；179 个旧 revision 保留为 revoked。
- 所有 553 个 unit 仍使用首供 TTL `2026-08-12T00:13:34Z`，重授权没有续期。
- 首次重下历史订单发现 artifact 固化问题，定位 `F-003`。
- 修复 `loadPickupSub2Delivery`：历史订单下载/推送时按 identity 合并当前 Redis 凭据。
- 重新部署后，历史订单 10 个账号中：
  - 3 个属于 179 个已变化 identity，已切到 553；
  - 7 个凭据原本未变化；
  - 0 个缺失或错配。

### 07:22—07:26 HTTPS Hub 与自动补池

- 仅在隔离环境启动自签 CA 的 HTTPS mock Hub
  `https://127.0.0.1:18443`，并显式启用私网 Hub 测试。
- 配置客户 Hub 和 live push；策略商品为 `team_1h`。
- 首次自动补池为 retryable：mock 未按应用的 flattened Sub2 import 结构解析。修正 mock 后重试。
- 自动补池先成功导入 2 个，再提高 watermark 导入 18 个；最终 20 个。
- mock Hub 20/20 credential fingerprint 与 553 当前状态一致。
- 该阶段 unit 状态：delivered=30（10 手工 + 20 自动）、ready=523。

### 07:26—07:30 warranty 与重新传播

- 启用隔离 delivery warranty worker；创建 20 条 warranty，全部 healthy。
- 首次传播验证为 transient：mock health test 返回的 SSE 不符合
  `parseSub2AccountTestBody` 契约。
- mock 改为 `data: {"type":"test_complete","success":true}` 后重试。
- 选取一个 551→553 已变化 identity，将 mock Hub 中该账号模拟回 551，并将健康记录设置为
  healthy / `last_propagated_at=NULL`。
- `POST /admin/api/supply/accounts/propagate`：
  - HTTP 200；
  - 第二次 attempt succeeded；
  - Hub applies=2、tests=2；
  - 目标最终指纹等于 553；
  - health `last_propagated_at` 已写入。

### 07:30—07:34 非全量重推与旧版本回放

- 生成 181 行最新增量：179 个变化 identity + 2 个新增 identity。
- 最新增量直接重推：181 duplicate。
- 为验证乱序，把 551 的 179 个旧版本作为子集重放：
  - 修复前结果为 179 updated，证明 active revision 可被回滚；
  - 再推最新 181 行恢复为 179 updated + 2 duplicate。
- 定位 `F-004`：finaliser 缺少凭据版本单调性校验。
- 修复：revision 写入前比较 incoming 和 active 的 credential expiry；incoming 更早则逐条
  rejected。
- 新增远程 PostgreSQL 集成回归
  `R-INGEST-17_rejects_stale_credential_replay`。
- 修复后真实 179 行旧子集：
  - HTTP 202；
  - 批次 `upl_3e997a336f4c4673b448cf8187f3da03`；
  - 终态 `completed_with_rejections`；
  - 179 rejected、0 updated；
  - 553/553 active revision 保持最新；
  - unit 总数 553、TTL distinct=1。

### 07:34—07:36 远程测试和受控压测

- 提链服务器 `go test ./...` 通过。
- 新建独立测试数据库 `codexflow_e2e_tests_20260812`，专项
  `TestParallelSupplyIngestRaceMatrix` 通过；未使用本机 PostgreSQL。
- 32 路突发，每路 181 行：
  - 4 个 `202`、28 个 `429`；
  - 28 个 `429` 均为 `supply_upload_admission_rejected`，`Retry-After=2`；
  - 4 个接纳批次全部 completed，724/724 duplicate；
  - 请求 p50 13.4 ms、p95 182.8 ms、最大 187.4 ms；
  - RSS 35,180–50,884 KiB；PG active 最大 4；
  - 批次计数不变量违规 0。
- 16 路按 Retry-After 自动重试：
  - 16/16 completed，2,896/2,896 duplicate；
  - 总请求尝试 40，单任务最多 4 次；
  - 总耗时 6.75 秒；
  - RSS 37,176–59,380 KiB；PG active 最大 5；
  - 批次计数不变量违规 0。

### 07:36—07:38 TTL 真实到期监控

- 创建隔离 `ttl_probe` 商品和一个 synthetic identity，服务 TTL=70 秒。
- 上传 HTTP 202、批次 completed。
- 每 5 秒采样一次，共 16 个样本：
  - 到期前 14 个样本 `db_sellable=1`；
  - 到期后 2 个样本 `db_sellable=0`。
- 到期时刻：`2026-08-11T23:37:34Z`。
- 到期后客户 API：
  `GET /api/customer/inventory/shelves?product=ttl_probe`
  返回 `buckets=[]`。
- unit 持久状态仍为 ready，但 `expires_at<=now()`；记录为可观测性问题 `F-006`，不会进入
  sellable predicate。
- team_1h 最终货架：
  - 一个 `2026-08-12T08:10:00+08:00` 桶；
  - available=523；
  - 553 个 unit 均为 `2026-08-12T00:13:34Z`。

### 07:38 最终链路复核

- 历史手工订单重新下载 HTTP 200，10/10 指纹匹配 553 最新凭据。
- mock Hub 20/20 指纹匹配 553。
- warranty：healthy=20。
- propagation：succeeded=1，max attempt=2。
- 非 probe 数据：active revision=553，revoked revision=179。
- 未发现重复 unit、TTL 漂移、批次计数失衡或压测后库存变化。

### 07:39 协议客户端和知识库收口

- 修复 `examples/supplier_bulk_upload.py` 的旧 multipart/201 契约：
  - 标准 JSON → NDJSON；
  - 256 MiB/10000 行校验；
  - 声明 count/bytes/SHA-256；
  - 稳定 Idempotency-Key；
  - 202 后轮询；
  - 429 Retry-After。
- 提链服务器 Python 编译和 2 行转换烟测通过。
- 更新 Admin、Supplier、Teampro、履约和客户状态机文档。
- 完整结论见 `findings.md` 和 `acceptance-matrix.md`。

### 07:40 最终健康不变量

- 候选应用日志关键字计数：panic=0、fatal=0、deadlock=0、
  connection_refused=0、persist_failed=0。
- PostgreSQL `idle in transaction=0`。
- 批次计数不变量违规=0。
- 每个 identity 的 active revision 数量异常=0。

### 07:41 隔离资源清理

- 停止隔离应用 `127.0.0.1:18080` 和 mock Hub `127.0.0.1:18443`；两端口均确认关闭。
- 按隔离前缀删除 1287 个测试 Redis key。
- 删除 `codexflow_e2e_20260812` 和 `codexflow_e2e_tests_20260812` 两个测试数据库；
  PostgreSQL 复核残留数为 0。
- 删除提链服务器受限测试目录及其中原始 JSON、生成的 NDJSON、Cookie、mock 状态和临时密钥。
- 脱敏结论、问题和验收矩阵已保存在本知识库；生产进程和生产数据未改动。

### 14:37 详细开发 / 修复计划落地（Agent 模式，未切 Plan Mode）

- 新增 `development-fix-plan.md`：阶段 A–F、缺陷矩阵、合入冲突面、生产 canary 门禁、
  全量相关知识库审计索引。
- 同步更新 `README.md` 文档索引与分支状态、`findings.md` 提交 SHA / 后续动作、
  `acceptance-matrix.md` 尚未完成项。
- 明确：仓库无 `dev`；`feat/parallel-delivery` 与本分支在交付/store 文件上高冲突，合入前须用户确认 Phase D 方案。

### 14:41—14:55 Phase B/C 开发验收与压测审计

- Phase B：订正 `04-api-contract`、`01-decisions-locked`、`07-acceptance`、parallel-ingest README、
  `environment-and-configuration`、teampro T-02 容量；删除 `customer_server.go` 重复 err 分支；
  新增 `examples/supplier_bulk_upload_smoke_test.py`。
- 重建隔离环境：`/root/codexflow-e2e-validation-*` → symlink；DB
  `codexflow_e2e_audit_20260812` / `codexflow_e2e_tests_audit`；Redis 前缀
  `codexflow:e2e:audit:20260812`；端口 `18080`。
- 单元测试：带生产 Admin env 会 401 污染 → 必须干净环境跑；干净 `go test ./...` 通过。
- RaceMatrix `-race`：发现 **F-007**（`ImportSupplyUpload` 并发写 `repository.store`）。
- 修复 F-007：`bindStore` + mutex；复跑 `-race` RaceMatrix 通过。
- 吞吐/并发压测（合成数据，非过期 551/553）：
  - 500 inserted：~397 rows/s，e2e 1.26s
  - 2000 inserted：~441 rows/s，e2e 4.54s
  - 32×200 duplicate 突发：6400/6400 duplicate，0 rejected；attempts_max=8；
    RSS 30–38 MiB；PG active≤5；~357 rows/s
  - 8 路旧凭据回放：全部 `completed_with_rejections` / rejected=1
  - 批次计数与 active revision 不变量：0 违规
- 证据：`runtime/load-audit-summary.json`、`runtime/go-test-race-matrix.log`（远端，含敏感路径，不入库）。

### 15:00 Phase D — merge main + PR

- 用户确认合入目标：`main`（非新建 `dev`）。
- `git merge origin/main`：仅 `customer_pickup_delivery.go` 冲突；保留 parallel-delivery 的
  snapshot/`wave_ordinal`/先 commit TX，并保留本分支 `useLatestCredentials` 刷新路径。
- 合并提交：`a08ff4d`；调用点补参提交：`6e7bcad`。
- PR：https://github.com/35844493/teambug/pull/14 → `main`，已合并（merge commit `a7cc2d7`）。
- 计划完工判断：**否**——A/B/C/D 完成；E（生产 canary）与 F（观测性长尾）仍待办。

### 15:44 自动 Hub 凭据重推开工（feat/auto-hub-credential-repush）

- 产品：重授权后对已有 warranty 的账号自动 Apply；Apply 成功即 succeeded；Test 抽检异步。
- 再更新：fingerprint 进唯一键，新令牌永远 ready-to-push。
- 吞吐：默认并发 32；hub_account_id 优先；否则每 Hub list-once。

### 16:10 审计修复 + 并发竞态矩阵

- 审计 P0/P1：过期 `applying` 回收；成功提交与 warranty 指纹同事务 CAS；旧指纹入队 supersede；verify `SKIP LOCKED`。
- P2：secret persist 失败不入队；settings PUT 暴露 `auto_repush_on_credential_update`；`hub_account_id` Get 校验。
- 回归：`TestCredentialRepushRaceMatrix`（reclaim / supersede / stale CAS / concurrent claim+process / gate off / dual verify）。

### 17:10 CPA 同名覆盖重推（官方 CLIProxyAPI 语义）

- 证据：`writeAuthFile`=`os.WriteFile` 同路径覆盖 + `upsertAuthRecord`；POST 为 replace 设计。
- 实现：warranty 含 `cpa`；repush worker 分支 Convert→`importCPA`；稳定 `cpaFilename`；`CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH`。
- 回归：`TestCredentialRepushCPAOverwritesSameFilenameOnReauth`、CPA env gate；文档 §6.1 Sub2/CPA 对照。
