# sogouedu.cc 客户控制台：UI 与系统模型调研

> 范围：2026-07-30 对公开 SPA 资源与用户提供的客户账号所作的只读 UI 调研。未创建订单、未兑换、未保存任何配置、未访问或尝试访问管理端功能；不包含账号密码、Token、Admin Key、账号 JSON 或二维码内容。

> 与本仓库实现的关系：本文是外部只读参考。`codexflow` 已部署契约以 `docs/customer-api-and-state-machine.md` 为准；运营全路由见 `docs/admin-operations-api.md`；缺口见 `docs/customer-portal-gap-audit.md`；索引见 `docs/README.md`。不要把外部站点行为写成我们的后端事实。


## 结论

这是一个 **OAuth 账号供应与 Hub 容量补货平台**，由同一 Vue 单页应用承载两种边界明确不同的能力：

1. **客户面**：余额、商品报价、手动/API 提货、订单交付、Hub 容量监控、可选自动补池。
2. **管理面**：从公开前端包的静态路由字符串可见，另有用户、商品、兑换码、履约、Workspace、母号、邮箱池、免费账号池、SMS、日志、设置与任务监控等功能。**未用客户账号尝试进入或测试管理面，不能据此断言其权限实现。**

推荐把它当成产品模型参考，而不是直接复刻前端或接入其未公开管理 API。现有 `codexflow` 应继续作为唯一控制面；可借鉴的是客户履约状态机、Hub adapter、容量预测和计费账本。

## 已验证的技术边界

| 项目 | 已观察事实 |
|---|---|
| 前端 | Vue 2.7.16 SPA；页面标题为“管理面板”；主要公开资源为 `/js/app.f20ae336.js`、`/js/chunk-vendors.796af120.js`。|
| 未登录界面 | 用户名、密码、登录、注册；浏览器首先请求 `/api/customer/me`。|
| 客户身份 | 正常登录后进入“OAuth Supply / 客户控制台”。经浏览器 Cookie 元数据确认，会话为 `team_customer_session`，属性为 `Secure`、`HttpOnly`、`SameSite=Strict`、路径 `/`；`HttpOnly` 解释了为何 `document.cookie` 不可见。`localStorage` 仅有 `customer_theme`。|
| API 会话 | 页面内置的外部 API 文档声明：登录返回约 12 小时 Token，后续服务端调用使用 `X-Customer-Token`。实际浏览器 UI 使用同源 `credentials: "same-origin"` 请求，依赖上述 Cookie；没有把 Token 写入 Web Storage。|
| 资源层 | 登录期间实际加载 `/api/customer/dashboard` 与 `/api/customer/products`，并有 `/api/customer/me`、`/api/customer/login`。客户仪表盘每 10 秒并行刷新 dashboard 与 products；时钟每秒更新。|
| 风格 | 深色/浅色切换、静态单页 Tab，无 URL 路由切换；客户账户当前显示的订单/余额为零，因此未查看任何历史订单或交付物。|

## 深入客户端实现

### 会话与请求边界

- 客户请求统一 JSON wrapper 使用 `credentials: "same-origin"`；非 GET 加 `X-Requested-With: customer-console`，JSON body 自动带 `Content-Type: application/json`。
- 返回 401 时，登录请求显示“用户名或密码错误”；其他客户请求清除前端的会话标记并发出 `customer-session-expired` 事件。**这只是前端处置；服务端 Cookie 失效、续期和 CSRF 校验无法从本次只读客户端分析确认。**
- 外部服务端 API 是另一种认证通道：UI 文档要求 `X-Customer-Token`。浏览器会话和外部 API Token 应在后端视为两种独立凭据、分别撤销和审计。
- 前端 bundle 末尾没有 `sourceMappingURL` 引用；本次仅基于压缩后的公开 bundle 与运行时 UI，不把推断误记为后端实现事实。

### 已验证的只读运行时契约

使用该客户会话只读取了 `me`、`dashboard`、`products`、`balance`，并对 `inventory?product=oauth_30d&quantity=1` 做了页面明确标注“不锁库存、不冻结余额”的报价查询；未请求订单、下载或写接口。

