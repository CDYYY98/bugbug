# 数据分类与处理基线

> 日期：2026-07-30  
> 状态：工程数据分类 v0.1（部署与代码事实）。**非正式法务/合规签字包。**  
> 相关：`docs/threat-model.md`、`docs/environment-and-configuration.md`、`docs/postgresql-schema-and-migrations.md`、`docs/operations-deployment-boundaries.md`。

---

## 1. 分类等级

| 等级 | 含义 | 示例 |
|---|---|---|
| **L0 Public** | 可公开 | 门户 HTML 壳、`/api/public/status` 的 online 文案 |
| **L1 Internal** | 仅运营/工程 | 商品目录结构、enabled 标志、聚合计数、作业 id、订单 public id |
| **L2 Confidential** | 客户或租户敏感 | 组织名、登录名、余额、订单明细、ledger、策略配置、API token **前缀** |
| **L3 Secret** | 可造成盗用/资金损失 | 密码、session 原文、`cfk_` 原文、Redis 中 AT/代理密文、R2/Admin/主密钥、邮箱 OTP 凭据、上游 Hub/Provider key |
| **L4 Restricted** | 上游身份/交付高敏 | 完整 account JSON、refresh/session token、CPA auth-file 明文、真实邮箱 OTP 内容 |

默认：**不知则按更高一级处理。**

---

## 2. 数据清单（已部署）

| 数据 | 等级 | 存储 | 允许出现 | 禁止 |
|---|---|---|---|---|
| 客户密码 | L3 | PG `password_hash`（bcrypt） | 仅校验 | 日志、响应、备份明文 |
| Session token | L3 | Cookie 原文；PG 仅 SHA-256 | 浏览器 Cookie | 日志、PG 明文、二次响应 |
| API Token `cfk_` | L3 | 创建响应一次；PG SHA-256 + prefix | 创建响应 | 列表回显全文、日志 |
| 登录名 / 组织名 | L2 | PG | 客户/运营 API | 跨租户响应 |
| 钱包/ledger/订单 | L2 | PG | 本组织 API、Basic Auth 运营加款 | 客户间共享、公开接口 |
| 商品 price/code | L1–L2 | PG | 已启用商品对客户 | 内部成本/上游映射若存在则 L2+ |
| Owned unit email | L2/L4 | PG identity | **仅内部** | 客户 take artifact（已脱敏） |
| `unit_id` | L1/L2 | PG | 内部 | 客户 take 响应（已禁止） |
| Join AT / 代理 | L3/L4 | Redis AES-GCM | `/admin` 作业 | 客户面、明文日志 |
| 邮件凭据 | L3/L4 | 导入路径/加密存储 | 运营导入 | 与 Provider 身份混用、客户可见 |
| Admin 密码 | L3 | bcrypt in env；明文仅 secrets 文件 600 | 运维主机 | git、文档、工单 |
| `CODEXFLOW_MASTER_KEY` / R2 / Artifact key | L3 | env / secrets 600 | 进程环境 | 文档正文、聊天 |
| R2 对象密文 | L3/L4 | R2 | 授权下载流程（未来） | 公共 bucket ACL、无过期 URL |
| 公开 status | L0 | 无状态 | 任何人 | 夹带版本密钥/客户计数细节 |

---

## 3. 处理规则

### 3.1 收集

- 公开注册只收集 account + password（+ confirmation）。
- 不强制真实邮箱；合成 `@customer.invalid` 仅兼容旧列。
- 运营加款必须经 API 写 `adjustment` ledger，禁止手工改余额列。

### 3.2 传输

- 公网仅 HTTPS（`example.com`）。
- 应用、PG、Redis 仅 loopback。
- 客户写请求：JSON、32KiB 上限、跨站 Origin 拒绝（无 Token 时）。

### 3.3 存储

- 密钥类：hash 或 AES-GCM 或外置 secret_ref。
- 业务表禁止明文 AT/密码/Hub key。
- 备份与日志默认按 L2 最低；含 L3 可能则按 L3 保管。

### 3.4 展示

- 客户 API 不返回内部 UUID、`unit_id`、供给 email、他组织数据。
- Token 列表只显示 prefix / 元数据。
- 运营导出 Sub2/账号视为 L3/L4 操作，需 Basic Auth + 最小化拷贝。

### 3.5 保留与删除（工程默认，非正式法务）

| 数据 | 工程默认 |
|---|---|
| Session | 绝对 1h + 空闲 15m；可撤销 |
| API Token | 默认 30 天；可撤销 |
| 订单/ledger | 长期保留（对账）；无自动匿名化作业 |
| Hold | 1h 过期语义；状态机释放 |
| R2 smoke 对象 | 验证后删除 |
| 日志 | 主机保留策略由运维决定；禁止写 L3 原文 |

正式保留期/删除权属于决策项 D-011 / D-012，需业务签字后覆盖本表。

### 3.6 事件与泄露

- 聊天/工单出现 L3 → 视为泄露：轮换密钥，更新 secrets（600），验证 401/200 与 R2。
- 客户 artifact 若再引入内部 id/email → 缺陷，需修复并回归。

---

## 4. 角色访问矩阵（当前实现）

| 角色 | L0 | L1 | L2（本组织） | L2（他组织） | L3/L4 |
|---|---|---|---|---|---|
| 匿名 | 是 | 否 | 否 | 否 | 否 |
| 客户会话/Token | 是 | 有限 | 是 | 否 | 否（除自己设的密码/token 原文一次） |
| 运营 Basic Auth | 是 | 是 | 是（全局商业+内部池） | 是 | 受控（导出/密钥操作） |
| 系统进程 | — | — | — | — | 仅内存/env 所需 |

**缺口（诚实）**：无 finance/auditor 分角色、无双人审批、无客户多成员 RBAC——见 gap audit。

---

## 5. 维护

- 新表/新响应字段必须标注等级并更新本文件。
- 升级为客户可见字段前做降级审查（默认拒绝内部 id）。
- 本文件 **不能** 替代法务 DPIA/合同附件；签字后另发版本号。
