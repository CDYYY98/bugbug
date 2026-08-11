# 09 — 提链部署回传（extract / bugteam.team）

> 日期：2026-08-11  
> 主机：extract `/www/wwwroot/codexflow`  
> 分支：`feat/supply-identity-email-ttl`
>
> 本页“已执行/冒烟”只证明 026/027 身份与 TTL 版本曾部署。teampro 批量/请求兼容收口属于后续 PR，**尚不能据此认定生产已部署**；必须核对新 build SHA 并重新跑本页验收。

## 已执行

1. PG 备份：`backups/codexflow-pre-026-*.dump`
2. 二进制备份：`codex-flow-linux.bak.identity-ttl-*`
3. `codex-flow-linux -migrate-only` 应用 `026_supply_identity_email_ttl.sql`
4. 带 `.env` 重启：`127.0.0.1:8000`；确认未泄漏 `CODEXFLOW_APPLY_MIGRATIONS=1` 进常驻进程

## 冒烟

| 检查 | 结果 |
|------|------|
| `GET /` | 200 |
| `GET /api/customer/dashboard` | 401（门户已初始化） |
| `GET /admin/api/supply/accounts/exists` 无鉴权 | 401 |
| `supply_schema_migrations` 含 026 | 是 |
| `supply_workspace_ttl_anchors` | 存在 |
| `supply_identities_workspace_email_uq` | 存在 |
| 旧 `supply_identities_workspace_global_uq` | 已删除 |

部署时点库存约：35 identities / 9 anchors（历史 unit 回填）。

## 对 teampro 的契约摘要

| 项 | 行为 |
|----|------|
| 身份 | `(workspace_id, email)` → 一成品一库存 |
| Redis `secret_ref` | `redis:sub2:workspace:<ws>:email:<email>`（读路径可回落旧纯 WS 键） |
| TTL | 该 WS 首次 `inserted` 用表单 `service_expires_at` 定锚；补号继承；`updated`/PUT pinned |
| uploads | 支持 `dry_run=1` / form `dry_run=true` |
| exists | `GET|POST /admin/api/supply/accounts/exists` |
| 售后 PUT | `PUT /admin/api/supply/accounts/{workspace_id}/credentials?email=` |
| scan/propagate | 本 PR 目标：支持 `targets`、`workspace_ids + email`、仅 `workspace_ids` 三种请求；scan / propagate / resolve 上限统一为 5000 账号；需部署新 build 后验收 |
| uploads 容量 | 本 PR 目标：单文件 64 MiB、至少 3000 账号、逐邮箱 items 完整；需部署新 build 后验收 |

完整的待部署验收、Key 轮换与回滚步骤见 [11-teampro-supply-contract.md](11-teampro-supply-contract.md)。

## 审计修复回传（同分支后续提交）

安全/缺陷审计 + 竞态矩阵后已合入：

- take 去重改为 `secret_ref`（同 WS 多邮箱 qty>1 可交付）
- TTL 首锚：`ttl|ws` advisory + `ON CONFLICT`
- targets/exists：按 `(ws,email)` 直查，不再 LIMIT 500 后过滤
- upload `updated`/`duplicate` 与 dry_run：ownership 对齐
- dual-read：person miss 时 legacy 必须 email 匹配；启动回填 person Redis
- upload/PUT/propagate 共用 `supply-account:ws|email` 锁
- migration `027`：退休无邮箱 identity 的 unit，并清理 health

竞态矩阵（extract `codexflow_test`）：S-ID-01/03、S-TTL-01/02、S-API-01/02、S-RACE-02/05 全绿。