| 资源 | 已验证响应结构 |
|---|---|
| `/api/customer/me` | 客户配置与状态：身份字段、余额/冻结额、Hub 类型、是否已经配置 Admin Key、模型、并发、自动补池与全部触发参数、最后 Hub 尝试/成功时间。响应只给 `admin_key_configured` 布尔值，不回显密钥。|
| `/api/customer/dashboard` | `customer`、当前 `product`、`products`、`active_orders`、`recent_orders`、`manual_orders`、`ledger`、`rate_series`、`coverage_series`、`default_models`。当前账号没有订单或历史样本，空数组不代表有订单时的 item 字段完整集合。|
| `/api/customer/products` | 数组元素为 `product`、`name`、`price_fen`、`quota_usd`、`enabled`。|
| `/api/customer/balance` | `balance_fen`、`held_fen`、`available_fen`、`currency`；分清总额、在途冻结额和可新建订单的可用额。|
| `/api/customer/inventory` | `available`、`missing`、`needs_production`、商品/数量、基准/预估单价与总价、预估就绪时间、当前现货有效期上下界。|

客户 API 响应均观察到 `Cache-Control: no-store`、`nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`、一年期 HSTS（含子域）。HTML 还发送以下政策：`default-src 'self'`、`object-src 'none'`、`frame-ancestors 'none'`、`form-action 'self'`、`connect-src 'self'`、同源 COOP/CORP 以及禁用相机/麦克风/定位/支付/USB 的 Permissions-Policy；内联样式仍被 CSP 明确允许。以上是响应头观察，不等价于已完成全站安全审计。


### 仪表盘数据模型

已从客户组件的访问字段恢复出核心只读模型：

```text
customer: balance_fen, held_fen, hub_type, last_hub_error, products
snapshot: consumption_per_minute, planning_rate_usd_per_minute,
          eta_minutes, expiring_unused_quota_usd,
          concurrency_used, concurrency_max, concurrency_utilization,
          planned_product, rate_confidence, fallback_reason
active_order: status
```

前端先请求 `dashboard` 和 `products`，再把 `dashboard.customer` 同步到设置表单。加载后会主动把 `admin_key` 清空；因此已保存密钥不应由浏览器回显。保存成功时，客户端还会比对服务端回传的 Hub 类型及非 CPA Hub 地址，拒绝明显不一致的确认结果。

### 配置保存的客户端约束

在**未提交**任何设置的前提下，静态代码显示 `PUT /api/customer/settings` 可能提交以下领域字段：Hub 类型/地址、Admin Key、分组、监控分组、模型、每账号并发、OpenAI 透传、自动补池、商品、低水位/上限、ETA/并发/定时触发参数及轮询间隔。

客户端在提交前仅验证：自动补池至少选一个商品、至少开一个触发条件、Sub2API 自动补池选专用监控分组。它不是安全边界；后端必须重做身份、字段白名单、Hub 所有权、密钥加密、额度限制与作业审批校验。

## 客户端信息架构

```mermaid
flowchart TD
  C[客户登录] --> D[运营概览]
  C --> R[自动补池]
  C --> M[手动提货]
  C --> A[API 接入]
  C --> G[交流群]
  C --> O[订单与余额]

  D --> H[Hub 供给与额度采样]
  R --> S[Sub2API Adapter]
  R --> P[CLIProxyAPI / CPA Adapter]
  M --> Q[库存与报价]
  M --> T[提货订单]
  A --> I[服务端集成 API]
  O --> B[补货订单]
  O --> L[余额账本]
```

### 1. 运营概览

页面把账号供给规划拆成可解释的运行指标：

- 账户余额、冻结金额与可用余额；
- 可调度 OAuth 数、原始剩余额度、到期前有效额度、预计因过期不可用额度；
- 当前实际消耗与保守规划、预计连续供给时长；
- 并发容量和采样状态；
- 自动补货计划、触发状态、未满足数量；
- 速率置信度（冷启动时不基于历史速率做 ETA）。

这比只显示“库存数”完整：它把 **可用价值、有效期、消耗速率、并发容量** 放入同一补货决策。

