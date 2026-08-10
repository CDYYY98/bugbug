# 运营与部署边界（production node / 宝塔）

> 公开仓库脱敏版：主机、域名、路径、账号和密钥存放位置均为示例值；真实生产参数只在受控运维文档中维护。

> 日期：2026-07-31  
> 状态：生产部署事实 + 操作边界。  
> 主机：`root@203.0.113.10`（production node）。  
> 域名：`https://example.com`。  
>
> 相关：`docs/production-deployment-migration-checklist.md`、`docs/development-vps-access.md`、`docs/environment-and-configuration.md`、`docs/postgresql-schema-and-migrations.md`、`docs/customer-api-and-state-machine.md`、`docs/admin-operations-api.md`、`docs/README.md`。

---

## 1. 进程与网络

| 组件 | 绑定 | 说明 |
|---|---|---|
| Go `codexflow` | `127.0.0.1:8000` | BT Go Project 管理；**禁止**直接公网监听 |
| PostgreSQL 16 | `127.0.0.1:5432` | BT Compose 项目 `codexflow-postgres` |
| Redis | `127.0.0.1:6379` | 队列/锁/缓存；**不是**客户账本 |
| 公网入口 | BT Nginx + Cloudflare TLS | 仅反代到 loopback Go |

```text
Internet
  → Cloudflare / TLS
    → BT Nginx (example.com)
      → 127.0.0.1:8000 codex-flow-linux
         ├─ PostgreSQL 127.0.0.1:5432   商业事实
         └─ Redis      127.0.0.1:6379   运行时
```

---

## 2. 路径与密钥位置

| 路径 | 用途 | 约束 |
|---|---|---|
| `/srv/codexflow/codex-flow-linux` | 生产二进制 | 由 scp + `mv` 原子替换 |
| `/srv/codexflow/.env` | 运行环境（见 `docs/environment-and-configuration.md`） | mode `600`；**禁止**打印内容 |
| `/var/log/codexflow/app.log` | 应用日志 | 不得含 token/密码/artifact 原文 |
| `/srv/compose/codexflow-postgres/.env` | PG Compose | 面板管理 |
| `/run/secrets/codexflow-admin.env` | 运营 Basic Auth 明文备份 | mode `600`；仅运维本机使用 |
| `/run/secrets/codexflow-cloudflare.env` | R2/Cloudflare 机密 | mode `600`；发生任何暴露后需轮换 |
| `/srv/codexflow/releases/codex-flow-linux` | 24h 临时开发账号上传区 | 只能由受限部署脚本校验后进入生产目录 |

Go 启动命令（BT 项目）：

```text
/srv/codexflow/codex-flow-linux -host 127.0.0.1 -port 8000
```

环境文件绑定：

```text
BT Go Project env_file = /srv/codexflow/.env
```

---

## 3. 路由边界

| 前缀 | 受众 | 保护 |
|---|---|---|
| `/` | 客户门户 HTML | 公开页面；业务 API 另鉴权 |
| `/api/public/status` | 健康/公开状态 | 无密钥；`{"status":"online",...}` |
| `/api/customer/*` | 客户 API | 会话 Cookie 或 `cfk_` Token；写请求 JSON + same-origin/Token 门 |
| `/admin/` | 运营 HTML | HTTP Basic Auth |
| `/admin/api/*` | 运营 API | HTTP Basic Auth；全表 `docs/admin-operations-api.md` |
| `/admin/operations/` | 旧生产 Team 作业台 | Basic Auth；内部资源操作 |
| `/admin/customers/` | 商品/加款/库存/开通 | Basic Auth |
| 旧 `/api/...` 运营路径 | — | 对公网返回 `404`（已迁到 `/admin/api`） |

写请求额外规则：

- 浏览器跨站写 → `403`
- 有效客户 API Token 可绕过浏览器 Origin 门（仍无 CORS 放行）
- 运营写全部要求 Basic Auth

---

## 4. 数据职责

| 存储 | 允许 | 禁止 |
|---|---|---|
| PostgreSQL | 组织、用户、会话摘要、钱包、hold、ledger、订单、商品、策略、API token digest、supply 单元/分配 | 明文密码、明文 API token、Hub key、上游 session |
| Redis | 旧作业队列、锁、限流、缓存，以及真实 Sub2 account AES-GCM 密文 | 客户余额真相、订单结算、明文凭据 |
| R2 | 订单 artifact AES-GCM 密文；Sub2 使用 `sub2_bundle_v1` / `sub2.json` | 明文 artifact、把独立 smoke 对象当客户交付 |
| 日志 | request 结果码、订单 public id、作业 id | 密码、OTP、QR、account JSON、Hub key、artifact 原文 |

---

## 5. 发布流程（必须）

完整可执行命令、migration 012 数据冲突预检、PG 备份、应用回滚与整库恢复条件见 `docs/production-deployment-migration-checklist.md`。本节只保留不可打乱的顺序：

