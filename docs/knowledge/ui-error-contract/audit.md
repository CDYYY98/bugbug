# 客户门户错误可见性审计

> 更新：2026-08-12  
> 范围：`templates/customer.html`、客户/代理 JSON API 与客户密码入口。  
> 结论：本轮关闭下列 P0/P1；低优先级和需要逐路由补充字段归因的项目仍保留，不能称为“全部修复”。

## 最小 API 错误契约

所有 `writeError` 响应保留旧消费者依赖的 `error`，并新增：

```json
{
  "error": "可读错误",
  "code": "bad_request",
  "status": 400,
  "fields": [],
  "retry_after": 30
}
```

- `code`、`status`、`fields` 总是存在。
- `field` 仅在服务端能明确归因到单字段时使用；`fields` 可表达多字段。
- `retry_after` 可选，单位秒，与数字型 `Retry-After` 响应头一致。
- 前端抛出的错误对象保存 `code/status/field/fields/retryAfter/payload`，展示文案仍优先使用兼容字段 `error`。

## 本轮已修复

### P0

- 客户 dashboard 启动不再吞掉错误：`401` 明确回到登录态并显示“登录已过期”，其他加载失败保留可见错误和失败 toast。
- 订单 artifact 下载改为带同源凭据的 `fetch → blob → object URL`；非 2xx 会解析结构化错误，不再把错误 JSON 当下载文件。
- 代理改价改为 `preview → 二次确认 → commit`，提交携带 expected rate/available/wallet version 与幂等键；hold、自产 CDK、cooldown 阻断原因可见。
- 代理充值改为元输入、严格转分，展示到账/实扣/毛差/父子费率，要求确认线下收款；提交 expected debit 与幂等键，服务端在同一事务内校验预期实扣。

### P1

- API Token 撤销有二次确认、成功反馈和失败反馈。
- 取消订单使用中文确认、中文成功信息和结构化失败反馈。
- 代理开户、充值、改价、重置密码、邀请码、余额造码弹窗均有持久 inline 错误，不再只依赖短暂 toast。
- 邀请码、开户和改价的费率选择来自启用 tiers，并限制在 `1.0–3.0` 且不低于自身；邀请码默认下一档、标注同档零毛差/高档毛差、无限次数并支持复制。
- `GET /api/customer/agent/children` 仅按已认证主体的内部组织 ID 返回本组织当前 `invite_code` / `invite_default_rate`；刷新后仍可显示和复制，不会把下级邀请码放入 children DTO。
- 余额造码使用元输入、最多两位小数、严格转 fen，提交前显示总扣款；批次面额和作废退款统一人民币格式。
- CDK 兑换的空值、请求失败和到账成功使用不同 toast 样式。
- 订单数量不再静默夹到边界，非法小数、空值和越界值会明确报错。
- Hub 列表/读取/校验/保存和自动补池加载/保存/测试错误保持可见；后台订单刷新和货架轮询失败不再 silent catch。
- 客户密码统一为合法 UTF-8 的 `8–72` 字节，仅长度、不要求组合；覆盖注册、Admin CreateCustomer、代理开户和可选重置。高权限 Admin operator 密码规则未放宽。

## 仍未完成

- 大多数既有客户与历史 Admin/agent handler 尚未逐一填写具体 `field`/`fields`；当前全局契约会返回空数组，关键 Admin 写路径已补字段归因。
- 非代理区域仍混用状态文字、页面错误条和 toast；尚未为报价、分页、Hub 每个子动作建立独立的表单级错误容器。
- dashboard 的凭据与 Hub 子加载采用部分成功策略，但没有统一“重试失败模块”按钮。
- 高频货架轮询只有持续可见错误，没有指数退避、离线检测和恢复提示去重。
- 登出仍以清理本地页面状态为优先并最终刷新；服务端注销失败不会阻止本地退出，也未提供重试入口。
- 剪贴板能力受限时，API 文档和交流群等低风险复制动作仍主要依赖浏览器 Promise；尚未全部提供手工选中回退 UI。
- Admin 门户现已保留并展示 `code/status/field/fields/retry_after`；尚缺所有历史 handler 的逐字段归因和浏览器级验收。
- 尚未完成真实浏览器下的键盘、读屏、窄屏和下载失败 E2E；本轮仅有契约字符串、Go 行为和 inline JavaScript 语法测试。

## Admin / 供货专项审计（47 项）

> 复核：2026-08-12。`[x]` 表示本工作树已有实现和自动化断言；`[~]` 表示只完成一部分，不能按关闭计算。

### Critical / High

