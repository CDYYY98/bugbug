# Codex Flow 文档索引

> 更新：2026-08-14<br>
> 读法：先分清 **已部署事实** / **目标架构** / **外部或离线调研**，避免把参考站或计划表当成线上行为。

---

## 1. 已部署事实（以代码+生产验证为准）

| 文档 | 内容 |
|---|---|
| [updates/2026-08-14-pr51-pr53-integration.md](./updates/2026-08-14-pr51-pr53-integration.md) | PR #51/#53 综合更新：CPA workspace 下线、自动补池恢复、迁移 041、PostgreSQL CI、发布与回滚 |
| [customer-api-and-state-machine.md](./customer-api-and-state-machine.md) | 客户/运营商业 HTTP 契约、鉴权、订单状态机、计费守恒 |
| [openapi-customer-v0.yaml](./openapi-customer-v0.yaml) | 已部署客户 API 的 OpenAPI 3 草案（`/api/customer/*`） |
| [customer-portal-ui-spec-from-screenshots.md](./customer-portal-ui-spec-from-screenshots.md) | 用户截图驱动的客户台 UI 复刻规格：全局壳、6 个 Tab、字段、文案、后端映射 |
| [state-machine-test-vectors.md](./state-machine-test-vectors.md) | 订单/钱包/库存/鉴权测试向量 |
| [admin-operations-api.md](./admin-operations-api.md) | `/admin` 全路由：商业 + Redis 作业/账号池 |
| [supply-upload-and-delivery.md](./supply-upload-and-delivery.md) | 操作员上传 team-sub2、JWT workspace 去重、Redis 密存、PG 库存、并发 take 与真实账号 artifact |
| [supplier-api.md](./supplier-api.md) | 供货员专用 v1 API：绑定 Key、批量上传、本人批次/明细/统计隔离和 Python 客户端 |
| [operator-auto-push-api.md](./operator-auto-push-api.md) | **操作人/teampro 自动推号对接手册**：Admin 供货+售后全链路、Supplier v1、auto-repush 语义、错误码与门闩 |
| [operations-deployment-boundaries.md](./operations-deployment-boundaries.md) | production node、宝塔、路由、发布、密钥路径 |
| [production-deployment-migration-checklist.md](./production-deployment-migration-checklist.md) | 生产构建、SSH 上传、PG 备份、012/013/014 数据预检、显式迁移、冒烟与回滚清单 |
| [development-vps-access.md](./development-vps-access.md) | 开发人员 24h 临时 SSH、受限上传/部署、权限与失效处理 |
| [environment-and-configuration.md](./environment-and-configuration.md) | 全部 `CODEXFLOW_*` 与 CLI 开关 |
| [postgresql-schema-and-migrations.md](./postgresql-schema-and-migrations.md) | 已应用表结构、迁移账本、查询注意 |
| [customer-portal-gap-audit.md](./customer-portal-gap-audit.md) | 已验证能力 vs 明确未完成项 |
| [glossary.md](./glossary.md) | 术语表 |
| [data-classification.md](./data-classification.md) | 数据分类与处理基线 |
| [threat-model.md](./threat-model.md) | 工程威胁模型（STRIDE） |
| [authorization-scope-register.md](./authorization-scope-register.md) | 授权范围清单（允许/禁止/待书面授权） |

生产域名：`https://example.com`  
主机：`203.0.113.10`（production node）

---

## 2. 目标架构与决策

| 文档 | 内容 |
|---|---|
| [capacity-platform-development-plan.md](./capacity-platform-development-plan.md) | 完整平台计划、阶段门、实现快照 |
| [platform-boundary-and-decision-register.md](./platform-boundary-and-decision-register.md) | 已验证边界、未决 D 项、技术证据 T 项 |
| [supply-adapter-and-artifact-knowledge-base.md](./supply-adapter-and-artifact-knowledge-base.md) | CPA/Sub2/Hub artifact **目标**契约（非 live 外部交付） |
| [customer-hub-push-scheme.md](./customer-hub-push-scheme.md) | 客户 Sub2/CPA Hub 配置密存与推送方案（live 默认关） |
| [team-auto-auth-old-package-integration-plan.md](./team-auto-auth-old-package-integration-plan.md) | **彻底开发计划**：旧包 auto-auth / Go Team OAuth / OTP / 授权 Seed 池合并到当前 barrier fire 后处理链 |
| [gpt-register-reusable-engine-integration-plan.md](./gpt-register-reusable-engine-integration-plan.md) | **彻底开发计划**：GPT Register Go 引擎中可复用的 admission seat、Seed/SID、mailbox provider、Sentinel、fingerprint/transport 能力与代码位置 |
| [knowledge/supply-identity-ttl/](./knowledge/supply-identity-ttl/) | **进行中**：成品号身份 `(workspace, email)`、WS TTL 首传锚定、售后按邮箱、与 teampro Live 联调门 |
| [knowledge/agent-system/](./knowledge/agent-system/) | **进行中**：多级代理树、费率差充值、邀请开户、代理造码与客户台代理页 |

