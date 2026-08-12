# 最终兜底验收 — 详细开发 / 修复 / 合入计划

> 日期：2026-08-12  
> 模式：Agent 模式执行计划（不切换 Plan Mode）  
> 工作分支：`fix/final-e2e-validation`  
> 工作树：`E:\project\teambug-wt-final-validation`  
> 当前 HEAD：`c6c8987`（清理记录） / `690d8f7`（功能修复）  
> 基线：`c3a1c1e`（并行 NDJSON 入库 cutover）  
> 集成目标：仓库**没有**本地或远端 `dev`；当前权威集成分支是 `main`（`origin/main`）。  
> 测试边界：提链服务器隔离环境；本机 PostgreSQL 不参与任何验收。

本文件是本轮“供货 → 购买 → 重授权 → 推送 → 压测 → 合入”的**唯一执行计划**。  
执行时必须同时回写：

| 文档 | 用途 |
|---|---|
| [README.md](README.md) | 边界、不变量、文档索引 |
| [run-log.md](run-log.md) | 逐步脱敏时间线与证据 |
| [findings.md](findings.md) | 问题 / 根因 / 修复 / 回归状态 |
| [acceptance-matrix.md](acceptance-matrix.md) | 逐项通过 / 待办结论 |
| 本文件 | 后续开发、修复、合入、生产 canary 的阶段门 |

---

## 0. 审计导航：相关知识库与契约位置

### 0.1 本轮专用知识库（审计入口）

| 路径 | 角色 | 审计时看什么 |
|---|---|---|
| `docs/knowledge/final-e2e-validation/README.md` | 范围与不变量 | 是否越界测生产、是否写敏感数据 |
| `docs/knowledge/final-e2e-validation/run-log.md` | 脱敏运行日志 | 每一步做了什么、结果码、计数 |
| `docs/knowledge/final-e2e-validation/findings.md` | 缺陷台账 F-001…F-006 | 根因、修复、回归、是否阻断合入 |
| `docs/knowledge/final-e2e-validation/acceptance-matrix.md` | 验收勾选表 | 551/553/TTL/购买/Hub/压测结论 |
| `docs/knowledge/final-e2e-validation/development-fix-plan.md` | **本计划** | 阶段、门禁、冲突面、合入/上线顺序 |

### 0.2 供货身份 / TTL / teampro 契约

| 路径 | 角色 | 与本轮关系 |
|---|---|---|
| `docs/knowledge/supply-identity-ttl/00-overview.md` | 身份+TTL 总览 | identity / unit / anchor 语义基线 |
| `docs/knowledge/supply-identity-ttl/01-decisions-locked.md` | 锁定决策 | 不可改口径清单 |
| `docs/knowledge/supply-identity-ttl/02-current-baseline.md` | 改造前基线 | 对照本轮实测差异 |
| `docs/knowledge/supply-identity-ttl/03-domain-and-ttl.md` | 领域与 TTL | 首供锚点、补号继承 |
| `docs/knowledge/supply-identity-ttl/04-api-contract.md` | API 契约（历史） | 若仍写 multipart，以本轮文档订正为准 |
| `docs/knowledge/supply-identity-ttl/05-migration-plan.md` | 迁移计划 | 生产迁移不在本轮执行范围 |
| `docs/knowledge/supply-identity-ttl/06-phased-roadmap.md` | 分阶段路线 | 对照未完成项 |
| `docs/knowledge/supply-identity-ttl/07-acceptance.md` | S-ID / S-TTL / T-01…T-09 | 矩阵 ID 对表 |
| `docs/knowledge/supply-identity-ttl/08-handoff-from-teampro.md` | teampro 交接 | 首供 / 售后链路 |
| `docs/knowledge/supply-identity-ttl/09-deploy-extract.md` | 提链部署回传 | 生产 build/迁移证据 |
| `docs/knowledge/supply-identity-ttl/10-race-matrix.md` | 身份竞态矩阵 | 与并行入库竞态互补 |
| `docs/knowledge/supply-identity-ttl/11-teampro-supply-contract.md` | teampro 供应契约 | **本轮已订正为 NDJSON/202/旧版本回放拒绝** |

### 0.3 并行入库知识库