1. 本机 `go test ./...`、`go vet ./...`、前端语法检查和 Linux amd64 构建，记录 SHA-256。
2. 使用仓库外临时 Key 上传候选二进制到 `/srv/codexflow/releases`，核对服务器摘要和 ELF 架构；此时不切换。
3. root/DB 运维创建并验证 PG custom-format 备份。
4. root/DB 运维运行 012/013 数据预检：workspace 不重复、同 identity 没有多个未 retired unit、没有半迁移对象、存在 enabled Sub2 商品；013 目标只能是无凭据/无 active allocation 的旧 `owned.invalid` 占位库存。
5. root 在生产目录加载 allowlist env，使用**候选二进制**执行 `-migrate-only`；禁止先重启新应用再补迁移。
6. 验证 migration ledger、上传表、唯一索引和 013 quarantine 结果齐全。
7. 执行 `/usr/local/sbin/deploy-codexflow` 原子切换；只通过宝塔 Go Project 管理进程。
8. 先做无凭据和供货 GET 只读冒烟，再开放运营上传；不要拿真实 Token 做无意义 POST 烟测。

`deploy` 无权读取生产 `.env` 或 PG Compose `.env`，因此涉及 schema 的发布不能只执行受限部署脚本。必须由 root/DB 运维先完成备份、预检和显式迁移；`CODEXFLOW_APPLY_MIGRATIONS=1` 仅作为启动幂等兜底，不替代发布前检查。

最低公网冒烟：

```text
GET  /                                      → 200
GET  /api/public/status                     → 200
GET  /admin/                                → 401（无凭据）
GET  /api/customer/balance                  → 401（无会话）
GET  /admin/api/supply/uploads              → 200（viewer+，只读）
GET  /admin/api/supply/operators/stats      → 200（viewer+，只读）
```

---

## 6. 运营动作边界

| 动作 | 允许方式 | 禁止 |
|---|---|---|
| 上架/改价商品 | `/admin/customers/` 或 `POST /admin/api/products` | 直接改 PG 跳过 ledger/审计意图 |
| 客户加款 | `POST /admin/api/wallets/topup`（写 `adjustment`） | 手工改 `posted_balance_fen` |
| 测试库存 | 旧 `/admin/api/inventory/seed` 已停用并返回 `410 Gone` | 新增 `owned.invalid` 占位库存，或把旧 seed 当真实产能 |
| 真实 Sub2 供货 | `POST /admin/api/supply/uploads`；workspace JWT 去重；Redis 密存 + PG 库存 | 直接写 PG Token、绕过批次统计、用邮箱或 `organization_id` 去重 |
| 客户开通 | 公开注册或 `POST /admin/api/customers` | 复用其他组织钱包 |
| 生产 Team 作业 | `/admin/operations/` | 从客户门户触发 |
| 外部 CPA/Sub2 推送 | **当前关闭** | 无书面授权/sandbox 契约前启用 live adapter |

---

## 7. 二进制运维开关

| 开关 | 作用 |
|---|---|
| `-host/-port` | 监听；生产固定 loopback |
| `-migrate-only` | 只跑 PG migrations |
| `-verify-r2` | 检查 R2 bucket 可达 |
| `-smoke-test-r2` | 加密上传/下载/删除探针 |

R2 smoke 使用随机内部 id，验证后删除；**不**创建客户订单。

---

## 8. 与齐射/旧作业文档的关系

- `docs/barrier-1000-concurrency.md` 描述 **内部 join 齐射**（Redis 账号池），属于 `/admin/operations/` 控制面。
- 客户门户商业履约使用 **PostgreSQL**；二者不得混为一谈。
- barrier 文档中“不上 PostgreSQL”仅针对 join 热路径，**不**否定客户账本已上 PG 的事实。

---

## 9. 事故与密钥

- Cloudflare/R2 凭据若在聊天或工单中出现，视为泄露：轮换后只写入受控 secrets 目录（`600`），再同步到运行所需 env，不写进 git/文档正文。
- 运营 Basic Auth 轮换：更新 `.env` 中的用户名与 bcrypt hash，保留明文备份于 secrets 文件，BT 重启后验证 `401/200`。
- 发现客户 artifact 含内部 `unit_id`/`secret_ref` 或其他订单账号视为缺陷。成功 Sub2 take 的 `artifact.accounts` 按设计包含本订单购买账号的 email/Token，因此必须组织隔离、`no-store` 且禁止日志记录正文。

---

## 10. 完成定义（部署侧）

部署“可用”至少同时满足：

1. 公网只打到 Nginx，Go/PG/Redis 均 loopback
2. 客户面与运营面路由隔离可测
3. 迁移版本可查询；发布可回滚到上一二进制
4. 日志与响应无秘密原文
5. 客户资金变动必经 ledger，不靠手工改余额
6. schema 发布前已完成可验证 PG 备份和重复数据预检；应用回滚与整库恢复条件清楚
