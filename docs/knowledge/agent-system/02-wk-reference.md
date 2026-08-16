# 02 — wk.akkkkk.top 调研参考（无密钥）

调研环境：myserver 站点根 `/www/wwwroot/154.201.66.73`，库名示意 `wk_akkkkk_top`。本文只记制度，不含账号口令。
更新：2026-08-11 对照 `apisub.php` / `index/userlist.php` / `index/dengji.php` 源码复核。

## 角色与菜单

- 站长（典型 `uid=1`）：站点/商品/密价/等级/货源等 admin 菜单。
- 普通代理：下单、订单、代理系统、上下级、个人中心、API 等。
- 同一套面板按权限分叉，不是两套产品。

## 核心表（概念）

| 表 | 要点 |
|----|------|
| `qingka_wangke_user` | `uuid`=上级 UID；`addprice`=费率；`yqm`/`yqprice`=邀请码与默认邀请费率；`money`=余额 |
| `qingka_wangke_dengji` | 等级名、rate、开通价、`addkf`/`gjkf`（开户/改价是否带初值费） |
| `qingka_wangke_mijia` | 用户+商品密价（BugTeam MVP **不做**） |
| `qingka_wangke_czk` | 充值卡；调研时为空 |

## 计费 / 消费（贴合点）

商品默认运算 `yunsuan='*'`：

```
unit = round(catalog_price * user.addprice, 2)
```

下单扣余额用该单价（可再叠加密价/质押，BugTeam 不做这两层）。
BugTeam 对应：`unit_fen = halfUp(catalog_fen * org.rate)`，hold/capture 走成交单价快照。

## 费率差充值（`userjk` 直属 / `khcz` 跨户）

输入面额 **M** = 下级到账金额。

```
上级实扣 = round(M × (上级 addprice / 下级 addprice), 2)
```

wk 历史例：上级 0.4、下级 0.8、M=100 → 上级扣 50，下级 +100。BugTeam 当前严格阶梯从 1.0 起，例如 1.0/1.2、M=120 → 扣 100。

- `userjk`：仅直属下级（`uuid=我`）
- `khcz`：需 `khqx=1`；BugTeam 用 `allow_cross_topup`（或前台站长）按 **uid** 给全站任意组织费率差充值

## 邀请 / 开户 / 改价 / 重置

| wk act | 行为 | BugTeam |
|--------|------|---------|
| 注册 + yqm | 邀请码必填；`addprice=yqprice` | 已对齐 |
| `adduser` | 选等级开户；可扣开户费+初值费率差 | `OpenAgentChild` |
| `usergj` | 改费率；`new_money=money/old*new` + 手续费 | API 改价已有；**余额重算可选未启用** |
| `user_czmm` | **重置下级密码**（固定临时口令） | `POST /api/customer/agent/reset-password` |
| `orderlist` | 仅站长全站列表 + 按 oid 搜 | 决策 10 代理售后查单；按单号一查一单；默认仅站长；可按 UID 授权；有权角色可下载 JSON、退未交付锁款；不移植无登录 `chadan` |
| `szyqm` / `yqprice` | 设邀请码/默认费率（可能扣手续费） | `SetOwnInviteCode` |
| `bs` / 订单补刷 | 网课履约补刷 | 业务域不同，不移植 |

## BugTeam 映射

| wk | BugTeam |
|----|---------|
| `uid` | `customer_organizations.uid`（从 1001 起） |
| `uuid` | `parent_organization_id`（对外展示 `parent_uid`） |
| `khqx` | `allow_cross_topup` |
| `addprice` | `customer_organizations.rate` |
| `yqm` / `yqprice` | `invite_code` / `invite_default_rate` |
| `dengji` | `agent_rate_tiers` |
| `money` 单列 | `customer_wallets.posted` + holds + ledger |
| `czk` | `customer_redeem_*` + `issuer_organization_id` |
| `user_czmm` | `ResetChildPassword` |
| `orderlist` 仅 `uid=1` 全站 + 按 oid 搜 | 决策 10：仅 1001 默认可查；站长可按 UID 授 `allow_order_lookup`。客户订单 API 不改。国王无登录 `chadan` 不移植 |