1. [x] Admin `api()` 对网络失败给出中文可见错误。
2. [x] Admin `api()` 可解析 JSON 和非 JSON 错误响应。
3. [x] 前端错误对象保留 `code`。
4. [x] 前端错误对象保留响应 `status`，并接受结构化 payload 中的状态。
5. [x] 前端错误对象保留 `field` 和 `fields`。
6. [x] 前端错误对象保留 `retry_after`/`Retry-After`。
7. [x] 写操作失败保留 inline 状态，不只依赖短暂 toast。
8. [x] 成功和失败 toast 使用不同样式和停留时间。
9. [x] 页面先读取 `/admin/api/me`，显示当前账号、角色和供货能力。
10. [x] 身份未读取完成前隐藏角色敏感区域。
11. [x] 商品/CDK/客户/Key/运营账号/审计/Outbox 的敏感入口按角色隐藏。
12. [x] 商品写入和调价后端要求 admin。
13. [x] 客户创建后端要求 admin。
14. [x] CDK 创建/列表后端要求 admin。
15. [x] Key 创建/列表/撤销和运营账号维护后端要求 admin。
16. [x] 审计查看与 Outbox 处理后端要求 admin。
17. [x] 加款申请要求 operator+，审批查看/决定要求 finance+，直充要求 admin。

### 供货上传

18. [x] 供货商品下拉只显示启用的 `sub2_bundle_v1` 商品。
19. [x] 前端和后端都限制单文件 64 MiB。
20. [x] 前端和后端都限制单文件最多 10000 个账号。
21. [x] 前端要求 `accounts` 为非空数组且账号为对象。
22. [x] 前端预检 `credentials.access_token` JWT 与 workspace_id。
23. [x] 前端预检 `credentials.email` 格式及 token 邮箱一致性。
24. [x] 前端预检商品、未来服务到期时间；后端再次校验。
25. [x] 页面提供显式 dry-run，不写 PostgreSQL/Redis。
26. [x] dry-run 返回安全逐账号预览，operator 归属冲突显示中文原因。
27. [x] 正式多文件上传逐文件继续，失败文件和拒绝账号持久展示。
28. [x] 上传 handler 对大小、数量、商品、到期时间、operator 冲突返回稳定 code/field。

### scan / PUT / propagate

29. [x] 选择键固定为 `(workspace_id, email)`，不再使用 workspace-only。
30. [x] 空选择不会触发全池操作，单批上限为 5000 个账号。
31. [x] viewer 只读；operator/finance/admin 才能 scan、PUT、propagate，后端同时校验。
32. [x] scan/propagate 的 HTTP 207 作为结果载荷解析，不误判为网络失败。
33. [x] scan/propagate 均渲染逐账号 workspace、email、state、HTTP/目标、计数和 message。
34. [x] 207 partial、401、transient、manual_review 和逐目标失败使用失败反馈。
35. [x] PUT 修复按钮仅在全部选中账号为 `unauthorized` 时可用。
36. [x] 后端 PUT 仍以 health state、归属、workspace/email 和新 fingerprint 为准，不信任前端。
37. [x] propagate 前置条件明确为：凭据已更新、更新后复检 healthy、尚未推送；失败结果含逐账号 message。

### Admin 表单与审计

38. [x] 客户创建预检名称、邮箱和 8–72 UTF-8 字节密码；常见后端错误有中文 code/field。
39. [x] 加款要求账号/public_id 二选一、整数分金额和备注，后端也拒绝双填/全空。
40. [x] CDK 校验精确到分、整数数量和未来有效期，并二次确认总额度。
41. [x] 审批按钮按角色、pending 状态和“不可自审”禁用，拒绝原因必填。
42. [x] 运营账号预检用户名、角色和至少 10 UTF-8 字节密码。
43. [x] Key 使用启用操作员下拉，限制 scope/role 和角色上界，展示固定 90 天有效期及安全轮换提示。
44. [x] 审计表展示后端 `detail_redacted`，使用文本节点渲染，不注入 HTML。
45. [x] Admin dashboard 不再宣称“库存种子/注入 ready 占位库存”，改为真实 team-sub2 供货。
46. [x] Admin inline JS 无空 catch；复制、下载、重置、撤销和写操作均有可见反馈。
47. [~] 全局错误结构已统一，关键 handlers 已补稳定 code/field；仍未逐一为所有历史 Admin/agent 路由填写字段归因。

### 本轮验证覆盖

- Go：结构化 Admin 错误、供货稳定 code/field、敏感 repository RBAC、既有 Admin/供货/客户行为测试。
- UI 契约：角色门控、Key 操作员下拉/90 天提示、dry-run、sub2 商品过滤、10000 上限、207 结果表、unauthorized-only PUT、审计 detail、过时文案与 silent catch。
- inline JavaScript：`node --check` 由 `TestAdminCustomersInlineJavaScriptSyntax` 执行。

### Admin / 供货仍未完成

- 尚未逐 handler 完成 `field/fields` 归因；未知内部错误继续只返回通用中文和稳定 5xx code，避免泄露 SQL、Redis、上游响应或凭据。
- 尚未做真实浏览器键盘/读屏/窄屏 E2E；当前只有 HTML 契约和 inline JavaScript 语法测试。
- 依赖 `CODEXFLOW_TEST_DATABASE_URL`、Redis 或外部 Hub 的集成测试在环境未配置时会跳过，不能据此声称已完成真实链路验收。
- scan/propagate 结果表当前只保留最近一次动作，没有历史筛选、导出或单账号重试按钮。
