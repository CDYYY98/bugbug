# Sub2 交付账号 401 自动保修

## 生效范围

该能力只处理已经由平台推送到客户 Sub2API Hub 的账号。客户必须满足：

- 已保存可用的 Sub2API Hub 配置；
- Hub 的 `live_push_enabled=true`；
- 服务进程显式启用 `CODEXFLOW_DELIVERY_WARRANTY_ENABLED=1`；该独立开关默认关闭，且不复用 `CODEXFLOW_HUB_LIVE_PUSH`；
- 原交付账号仍未超过 `supply_units.expires_at`。

客户只下载 JSON 后导入到未受平台管理的本地程序时，**不走本 worker**。无成功 Hub `import` 的散户已交付号由独立开关 `CODEXFLOW_RETAIL_401_RECOVERY` 覆盖，见 [`retail-401-recovery-plan.md`](retail-401-recovery-plan.md)。

## 检测与修复

Worker 每 1 分钟执行一次：

1. 分页读取 `GET /api/v1/admin/accounts`。
2. 按标准化 email 和 workspace ID 同时匹配原交付账号。
3. 对异常账号调用 `POST /api/v1/admin/accounts/{id}/test` 深检。
4. Sub2 管理 API 自身返回 401 时，只标记 Hub Key 无效，不把它当成子账号故障。
5. 只有账号测试明确返回上游 401 / unauthorized 才进入凭据修复。
6. 使用 Redis 中该 workspace 当前保存的 refresh token 调 OAuth refresh。
7. 新 access token 必须同时通过 email 与 workspace ID 校验。
8. Redis 覆盖新的加密 account JSON，PostgreSQL 撤销旧 session revision 并记录新 fingerprint。
9. 对已经严格匹配的 Hub account ID 调用 `apply-oauth-credentials` 原地覆盖凭据；不使用启发式 `update_existing`，避免生成重复账号。
10. 再次执行账号测试，恢复后回到每分钟健康巡检。

要临时关闭客户 Hub 状态检测和自动保修，只需移除 `CODEXFLOW_DELIVERY_WARRANTY_ENABLED` 或将其设为非 `1` 值，然后重启服务。关闭该开关不影响普通 Hub 推送能力。

修复不创建新订单、不修改原订单金额、不写新的钱包扣款，也不会延长原商品有效期。

## 失败处理

- OAuth `invalid_grant`、缺少 refresh token、email/workspace 不一致：进入 `manual_review`。
- 429、5xx、超时、Hub 暂时不可达：进入 `retry_wait`，下一轮继续检查。
- 单个交付项最多自动刷新并覆盖 3 次，超过后转人工。
- 当前版本不在 refresh token 永久失效后自动分配另一个 workspace；真正换号需要单独的零扣费替换库存策略。

## 数据与并发

- Migration：`019_customer_delivery_warranty.sql`。
- `customer_delivery_warranties` 保存当前健康状态、保修截止、Hub 账号映射和 lease。
- `customer_delivery_warranty_repairs` 保存不含明文凭据的修复审计与幂等状态。
- 同一 workspace 使用 PostgreSQL advisory lock，与供货员重新上传凭据互斥。
- Redis 仍只保存 AES-GCM 密文；PostgreSQL 只保存 `secret_ref`、fingerprint 和状态。
- Worker lease、唯一约束和版本字段避免多实例重复刷新、重复推送。
