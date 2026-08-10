# 授权范围清单（Authorization Scope Register）

> 日期：2026-07-30  
> 状态：工程授权边界 v0.1。记录**系统被允许做什么 / 明确禁止什么**，以及哪些范围仍待书面授权。  
> **本文件不是**法务合同、也不是上游官方授权书；D-006/D-007 等业务项签字前，live 外部副作用保持关闭。  
> 相关：`docs/platform-boundary-and-decision-register.md`、`docs/threat-model.md`、`docs/data-classification.md`、`docs/customer-portal-gap-audit.md`、`docs/admin-operations-api.md`。

---

## Admin API Key 与账号供货 RBAC（2026-07-31）

- Admin API Key 的创建、查看和撤销仅允许 `admin`；创建请求必须指定已存在且已启用的 `operator_username` 和明确的 `scope=admin|supplier`。
- `operator_username` 是 Key 实际代表的操作员身份；`created_by` 只记录签发该 Key 的管理员，不能作为 API 调用身份。
- Key 的有效权限为 `min(key.role, admin_operators.role)`。绑定操作员被降权后立即按较低权限执行；被停用或删除后 Key 立即失效。
- Key 创建时请求的 `role` 不得高于绑定操作员当前角色；不存在或已停用的操作员不得绑定。
- migration `014_admin_api_operator_binding.sql` 为旧 Key 以 `lower(btrim(created_by))` 回填非空 `operator_username`，并继续保留 `created_by` 作为签发审计字段。
- migration `015_admin_api_credential_scope.sql` 增加非空 scope、`admin|supplier` check 和 active index；全部历史 Key 固定保留为 `scope=admin`，不会自动获得 Supplier API 权限。
- `scope=admin` 只能访问 `/admin/api/*`；`scope=supplier` 只能访问 `/api/supplier/v1/*`。scope 不匹配按无效 audience 返回 `401`，不能通过更换 URL 扩权。
- supplier scope 只允许 `viewer` 或 `operator` role：viewer 只读本人记录，operator 可上传并读取本人记录；外部供货员只能收到 supplier scope Key。
- 当前角色层级 `viewer < operator < finance < admin` 的继承只适用于 admin scope 的后台接口，因此 `finance` 可执行后台供货上传/全量查看并处理财务；这不表示 supplier scope 可以使用 finance/admin role。
- `POST /admin/api/supply/uploads` 要求 admin scope 且 `operator+`；三个 `/admin/api/supply/...` 查询允许 admin scope 且 `viewer+`，属于管理后台全量视图。
- `/api/supplier/v1/uploads`、详情和 stats 始终按 Key 的 `operator_username` 过滤；跨操作员详情返回不泄露归属的 `404`。

## 1. 总原则

1. **只管理已获明确授权、且符合相应上游服务条款的资源与组织。**  
2. **不建设**自动注册、接码/SMS 滥用、设备伪造、限制规避、未授权账号操作。  
3. 客户面只见本组织商业事实；不见母号、子号、代理、上游凭据、内部作业。  
4. 内部 join/team-auth 仅经 `/admin` Basic Auth；旧公网运营 `/api/*` 为 404。  
5. 无书面授权 + sandbox 契约 + 测试证据前，`live_delivery=false`（外部 Hub/Provider）。

---

## 2. 已授权 / 已启用的系统能力（工程）

| 范围 ID | 能力 | 执行面 | 数据面 | 授权依据（工程） |
|---|---|---|---|---|
| S-001 | 客户公开注册/登录/会话 | `/api/customer/*` | PG 组织/用户/会话 hash | 产品选择：开放注册、无 CDK |
| S-002 | 客户商品只读、库存报价 | 客户 API | PG products + supply_units 计数 | 自有商业目录 |
| S-003 | 客户建单 hold / take / cancel / ledger | 客户 API | PG 订单/钱包/ledger/owned 分配 | 自有库存履约 MVP |
| S-004 | 客户 API Token 管理 | 客户 API | PG token digest | 自有服务凭据 |
| S-005 | 自动补池策略影子保存 | 客户 API | PG settings | 配置-only；无执行器 |
| S-006 | 运营商品/加款/owned 库存 seed/开通客户 | `/admin/api` 商业 | PG | Basic Auth 运维 |
| S-007 | 内部账号池、代理、join batch/barrier、team-auth 作业 | `/admin/api` + Redis | Redis 加密 AT/代理 | 既有 codexflow 控制面；**仅**对已导入且运营持有的 token 作业 |
| S-008 | R2 加密对象 smoke（upload/download/delete） | CLI `-verify-r2` / `-smoke-test-r2` | R2 | 存储链路验证；**不**绑定客户订单 |
| S-009 | 公网 TLS 入口与 loopback 服务 | Nginx → 127.0.0.1:8000 | — | 部署边界文档 |

---

## 3. 明确禁止（系统不得实现/启用）