### 2. 自动补池

两种接入被抽象为 Hub adapter，公共部分是补货触发器与导入策略。

| 能力 | Sub2API | CLIProxyAPI / CPA |
|---|---|---|
| 连接配置 | Hub HTTPS 根地址、Admin Key、目标分组 ID、读取分组 | CPA 根地址或 `/v0/management` 地址、Management Key |
| 度量 | 账号、额度、每账号并发 | 健康 Codex OAuth、真实额度窗口；UI 明确不虚构逐账号并发 |
| 导入附加项 | 每账号并发、可选 OpenAI 兼容透传 | 不展示推测并发 |
| 密钥提示 | 文案声明加密保存，留空不覆盖原 Key | 文案声明加密保存，不在页面回显 |

公共的补货策略：

- 可开关的自动补池（关闭时只监控、不生产或推送）；
- 商品选择与 30 天优先、耗尽后降级 7 天的供给优先级；
- 单次补货下限/上限；
- ETA 触发：预计在阈值分钟内断供时补；成功后必须恢复到阈值外才允许再次触发；
- Sub2API 独有的并发利用率触发；
- 定时补号：首次完整间隔后才执行，任何成功补货会重置计时，避免与其他触发器重叠；
- 最低 5 秒的监控间隔；
- 仅在有足够有效样本时使用速率预测，样本不足回退到已开启的容量/空 Hub 条件；
- 导入时限制允许使用的模型。

**可复用设计要点**：触发器需要锁和回滞（hysteresis）。不能“发现阈值即不断下单”；必须把补货单的执行、Hub 恢复稳定窗口、余额/库存约束和下一次可触发条件放在同一个持久化状态机内。

### 补池逻辑的进一步静态恢复

公开 bundle 中的客户设置字段为：`auto_replenish`、`products`、`low_watermark`、`replenish_limit`、`replenish_on_eta`、`forecast_lead_minutes`、`replenish_on_concurrency`、`concurrency_threshold_percent`、`replenish_on_schedule`、`schedule_interval_minutes`、`schedule_quantity`、`poll_interval_seconds`、`account_concurrency`、`models`、`openai_passthrough`。这是前端配置模型，不代表服务端仅接受或仅使用这些字段。

已验证的静态交互语义：

- 开关关闭时“只监控 Hub，不自动生产或推送”；开启后任一已启用条件达到阈值才生产并推送。
- 多商品同时选择时，30D 优先；仅在 30D 母号全部耗尽后才降级 7D。前端将此作为授权降级而非等价替换。
- ETA 触发综合剩余时效、到期前有效额度和并发容量；成功补货后必须先恢复到 ETA 阈值外才可再次触发。
- 并发触发独立于 ETA：达到比例立即触发，单次目标是将预计并发降回阈值以下；回落前不连续下单。
- 定时触发首次开启后等待完整间隔；任意补货成功会重置计时，防止与 ETA/并发触发重叠。其单次数量可配置，前端输入上限为 500。
- 单个告警不得通过拆单绕过 `replenish_limit`；公开文案还声明 Hub 恢复健康并稳定 30 秒后，才接收下一次触发。
- 监控间隔前端下限为 5 秒；速率样本不足时标为 `cold_start`，仅按已启用的并发或空 Hub 条件兜底，不以缺乏样本的 ETA 触发。

这些只证明前端期望的产品语义，不能证明后端锁、事务、稳定窗口或结算实现存在。因此自身实现应把上述回滞、限额和稳定期落实为持久化策略状态机，而非浏览器校验。


### 3. 手动提货与订单交付

客户先选择商品、数量与导出格式（默认界面显示 Sub2API 单 JSON），再查询库存和报价。UI 文案说明：

- 商品分类为 30D / 7D；这只是商品类型，不承诺交付后仍有完整 30/7 天；
- 下单时按完整 60 分钟基准价冻结余额；
- 交付生成时按每个账号的实际剩余有效分钟结算；
- 未使用冻结金额释放回余额。

这对应一个清晰的账务状态机：

