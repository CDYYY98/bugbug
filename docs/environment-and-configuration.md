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
| `CODEXFLOW_RETAIL_401_RECOVERY` | 散户已交付 401 巡检 | 空（关闭） | 仅值为 `1` 时启动散户 chatgpt.com probe + 换票 worker，并允许订单「检查 401」；与 `CODEXFLOW_DELIVERY_WARRANTY_ENABLED` 独立 |
| `CODEXFLOW_CHATGPT_BASE_URL` | 散户/运营扫号 probe | `https://chatgpt.com` | `probeCentralSupplyAccount` 目标；测试可指向 `httptest` |
| `CODEXFLOW_HUB_LIVE_READ` | 客户 Hub 状态采样 | 跟随 `CODEXFLOW_HUB_LIVE_PUSH` | `1` 强制启用、`0` 强制关闭；未设置时，实时推送已开启则自动进行只读容量采样 |
| `CODEXFLOW_HUB_ALLOW_INSECURE` | 否 | 空 | `1`/`true`/`yes`/`on` 时允许内网/回环 Hub；公网 `http://` 与 `https://` 均已允许，不再强制 HTTPS |
| `CODEXFLOW_TEST_DATABASE_URL` | 仅测试 | 无 | 集成测试；生产勿设 |
| `CODEXFLOW_SMTP_ENABLED` | 邮箱 OTP/到货信 | 空 | `1` 启用发信 |
| `CODEXFLOW_ARRIVAL_MAIL_ENABLED` | 到货信工人 | 空 | 默认开；`0` 只停到货信，不影响 OTP |
| `CODEXFLOW_ARRIVAL_MAIL_INTERVAL_MIN` | 到货信按人合并 | `30` | 同一邮箱最少间隔分钟；只在订单 `completed` 后发，部分到货不发 |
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
| `CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP` | 注册 OTP | `1`（缺省开启） | `0`/`false` 时注册不发、不校验邮箱验证码；找回密码仍要验证码。关闭时注册仍写入 `email_verified_at`，否则无法登录 |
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
- Hub 异步推送：`CODEXFLOW_PICKUP_PUSH_CLAIM_LIMIT`（并行 job 数，默认 16，硬顶 64；工人重叠领取，一笔大单只占 1 槽）、`CODEXFLOW_HUB_PUSH_CLAIM_LIMIT`（每个 job 每波认领座位数，默认 100）、`CODEXFLOW_HUB_IMPORT_HTTP_TIMEOUT`（导入 POST，默认 60s）、`CODEXFLOW_HUB_GROUPS_HTTP_TIMEOUT`（门户 `/groups` 与 validate，默认 5s）、`CODEXFLOW_HUB_RUNNING_TIMEOUT`（running 租约收尸，默认 10m）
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
- `CODEXFLOW_HUB_LIVE_READ` 未设置时跟随 `CODEXFLOW_HUB_LIVE_PUSH`：已开启实时推送的部署会自动进行只读容量采样；设为 `0` 可显式关闭，设为 `1` 可在不启用推送时单独读取。它绝不因此开启 Hub 写入，状态读取也不能替代推送授权。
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

## 5. 启动配置与 Hub 状态读取

### 5.1 本地开发最小集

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

### 5.2 正式 Hub 状态读取

客户控制台的 Hub 监控读取的是已绑定 Hub 的**正式在线采样**，不是本机文件快照。先确保数据库已应用 Hub 状态迁移（至少包含 `047_customer_hub_status.sql` 与 `054_customer_hub_capacity_insights.sql`）。若已设置 `CODEXFLOW_HUB_LIVE_PUSH=1`，状态读取会自动启用；只想读取而不启用推送时，显式设置：

```text
CODEXFLOW_HUB_LIVE_READ=1
```

设为 `0` 可在已开启实时推送的部署中关闭采样。无论该开关取值如何，都不得因为状态读取而顺带打开 validate、import 或 propagate 等写入流程。

#### 采样与展示语义

