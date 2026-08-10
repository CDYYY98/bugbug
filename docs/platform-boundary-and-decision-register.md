# 容量交付平台：边界与决策登记册

> 状态：Phase 0 临时基线 v0.1；未经变更记录不得视为生产承诺。  
> 日期：2026-07-30。  
> 用途：将“已经由代码/只读调研确认的边界”与“必须由业务、运营、财务或授权方决定的边界”分开，避免把推测写成实现前提。

相关文档：

- `docs/README.md`：文档索引与完成定义
- `docs/glossary.md`：术语表
- `docs/data-classification.md`：数据分类
- `docs/threat-model.md`：工程威胁模型
- `docs/authorization-scope-register.md`：授权范围清单
- `docs/state-machine-test-vectors.md`：状态机测试向量
- `docs/capacity-platform-development-plan.md`：目标架构、领域模型、阶段计划和验收门
- `docs/customer-api-and-state-machine.md`：已部署客户/运营商业 API 与状态机
- `docs/openapi-customer-v0.yaml`：已部署客户 OpenAPI 草案
- `docs/admin-operations-api.md`：已部署 `/admin` 全路由
- `docs/operations-deployment-boundaries.md`：生产部署、路由与发布边界
- `docs/environment-and-configuration.md`：环境变量与 CLI
- `docs/postgresql-schema-and-migrations.md`：已应用 schema
- `docs/customer-portal-gap-audit.md`：已验证能力与诚实缺口
- `docs/sogouedu-portal-ui-system-research.md`：外部客户侧只读产品参考
- `docs/cpa-protocol-pool-automation-research.md`：来源项目离线静态调研和风险边界
- `docs/supply-adapter-and-artifact-knowledge-base.md`：artifact/adapter 目标契约

---

## 1. 结论

**系统已具备受保护的自有库存手动履约实现与生产验证；尚不足以视为获得业务、财务、法务和外部 Provider 批准的商业交付平台。**

已经编码的内容只能落实架构决策，不会自动补齐真实业务决策：卖什么、何时可对外销售、余额/退款责任、哪些 Provider/Workspace 有授权、哪些管理动作可自动化、实际 Hub 的可靠交付契约。

开发时必须区分三种陈述：

| 分类 | 含义 | 能否直接编码 |
|---|---|---|
| 已验证事实 | 在现有源码、授权客户只读响应或公开 bundle 中观察到 | 可以作为参考，但仍要自身测试。 |
| 架构决策 | 为本系统选择的实现方式，例如 PostgreSQL 账本、持久化幂等、RBAC | 可进入设计和实施。 |
| 未决业务前提 | 需要产品/财务/授权方确认，例如信用、退款、资源许可范围 | 不能擅自实现为永久规则。 |


## 1.1 临时策略基线 v0.1

以下值是当前用于 schema、状态机、模拟和验收测试的**临时默认值**。它们不代表对客户的销售承诺；任何生产启用仍需将对应 D 项改为正式决定。

| 域 | 临时值 | 精确语义 |
|---|---|---|
| 首发 SKU | 可由受保护运营台创建的技术测试 SKU；示例 `oauth_30d` | 仅用于自有库存的履约联调，不构成 D-001/D-002 的商业承诺或价格批准。 |
| 资源有效期 | `3600` 秒（1h） | 每个成功交付 item 按实际剩余可用秒数计费，最大不超过 3600 秒。到期只改变本系统可售/可分配状态，不自动删除上游对象。 |
| 管理主体轮换 | 每 `1h` 进行一次**资格评估** | 默认 `auto_handover=false`：评估只生成建议/告警。实际 handover 仍必须满足健康检查、独占锁、fencing token 和人工批准。1h 不等于每小时强制切换。 |
| Binding / Allocation 租约 | `1h` | 租约到期进入 `release_pending` / `uncertain`，等待状态确认；不自动移除成员或释放正在交付的资源。 |
| 报价与预留 | quote 不锁钱/库存；订单 hold `1h` | 报价是只读快照。订单创建冻结资金；take 按 item 剩余有效秒数 capture，并 release 未使用金额；取消 release 全额未捕获 hold。 |
| 自动补池 | 持久化 shadow 策略；无 executor | 记录/回读配置，不创建订单、不绑定资源、不推送 Hub。后续启用仍受预算、锁、回滞与审批控制。 |
| 补池稳定窗口 | `30s` | 交付确认后 Hub 健康连续 30 秒才离开 `stabilizing`；这是可调整的初始运行参数。 |
| 客户资金 | CNY 预付；信用额度 `0`；无自动退款 | 当前加款是受 Basic Auth 保护的技术运营 adjustment。正式加款、退款、调账必须走 D-003 的双人审批与财务制度。 |
| 客户 API | 账号+密码公开注册；Session 与 API token 分离 | Session 绝对有效期 `1h`、空闲 `15m`；`cfk_` token 仅 digest 落库、可撤销/到期。正式 scope、IP 限制、公共 API 政策仍由 D-005 决定。 |
| Hub / Provider | 仅 owned 测试库存、mock 或正式 sandbox adapter | `live_delivery=false`；未获得书面授权、正式契约和测试结果前，不触发真实外部副作用。 |
| artifact 访问 | take 返回订单 scope JSON + R2 1h 预签名下载（AES-GCM `order_meta_v1`） | 删除/争议保留策略仍待 D-011。 |