| 路径 | 角色 | 与本轮关系 |
|---|---|---|
| `docs/knowledge/supply-parallel-ingest/README.md` | 协议、调参、压测门 | 202/NDJSON/admission/`R-INGEST-*` |
| `docs/knowledge/supply-parallel-ingest/production-cutover.md` | 生产 cutover | canary 100→1k→10k 顺序 |

### 0.4 运营 / 客户 / 供货契约（仓库文档）

| 路径 | 角色 | 本轮状态 |
|---|---|---|
| `docs/admin-operations-api.md` | Admin 运营 API 全表 | 已订正 uploads=`202` NDJSON |
| `docs/supplier-api.md` | Supplier API v1 | 已订正 uploads=`202` + items 分页 |
| `docs/supply-upload-and-delivery.md` | 上传与交付边界 | 已订正 curl/ dry_run 移除 |
| `docs/customer-api-and-state-machine.md` | 客户状态机 | uploads 行已订正 |
| `docs/customer-hub-push-scheme.md` | Hub 推送方案 | 手工订单不 push（F-005） |
| `docs/operations-deployment-boundaries.md` | 部署边界 | 生产/隔离边界 |
| `docs/environment-and-configuration.md` | 环境变量 | Hub live / parallel ingest 开关 |
| `docs/development-vps-access.md` | 提链 SSH 访问 | 仅会话内使用，不写凭据 |
| `examples/supplier_bulk_upload.py` | 供货客户端示例 | 已改为 NDJSON 异步客户端（F-001） |

### 0.5 代码落点（修复对照）

| 主题 | 主要文件 | Finding |
|---|---|---|
| versioned secret_ref 解析 | `store.go`, `store_test.go` | F-002 |
| 货架可售 predicate | `shelf_commerce.go`, `customer_shelf_commerce_test.go` | F-002 |
| take 路径解析 | `customer_pickup_take.go` | F-002 |
| 历史订单下载刷新凭据 | `customer_pickup_delivery.go`, `customer_pickup_delivery_test.go` | F-003 |
| 旧凭据回放拒绝 | `supply_parallel_finalise.go`, `supply_parallel_ingest_race_test.go` | F-004 |
| 供应商客户端协议 | `examples/supplier_bulk_upload.py` | F-001 |

### 0.6 并行进行中的其他 worktree（冲突面）

| Worktree | 分支 | 状态（写本计划时） | 冲突风险 |
|---|---|---|---|
| `E:\project\teambug` | `main` | 干净，跟踪 `origin/main` | 合入目标 |
| `E:\project\teambug-wt-final-validation` | `fix/final-e2e-validation` | 本计划分支，已提交 | 本轮主战场 |
| `E:\project\teambug-wt-parallel-delivery` | `feat/parallel-delivery` | **有大量未提交改动** | 与 `customer_pickup_delivery.go` / `store.go` / `docs/supply-upload-and-delivery.md` **高冲突** |
| `E:\project\teambug-wt-delivery-audit` | `fix/parallel-delivery-audit` | 审计旁路 | 可能再读交付代码，合入前先对齐 |

**硬规则：** 本轮合入不得覆盖或重置其他 worktree 的未提交工作；若目标分支有重叠脏树，先停合并，改为 PR 或新建干净 `dev`/`integration` 分支。

---

## 1. 当前完成态（不得回退）

下列结论来自提链隔离环境实测，证据见 [run-log.md](run-log.md) 与 [acceptance-matrix.md](acceptance-matrix.md)。

### 1.1 已打通链路

1. **551 首供**：NDJSON 上传 `202` → `completed`；551 identity / unit / active revision。  
2. **货架可售**：修复 F-002 后货架由 0 → 551。  
3. **客户购买**：真实客户会话购买 10 个 `team_1h`，扣款/释放/交付守恒。  
4. **553 重授权全量**：179 updated / 372 duplicate / 2 inserted；TTL 锚点不变。  
5. **历史订单重新获取令牌**：修复 F-003 后，已购订单下载 10/10 匹配 553 最新指纹。  
6. **自动补池 + Hub**：20 账号导入 mock Hub；20 warranty healthy；propagate 成功刷新。  
7. **非全量增量**：181 行最新子集可独立推送；重复推送为 duplicate。  
8. **旧版本回放保护**：修复 F-004 后 179 行旧子集全部 `rejected`，active revision 不回滚。  
9. **TTL 真实到期**：70s 探针到期后不可售、货架空桶。  
10. **压测 / 准入**：32 路突发出现正确 `429 + Retry-After`；16 路重试全部 completed；批次计数守恒。  
11. **隔离资源清理**：测试库、Redis 前缀、进程、敏感临时文件已删除。

