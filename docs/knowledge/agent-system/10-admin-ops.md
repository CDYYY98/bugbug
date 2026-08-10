# 10 — Admin 运营

## 种子邀请码

- 创建/轮换平台邀请码；绑定 default_rate；旧码 inactive
- 用种子码注册的用户 `is_top_agent=true`
- 已发出顶级身份在码轮换后**保留**（R-AUTH-04）

## 等级表

- CRUD `agent_rate_tiers`
- 禁用档不可再用于新开户
- 最低 rate 与成本地板配置（环境变量或 config 表）：开户/改价时校验

## 顶级标记修复

- 脚本/API：将存量 org 标为顶级（应急）
- 审计谁改了 `is_top_agent`

## 平台 CDK / 加款

- 保持现有 admin 造码与 topup
- 加款对象通常为顶级；政策上不鼓励给非顶级直接加款（可保留超管能力但打日志）

## 风控

- 充值/造码频率限流（复用客户 API 限流）
- 对账：按 org 重放 ledger vs posted
- 功能旗标 `CODEXFLOW_AGENT_V1`
