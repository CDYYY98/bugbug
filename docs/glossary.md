# 术语表（Codex Flow / 容量交付）

> 日期：2026-07-30  
> 状态：工程术语基线，与已部署代码/文档对齐。  
> 相关：`docs/customer-api-and-state-machine.md`、`docs/postgresql-schema-and-migrations.md`、`docs/supply-adapter-and-artifact-knowledge-base.md`。

---

## A. 产品与控制面

| 术语 | 定义 |
|---|---|
| 客户门户 | 公网 `/` 与 `/api/customer/*`：注册登录、余额、提货、API Token、影子补池策略。 |
| 运营台 | `/admin/*`：Basic Auth。含商业履约页与旧 Team/join 作业台。 |
| 商业履约内核 | PostgreSQL 中的商品、钱包、hold、ledger、pickup order、owned 库存分配。 |
| 内部作业控制面 | Redis 中的账号池、代理、join/team-auth 作业；仅 `/admin/api` 可达。 |
| Barrier 齐射 | join 模式：预热后同一时刻发邀请请求；热路径不写 Redis。 |
| Batch join | 稳健批处理 join：worker 池、可选重试/等成员。 |
| Shadow 补池 | 策略可保存回读；**不**自动建单、不访问外部 Hub。 |
| Owned 库存 | `provider_code=owned` 的测试/自有 `supply_units`，非外部 Provider 产能。 |

## B. 身份与鉴权

| 术语 | 定义 |
|---|---|
| Organization | 客户组织；钱包与订单归属单位；`public_id` 形如 `cus_…`。 |
| Account / login_normalized | 客户登录名（小写）；公开注册主键。 |
| Session | 浏览器 Cookie `codexflow_customer_session`；库内仅 SHA-256。 |
| API Token / `cfk_` | 服务端调用凭据；创建时明文一次；库内 SHA-256；可用 `X-Customer-Token` 或 Bearer。 |
| Basic Auth | 运营门禁；用户名 + bcrypt hash 环境变量。 |
| RBAC | 多角色权限模型；**目标**能力，当前运营仅为单一 Basic Auth。 |

## C. 资金与订单

| 术语 | 定义 |
|---|---|
| fen | 金额最小单位（分）；所有 API 使用 `*_fen` 整数。 |
| posted_balance_fen | 钱包账面余额。 |
| hold | 建单冻结；占用 available，不立即减少 posted（capture 时再扣）。 |
| available | `posted_balance - open_holds`。 |
| capture | take 时按实际有效秒数扣款。 |
| release | 释放未使用冻结（take 余量或 cancel）。 |
| ledger | 只追加账本：`hold` / `capture` / `release` / `adjustment`。 |
| Quote | 只读库存/价格建议；**不**锁库存、**不**冻余额。 |
| Pickup order | 客户提货订单；状态见下。 |
| Idempotency-Key | 建单头；同组织同 key 同 payload 返回原订单；不同 product/quantity → `409`。 |
| Take | 领取交付；全量分配成功后 completed；不足则 202 等待。 |
| Artifact | 交付物；take 返回订单 scope JSON + R2 AES-GCM 对象 1h 预签名下载。 |

### 订单状态

| 状态 | 含义 |
|---|---|
| `waiting_inventory` | 已 hold，等待全量 ready 库存。 |
| `ready` | 已分配待结算（实现路径上常与 take 同事务推进）。 |
| `completed` | 已交付并 capture/release。 |
| `cancelled` | 已取消并释放未捕获 hold。 |
| `uncertain` | 预留异常态；当前主路径少用。 |

## D. 供给与适配

| 术语 | 定义 |
|---|---|
| Supply identity | Provider 侧主体抽象。 |
| Supply unit | 可售能力单元；`ready → reserved → delivered`。 |
| Allocation | 单元与 delivery item 的独占租约。 |
| Delivery batch/item | 一次 take 的批次与序号项。 |
| Fulfillment kind | `sub2_bundle_v1` / `cpa_zip_v1` 等交付格式标签。 |
| Hub | 客户侧容量汇聚端；live adapter **关闭**。 |
| Provider | 上游资源方；live 操作需书面授权。 |
| Controller / 母号 | 管理 Workspace 的授权主体（内部模型）。 |
| Member resource / 子号 | 可绑定成员资源（内部模型）。 |
| CPA | 单资源 auth-file + ZIP 容器类交付形态（目标契约）。 |
| Sub2 | `accounts[]` 聚合文档形态。 |
| secret_ref | 密文外置引用；业务表不存明文 token。 |

## E. 运行与存储

| 术语 | 定义 |
|---|---|
| production node | 生产主机 `203.0.113.10`。 |
| BT / 宝塔 | 面板；Go Project、Nginx、Compose PG。 |
| R2 | S3 兼容对象存储；加密 smoke 已通，订单未绑定。 |
| Migration ledger | `supply_schema_migrations`。 |
| Loopback-only | Go/PG/Redis 仅 `127.0.0.1`；公网只打 Nginx。 |

## F. 缩写

| 缩写 | 全称 |
|---|---|
| AT | Access Token（内部账号池，非客户 API Token） |
| E2E | End-to-End 验收 |
| PG | PostgreSQL |
| SKU | 可售商品代码（`customer_products.code`） |
| TTL | 有效期（秒） |
| OTP | 一次性验证码（邮箱辅助，与主体凭据分离） |