### 1.2 已落库提交（本分支）

| Commit | 内容 |
|---|---|
| `690d8f7` | `fix(supply): keep refreshed credentials current end-to-end` |
| `c6c8987` | `docs: record final validation cleanup` |

### 1.3 非阻断 / 契约保留项

| ID | 结论 | 后续是否必须修 |
|---|---|---|
| F-005 | 手工订单禁止 Hub push，按设计 | 否；文档保持 |
| F-006 | `supply_units.status` 到期后仍可能显示 `ready`，但 sellable predicate 正确 | 否阻断合入；建议独立观测性任务 |

---

## 2. 总体目标与成功标准

### 2.1 产品目标

把“操作台供货 API → 并行入库 → 货架分桶/TTL → 客户购买/重取令牌 → 自动补池/Hub 传播 → 旧版本不可回放”收成一条**可审计、可回归、可合入**的闭环，再按受控 canary 上生产。

### 2.2 合入前成功标准（Definition of Done）

- [ ] 本计划全部 P0 项完成或显式豁免并写进 findings  
- [ ] `go test ./...` 绿（提链或 CI）  
- [ ] `TestParallelSupplyIngestRaceMatrix`（含 R-INGEST-17）绿  
- [ ] 与 `feat/parallel-delivery` 的重叠文件冲突策略已书面确认并执行  
- [ ] 合并到权威集成分支（见 §4：优先新建 `dev`，否则 PR 到 `main`）  
- [ ] 生产 canary **未**把过期 551/553 样本写入真实可售库存  
- [ ] 知识库四件套 + 本计划同步到合入分支  

### 2.3 明确不做

- 不在本机 PostgreSQL 做实测。  
- 不把过期真实凭据导入生产 `team_1h` 可售池。  
- 不放宽手工订单自动 Hub push（F-005）。  
- 不 force-push `main`；不改其他 agent 未提交工作树。  
- 不在知识库写入 Token / Cookie / 完整 account JSON。

---

## 3. 分阶段执行计划

### Phase A — 计划冻结与知识库对齐（当前阶段）

**目标：** 把本轮“已做完什么 / 还差什么 / 去哪审计”写成可执行门禁。

| 步骤 | 动作 | 产出 | 知识库/契约 |
|---|---|---|---|
| A1 | 写入本计划 | 本文件 | 本目录 |
| A2 | 更新 README 索引指向本计划 | README 文档表 | [README.md](README.md) |
| A3 | 刷新 acceptance-matrix「尚未完成」 | 勾选与现状一致 | [acceptance-matrix.md](acceptance-matrix.md) |
| A4 | findings 状态与提交 SHA 对齐 | F-001…F-004 标注已提交 | [findings.md](findings.md) |
| A5 | 记录并行 worktree 冲突面 | §0.6 | 本文件 |

**出门标准：** 审计员只读本目录即可还原范围、证据、缺陷、后续阶段。

---

### Phase B — 代码与文档残余订正（P0）

**目标：** 消除文档/矩阵里仍可能误导接入方的历史口径，并补齐低成本回归。

| ID | 任务 | 优先级 | 代码/文档 | 关联 KB |
|---|---|---|---|---|
| B1 | 扫描仍写 multipart/`201`/`dry_run` 的 docs，按 NDJSON/`202` 订正或加“已废弃”脚注 | P0 | `docs/knowledge/supply-identity-ttl/04-api-contract.md`、`01-decisions-locked.md`、`07-acceptance.md`（S-API-02/T-09 dry_run）、`docs/environment-and-configuration.md` | 0.2 / 0.4 |
| B2 | 更新 `supply-parallel-ingest/README.md` Race 说明，写明 R-INGEST-17=旧凭据回放拒绝、原 partial 场景改为 R-INGEST-18 | P0 | `docs/knowledge/supply-parallel-ingest/README.md` | 0.3 |
| B3 | 同步 `07-acceptance.md` T-09：`dry_run` → 旧版本回放 + exists + Hub gate | P0 | `docs/knowledge/supply-identity-ttl/07-acceptance.md` | 0.2 / F-004 |
| B4 | 复核 `customer_server.go` 下载错误分支是否有重复 `if err`（清理噪音，不改行为） | P1 | `customer_server.go` | 代码卫生 |
| B5 | 为 Supplier 客户端增加最小单测或脚本烟测（可选：仓库内 `*_test.py` 或 CI 步） | P1 | `examples/supplier_bulk_upload.py` | F-001 |
| B6 | 确认 `docs/supply-upload-and-delivery.md` 中 body 上限叙述与代码 `256 MiB` 一致 | P0 | 履约文档 | 0.4 |

