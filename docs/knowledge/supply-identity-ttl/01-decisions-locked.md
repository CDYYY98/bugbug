# 01 — 已锁定决策

不可在实现过程中 internally 摇摆。变更须修订本文件并同步 `07-acceptance.md`。

| ID | 决策 | 说明 |
|----|------|------|
| **S1** | 身份键 = `(workspace, email)` | `supply_identities` 唯一约束改为 `(workspace_external_id, canonical_email_normalized)`；advisory lock = `hashtextextended(ws \|\| '|' \|\| email, 0)`。 |
| **S2** | Redis 一人一密 | `secret_ref = redis:sub2:workspace:<ws>:email:<email_normalized>`；禁止同 WS 多邮箱共享一份密文。 |
| **S3** | WS TTL 首传锚定 | 表 `supply_workspace_ttl_anchors`；该 WS **第一次**任一成品 `inserted` 时用请求 `service_expires_at` 定锚；同 WS 后续新邮箱 **继承**锚点；`updated`/售后 PUT **pinned** 不改 `expires_at`。 |
| **S4** | 废弃 Team 默认 `first_seen_plus_1h` | Team / `sub2_bundle_v1` 上传路径不得再用 `now+1h` 作为 unit 货架钟；`quality_snapshot.clock_rule` 改为 `workspace_ttl_anchor`。 |
| **S5** | 售后按邮箱定位并支持一车批量 | `PUT /admin/api/supply/accounts/{workspace_id}/credentials?email=`；scan/propagate 支持 `targets:[{workspace_id,email}]`；兼容顶层 `workspace_ids + email`；仅 `workspace_ids` 时表示该 WS 下全部 owned 账号。scan、propagate、resolve 均按**账号数**最多 5000。 |
| **S6** | 探测 API 一期必做 | `exists(ws,email)` 必做；uploads `dry_run` **已由异步 NDJSON 协议移除**（返回 `supply_upload_dry_run_removed`），隔离真实小批次替代；`inventory/levels` 放二期，不挡 teampro Live 联调。 |
| **S7** | 迁移纪律 | 双读（新键优先，旧 `redis:sub2:workspace:<ws>` 只读回落）→ 迁写旧 identity 为 `(ws, email_from_secret)` → 删除 `supply_identities_workspace_global_uq`；**禁止**自动展开历史多成品。 |

## 已拍板的实现默认

1. **邮箱**：取 credentials.email / account.name，归一化 `lower(trim)`；缺失 → 该条 `rejected`。
2. **同 WS + 新邮箱** → 新 identity + 新 ready unit（补号）；TTL = 锚点。
3. **同 WS + 同邮箱 + 同指纹** → `duplicate`。
4. **同 WS + 同邮箱 + 指纹变** → `updated`（换 secret；TTL pinned）。
5. **跨 WS + 同邮箱** → 两个独立 identity（保持）。
6. **文件内去重键** 从纯 WS 改为 `(ws, email)`。
7. **分支**：`feat/supply-identity-email-ttl`；提链部署后才开 teampro Live 小车联调。
8. **健康表**：`supply_account_health.workspace_external_id UNIQUE` 改为以 `identity_id` 为唯一真相（已是 PK）；去掉或放宽 WS 级 UNIQUE，改为 `(workspace_external_id, email_normalized)` 唯一，与身份对齐。
9. **大批上传**：`application/x-ndjson` 原始 body 上限 **256 MiB**，`accounts` 仍为 1–10000，必须能接收 teampro 单车至少 3000 个账号；成功为 `202` 并轮询终态。
10. **teampro Key**：普通外部供货默认 `scope=supplier`；可信 teampro 因需调用 `/admin/api/*` 售后链，使用 `scope=admin + role=operator`，并在首供、PUT、propagate 及 Key 轮换期间保持同一 `operator_username`。

## 否决项

| 否决 | 原因 |
|------|------|
| 继续纯 WS 身份 | 与「一件一号」冲突 |
| 补号刷新 `expires_at` 为 now+1h | 与 S3 冲突 |
| PUT 不带 email 却假定唯一成品 | 同 WS 多邮箱无法定位 |
| 自动把旧一车展开成 800 unit | 本地无历史邮箱列表，会臆造库存 |
| 一期强依赖 inventory/levels | S6：不挡联调 |
| 路径风格 `.../{ws}/{email}/credentials` 作为唯一方案 | 采用 query `?email=` 兼容现有路径 |

## 商业口径（再钉死）

- SKU：`team_1h`，基准价 ¥5。
- 一件库存 = 一个成品号。
- 非目标：¥5 卖「一整车多号打包」。
