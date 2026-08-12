# 问题清单与修复状态

> 执行计划与阶段门禁见 [development-fix-plan.md](development-fix-plan.md)。  
> 功能修复提交：`690d8f7`。清理记录：`c6c8987`。合入/上线前状态均为“已修复已提交，未合入生产”。

## F-001 操作台/供货员示例仍使用旧 multipart 协议

- 严重度：高
- 现象：服务端仅接受 `application/x-ndjson`、`202` 异步批次和声明元数据；旧
  `examples/supplier_bulk_upload.py` 发送 multipart 并只接受 `201`。
- 影响：按仓库示例接入会稳定收到 `415`，无法供货。
- 修复：客户端改为内存转换标准 `accounts` JSON 为 NDJSON，发送
  Idempotency-Key、行数、字节数和 body SHA-256，处理 `429 Retry-After`，并轮询批次终态。
  同步更新 Supplier/Admin/Teampro/履约文档。
- 回归：提链服务器 Python 编译和 2 行转换/摘要校验通过；真实 551/553 使用同一 NDJSON
  契约完成。
- 后续：Phase B 继续扫 `supply-identity-ttl/04`、`07`、`environment-and-configuration` 等残留 multipart/`dry_run` 叙述。
- 状态：已修复并提交 `690d8f7`；未合入 / 未上线。
- 审计：`examples/supplier_bulk_upload.py`；`docs/supplier-api.md`；`docs/admin-operations-api.md`；计划 §0.4 / §3 Phase B。

## F-002 并行入库版本化 secret_ref 不可售、不可 take

- 严重度：阻断
- 现象：551 批次成功、数据库有 551 个 ready unit，但客户货架为 0。
- 根因：并行入库写 `redis:sub2:v1:*`，货架 predicate 和 take 只接受历史
  `redis:sub2:workspace:*`。
- 修复：增加统一解析函数，同时接受 legacy/versioned 引用；货架 predicate 同时识别两种
  前缀；take 使用统一解析。
- 回归：货架由 0 恢复为 551；客户实际购买并下载 10 个账号；新增 predicate 和解析单测。
- 状态：已修复并提交 `690d8f7`；未合入 / 未上线。
- 审计：`store.go`；`shelf_commerce.go`；`customer_pickup_take.go`；计划 §0.5 / Phase C/E。

## F-003 已购买订单下载固化旧凭据

- 严重度：高
- 现象：553 更新 active credential revision 后，历史交付 artifact 仍可能包含 551 旧令牌。
- 根因：下载和 Hub push 只读取交付时保存的 artifact，没有按已交付 identity 合并当前 Redis
  凭据。
- 修复：交付查询携带 `secret_ref`；下载和 push 在渲染前只对 identity 匹配的 item 应用当前
  凭据，不改变订单、unit 或 TTL。
- 回归：10 个历史已购账号最终下载 `10/10` 与 553 最新指纹一致；仅匹配 identity 替换的单测
  已增加。
- 后续：Phase C6 建议补 PG 集成测试；合入时注意与 `feat/parallel-delivery` 冲突保留本修复。
- 状态：已修复并提交 `690d8f7`；未合入 / 未上线。
- 审计：`customer_pickup_delivery.go`；计划 §0.5 / §0.6 / Phase D。

## F-004 旧凭据子集可回滚 active revision

- 严重度：高
- 现象：553 生效后重放 551 中 179 个变化账号，原实现将 179 个 active revision 回滚到旧
  指纹；再次推 553 才恢复。
- 根因：并行 finaliser 只比较指纹是否不同，没有比较当前和输入 credential expiry。
- 修复：identity 已绑定后、写 revision 前，比较 incoming 与 active revision 的
  `expires_at`；incoming 更早时逐条 `rejected`，原因
  `凭据到期时间早于当前版本，拒绝旧版本回放`。相同指纹仍保持 duplicate。
- 回归：
  - 修复前：旧子集 `179 updated`，最新子集恢复为 `179 updated + 2 duplicate`；
  - 修复后：旧子集 `179 rejected + 0 updated`，553 个 active revision 全部保持最新；
  - 远程 PostgreSQL 集成回归 `R-INGEST-17_rejects_stale_credential_replay` 通过。
- 后续：Phase B2/B3 把 R-INGEST-17 / T-09 写进并行入库与 TTL 验收文档。
- 状态：已修复并提交 `690d8f7`；未合入 / 未上线。
- 审计：`supply_parallel_finalise.go`；`supply_parallel_ingest_race_test.go`；
  `docs/knowledge/supply-identity-ttl/11-teampro-supply-contract.md`。

## F-005 手工订单不能直接执行 Hub push

- 严重度：非缺陷/契约限制
- 现象：手工购买订单调用 push 会被拒绝。
- 原因：产品只允许 `source=auto_replenish` 的订单自动外推，避免客户手工订单被后台静默写入
  Hub。
- 处理：自动补池链路另建 live 策略实测，不放宽手工订单安全边界。
- 回归：20 个自动补池账号全部进入 mock Hub，20 个 warranty 均为 healthy。
- 状态：按设计保留。
- 审计：`docs/customer-hub-push-scheme.md`；计划 §1.3 / §2.3。

## F-006 过期 unit 的持久状态仍显示 ready

- 严重度：低/可观测性
- 现象：实际到期后 `supply_units.status` 仍为 `ready`。
- 风险判断：所有可售、报价和分配查询同时要求 `expires_at > now()`，远程 70 秒 TTL 探针在
  到期后从客户货架消失并变为不可售，因此没有交付风险；但仅看 status 的运维查询会高估库存。
- 建议：监控必须使用 sellable predicate 或同时过滤 `expires_at > now()`；如需要状态字段物化，
  后续可增加 expiry reconcile worker，不应依赖它保证正确性。
- 状态：已记录，不阻断本轮合并；列入计划 Phase F1。
- 审计：计划 §3 Phase F；[acceptance-matrix.md](acceptance-matrix.md) TTL 节。

## F-007 并发 ImportSupplyUpload 写 repository.store 数据竞争

- 严重度：高（`-race` 必现）
- 现象：`go test -race -run TestParallelSupplyIngestRaceMatrix` 在
  `R-INGEST-03_same_identity_two_batches` 报告
  `supply_upload.go` 对 `repository.store` 的并发写。
- 根因：`ImportSupplyUpload` 无锁执行 `repository.store = store`；同 repository 并发导入时竞态。
- 修复：`CustomerRepository.bindStore` + `storeMu`；`WithStore` / `ImportSupplyUpload` 改为绑定，
  仅首次非空写入。
- 回归：提链 `go test -race -run '^TestParallelSupplyIngestRaceMatrix$'` 通过；`go test ./...` 通过。
- 状态：已修复（本轮工作树，待提交）。
- 审计：`customer_repository.go`；`supply_upload.go`；`runtime/go-test-race-matrix.log`。