**出门标准：** 新接入方按 docs + example 走，不会再撞 `415`/`201` 旧协议。

---

### Phase C — 回归加固（P0/P1）

**目标：** 把隔离环境里踩到的坑固化成自动化，避免合入后回退。

| ID | 任务 | 优先级 | 测试/文件 | 关联 Finding / 矩阵 |
|---|---|---|---|---|
| C1 | 保持 `TestParseAnySub2SecretRefSupportsLegacyAndVersionedRefs` | P0 已有 | `store_test.go` | F-002 |
| C2 | 保持 `TestSellableUnitPredicateAcceptsLegacyAndVersionedSub2Refs` | P0 已有 | `customer_shelf_commerce_test.go` | F-002 |
| C3 | 保持 `TestApplyCurrentPickupCredentialsReplacesOnlyMatchingDeliveredIdentity` | P0 已有 | `customer_pickup_delivery_test.go` | F-003 |
| C4 | 保持 `R-INGEST-17_rejects_stale_credential_replay` | P0 已有 | `supply_parallel_ingest_race_test.go` | F-004 |
| C5 | 提链再跑一次：`go test ./...` + `CODEXFLOW_TEST_DATABASE_URL` 下 RaceMatrix | P0 | 提链临时测试库 | [acceptance-matrix.md](acceptance-matrix.md) |
| C6 | （建议）增加“历史订单下载在 credential refresh 后返回最新指纹”的 PG 集成测试 | P1 | 新 integration test | F-003 / S-TTL-03 邻近 |
| C7 | （建议）增加 sellable SQL 集成：versioned secret_ref 时 shelves.available > 0 | P1 | shelf commerce integration | F-002 |

**出门标准：** 无提链手工环境也能挡住 F-002/F-003/F-004 回退。

---

### Phase D — 合入策略（P0，需用户确认分支名）

**背景：** 用户原始要求“完善后合并到 `dev`”，但仓库当前不存在 `dev` / `origin/dev`；权威分支是 `main`。  
`feat/parallel-delivery` 正在改重叠文件，**禁止**在该 worktree 脏时直接 hard-reset 或强推。

#### D 方案（按推荐顺序）

| 方案 | 动作 | 适用 | 风险 |
|---|---|---|---|
| **D-A（推荐）** | 从最新 `main` 创建本地 `dev`（或 `integration/dev`），把 `fix/final-e2e-validation` rebase/merge 进去，再开 PR：`dev` ← 本分支 或 `main` ← `dev` | 需要保留“先合 dev 再合 main”的流程 | 低；需用户确认创建 `dev` |
| **D-B** | 直接开 PR：`main` ← `fix/final-e2e-validation` | 没有独立 dev 流程时 | 中；需避开 parallel-delivery 冲突窗口 |
| **D-C** | 暂留本分支，等 `feat/parallel-delivery` 合入/让路后再合并 | 并行交付优先级更高时 | 合入延迟；本分支需定期 rebase |

#### D 执行清单（选定方案后严格按序）

1. `git fetch origin`  
2. 在本 worktree：`git rebase origin/main` 或 `merge origin/main`（优先 rebase，若冲突大则 merge）  
3. **重点冲突文件预审：**  
   - `customer_pickup_delivery.go`（F-003 最新凭据合并 vs parallel delivery）  
   - `store.go`（secret_ref 解析 vs parallel delivery）  
   - `docs/supply-upload-and-delivery.md`  