```text
quote (不锁库存/余额)
  → order created + hold
  → ready (现货预留) | waiting_inventory (备货)
  → take (生成交付物并按实际剩余时间结算)
  → completed / cancelled (释放未用冻结款)
```

### 订单状态、取消与账本细化

客户端静态代码把两类订单分开处理：

| 类别 | 状态/动作 | 账务与边界 |
|---|---|---|
| 手动提货 | `waiting_inventory` → `ready` → `completed`；可取消；`reservation_timeout` 显示为“已超时释放” | `ready` 后调用 finalize 生成文件；取消时释放锁款；页面根据 `expires_at` 倒计时。|
| 自动补池履约 | `queued`、`delivering`、`completed`、`partial`、`blocked_balance`、`blocked_inventory`、`blocked_hub`、`cancelled` | 客户可取消未交付部分；UI 明确已成功导入的账号不受影响。`fulfillment_timeout` 在 UI 显示为“三分钟未补齐，已释放”。|
| 手动直推 | 创建后直接交付到客户 Hub | 与导出文件的手动提货不同，交付目标是已配置 Hub。|

账本类型在客户端被标注为：人工充值、兑换码充值、订单预扣、成功交付扣款、释放预扣、余额调整。推荐的后端不变量：**同一 order ID 的锁款、交付数量、最终扣款、释放金额和 artifact 必须原子可审计；取消只能影响未交付余额。**


### 4. 客户 API（页面公开文档）

以下是 UI 内置的服务端调用契约摘要；不记录任何会话值：

| 用途 | 方法与路径 | 关键语义 |
|---|---|---|
| 登录 | `POST /api/customer/login` | 返回约 12 小时 Token。|
| 库存与报价 | `GET /api/customer/inventory?product=...&quantity=...` | 报价不锁库存、不冻结余额；返回可交付数、缺口、是否需要生产与有效期范围。|
| 创建取货单 | `POST /api/customer/pickup/orders` | 按完整 60 分钟基准价先冻结余额；返回 `order.id`、状态 URL、提货 URL。|
| 查询订单 | `GET /api/customer/pickup/orders/<id>` | 订单未准备好时继续轮询。|
| 取货 | `POST /api/customer/pickup/orders/<id>/take` | 未就绪返回 202 与重试建议；完成返回一次交付物；同一已完成订单可安全重试且不重复扣费。|
| 余额 | `GET /api/customer/balance` | 区分 `balance_fen`、`held_fen`、`available_fen`，金额单位为人民币分。|

订单状态码文案：200 查询/交付成功，201 建单并冻结，202 等待库存，400 参数无效，401 Token 失效，402 可用余额不足，409 已取消且冻结已释放。

## 静态发现的管理端能力（未访问）

公开 bundle 中可见 `/api/admin/...` 路径，名称覆盖：管理员登录/退出、全局设置和代理池、工作区、母号自动登录与探测、免费账号池及导入/检测、邮箱池及导入、SMS 国家/库存/余额、任务监控、日志流、Sub2API 状态、客户/商品/兑换码/履约。这只证明前端代码包含相关功能字串，**不证明端点开放、鉴权缺失或客户可访问**。

### 静态管理端工作流地图

下表来自公开 bundle 的组件行为与路由字串，**没有发出任何 `/api/admin` 请求**。

| 子系统 | 静态可见行为 | 运行模型 |
|---|---|---|
| 管理会话 | `/super-admin/login` 页面向 `/api/admin/login` 提交一个 password 字段；退出请求 `/api/admin/logout` | 前端本地仅保留“已登录”界面标记；它不是授权事实。服务端如何绑定/校验管理员会话未知。|
| 全局配置 | 读取/更新全局设置、代理池、Hub 分组与 SMS 国家数据 | 把供应商连接参数同一个配置域集中管理。|
| 供应池 | 导入邮箱池、导入 Free 账号池、启动 Free 账号检查、轮询检查状态 | 后台作业返回存活、回收、删除、不确定等计数；前端约每 1.5 秒轮询。|
| 履约 | 管理客户、商品、兑换码、余额加款 | 管理端显示为客户—产品—兑换码—订单的账务域，而非只有“账号列表”。|
| Workspace | 创建/克隆/排序、健康重置、runner 启停、设置、artifact 下载 | 工作区是一等资源，具有独立运行器、健康状态、设置、产物与日志。|
| 母号任务 | 启动自动上号或存活探测，再以 job ID 从轮询接口增量取日志 | 不是同步请求：上号 UI 最多按 8 秒长轮询 240 次；探测最多 60 次。|
| 可观测性 | 全局或某个工作区日志通过 `EventSource` 的 SSE 流消费；另有 5 秒任务监控刷新 | 日志流与任务状态是独立通道，适合映射到事件/作业架构。|

