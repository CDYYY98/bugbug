# 威胁模型（工程基线）

> 日期：2026-07-30  
> 方法：STRIDE 简表 + 资产/信任边界，基于**已部署**架构。  
> 状态：工程威胁模型 v0.1；**非**外部渗透测试报告或正式安全签字。  
> 相关：`docs/data-classification.md`、`docs/operations-deployment-boundaries.md`、`docs/customer-api-and-state-machine.md`、`docs/admin-operations-api.md`。

---

## 1. 范围

**在范围内**

- `https://example.com` → Nginx → `127.0.0.1:8000` Go
- PostgreSQL 客户商业数据
- Redis 内部 join 池/作业
- 客户门户与 `/admin` 运营面
- R2 配置与独立 smoke（订单未绑定）

**范围外（明确）**

- 上游 OpenAI/ChatGPT/Hub 自身安全
- Cloudflare 账号被盗的完整云厂商响应
- 未授权对第三方站点的攻击性测试
- 物理机房与运营商骨干

---

## 2. 资产

| 资产 | 等级 | 影响 |
|---|---|---|
| 客户资金账本（余额/hold/ledger） | L2/L3 | 盗刷、错账、拒付争议 |
| 客户会话与 API Token | L3 | 冒充下单/取货 |
| 运营 Basic Auth | L3 | 全库加款、库存、内部账号池 |
| Redis AT/代理 | L3/L4 | 上游身份滥用 |
| 主密钥 / R2 / Artifact key | L3 | 解密历史密文 |
| 内部作业（join 齐射） | L2/L3 | 对上游造成异常流量/封禁 |
| 供应库存真实性 | L2 | 超卖、错交付 |

---

## 3. 信任边界

```text
[Internet]
    |  TLS 终止 / WAF（Cloudflare+Nginx）
    v
[BT Nginx] ----不信任----> 浏览器、脚本、爬虫
    |
    v  loopback only
[Go codexflow]
    |-- PG  (商业事实)
    |-- Redis (内部作业)
    |-- env secrets
    +-- (未来) R2 出站 HTTPS
```

- 浏览器**不可信**。
- 持有 `cfk_` 的服务器客户端**半可信**（等同该组织）。
- 持有 Basic Auth 的运营**高权限**，当前无再分权。
- PG/Redis 若被同主机其他进程访问 → 主机沦陷场景。

---

## 4. STRIDE 摘要

| 威胁 | 示例 | 现有缓解 | 残余风险 |
|---|---|---|---|
| **S**poofing | 盗会话/Token；撞库 | bcrypt；session/token 仅 hash；Secure/HttpOnly/SameSite；注册限流 | 无 MFA；Token 无 IP 绑定/scope |
| **T**ampering | 改余额、改订单 | PG 事务；hold 约束；ledger 追加；客户只能碰本组织 | 运营可任意 topup；无双人审批；DB 超级用户 |
| **R**epudiation | 否认加款/take | ledger + order public id；take content_sha256 | 无不可变审计导出；无请求 ID 全链路 |
| **I**nfo disclosure | 他组织数据；内部 unit_id | 组织过滤；take 脱敏；客户 API no-store；管理 401 | Basic Auth 单因子；日志若误打 L3；导出 Sub2 |
| **D**enial of service | 注册/建单打爆；齐射打满 FD | 注册 5/15min；body 32KiB；loopback；ulimit runbook | 无全局限流/WAF 细则文档化；barrier 可对上游造成压力 |
| **E**levation | 客户调到 /admin；跨组织 | 路由拆分；旧 /api 运营 404；admin Basic Auth | 无 RBAC；admin 即全局上帝 |

---

## 5. 关键滥用场景与控制

### 5.1 跨站浏览器写

- 控制：无客户 Token 时拒绝跨站 Origin / `Sec-Fetch-Site: cross-site`。
- 残余：Token 持有者可服务端调用（有意）。

### 5.2 余额穿透

- 控制：建单锁钱包；available 校验；402；capture 条件更新；同 key 不同 payload → 409。
- 残余：并发压测门未关。

### 5.3 部分库存超卖/错账

- 控制：take **全量**分配，否则事务回滚；`FOR UPDATE SKIP LOCKED`。
- 残余：极端并发下需持续压测。

### 5.4 交付内容泄露

- 控制：artifact 无 `unit_id`/email；组织校验。
- 残余：JSON 仍含订单内计费元数据；R2 绑定后需预签名 ACL。

### 5.5 运营误操作/内鬼

- 控制：Basic Auth；ledger 留 adjustment。
- 残余：**无**分角色、**无**审批、**无**二次确认——高风险。

### 5.6 密钥泄露（聊天/备份）

- 控制：文档禁止粘贴；secrets 600；轮换 runbook。
- 残余：历史聊天已暴露过 CF 类密钥 → 必须轮换（运维动作）。

### 5.7 齐射对上游

- 控制：仅 admin；文档要求授权账号；阶梯 concurrency。
- 残余：授权与配额由运营自负；系统不代替上游 ToS。

---

## 6. 安全控制清单（已部署）

- [x] 公网 TLS + 应用 loopback  
- [x] 客户/运营路由分离  
- [x] 密码 bcrypt；session/token SHA-256  
- [x] 客户 API Cache-Control: no-store  
- [x] 写请求 JSON 严格解码 + 大小限制  
- [x] 跨站写拒绝（Cookie 路径）  
- [x] 注册速率限制  
- [x] 钱包 hold/capture/release 约束  
- [x] take 全量分配 + 脱敏  
- [x] Redis 敏感字段 AES-GCM  
- [x] Admin bcrypt（生产应启用）  

## 7. 明确未控制（勿假装完成）

- MFA / WebAuthn  
- 运营 RBAC 与双人审批  
- 正式 WAF/Bot 策略文档与告警 SLO  
- 请求 ID 与不可变审计导出  
- 订单级 R2 预签名与下载审计  
- 外部渗透测试与漏洞奖励  
- KMS/Vault 托管与自动轮换  

---

## 8. 威胁模型维护

- 新公网路由或新秘密字段 → 更新本文件 §2/§4。  
- 引入 live Hub/Provider → 必须新增信任边界与授权前提。  
- 外部正式评审报告应**追加**为新版本附件，不覆盖本工程基线。
