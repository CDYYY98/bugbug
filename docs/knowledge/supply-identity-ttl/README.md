# Supply 身份键 / TTL 锚点知识库

本目录是 BugTeam **成品号身份 = (workspace, email)**、**Team 空间 TTL 首传锚定**、**售后按邮箱定位** 的唯一权威文档。  
源起 teampro 交接 `14-teambug-api-adaptation-request.md`（归档见 [08-handoff-from-teampro.md](08-handoff-from-teampro.md)），并由 2026-08-11 的批量/兼容收口清单补充（见 [11-teampro-supply-contract.md](11-teampro-supply-contract.md)）。

实现与评审以本目录为准；旧手册 [supply-upload-and-delivery.md](../../supply-upload-and-delivery.md) 在改造完成前仅作历史参考。

## 阅读顺序

| 序 | 文档 | 用途 |
|----|------|------|
| 0 | [00-overview.md](00-overview.md) | 商业口径、与 teampro / 现有 upload 关系 |
| 1 | [01-decisions-locked.md](01-decisions-locked.md) | 已锁定决策 S1–S7 与否决项 |
| 2 | [02-current-baseline.md](02-current-baseline.md) | 改造前代码事实（纠正手册漂移） |
| 3 | [03-domain-and-ttl.md](03-domain-and-ttl.md) | 身份键、锚点表、Redis、补号/售后语义 |
| 4 | [04-api-contract.md](04-api-contract.md) | uploads NDJSON/202 / exists / PUT?email / targets（dry_run 已移除） |
| 5 | [05-migration-plan.md](05-migration-plan.md) | `026` 双读、迁写、禁止臆造展开 |
| 6 | [06-phased-roadmap.md](06-phased-roadmap.md) | 分支、分期文件清单、联调门 |
| 7 | [07-acceptance.md](07-acceptance.md) | 验收矩阵与测试名映射 |
| 8 | [08-handoff-from-teampro.md](08-handoff-from-teampro.md) | teampro 原文归档（只读） |
| 9 | [09-deploy-extract.md](09-deploy-extract.md) | 提链部署回传与联调门 |
| 10 | [10-race-matrix.md](10-race-matrix.md) | 并发 / 双读竞态矩阵 |
| 11 | [11-teampro-supply-contract.md](11-teampro-supply-contract.md) | teampro T-01～T-09、自包含联调/部署/回滚手册 |

## 工程入口（实现后）

- 迁移：`migrations/026_supply_identity_email_ttl.sql`（及健康表增量）
- 核心：`supply_upload.go`、`store.go`（Redis secret_ref）、`supply_account_manual_*.go`、`shelf_commerce.go`
- 测试：`TestSupply_Identity_*`、`TestSupply_TTL_*`（见 `07-acceptance.md`）
- 分支：`feat/supply-identity-email-ttl`

## 变更纪律

- 产品/契约决策变更必须先改 `01-decisions-locked.md`，再改代码。
- Team SKU 禁止回到 `first_seen_plus_1h` 作为默认货架钟。
- 禁止把历史「纯 WS」库存自动展开成 N 个邮箱 unit。
- teampro Live 联调门：本目录 Phase E 部署完成前不得默认开 Live。