这些默认值刻意保守：默认禁用商业交付、外部副作用、自动轮换和自动补池。它们能让工程先建立正确状态机和测试，而不会把“1h”误实现为每小时破坏性动作。

---

## 2. 已明确且可作为设计基线的边界

| 编号 | 边界 | 当前结论 | 证据类型 |
|---|---|---|---|
| B-001 | 产品形态 | 一个后端内核，客户门户、运营总控台、资源编排台三张工作台；不建立第二套控制面。 | 架构决策。 |
| B-002 | 客户隔离 | 客户只操作自己的余额、订单、策略与 API 凭据；不能查看或调度底层资源、母号、代理或内部作业。 | 架构决策；部署路由验证。 |
| B-003 | 商业事实来源 | PostgreSQL 保存余额、冻结、账本、订单、分配；Redis 仅供内部 join 队列、锁、限流、缓存与加密账号池。 | 架构决策；已部署。 |
| B-004 | 订单模型 | 报价不锁资源；创建订单冻结资金；全量分配后 take 按剩余秒结算；未用冻结释放；重复 take 同 artifact。 | 已验证生产 E2E + 架构决策。 |
| B-005 | API 可靠性 | 写 API 使用持久化 `Idempotency-Key`；同 key + 同 payload 返回原订单；同 key + 不同 product/quantity → `409`（`request_hash_sha256`）。 | 已部署并生产验证。 |
| B-006 | 凭据边界 | Hub Key、Session、Refresh Token、邮箱凭据、artifact 都是秘密；业务表只持 hash/`secret_ref`；take 不回 `unit_id`/供给 email。 | 架构决策；take 脱敏已验证。 |
| B-007 | 资源模型 | 控制器、成员、Workspace、Binding、Allocation 分离；一活动 allocation 不可重复占用同一资源（DB 唯一索引已建）。 | 架构决策；schema 已落地。 |
| B-008 | 自动补池 | 策略可持久化；执行必须为状态机+锁+预算。**当前仅 shadow 保存，无 executor。** | 部分已部署。 |
| B-009 | 授权范围 | 只处理明确授权且符合上游规则的资源；不建设自动注册、接码、设备伪装、规避限制或未授权操作。 | 范围约束。 |
| B-010 | 当前系统暴露面 | 客户 `/api/customer/*` 需会话或 `cfk_` Token；`/admin/*` Basic Auth + 多运营账号（`admin_operators`）；加款默认双人审批；旧根路径运营 `/api/*` → `404`。 | 代码与生产验证。 |

---

## 3. 不能从现有调研推断的外部边界

以下问题在没有新的书面授权、测试环境和接口资料时必须保持未知。禁止将公开前端字符串或客户 UI 表现误写为服务端实现事实。

| 编号 | 未知项 | 为什么不能推断 | 正确获取方式 |
|---|---|---|---|
| U-001 | 外部站点管理端的真实授权、事务、锁、CSRF、审计和错误处理 | 仅做了公开 bundle 与客户只读分析；未访问管理员资源。 | 不依赖它实现自身系统；若继续研究，使用书面 ROE 和隔离管理员测试账号。 |
| U-002 | 外部站点自动补池的服务端决策代码和实际订单锁 | 前端可表达产品意图，不能证明后端并发/账务实现。 | 自身实现独立策略状态机和测试，不复制推测。 |
| U-003 | 外部交付 artifact 的完整结构、持久化位置和撤销模型 | 当前客户无订单；未创建/下载订单。 | 在自有测试环境定义契约；不要求或下载他人订单。 |
| U-004 | Provider 的真实许可、成员操作限制、状态枚举和配额语义 | 上游接口行为取决于授权、组织和服务条款。 | 每个 Provider 使用官方/获授权接口和测试租户建立 adapter 契约。 |
| U-005 | 第三方 Hub 的可靠幂等、回执、取消、库存和费用语义 | 静态 UI 只能显示配置概念。 | 获得该 Hub 的正式 API 文档、sandbox 和契约测试账号。 |

---

## 4. Phase 0 必须决定的业务项

每项必须有 Owner、决定日期、版本化结论和审计记录。未决定项要保持 feature flag 关闭，而不是以开发人员猜测填空。