| 禁止 ID | 行为 | 说明 |
|---|---|---|
| X-001 | 自动批量注册上游身份 | 不接码、不养号工厂、不绕过注册风控 |
| X-002 | SMS/OTP 滥用或未授权读信 | 邮箱凭据若存在，仅用于**已授权**账号的 OTP 辅助；不扫公共邮箱池攻击 |
| X-003 | 设备指纹伪造 / 反检测对抗 | 研究工具不演变成规避平台限制的产品能力 |
| X-004 | 未授权 Workspace/组织操作 | 无 owner 授权不做成员增删、席位、邀请齐射 |
| X-005 | 客户面暴露内部资源 | 禁止返回母号、代理、AT、unit_id、供给 email、他组织数据 |
| X-006 | 静默改余额 | 禁止跳过 ledger 的手工改 `posted_balance_fen` |
| X-007 | 无鉴权公网运营 API | 禁止再把 join/导出挂到裸 `/api` |
| X-008 | 把 owned seed 当成外部产能售卖承诺 | seed 仅联调；商业承诺需 D-001/D-002 |
| X-009 | live Hub/Provider 自动推送 | 无书面授权与契约测试前关闭 |
| X-010 | 文档/日志输出 L3/L4 原文 | 密码、token、account JSON、Hub key、OTP |

---

## 4. 待书面授权后才可扩大的范围

| 范围 ID | 需要的授权/材料 | 阻塞 | 对应决策 |
|---|---|---|---|
| P-001 | 首发 Hub 正式 API 文档、sandbox、幂等/回执语义、故障联系人 | live hub adapter、自动补池执行 | D-006、T-004 |
| P-002 | Provider/Workspace 清单：可操作 org、动作许可、所有者 | 资源编排自动化、成员绑定 | D-007、D-009 |
| P-003 | 母号/控制器轮换策略与审批级别 | auto_handover | D-008 |
| P-004 | 客户合同：SKU 承诺、计价、退款、保留期 | 对外销售与 SLA | D-001–D-003、D-011 |
| P-005 | 客户身份 KYC/MFA/多成员角色 | 正式企业开户 | D-004、D-005 |
| P-006 | 自动补池客户白名单与预算 | 非 shadow 执行 | D-010 |
| P-007 | 真实上游 workspace 的 barrier 齐射许可 | 生产 1000 齐射业务冒烟 | 运营 + 资源 owner |
| P-008 | 外部安全评审/渗透范围 ROE | 公网攻击性测试 | 安全 |

**规则：** 上表任一项在决策登记册勾选并归档证据前，对应代码路径保持关闭或仅 shadow/owned。

---

## 5. 身份与凭据边界

| 凭据种类 | 用途 | 存储 | 谁可用 |
|---|---|---|---|
| 客户密码 | 门户登录 | bcrypt | 客户本人 |
| 客户 session | 浏览器 | Cookie 原文 / PG hash | 客户浏览器 |
| 客户 `cfk_` | 服务端 API | 一次明文 / PG hash | 该组织集成方 |
| 运营 Basic Auth | `/admin` | bcrypt env | 运维 |
| Redis 内 AT/代理 | join 作业 | AES-GCM | 仅 admin 作业 |
| 邮箱 Graph/IMAP | OTP 辅助 | secret 路径 | 运营导入；**≠** ChatGPT 身份 |
| Hub/Provider admin key | 外部副作用 | 未来 secret_ref | 未启用 live |
| R2 / 主密钥 / artifact key | 存储与加密 | env 600 | 进程/运维 |

**硬分离：** OpenAI/ChatGPT 身份会话 ≠ 邮箱 OTP 凭据 ≠ 客户门户账号 ≠ 运营 Basic Auth。

---

## 6. 网络与部署范围

| 允许 | 禁止 |
|---|---|
| 公网只访问 `example.com` TLS → Nginx | Go/PG/Redis 对公网监听 |
| 应用出站仅按未来 adapter allowlist（现 live 关） | 任意 SSRF 到内网 metadata |
| 运维 SSH 至 production node | 文档粘贴生产密钥 |
| loopback `127.0.0.1:8000/5432/6379` | 第二套未纳入 BT 的前台野进程作为主生产 |

主机：`203.0.113.10`（production node）。路径见 `docs/operations-deployment-boundaries.md`。

---

## 7. 变更流程

1. 新能力若触及上游写操作或新秘密 → 先更新本清单 + 决策登记册 D/U 项。  
2. 从 shadow/owned 升到 live → 必须附：书面授权引用、sandbox 证据、回滚条件。  
3. 缩小范围（禁用）可热更新 feature flag；扩大范围需文档版本 + 审批记录。  
4. 版本：本文 v0.1；变更追加日期与理由，不删历史禁止项（可标记为 superseded）。

---

## 8. 与「完成」的关系

- **工程文档完成**：本清单已存在并与代码边界一致。  
- **业务授权完成**：§4 表项仍开，不阻塞文档关闭，阻塞 live 外部交付与正式对外销售承诺。
