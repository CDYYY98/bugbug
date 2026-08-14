# 环境变量与运行配置

> 日期：2026-07-30  
> 状态：与当前 Go 代码 `os.Getenv` 一致。  
> 生产 env 文件：`/srv/codexflow/.env`（mode `600`）。  
> **禁止**在文档、工单、聊天中粘贴真实密钥；轮换后只写入 secrets 文件。

---

## 1. 一览

| 变量 | 必需 | 默认 | 用途 |
|---|---|---|---|
| `CODEXFLOW_REDIS_URL` | 建议；真实 Sub2 供货必需 | `redis://127.0.0.1:6379/0` | 内部 join 资源，以及供货 Sub2 AES-GCM 凭据仓 |
| `CODEXFLOW_REDIS_PREFIX` | 否 | `codexflow` | Redis key 前缀 |
| `CODEXFLOW_REDIS_POOL_SIZE` | 否 | `GOMAXPROCS*16`（≥64） | 连接池 |
| `CODEXFLOW_MASTER_KEY` | 否*；生产真实供货必需 | 本地 `runs/go/.master-key` | AES-GCM 加密 Redis 中的 token/代理/Sub2 account object |
| `CODEXFLOW_DATABASE_URL` | 客户门户 | 无 | PostgreSQL；缺省则客户仓储为 nil |
| `CODEXFLOW_APPLY_MIGRATIONS` | 否 | 空 | `1` 时启动应用 migrations |
| `CODEXFLOW_ADMIN_USERNAME` | 生产运营 | 无 | 与 hash **成对**；都空=关闭 Basic Auth |
| `CODEXFLOW_ADMIN_PASSWORD_HASH` | 生产运营 | 无 | bcrypt hash（非明文） |
| `CODEXFLOW_R2_ENDPOINT` | R2 | 无 | HTTPS S3 兼容 endpoint |
| `CODEXFLOW_R2_BUCKET` | R2 | 无 | bucket 名 |
| `CODEXFLOW_R2_ACCESS_KEY_ID` | R2 | 无 | access key |
| `CODEXFLOW_R2_SECRET_ACCESS_KEY` | R2 | 无 | secret |
| `CODEXFLOW_ARTIFACT_KEY_ID` | R2 加解密 | 无 | 密钥版本 id |
| `CODEXFLOW_ARTIFACT_KEY` | R2 加解密 | 无 | 32-byte key 的 base64/编码材料 |
| `CODEXFLOW_HUB_LIVE_PUSH` | 客户 Hub 外部写入 | 空（关闭） | 仅值为 `1` 时允许真实 Hub validate/import/propagate；还需客户 Hub 自身 `live_push_enabled=true` |
| `CODEXFLOW_TEST_DATABASE_URL` | 仅测试 | 无 | 集成测试；生产勿设 |
| `CODEXFLOW_SMTP_ENABLED` | 邮箱 OTP/到货信 | 空 | `1` 启用发信 |
| `CODEXFLOW_SMTP_HOST` | SMTP | 空 | 如 `smtp.resend.com` |
| `CODEXFLOW_SMTP_PORT` | SMTP | `465` | 端口 |
| `CODEXFLOW_SMTP_USERNAME` | SMTP | 空 | 如 `resend` |
| `CODEXFLOW_SMTP_PASSWORD` | SMTP | 空 | **仅部署机**；勿入库 |
| `CODEXFLOW_SMTP_FROM` | SMTP | `noreply@akkkkk.top` | From 地址 |
| `CODEXFLOW_SMTP_FROM_NAME` | SMTP | `BugTeam` | From 显示名（爆炸车 Team 补货运营台） |
| `CODEXFLOW_SMTP_SSL` | SMTP | `1` | 隐式 TLS（465） |
| `CODEXFLOW_SMTP_STARTTLS` | SMTP | `0` | STARTTLS |
| `CODEXFLOW_EMAIL_OTP_EXPIRE_MIN` | OTP | `10` | 验证码有效分钟 |
| `CODEXFLOW_EMAIL_OTP_INTERVAL_SEC` | OTP | `60` | 发码间隔 |
| `CODEXFLOW_EMAIL_OTP_MAX_ATTEMPTS` | OTP | `5` | 错码上限 |
| `CODEXFLOW_EMAIL_OTP_LENGTH` | OTP | `6` | 验证码长度 |
| `CODEXFLOW_EMAIL_OTP_DEV_CAPTURE` | 仅开发 | 空 | `1` 时 OTP 可本地捕获（无 SMTP） |
| `CODEXFLOW_EMAIL_OTP_PEPPER` | 生产 OTP | 建议 | HMAC pepper；缺省回落 `CODEXFLOW_MASTER_KEY`；SMTP 启用时二者必有其一 |
| `CODEXFLOW_TRUST_PROXY` | 反代 | 空 | `1` 时才信任 `X-Real-IP` 做限流 |

\* 多实例必须显式同一 `CODEXFLOW_MASTER_KEY`。

---

## 2. 命令行开关（`main.go`）

