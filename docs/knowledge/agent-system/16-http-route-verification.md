# 16 - 代理 HTTP 路由与发布验收

## 事故根因

代理系统首次合入时已经包含业务 handler 和客户/Admin UI，但 `NewServer` 没有把
`customer_agent_http.go` 中的 handler 注册到 `http.ServeMux`。因此页面能够发起请求，
请求也能经过 Cloudflare 和 Go 的公共中间件，但最终由 ServeMux 返回 `404 page not found`。

这类 404 不是 Nginx、Cloudflare、登录态或 `CODEXFLOW_AGENT_V1` 功能开关导致的。

## Customer API

| Method | Path |
|---|---|
| GET / POST | `/api/customer/agent/children`（GET 支持 `page`/`page_size`/`type`/`q`） |
| GET | `/api/customer/agent/topup-history` |
| POST | `/api/customer/agent/topup` |
| POST | `/api/customer/agent/topup/preview` |
| POST | `/api/customer/agent/deduct` |
| POST | `/api/customer/agent/deduct/preview` |
| POST | `/api/customer/agent/rate/preview` |
| POST | `/api/customer/agent/rate/commit` |
| POST | `/api/customer/agent/rate`（旧协议已停用，固定返回 426；不可绕过 preview/expected state） |
| POST | `/api/customer/agent/reset-password` |
| POST | `/api/customer/agent/invite` |
| POST | `/api/customer/agent/contact` |
| POST | `/api/customer/agent/announcement` |
| GET | `/api/customer/agent/tiers` |
| POST | `/api/customer/agent/cdk/mint` |
| GET | `/api/customer/agent/cdk/batches` |
| POST | `/api/customer/agent/cdk/revoke` |
| GET | `/api/customer/agent/directory` |
| POST | `/api/customer/agent/permissions` |
| POST | `/api/customer/agent/reparent` |
| GET | `/api/customer/agent/orders`（决策 10 售后查单；已注册。未登录应为 401 不是 404） |
| GET | `/api/customer/agent/orders/{id}/download`（有权角色下载 Sub2 JSON；未登录 401） |
| POST | `/api/customer/agent/orders/{id}/refund`（有权角色退未交付锁款；未登录 401） |

## Admin API

| Method | Path |
|---|---|
| POST | `/admin/api/agent/top-agent` |
| GET / POST | `/admin/api/agent/tiers` |
| GET / POST | `/admin/api/agent/platform-invites` |
| DELETE | `/admin/api/agent/platform-invites/{code}` |

Admin 路由在内部 Admin mux 中以 `/api/agent/*` 注册，外层 `/admin/` 使用
`http.StripPrefix`，所以公网路径必须保留 `/admin/api/agent/*`。

## 状态码判定

对 `GET /api/customer/agent/children` 和 `GET /api/customer/agent/orders` 使用无 Cookie、无 Token 的请求：

- `401`：路由存在，代理功能开启，客户尚未登录；
- `503`：路由存在，但 `CODEXFLOW_AGENT_V1=0`；
- `404`：失败，通常表示路由未注册或部署的二进制版本不包含本修复。

```bash
curl -i https://bugteam.team/api/customer/agent/children
curl -i https://bugteam.team/api/customer/agent/orders
```

发布后还应在真实代理账号登录状态下确认 children 响应为 `200`，并包含：

```json
{"children":[],"rate":1.2,"is_top_agent":false,"parent_agent_name":"直属代理名称","can_lookup_all_orders":false}
```

`parent_agent_name` 只返回当前客户直属上级组织的公开 `display_name`，不会额外返回
上级的组织 ID、登录账号、邮箱、费率或邀请码字段。当前系统自动开户的组织名称默认
形如“账号 的组织”，运营也可以维护为独立代理名称。顶级代理、平台直客等没有上级
组织的账号仍返回 `200`，并显式返回：

```json
{"children":[],"rate":1.0,"is_top_agent":true,"parent_agent_name":null,"can_lookup_all_orders":false}
```

站长的 `can_lookup_all_orders` 为 `true`。直属顶级默认 `false`，被授予 `allow_order_lookup` 后为 `true`。字段值以实际账号为准，但
`children`、`rate`、`is_top_agent`、`parent_agent_name` 和 `can_lookup_all_orders`
五个顶层字段必须存在。

## 发布清单

1. 合入代理系统迁移 `024`、`025`、`028_strict_agent_rate_ladder.sql`
   和 `030_agent_rate_revaluation.sql`。
2. 构建并部署包含 `registerAgentRoutes` 的 Go 二进制。
3. 重启应用后执行上面的无会话 smoke test，结果不得为 404（`/children` 与 `/orders` 均须 401 或 503）。
4. 使用客户代理账号验证 children、tiers、CDK batches 三个 GET 请求。
5. 使用有权账号验证 `GET /api/customer/agent/orders` 为 200；无权账号为 403。
6. 使用 Admin 身份验证 tiers、platform invites 和 top-agent 操作。
7. 保留 `TestRegisterAgentRoutes` 与 `TestNewServerExposesCustomerAgentChildren`
   作为路由回归测试。
