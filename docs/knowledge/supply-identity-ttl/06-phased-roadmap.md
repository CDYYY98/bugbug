# 06 — 分期路线图

分支：`feat/supply-identity-email-ttl`  
对端：teampro `feat/bugteam-auto-supply`（Auto/Live 默认关）

## Phase A — 文档（本目录）✅

- 知识库 00–08 + docs 索引指向  
- 不改生产二进制

## Phase B — Schema + 上传核心 ✅（代码已合入本分支）

| 项 | 文件 |
|----|------|
| 迁移 | `migrations/026_supply_identity_email_ttl.sql` |
| 上传 | `supply_upload.go`（复合锁/查找、锚点、继承 TTL、文件内去重、dry_run） |
| Redis | `store.go`（新 secret_ref、双读、校验前缀） |
| 货架 | `secret_ref LIKE 'redis:sub2:workspace:%'` 仍匹配新格式 |

出门：同 WS 两邮箱 → 两 ready unit；TTL 同锚点；`service_expires_at` 首传生效。

## Phase C — 售后 API ✅

| 项 | 文件 |
|----|------|
| 路由/handler | `server.go`、`supply_account_manual_*.go`、`supply_account_exists.go` |
| 健康 UQ | 含在 026 |
| PUT | `?email=`；scan/propagate 支持 `targets` |

出门：PUT?email= 只更新目标成品；scan/propagate `targets` 工作。

## Phase D — exists / dry_run + 验收测试 ✅（部分）

| 项 | 文件 |
|----|------|
| exists | `GET|POST /admin/api/supply/accounts/exists` |
| dry_run | uploads form/query `dry_run` |
| 矩阵 | `supply_identity_ttl_test.go`（S-ID-01 / S-TTL-01 / S-API-02，需 test DB） |

出门：短测 `go test -short` 绿；带 `CODEXFLOW_TEST_DATABASE_URL` 跑集成矩阵。

## Phase E — 提链 + teampro 联调

```text
1. PR 审过 → 合 main
2. 提链：备份 PG → 应用 026 → 部署二进制 → 冒烟 uploads/exists
3. 回传：身份键 / TTL 锚点 / secret_ref 变更摘要
4. teampro Ops：Base URL + Admin Key → Probe → 小车 Auto+Live
5. 验收 #10：bugteam ready 增量 = 本地首供成功数
6. 生产 Auto/Live 仍建议默认关、按需开
```

## 推荐顺序（总）

```text
docs (A) → 026+upload+redis (B) → aftercare (C) → exists/dry_run/tests (D) → deploy+联调 (E)
```

## 明确不做（本改造）

- teampro 热路径改造  
- inventory/levels（二期）  
- 旧库存自动展开  
- 代理制度以外的客户门户改动