- 启用读取后，服务启动时会先执行一轮采样。后台每 5 秒检查一次是否有 Hub 到达各自保存的 `monitor_interval_seconds`（最小 5 秒）；多实例通过 PostgreSQL advisory lock 保证同一轮只由一个实例执行。单轮最多处理 50 个目标、最多 4 个并发，单个 Hub 请求最长 15 秒，整轮最长 45 秒。目标较多或 Hub 变慢时，剩余目标会留待后续轮次。
- 仅已保存且配置了管理员 API Key 的 Hub 会被主动采样；Sub2 的所有管理请求固定使用 `x-api-key`，不使用管理员邮箱/密码登录或 JWT。`GET /api/customer/hub-status` 返回当前组织内各 Hub 的已保存、脱敏样本；`customer_owner` 和 `customer_operator` 可调用 `POST /api/customer/hubs/{hub_id}/status/refresh` 立即更新单个 Hub，同一组织、同一 Hub 最多 4 次/分钟。
- 页面主指标“正常可调度账号数”比 Hub 原生调度条件更严格：账号必须为 `active`、`schedulable=true`、当前未被限流/过载/临时不可调度，并且没有固定到期时间或 `expires_at` 尚未到期。`expires_at=null` 表示无固定到期，应计入；明确到期的账号即使 Hub 关闭了自动暂停、仍允许调度，也不计入主指标，而是以“已到期但 Hub 手动保留调度”聚合单独说明。非正常、临时不可用和有效期未知也分别聚合展示。
- “配置并发容量”仅为 `正常可调度账号数 × 已保存的每账号并发`，是配置推导值，**不是**实时占用并发；明确返回 `0` 才表示无正常可调度账号，没有可用样本时该值为空，不能当作 `0`。自动补池的实际调度仍使用 Hub 原生可调度数，展示口径不会改变线上供货决策。
- `approximate=true` 或 `degraded` 表示上游只提供近似汇总。健康/降级样本超过该 Hub 监控间隔的 3 倍未更新会显示为 `stale`（页面文案为“采样超时”），它不表示账号已过期。
- Sub2 可额外返回保存监控分组、OpenAI 平台在**过去一小时滚动窗口**内的 `request_count_total` 与 `token_consumed`，并最多每 60 秒采样一次。它们是 Hub 已转发流量的计数和速率数据，**不是 OAuth 余额、OAuth 配额，也不能据此预测 OAuth 耗尽或剩余可用时长**。流量查询失败不影响容量样本；最后一次完整流量样本会保留，过期后应显示为未提供而不是填 `0`。
- “预计连续供给”只根据正常可调度账号的可验证到期时间与自动补池低水位计算：有限且精确时给出达到低水位的时间；存在无固定到期账号时标记为开放期限；有效期未知、Hub 手动保留到期账号、近似样本或已低于水位时不作有限时间承诺。该指标不包含 OAuth 配额耗尽、后续自动补池成功或实时并发占用。
- 组织选择多个 `live_push_enabled` Hub 时，概览不将账号或流量简单相加：只有全部选中目标均为新鲜、精确采样时，正常账号数和连续供给才按最弱目标显示；任一目标采样超时、近似或不可用时，概览明确显示数据不完整而不作组织级预测。流量仍按该最弱目标的独立窗口展示，避免把镜像目标的同一类流量重复累计。
- 失败只暴露固定错误码，例如 `hub_not_configured`、`live_read_disabled`、`monitor_group_required`、`unauthorized`、`forbidden`、`not_found`、`rate_limited`、`timeout`、`protocol_error`、`configuration_error`、`hub_unavailable`；不返回上游响应正文或错误原文。关闭读取开关后，后台不会再向 Hub 发请求；已有样本保留，未采样的已配置 Hub 显示 `disabled` / `live_read_disabled`，手动刷新返回冲突。

#### 权限、安全与无写入边界

- 状态列表要求已登录的客户会话，并按组织隔离；普通组织成员只能读取本组织的脱敏状态。Hub 配置、校验、分组读取和手动状态刷新仅限 `customer_owner` / `customer_operator`。
- 状态 API 和本地状态表只保留 Hub ID、类型、标签、状态、采样时间、正常可调度账号数、已过期/手动保留/非正常/临时不可用/有效期未知等聚合、配置并发、推导容量、供给期限标记、过去一小时流量聚合、近似标记和固定错误码。不得返回或记录 Hub URL、API Key、密文、分组 ID/名称、账号/邮箱/workspace 明细、单账号到期时间、OAuth 余额/配额或原始 Hub 响应。
- 采样和手动刷新只对已保存 Hub 发送读取请求，绝不创建 Sub2 监控分组、修改 Hub 配置、导入/推送账号、创建订单或写入余额。Sub2 未保存监控分组时仅返回 `monitor_group_required`；不会为监控而创建该分组。采样结果会写入本服务 PostgreSQL 的脱敏状态表，这是本地持久化，不是对 Hub 的写入。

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