4. 冲突解决原则：  
   - **不得丢掉** `applyCurrentPickupCredentials` / `useLatestCredentials=true`  
   - **不得丢掉** `parseAnySub2SecretRef` 与货架 `redis:sub2:v1:%`  
   - **不得丢掉** `rejectStaleCredentialRows`  
   - parallel-delivery 的并发交付能力以“两者并存”为目标，不二选一删掉  
5. 提链或 CI 复跑 Phase C  
6. 创建 PR（标题/摘要引用 F-001…F-004 与本计划路径）  
7. 合并后回写 [run-log.md](run-log.md)：合入 SHA、目标分支、冲突文件清单  

**出门标准：** 集成分支包含本轮修复；并行交付分支若未合，至少有书面冲突预案。

---

### Phase E — 生产 canary（P0，独立维护窗）

**硬约束：** 不得把本轮过期 551/553 样本写入生产可售库存。

| 步骤 | 动作 | 门禁 | KB |
|---|---|---|---|
| E0 | 备份 binary / PG / Redis / Nginx | 清单勾选 | [production-cutover.md](../supply-parallel-ingest/production-cutover.md) |
| E1 | 确认 migration `031` 已在生产；本轮**无新 migration** | schema 回传 | [09-deploy-extract.md](../supply-identity-ttl/09-deploy-extract.md) |
| E2 | Nginx `client_max_body_size ≥ 258m`，`proxy_request_buffering off` | 代理探测 | teampro 契约 §3 |
| E3 | 部署含 `690d8f7` 修复的二进制 | build SHA 记录 | run-log |
| E4 | teampro / 操作台切换 NDJSON 客户端（或本仓库 example） | 小文件 `202`+轮询 | F-001 |
| E5 | canary：合成/非过期 fixture `100 → 1k → …` | 每档 reconcile：batch 计数、items、identity owner、sellable、Redis secret | parallel-ingest cutover |
| E6 | 抽检：货架 `available>0`（versioned ref 路径） | 防 F-002 回归 | shelves API |
| E7 | 抽检：同一已购订单在 PUT/重授权后重下为新指纹 | 防 F-003 回归；用**授权测试号** | pickup download |
| E8 | 抽检：故意上传更旧 `credentials.expires_at` → rejected | 防 F-004 回归 | uploads items |
| E9 | Hub live 仍默认关；仅授权窗口开三门闩 | 关闭时 propagate 明确冲突 | hub-push-scheme |
| E10 | 回滚预案 | `CODEXFLOW_SUPPLY_PARALLEL_INGEST=0` drain；必要时回旧 binary | production-cutover |

**出门标准：** canary 全绿且无真实过期样本进入客户交付路径。

---

### Phase F — 观测性与后续增强（P2，不阻断合入）

| ID | 任务 | 说明 | 关联 |
|---|---|---|---|
| F1 | expiry reconcile worker 或运维视图 | 物化 `expired` 状态或监控视图强制 `expires_at>now()` | F-006 |
| F2 | 管理台上传 UI 若仍走 multipart，改为 NDJSON/轮询 | 与 example 对齐 | F-001 |
| F3 | teampro 实机联调 T-01…T-09 在生产 canary 账号上勾选 | 不用过期样本 | [07-acceptance.md](../supply-identity-ttl/07-acceptance.md) |
| F4 | 10k/60s benchmark grid 在生产形 clone 复跑 | 性能门，非功能正确性门 | parallel-ingest README |
| F5 | 知识库归档：合入后在 README 标注“隔离环境已清理；结论以 Git 为准” | 审计收口 | 本目录 |

---

## 4. 缺陷驱动修复矩阵（执行优先级）

| Finding | 严重度 | 合入阻断 | 状态 | 下一动作 |
|---|---|---|---|---|
| F-001 旧 multipart 客户端/文档 | 高 | 是（文档+客户端） | 已修已提交 | Phase B 扫残留 docs |
| F-002 versioned secret 不可售 | 阻断 | 是 | 已修已提交 | Phase C/E 回归 |
| F-003 历史订单旧令牌 | 高 | 是 | 已修已提交 | Phase C6 建议加强测；E7 抽检 |
| F-004 旧凭据回放回滚 | 高 | 是 | 已修已提交 | Phase B2/B3 文档；E8 抽检 |
| F-005 手工订单不 push | 契约 | 否 | 保留 | 文档说明即可 |
| F-006 status 未物化 expired | 低 | 否 | 已记录 | Phase F1 |

