# 07 — 注册与开户

## 邀请码注册（2A + OTP）

1. `POST .../send-verify-code` 不变（邮箱 OTP）
2. `POST .../register` body 增加 **必填** `invite_code`
3. 解析码：
   - 命中平台种子码 → parent=NULL，`is_top_agent=true`，rate 固定 1.0
   - 命中某 org.invite_code（active 且已设 invite_default_rate）→ parent=该 org，`is_top_agent=false`，rate=invite_default_rate
4. 校验 rate 命中严格公共档，普通邀请 `rate >= parent.rate`；顶级必须为 1.0
5. 一事务：OTP 消费 + org/user/wallet + 邀请审计

平台种子码和普通组织邀请码均无限使用。迁移会先撤销旧平台码，避免原有单次码直接变成无限码。失败：无码 / 无效 / 未设 default_rate / OTP 错 → 不建 org。

## 手动开户（6B）

上级登录代理台：

- 输入下级登录名/邮箱/密码（或生成后展示一次）
- 选择 `agent_rate_tiers` 中合法档
- 可选初值 M、是否开通邀请码
- 启用下级邀请码但未显式给默认档时，默认使用该下级自己的合法档

权限：仅直属边；上级档 `allow_open_child`；余额够 fee+debit。

## 存量用户

- 已 verified：可继续登录
- 默认不自动 `is_top_agent`
- 无 parent 的存量视为历史根；**不可再**无码注册新根
- 运营可将指定 org 标顶级并补种子关系

## 登录

仅已验证邮箱（现有策略保持）；费率只读展示于 dashboard / 代理页。