| ID | 决策 | 选项/需要确认的事实 | Owner | 阻塞范围 |
|---|---|---|---|---|
| D-001 | SKU 与交付承诺 | 每个商品的能力、有效期计量、可交付格式、部分交付规则、是否允许降级。 | 产品 + 运营 | 商品、报价、订单、API。 |
| D-002 | 定价与结算 | 分钟/额度/并发的计价公式、向上/向下取整、优惠、税务、币种。 | 财务 + 产品 | 钱包、账本、对账。 |
| D-003 | 充值、信用与退款 | 预付/授信、人工加款审批、拒付、取消、交付后争议与退款条件。 | 财务 + 法务 | 钱包、客服、审计。 |
| D-004 | 客户身份与开户 | 客户组织模型、KYC/合同要求、Owner/Operator 权限、MFA 是否强制。 | 业务 + 安全 | 登录、RBAC、审核。 |
| D-005 | API 凭据策略 | Key 生命周期、scope、IP 限制、轮换、速率、Webhook 是否需要。 | 安全 + 产品 | 客户 API。 |
| D-006 | Hub 支持矩阵 | 首发只支持的一个 Hub、授权方式、健康指标、导入/回执/撤销能力、故障联系人。 | 运营 + 技术 | Adapter、履约。 |
| D-007 | Provider/Workspace 授权清单 | 哪些组织、Workspace、管理主体可被系统操作；每个动作的许可与所有者。 | 资源运营 + 法务 | 资源编排台。 |
| D-008 | 母号/控制器策略 | 哪些事件可触发轮换、是否允许自动、冷却期、最大并行、审批级别、失败停机条件。 | 资源运营 + 安全 | 轮换作业。 |
| D-009 | 子号/成员资源策略 | 导入来源、验证标准、隔离阈值、释放/退役规则、人工恢复权限。 | 资源运营 | Binding/Allocation。 |
| D-010 | 自动补池授权 | 哪些客户可开、预算上限、触发优先级、商品降级、低置信度策略、通知方式。 | 产品 + 财务 + 运营 | 自动补池。 |
| D-011 | 交付物保留 | artifact 格式、加密、下载次数/有效期、客户公钥选项、删除与争议保留。 | 安全 + 产品 | 取货/存储。 |
| D-012 | 部署与恢复目标 | 地域、网络分区、备份 RPO/RTO、KMS/Vault、监控、值班与事故响应。 | 平台 + 安全 | 生产上线。 |

---

## 5. Phase 0 需要补齐的内部技术证据

这些不是用户决策，应由工程调研与原型在编码大功能前完成。

| ID | 需要证明的事情 | 最低验证 |
|---|---|---|
| T-001 | PostgreSQL 可支持订单、行锁、ledger append-only、outbox 与恢复流程 | 迁移、行锁、hold/take/cancel 的生产 E2E 和集成回归已完成；并发建单、outbox 与恢复流程仍待证明。 |
| T-002 | Secret abstraction 可完成加密、版本、轮换、最小权限读取 | 无明文日志测试、轮换/回滚测试。 |
| T-003 | 现有 `codexflow` 执行器可隔离为内部 Worker | 把内部 API 和 Worker 网络边界分开，验证无公网高权限路由。 |
| T-004 | 首个 Hub adapter 可定义 Prepare/Commit/Get/Cancel 的可靠契约 | sandbox 契约测试，覆盖超时、重复、部分成功和未知状态。 |
| T-005 | artifact 存储可支持单订单/单客户授权与内容哈希 | R2 加密 upload + take 绑定 + 1h 预签名生产已验；删除/争议保留仍待 D-011。 |
| T-006 | 作业系统可在进程退出后恢复 | commerce outbox（pending/processing/done/dead + stale reclaim）已部署；Hub 作业恢复仍待。 |
| T-007 | 自动补池触发可在影子模式解释 | 给定采样序列的确定性决策测试与决策事件记录。 |

---

## 6. 开发前的 Ready 条件

- [x] 客户/运营路由拆分与 Basic Auth（`docs/admin-operations-api.md`；生产 401/404 验收）。完整 RBAC/安全评审仍开。
- [x] Phase 0 **工程**产物已落盘：术语表、授权范围清单、数据分类、威胁模型、OpenAPI 草案、状态机测试向量（见 `docs/README.md`）。**业务/法务签字与 Hub 书面授权仍开。**
- [ ] D-001 至 D-006 已确认并记录版本；
- [ ] D-007 至 D-010 至少确定为“手工审批、暂不开自动化”或给出明确自动化策略；
- [ ] 首发 Hub 的正式接口资料、测试环境和授权已到位（工程禁止项见 `docs/authorization-scope-register.md` §4）；
- [ ] 数据分类、密钥服务和部署边界已**批准**（工程文档 `docs/data-classification.md` + 部署 runbook 已有；KMS/Vault/正式分类签字仍开）；
- [ ] 订单/余额/冻结/交付的状态机例表已由产品、财务、运营共同评审（工程向量 `docs/state-machine-test-vectors.md` + E2E 已有；业务签字仍开）；
- [ ] T-001 至 T-003：T-001 部分完成（迁移+hold/take/cancel）；outbox/恢复、密钥抽象轮换、独立 Worker 分区未完成。

## 7. 文档维护规则

- 每个 D 项变更都增加版本、日期、Owner、理由和受影响 API/schema/migration；不改写历史决定。
- 每个 U 项被验证时，记录证据来源、范围、时间和限制；不把假设改写为事实。
- 每个自动化策略必须同时更新：状态机、授权矩阵、预算、失败处理、指标、告警和 Runbook。
- 代码实现前必须回链到本登记册、开发计划中的阶段验收门和相应测试用例。