---

## 5. 链路过程图（审计用）

```text
操作台/Supplier
  POST application/x-ndjson + Idempotency/Count/Bytes/SHA256
        |
        v
  202 accepted batch ---- poll ----> completed | completed_with_rejections | failed
        |
        +--> Redis AES-GCM secret (legacy 或 redis:sub2:v1:*)
        +--> PG identity / credential_revision / supply_unit / TTL anchor
        |
        v
  货架 ListInventoryShelves (sellable: ready + expires_at>now + secret_ref 合法)
        |
        v
  客户购买 CreatePickupOrder / take
        |
        +--> 手工订单：网站下载（每次合并当前凭据）—— 不自动 Hub push
        +--> 自动补池订单：Hub import + warranty + propagate
        |
        v
  重授权上传（全量或增量）
        |
        +--> 同指纹 => duplicate
        +--> 新指纹且 credential_expires_at 更新 => updated（TTL pinned）
        +--> 新指纹但 credential_expires_at 更旧 => rejected（防回放）
        |
        v
  客户重新下载 / Hub propagate => 最新令牌
```

对应实测证据段落：

- 551/553 / 购买 / Hub / 压测 / TTL → [run-log.md](run-log.md)  
- 缺陷与修复 → [findings.md](findings.md)  
- 勾选结论 → [acceptance-matrix.md](acceptance-matrix.md)

---

## 6. 环境与安全门禁（每阶段复查）

| 门禁 | 规则 |
|---|---|
| 数据隔离 | 仅独立 DB、独立 Redis prefix、独立端口；生产进程不动 |
| 敏感数据 | 原始 JSON 0600；不入库；日志只留 SHA/计数/batch id |
| Hub | 默认关闭 live；隔离 mock 才允许私网测试开关 |
| 压测 | 先 admission/429 行为，再吞吐；不冲垮生产 |
| 清理 | 阶段结束删除临时密钥、Cookie、NDJSON、mock 状态；DB/Redis 按审计决定快照或删除（本轮已删除） |
| Git | 只在用户明确要求时 commit/push/merge；不改 git config；不 force-push main |

---

## 7. 建议执行顺序（Agent 下一刀）

1. **立刻（本会话可继续）：** 完成 Phase A（本文件 + README/矩阵/findings 对齐）。  
2. **下一会话 / 同会话续作：** Phase B 残留文档订正。  
3. **合入前：** Phase C5 提链复跑测试。  
4. **停下来问用户：** Phase D 选 D-A / D-B / D-C（因无 `dev` 分支且存在并行冲突面）。  
5. **合入后另开维护窗：** Phase E canary。  
6. **排期：** Phase F 观测性。

---

## 8. Phase A 勾选（本文件落地时）

- [x] A1 写入本计划
- [x] A2 README 索引指向本计划
- [x] A3 acceptance-matrix「尚未完成」与现状对齐
- [x] A4 findings 与提交 SHA / 后续阶段对齐
- [x] A5 并行 worktree 冲突面写入 §0.6

## 8b. Phase B/C 勾选（2026-08-12 14:55）

- [x] B1–B3 / B6 文档订正
- [x] B4 下载 handler 重复 err 清理
- [x] B5 Supplier smoke
- [x] C5 提链 `go test` + `-race` RaceMatrix
- [x] 吞吐 / 并发 / 旧回放压测门禁
- [x] F-007 数据竞争修复并复验
- [x] D 合入目标确认：PR → `main`（用户 2026-08-12 指定）
- [ ] E/F 生产 canary 与观测性长尾（合入后，不阻断本 PR）

## 9. 变更记录

| 时间 (UTC+8) | 变更 |
|---|---|
| 2026-08-12 07:xx | 隔离实测与 F-001…F-004 修复、提交 `690d8f7` / `c6c8987`。 |
| 2026-08-12 14:37 | 初版详细计划：固化已完成验收、分阶段 A–F、知识库审计索引、合入冲突面与 canary 门禁；完成 Phase A。 |
| 2026-08-12 14:55 | Phase B/C：文档订正、F-007 race 修复、RaceMatrix `-race` 与吞吐/并发压测门禁通过。 |