| 开关 | 作用 |
|---|---|
| `-host` | 默认 `127.0.0.1` |
| `-port` | 默认 `8000` |
| `-migrate-only` | 只跑 PG migrations 后退出（需 `CODEXFLOW_DATABASE_URL`） |
| `-verify-r2` | 检查 bucket 可达后退出 |
| `-smoke-test-r2` | 加密上传/下载/删除探针后退出 |
| `-export-local-hub-preview <file\|->` | 读取已保存 Hub 的容量汇总，输出脱敏快照；`-` 写到 stdout |
| `-local-hub-preview-file <file>` | 加载脱敏快照并开启本机只读预览；仅允许监听 `127.0.0.1`、`::1` 或 `localhost` |
| `-local-hub-preview-customer <login\|email>` | 导出 Hub 快照时的客户登录名或邮箱；导出命令必填 |
| `-local-hub-preview-hub <id>` | 多个已保存 Hub 时选择要读取的 Hub |

生产 BT 命令：

```text
/srv/codexflow/codex-flow-linux -host 127.0.0.1 -port 8000
```

---

## 3. 分组说明

### 3.1 Redis（内部作业 + 真实供货凭据）

- 存：账号池、代理、join/team-auth 任务、结果、日志，以及运营上传的真实 Sub2 account object
- 敏感字段：AES-GCM；密钥来自 `CODEXFLOW_MASTER_KEY` 或 `runs/go/.master-key`
- Sub2 逻辑引用：`redis:sub2:workspace:<workspace_id>:email:<email_normalized>`；迁移窗口可只读回落旧纯 WS ref；实际 Redis key 还带 `CODEXFLOW_REDIS_PREFIX`
- **不是**客户余额/订单/库存状态真相源；这些仍在 PostgreSQL
- 生产多实例必须使用相同 Redis、相同 prefix 和相同 `CODEXFLOW_MASTER_KEY`，否则上传节点写入的账号无法被 take 节点解密

### 3.2 PostgreSQL（客户商业）

- URL 形态：`postgres://codexflow@127.0.0.1:5432/codexflow?sslmode=disable`（无密码本地示例；生产从 secret 注入认证参数）
- 未配置时：默认**拒绝启动**（避免 HTML 可开但 `/api/customer/*` 全 503）。仅本地无门户工具可设 `CODEXFLOW_ALLOW_NO_DATABASE=1`
- `.env` 若写 `export CODEXFLOW_DATABASE_URL=...`，用 shell `source` 没问题；任何非 shell 加载器必须去掉 `export ` 前缀，否则会读成空
- Hub 推送准入（导入 + 凭据重推共用）：`CODEXFLOW_HUB_ACTIVE_WEIGHT`（每 Hub in-flight，默认 32）、`CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT`（全进程天花板，默认 160）、`CODEXFLOW_HUB_ADMISSION_TIMEOUT`（默认 60s）
- Hub 凭据重推（可选）：`CODEXFLOW_HUB_CREDENTIAL_REPUSH_CONCURRENCY`（默认 32）、`CODEXFLOW_HUB_CPA_CREDENTIAL_REPUSH=0` 只关 CPA 同名覆盖分支
- 测试库：`CODEXFLOW_TEST_DATABASE_URL` 指向隔离库（如 `codexflow_test`）
- 真实账号供货同时依赖 PostgreSQL 与 Redis：PG 保存 upload batch、workspace identity、credential `secret_ref` 和 `supply_units`；Redis 保存凭据密文。任一端未初始化时上传/真实交付不可用

### 3.3 运营 Basic Auth

```text
CODEXFLOW_ADMIN_USERNAME=admin
CODEXFLOW_ADMIN_PASSWORD_HASH=$2a$...   # bcrypt
```

- 只设其一 → 进程启动失败
- 都空 → `/admin/` **无** Basic Auth（仅限本地开发；生产禁止）
- 明文密码可另存 `/run/secrets/codexflow-admin.env`（600），**不要**进 `.env` 明文密码字段

### 3.4 R2 与 artifact 密钥

用于订单 artifact 加密对象存储：

```text
CODEXFLOW_R2_ENDPOINT=https://<accountid>.r2.cloudflarestorage.com
CODEXFLOW_R2_BUCKET=...
CODEXFLOW_R2_ACCESS_KEY_ID=...
CODEXFLOW_R2_SECRET_ACCESS_KEY=...
CODEXFLOW_ARTIFACT_KEY_ID=v1
CODEXFLOW_ARTIFACT_KEY=<32-byte material>
```

未配置 R2 时，订单 `take` 仍以 `storage_state=inline` 返回真实 artifact。配置完整 R2 + 32-byte artifact key 后，take 写 `pending` outbox，随后上传 AES-GCM 密文并转为 `ready`；Sub2 下载格式/文件名为 `sub2_bundle_v1` / `sub2.json`，预签名链接有效期 1 小时。

R2 只改变下载存储方式，不改变 PostgreSQL 结算幂等性。上传到 R2 的对象也不得以明文形式进入访问日志或对象元数据。

