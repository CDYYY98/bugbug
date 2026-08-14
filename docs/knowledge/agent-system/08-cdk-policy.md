# 08 — CDK 政策

## 平台码

- `issuer_organization_id IS NULL`
- Admin `CreateRedeemCodes` 继续造平台码
- **仅** `is_top_agent=true` 的组织用户可兑（不要求 `parent IS NULL`）
- 非顶级兑：拒绝，码保持 unused（R-CDK-01/07）
- 鉴权看**兑入者**身份，不看谁复制了字符串
- 收树后原顶级保留 `is_top_agent`，仍可兑平台码

## 代理自产码

- `POST /api/customer/agent/cdk/mint`：amount、quantity、label
- 先扣发行人 `available`，ledger `agent_cdk_mint`
- batch.issuer = 发行人 org，并快照 `issuer_rate_snapshot`
- **任意已登录用户**持码可兑到自己钱包（决策默认）
- 到账按购买力折算：`credit = halfUp(face × recipient.rate / issuer_rate_snapshot)`；同费率 credit = face
- 缺发行费率快照：fail-fast，码保持 unused（409）
- 折算后到账不足 1 分：拒绝，码保持 unused（422）
- 作废未用码按票面退回发行方，不按兑入折算退
- migration 030 不使用迁移时的组织 rate 猜测历史快照；若发现缺少快照的旧代理 batch，直接 fail-fast，要求人工处理
- 并发兑同一码：仅一成功（现有码行锁 + R-CDK-05）

## UI 区分

- 钱包页：兑码输入（非顶级兑平台码时明确错误文案；跨费率兑入 toast 展示到账与票面）
- 代理页：「用户规则」弹窗写清造码扣票面、通兑、购买力折算、作废退票面
- 代理页：「我发出的批次」列表（不回显明文；造码响应一次性展示）

## 与决策 7

二级不能对平台直充；不能兑平台码；可通过自有余额造码再卖（体系内）。