---

## 3. 内部作业（非客户账本）

| 文档 | 内容 |
|---|---|
| [admin-operations-api.md](./admin-operations-api.md) | `/admin/api` 账号池、代理、父号、join/team-auth 全表 |
| [barrier-1000-concurrency.md](./barrier-1000-concurrency.md) | Redis 账号池 barrier 齐射语义与发布 |
| [team-auto-auth-old-package-integration-plan.md](./team-auto-auth-old-package-integration-plan.md) | Fire 后自动授权、Go/Python Team Auth 引擎、授权 Seed/SID 路由、批次与状态工具 |
| [gpt-register-reusable-engine-integration-plan.md](./gpt-register-reusable-engine-integration-plan.md) | Team Auth 提速底座：SID/seat/provider/Graph cache/Sentinel SO，不替换 barrier fire |

客户钱包/订单在 **PostgreSQL**。Barrier 热路径不写 PG；Load/Sink 才写 Redis。
真实 Sub2 供货同时使用两库：Redis 保存 AES-GCM 凭据，PostgreSQL 保存 workspace identity、`secret_ref`、库存和购买事务。

---

## 4. 外部/离线调研（只读参考）

| 文档 | 内容 |
|---|---|
| [sogouedu-portal-ui-system-research.md](./sogouedu-portal-ui-system-research.md) | 外部门户 UI 只读调研；**不**覆盖本仓 API |
| [cpa-protocol-pool-automation-research.md](./cpa-protocol-pool-automation-research.md) | cpa-protocol 离线风险；**禁止**整包合并 |

---

## 5. 推荐阅读顺序

```text
新成员 / 运维
  docs/README.md
  → glossary.md
  → authorization-scope-register.md
  → operations-deployment-boundaries.md
  → production-deployment-migration-checklist.md（生产发布/迁移时）
  → development-vps-access.md（仅临时开发 SSH 发布）
  → environment-and-configuration.md
  → supply-upload-and-delivery.md
  → customer-api-and-state-machine.md
  → openapi-customer-v0.yaml

产品 / 研发接客户门户
  customer-portal-gap-audit.md
  → customer-api-and-state-machine.md
  → state-machine-test-vectors.md
  → postgresql-schema-and-migrations.md
  → supply-upload-and-delivery.md
  → data-classification.md / threat-model.md
  → capacity-platform-development-plan.md（阶段门）

资源/适配器设计
  supply-adapter-and-artifact-knowledge-base.md
  → authorization-scope-register.md
  → platform-boundary-and-decision-register.md
  → cpa-protocol 调研（风险，非实现说明书）

内部齐射
  admin-operations-api.md
  → operator-auto-push-api.md（操作人/teampro 自动推号对接）
  → knowledge/supply-identity-ttl/（进行中：成品号身份 + TTL 锚点；权威）
  → knowledge/agent-system/（进行中：多级代理与费率差；权威）
  → supply-upload-and-delivery.md（改造前手册，有漂移）
  → barrier-1000-concurrency.md
  → team-auto-auth-old-package-integration-plan.md
  → gpt-register-reusable-engine-integration-plan.md
  （部署以 operations-deployment-boundaries 的 BT 路径为准）
```

---

## 6. 文档完成定义与验收戳

文档集视为“可交付”当且仅当：

1. 每条**已上线** API/表/env 都有对应说明，且与代码一致  
2. 每条**未上线**能力在 gap audit / 决策册中显式列出，不被摘要省略成“已完成”  
3. 外部调研文首声明“非本仓契约”  
4. 密钥、密码、token、artifact 原文不出现在任何 md  
5. `README.md`（仓库根）与本索引互相链接且无过时路径（如旧 `/srv/codexflow-legacy` 无鉴权裸奔作为现行生产步骤）  
6. Phase 0 **工程**产物齐备：术语表、授权范围清单、数据分类、威胁模型、OpenAPI 草案、状态机测试向量  

### 2026-07-30 验收戳

| 检查 | 结果 |
|---|---|
| `docs/*` 索引 | 全部 md + OpenAPI 草案已收录 |
| Phase 0 工程产物 | 术语表、授权范围清单、数据分类、威胁模型、OpenAPI 草案、状态机测试向量 **均已落盘** |
| 代码路由 / env / migrations | 与实现一致 |
| 目标 `/api/v1` | 仅计划；生产与 OpenAPI 草案为 `/api/customer/*` |
| 未完成 | 业务签字、Hub 书面授权、live 履约、R2 订单绑定、idempotency 409、RBAC 等仍开且显式记录 |

**结论：工程文档集已关闭（Phase 0 工程产物全集齐备）。**  
业务/法务/安全签字与 Hub 书面授权是 Ready 门，不是“文件没写”。

之后只随代码变更增量修订。

维护：改路由/表/env/状态机时，同一变更更新本索引所列相关文档。