### 3.5 teampro、Hub 门闩与大批请求

- teampro 首供 + 售后使用 `scope=admin + role=operator` 的 Admin API Key，并固定绑定首次供货的 `operator_username`；普通外部供货默认使用 `scope=supplier`。
- Key 不写入本服务 `.env`；应保存在 teampro 的受控 secret store。轮换顺序为“同绑定新 Key → Probe → 滚动切流 → 撤销旧 Key”，详见 `knowledge/supply-identity-ttl/11-teampro-supply-contract.md`。
- `CODEXFLOW_HUB_LIVE_PUSH` 默认关闭。只有已授权联调才设为 `1`；关闭时 propagate 返回明确阻断，不得把它当随机重试错误。
- 应用接受最大 **256 MiB** `application/x-ndjson` upload body（旧 multipart 同步上传已移除）。反向代理建议 `client_max_body_size 258m`、`proxy_request_buffering off`、upload/scan 读写超时至少 120 秒。
- 若有 CDN/WAF/LB，必须逐层同步 body 和 timeout；生产开启 teampro Live 前先完成 3000 账号 HTTP 验收。

---

## 4. 生产文件布局

| 路径 | 内容 |
|---|---|
| `/srv/codexflow/.env` | 运行时全部 `CODEXFLOW_*`（600） |
| `/run/secrets/codexflow-admin.env` | 运营账号明文备份（600） |
| `/run/secrets/codexflow-cloudflare.env` | R2/CF 机密备份（600）；发生任何暴露后须立即轮换 |
| `/srv/compose/codexflow-postgres/.env` | PG 容器 | 

BT Go Project 的 `env_file` 必须指向 `/srv/codexflow/.env`。历史事故：面板改写 env 丢掉 auth → 表现为 `/admin` 无 401。

---

## 5. 本地开发最小集

```powershell
$env:CODEXFLOW_REDIS_URL = 'redis://127.0.0.1:6379/0'
# 本地默认可自动生成 master key；多实例/生产必须显式固定：
$env:CODEXFLOW_MASTER_KEY = '<shared-master-key-material>'
# 可选客户门户：
$env:CODEXFLOW_DATABASE_URL = 'postgres://codexflow@127.0.0.1:5432/codexflow?sslmode=disable'
$env:CODEXFLOW_APPLY_MIGRATIONS = '1'
# 可选运营台：
$env:CODEXFLOW_ADMIN_USERNAME = 'admin'
$env:CODEXFLOW_ADMIN_PASSWORD_HASH = '<bcrypt>'
go run . -host 127.0.0.1 -port 8000
```

### 5.1 本机只读 Hub 容量预览

该流程只用于查看当前 Hub 的脱敏容量汇总。导出代码只执行 PostgreSQL 查询和 Hub `GET /api/v1/admin/accounts`，不会创建订单、写余额、保存配置或触发推送。

1. 在持有已保存 Hub 配置和解密材料的受控环境导出快照：

```text
codex-flow-linux -export-local-hub-preview - -local-hub-preview-customer <customer-login>
```

   Sub2 必须已有保存的监控分组；导出器缺少该分组时会拒绝，而不会创建分组、写回配置或触发任何 Hub 写操作。

2. 将 stdout 保存为本机 `runs/local-preview/hub-snapshot.json`。快照 schema 会拒绝未知字段，且只含 Hub 类型、可调度账号数、配置并发、采样时间和状态；不含 Hub 地址、密钥、密文、分组、客户身份或任何账号明细。
3. 本机启动预览。即使 shell 中有 `CODEXFLOW_DATABASE_URL`，预览模式也会忽略它：

```powershell
go run . -host 127.0.0.1 -port 8000 -local-hub-preview-file runs/local-preview/hub-snapshot.json
```

4. 打开 `http://127.0.0.1:8000/?local_hub_preview=1`。这个专用模式只允许本机客户端读取预览接口；其他客户 API 返回 404，写请求返回 405，且不会启动后台 worker。

快照写入使用私有临时文件再替换目标文件；在 POSIX 系统上模式为 `0600`。Windows 上不要仅依赖 Unix mode 断言 ACL，仍应把文件保存在当前用户的受控目录。OAuth 美元额度、消耗速率、实时并发占用与连续供给预测没有可靠数据源时必须明确显示为“未提供”，不能显示成 `$0`。

集成测试：

```powershell
$env:CODEXFLOW_TEST_DATABASE_URL = 'postgres://.../codexflow_test?sslmode=disable'
go test ./...
```

---

## 6. 变更规则

1. 新增 env 必须改本文件 + `operations-deployment-boundaries.md`（若影响发布）。
2. 密钥只出现在 600 文件；文档用占位符。
3. 轮换 R2/Admin 后做：`401/200` 路由烟测 +（如适用）`-verify-r2`。teampro Admin Key 必须先 Probe 和切流，最后才撤销旧 Key。
4. 禁止把 `.env` 提交 git 或贴进 issue。