这套管理面应被视为 **受控后台作业平台**：设置写入、供应池变更、工作区生命周期、履约账务和日志都属于审计对象。公开 JS 中出现 UI 路径、前端 localStorage 标志或 `X-Requested-With`，都不构成服务器已正确授权或防 CSRF 的证据；缺少管理员授权和明确 ROE 时不应验证。

### 管理端前端架构补充

- 静态组件命名包括 `AdminLayout`、`GlobalSettings`、`AccountPools`、`FulfillmentAdmin`、`WorkspaceList`、`WorkspaceLogs`、`RuntimeLogs`、`TaskMonitor`、`SMSPanel`。这支持“一个 SPA、多个后台作业域”的判断。
- 管理端通用客户端封装存在 GET/POST/PUT/DELETE 请求形式，均设置同源凭据；日志则用同源 `EventSource` 订阅。浏览器会自动携带匹配的 HttpOnly Cookie，但本次没有管理员 Cookie，也没有实际订阅日志流。
- 管理员前端在登录成功后设置 `admin_session_active` 这个 localStorage 标志以控制 UI 路由；它只能是体验状态，后端不应把它当身份凭据。
- 母号作业前端包含对文本化会话 Cookie 的规范化/解析逻辑，表明上游会话材料可能被粘贴进管理配置。若在自身产品实现，密钥输入应尽量隔离、立即加密、永不回显，并确保日志/下载/错误消息不会传播原文。

没有管理员会话与明确许可前，管理端可继续做的只有静态分析；实际菜单、数据、作业响应和权限边界均保持未知。



## 对现有 codexflow 的可取与不可取

### 应采用

1. **适配器边界**：定义 `HubAdapter`，各实现只负责健康、容量、导入和可选分组；调度器不耦合 Sub2API/CPA 细节。
2. **补货规划模型**：独立保存采样、速率置信度、ETA、容量、触发原因、回滞和稳定窗口。指标不足时明确标记 `cold_start`，不要伪造预测。
3. **订单+账本**：订单、冻结、最终实际结算、释放金额、交付 artifact 与幂等取货键必须可审计且同一事务提交。
4. **客户/管理边界**：客户 Token 只允许本人的余额、订单和配置；任何 Hub 管理密钥、账号凭据、导入产物、工作区操作只在管理员权限下执行。
5. **交付幂等**：每个订单的交付物加密持久化，重复取货返回同一 artifact，绝不重复扣款或重新生产。

### 不应照搬

- 不引入第二个 Node/Vue 控制面或未授权的 `/api/admin` 调用；
- 不把账号、邮箱、Hub Key、客户 Token 或交付 JSON 直接放在浏览器、日志或聊天；
- 不把“预计连续供给”当承诺。它只能是有样本和明确置信度的运营预测；
- 不让单个页面的 `保存配置` 直接触发采购、导入或批量账号动作。应走后端审计、RBAC、确认和作业队列。

## 后续实施建议

若要在 `codexflow` 内落地，按以下顺序：

1. 先增加只读的 Hub 健康/容量采样和时间序列；
2. 增加可解释的预测与告警，不自动执行；
3. 再实现有审批、额度上限、回滞锁、幂等键和审计日志的补货作业；
4. 最后才开放客户提货 API，并以订单账本与加密交付物作为唯一事实来源。

任何与上游账户、Workspace、OAuth 或邮箱凭据有关的动作，必须在你拥有授权的账户和服务条款允许的范围内运行。
