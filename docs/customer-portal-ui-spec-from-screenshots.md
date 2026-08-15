# 客户控制台 UI 规格（截图全量还原）

> 日期：2026-07-30  
> 来源：用户提供的 6 张客户台截图（Image #1–#6）+ 既有 `docs/sogouedu-portal-ui-system-research.md` 只读调研补全未截全的「交流群 / 订单与余额」语义。  
> 用途：`templates/customer.html` **视觉与信息架构** 的权威规格；后端契约仍以 `docs/customer-api-and-state-machine.md` 为准。  
> 品牌文案按截图：**OAuth Supply · 客户控制台 · 爆炸车 Team 补货运营台**（部署在 example.com，不冒充 sogouedu 后端）。

---

## 0. 截图资产清单

| 编号 | 内容 | 覆盖 Tab / 区域 |
|---|---|---|
| Image #1 | 顶栏 + 标题 + Tab + **自动补池** 上半：Hub 连接 + 补货策略起首 | 壳 + 自动补池 |
| Image #2 | **自动补池** 下半：触发器、监控、模型、保存 | 自动补池 |
| Image #3 | **手动提货** 全页（空订单） | 手动提货 |
| Image #4 | **API 接入** 上半：Base URL、01 登录、02 库存、03 建单 | API 接入 |
| Image #5 | **API 接入** 下半：04 取货、05 余额、商品/状态码表、结算公式 | API 接入 |
| Image #6 | （与 #2 同系）自动补池策略下半细节 / 模型标签 | 自动补池 |

截图原件来自会话附件；本仓实现以本文 OCR/结构为准。生产重构后的验收截图已保存：`docs/assets/customer-portal-ui/production-wallet-tab-after-rebuild.webp`。

---

## 1. 全局壳（所有 Tab 共用）

### 1.1 顶栏（sticky）

| 区域 | 文案 / 控件 | 行为 |
|---|---|---|
| 左品牌 | 圆角紫方块 Logo + **OAuth Supply** + 次文案 **客户控制台** | 点击回运营概览 |
| 右状态 | 绿点 + **自动补货服务在线** | 读公开状态 / 会话在线；离线改红文案 |
| 右主题 | 日/月图标按钮 | `localStorage.customer_theme` = `dark` \| `light`（默认 dark） |
| 右退出 | **退出登录**（红描边） | `POST /api/customer/logout` |

### 1.2 页头

| 元素 | 文案 |
|---|---|
| 面包屑 | **爆炸车 TEAM · SUPPLY OPERATIONS** |
| H1 | **爆炸车 Team 补货运营台** |
| 副标题 | **爆炸车 Team 为你监控 Hub 容量、OAuth 额度消耗与自动补货进度** |
| 右上按钮 | **刷新数据**（旋转图标）→ 重拉 dashboard / products / hubs / credentials |

### 1.3 主导航 Tab（胶囊条）

| data-tab | 显示名 | 角标 | 说明 |
|---|---|---|---|
| `overview` | **运营概览** | — | 默认 Tab |
| `automation` | **自动补池** | — | Hub + 策略 |
| `pickup` | **手动提货** | 活跃/未完成手动单数量 | 报价→建单→取货 |
| `api` | **API 接入** | — | 文档 + Token |
| `community` | **交流群** | — | 静态社群入口（无后端） |
| `wallet` | **订单与余额** | 未结订单数或 0 | 订单表 + 账本 + 充值区 |

激活态：浅填色 + 底部强调线（蓝/紫）。

### 1.4 视觉 Token（深色默认，对齐截图）

```text
--bg:        #070b14 ~ #0a0e17
--panel:     #0d1424 / #111827
--line:      #1e2a3f
--ink:       #e8eef9
--muted:     #8b9bb3
--brand:     #7c6cf0 → #4f8cff 渐变（主 CTA）
--ok:        #3dd68c
--warn:      #f0a45a
--danger:    #ff6b7a
--accent-blue / orange 用于 KPI 左边条
圆角: 卡片 14–16px；输入 10–12px；Tab 12px
字体: 中文 UI 无衬线；代码块等宽
```

浅色主题：反转 panel/ink，保留品牌渐变。

### 1.5 登录 / 注册（未登录）

居中卡片，保留现有能力：

- 登录：账号 + 密码 → `POST /api/customer/login`
- 注册：账号 + 密码 + 确认 → `POST /api/customer/register`
- 文案可改为「进入爆炸车 Team 补货运营台」

---

## 2. Tab：运营概览（`overview`）

### 2.1 目的

一眼看：**钱、Hub 可调度容量、预测、并发、补货计划、充值入口**。  
Hub 真实采样未授权 live 前，容量/预测类指标显示 **占位**（`--` / **等待 Hub 首次采样** / **暂无预测**），**禁止伪造曲线**。

### 2.2 KPI 四卡

| 卡 | 标题 | 主值来源 | 副文案 |
|---|---|---|---|
| 1 | **可用余额** | `wallet.available_fen` | **账户 ¥X · 冻结 ¥Y**（balance / held） |
| 2 | **OAuth 可调度** | Hub 采样（无则 `--`） | **等待 Hub 首次采样** |
| 3 | **预计连续供给** | 预测（无则 **暂无预测**） | **等待 OAuth 额度采样，需要先取得账号额度、时效和并发采样** |
| 4 | **并发容量** | 采样（无则 `--`） | **尚无并发采样** |

### 2.3 区块：消耗速率与连续供给

- 眉题：**OAuth CONSUMPTION**
- 标题：**消耗速率与连续供给**
- 图例：**实际消耗**（青绿）· **保守规划**（橙）
- 四指标列：

| 标签 | 空态 |
|---|---|
| **原始剩余额度** | $0 / 采样值 |
| **到期前有效额度** | $0 |
| **预计过期不可用** | $0 |
| **连续供给** | **暂无预测** |

- 空图中心文案：**正在积累真实额度消耗样本**
- 底栏左：**未来仍存活的可用额度**；右（橙）：**当前未发现供给缺口**（有缺口时改文案）

### 2.4 底栏：计划 / 状态五列

| 列 | 标题 | 内容 |
|---|---|---|
| 1 | **自动补货** | 绿点 + **已关闭，仅保留 Hub 监控** / 或已开启说明 |
| 2 | **实际计划商品** | 商品名或 **未选择商品**；副：**置信度 cold_start** |
| 3 | **到期前有效额度** | $…；副：原始/过期/系统探测/外部探测/待探测 |
| 4 | **单次补货上限** | **N 个**；副：本轮计划 · 未满足 |
| 5 | **任务状态** | **等待触发** + 细进度条 |

### 2.5 余额充值条

- 标题：**余额充值**
- 说明：**输入兑换码，兑换成功后余额立即到账 · 立即购买**（「立即购买」为外链/说明链，本仓可指向运营说明，**不伪造兑换 API**）
- 输入 placeholder：**输入兑换码**
- 主按钮：**立即兑换**（若后端无 redeem 路由 → 明确提示「兑换码通道未开通，请联系运营加款」）
- 次按钮：**购买兑换码**

> 本仓账务加款现为 **管理双人审批**；客户兑换码 API 未部署时 UI 必须诚实失败，不得假装到账。

---

## 3. Tab：自动补池（`automation`）

### 3.1 卡片标题

- 图标齿轮 + **Hub 与补货配置**
- 副标题：**连接、容量和导入策略**
- 右上：**更新于 HH:MM**

### 3.2 分区 A — Hub 连接

#### Hub 类型切换（分段按钮）

| 值 | 标签 |
|---|---|
| `sub2api` | **Sub2API**（默认高亮） |
| `cpa` | **CLIProxyAPI (CPA)** |

#### Sub2API 字段（截图）

| 字段 | 标签 | 说明文案（verbatim） |
|---|---|---|
| base_url | **Hub 地址** | **用于连接客户的 Hub 管理接口，请填写可公网访问的 HTTPS 根地址。** |
| api_key | **Admin Key** | **用于读取账号、额度和并发并执行补货导入；已加密保存，留空不会覆盖现有 Key。** placeholder 掩码 |
| group_ids | **账号推送绑定分组 ID** | placeholder **例如 7, 8**；说明：**新账号会推送到这些业务分组；多个 ID 用英文逗号分隔，专用监控分组会自动加入每次推送，无需重复填写。** |
| 旁按钮 | **读取分组** | 目标：拉 Hub 分组列表。**本仓 live 关闭时**：仅提示「出站读取未授权 / 请手动填写」或本地已存分组 |

#### CPA 字段（切换后）

| 字段 | 说明 |
|---|---|
| Hub / management 根地址 | HTTPS |
| Management Key | 加密保存，留空不覆盖 |

### 3.3 分区 B — 补货策略

#### 总开关

- **开启自动补货**（截图默认 OFF）
- OFF 副文案：**只监控 Hub，不自动生产或推送**
- ON 时：本仓仍为 **shadow**，直到 Ready 门；UI 可显示「策略已保存 · 执行模式 shadow」

#### 商品选择说明

> **选择一个商品时按该商品补货；同时选择 30 天和 7 天时优先生产 30 天，仅在 30 天母号全部耗尽后自动降级到 7 天。**

#### 商品卡（多选视觉；后端若单 product_code 则主选 + 降级标记）

| 卡 | 价展示（截图） |
|---|---|
| **Bug Team · 30D** | **¥10.00 / 个 · 220 USD** |
| **普通 Team · 7D** | **¥5.00 / 个 · 110 USD** |

实际价/名以 `GET /api/customer/products` 为准；无 `quota_usd` 时只显示人民币价。

#### 三列数值

| 字段 | 截图默认 | 说明（verbatim 要点） |
|---|---|---|
| **单次补货下限** | 1 | 触发后至少补的账号数；余额或供给不足按实际可用 |
| **单次补货上限** | 100 | 单次最大账号数；同一次耗尽/并发/空 Hub **不拆单绕过**；Hub 恢复健康并稳定 30 秒后才接受下次触发 |
| **每账号并发** | 30 | 新账号导入 Hub 的并发上限，计入 Hub 真实并发容量 |

映射后端（已有 settings）：

| UI | API 字段 |
|---|---|
| 下限 | `low_watermark` |
| 上限 | `replenish_limit` |
| 每账号并发 | Hub `account_concurrency`（hubs API） |
| 开启 | `enabled` |
| ETA | `replenish_on_eta` + `forecast_lead_minutes` |
| 定时 | `replenish_on_schedule` + `schedule_interval_minutes` + `schedule_quantity` |
| 监控间隔 | `poll_interval_seconds` |

#### 触发卡片

**1) 预计供给中断触发**（截图 ON）

- 文案：**仅控制 ETA 条件：综合账号剩余时效、到期前有效额度和并发容量，预计在设定时间内断供时触发。补货成功后须先恢复到阈值外，才允许再次触发。**
- 数值：**10** + 单位 **分钟内中断** → `forecast_lead_minutes`

**2) 并发利用率触发**（截图 OFF）

- 文案要点：达到设定比例立即触发，不等待 ETA；单次目标把预计利用率降回阈值以下；回落前不连续下单。
- 数值：**80** + **% 及以上**  
- 后端：若尚无 `replenish_on_concurrency` / `concurrency_threshold_percent`，UI 仍展示并 **本地保存到扩展 JSON 或忽略并提示「字段待后端」**——优先扩展 settings 结构；本波 UI 先展示，PUT 时若后端拒绝则降级只存已支持字段。

**3) 定时补号**（截图 OFF）

- 文案：适合用量稳定、希望按自己的估算周期补货；首次开启后等待完整间隔；任意补货成功会重置计时，避免与 ETA 或并发补货叠加。
- **60** 分钟一次 · **1** 每次账号数

#### 监控与置信度

| 字段 | 默认 | 说明 |
|---|---|---|
| **监控间隔** | 5 | 秒，最低 5；间隔越短越能及时发现突发消耗，但会增加 Hub 查询频率 |
| **速率置信度** | cold_start（只读） | 0 个有效样本；样本不足时只按已启用的并发或空 Hub 条件兜底 |

#### OpenAI 透传

- 开关默认 OFF：**启用 OpenAI 透传**
- 说明：**导入账号时同步启用 Hub 的 OpenAI 兼容透传能力；不需要时保持关闭。**
- 无后端字段时：UI 展示 + 保存时忽略或进 hub 扩展 note。

#### 导入模型

- 标题：**导入模型** · 右链 **恢复默认**
- 说明：**仅允许这些模型使用新导入的账号；删除不需要的模型，或输入模型名称后按 Enter 添加。**
- 默认标签（截图）：

```text
gpt-image-2
gpt-5.3-codex
gpt-5.4
gpt-5.4-mini
gpt-5.5
gpt-5.6
gpt-5.6-sol
gpt-5.6-luna
gpt-5.6-terra
codex-auto-review
```

- 输入：**输入模型名称后 Enter** + **+** 按钮
- 标签可删（垃圾桶图标）

#### 底栏主按钮

- 全宽渐变：**保存配置**（✓）
- 另可保留次级：**影子评估**（本仓 `POST /api/customer/settings/evaluate`）

### 3.4 保存时 API 编排

1. `PUT /api/customer/hubs`（类型、base_url、key、group_ids、concurrency…）
2. `PUT /api/customer/settings`（enabled、product、水位、ETA/定时/poll…）
3. 成功 toast：**配置已保存（live 推送仍关闭 / shadow）**
4. Key **永不回显**；保存后清空 password 输入框

---

## 4. Tab：手动提货（`pickup`）

### 4.1 头

- 图标 + **手动提货**
- 副标题：**按账号交付时的实际剩余有效分钟结算**
- 右上：**可用 ¥X.XX**

### 4.2 信息条

- 标题：**先锁款，后按分钟结算**
- 正文（verbatim 要点）：  
  **30D / 7D 是商品类型，不代表账号交付后仍可使用 30 天或 7 天。下单时按完整 60 分钟基准价冻结余额，生成文件时按每个账号交付时的实际剩余有效分钟收费，未使用的锁款会自动退回余额。**

### 4.3 表单行

| 控件 | 截图 |
|---|---|
| **商品** | 下拉：`Bug Team · 30D · ¥10.00`（数据源 products） |
| **数量** | 默认 1 |
| **导出格式** | 默认 **Sub2API 单 JSON**；可选项：Sub2API 单 JSON / 聚合 bundle / CPA auth-file（导出只影响 artifact 包装说明；履约仍走 take） |
| 按钮 | **查询库存与报价** |

### 4.4 待处理订单区

- 标题：**待处理订单** · 右 **N 笔**
- 空态图标 + **暂无待处理订单**
- 仅展示仍在履约、Hub 推送或 401 售后处理中的订单；已完全结束的订单转入「订单与余额」历史
- 每页最多 5 张卡，显示 order_id、商品、数量、状态、报价、结算、Hub/售后状态和操作
- 数字页码 + 首尾/前后图标 + 输入页码跳转；队列缩短导致页码越界时只回退一次到新的最后一页
- 3 秒刷新当前页；页面不可见时暂停，操作按钮进行中不替换对应卡片节点

### 4.5 交互流（接现有 API）

```text
查询 → GET /api/customer/inventory?product&quantity
确认提货 → POST /api/customer/pickup/orders + Idempotency-Key
取货 → POST .../take → 展示 download_url（1h）或 inline 脱敏结果
取消 → POST .../cancel
```

报价区展示：available / missing / needs_production / 预估金额（**不锁库存、不冻余额**）。

---

## 5. Tab：API 接入（`api`）

### 5.1 头

- **取货 API 接入**
- 副标题：**程序化购买 OAuth 账号，库存、锁款和分钟计费规则与手动提货完全一致**
- 右徽章：**JSON API · HTTPS**

### 5.2 Base URL

- 标签：**BASE URL**
- 值：部署域名，如 `https://example.com`（**不要写死 sogouedu.cc**；文档示例可用当前 origin）
- 旁注：**API 适合服务端调用，请勿把客户密码或 Token 写入网页、公开仓库和客户端安装包；`X-Customer-Token` 应只保存在你的服务端密钥配置中。**

### 5.3 分步文档（每步「复制」按钮）

#### 01 登录并取得 Token

- `POST /api/customer/login`
- 说明：调用客户登录接口，响应中的 token 有效期以本仓为准（截图写 12 小时；**本仓会话/Token 策略见 customer-api 文档**）。后续通过 `X-Customer-Token` 发送，不需要浏览器 Cookie。
- curl 示例（账号字段用本仓 `account`）：

```bash
curl -X POST https://<host>/api/customer/login \
  -H "Content-Type: application/json" \
  -d '{"account":"YOUR_ACCOUNT","password":"YOUR_PASSWORD"}'
```

> 本仓浏览器 UI 用 Cookie 会话；**服务端集成**推荐 `POST /api/customer/api-credentials` 拿 `cfk_` Token（只显示一次），文档中两种都写清。

#### 02 查询库存与报价

- `GET /api/customer/inventory?product=oauth_30d&quantity=10`
- 说明：available / missing / needs_production；报价不锁库存、不冻余额；fen 为单位。

#### 03 创建订单

- `POST /api/customer/pickup/orders`
- Header：`X-Customer-Token`、`Content-Type`、`Idempotency-Key`（本仓**必填**）
- Body：`{"product":"oauth_30d","quantity":10}`（截图数组写法以本仓对象契约为准）
- 201：保存 order_id；余额不足 **402** 不建单

#### 04 查询订单并取货

- `GET /api/customer/pickup/orders/{order_id}`
- `POST /api/customer/pickup/orders/{order_id}/take`
- 202 备货中 + retry；200 完成；可安全重试不重复扣款
- 本仓 take 另含 `download_url` / `storage_state`（R2）

#### 05 查询余额

- `GET /api/customer/balance`
- `balance_fen` / `held_fen` / `available_fen` / `currency`

### 5.4 参考表：商品、计费与状态码

| 商品名 | code | 价 |
|---|---|---|
| Bug Team · 30D | oauth_30d（以目录为准） | ¥10.00 / 完整 60 分钟基准价 |
| 普通 Team · 7D | oauth_7d | ¥5.00 / 完整 60 分钟基准价 |

| 码 | 含义 |
|---|---|
| 200 | 查询成功或取货完成 |
| 201 | 订单创建并已锁款 |
| 202 | 订单仍在等待备货 |
| 400 | 商品或数量参数无效 |
| 401 | Token 缺失、错误或已过期 |
| 402 | 可用余额不足，订单未创建 |
| 409 | 订单已取消、锁定已释放 / 或幂等冲突 |

**结算公式（verbatim）：**  
完整 60 分钟基准价 × 账号交付时剩余有效秒数 ÷ 3600，最终以 `order.charged_fen` 为准。未使用的冻结金额写入 `released_fen` 并立即释放。手动提货和 API 提货都按账号交付时的实际剩余有效分钟计费。

### 5.5 本仓附加：API 凭据管理

截图以登录 Token 为主；本仓保留：

- 创建 `cfk_` Token（一次明文）
- 列表 / 撤销  
放在 API 文档下方独立卡片 **服务端长期凭据**。

---

## 6. Tab：交流群（`community`）

截图未给完整页；按产品常见形态 + 调研 IA 落地：

| 区块 | 内容 |
|---|---|
| 标题 | **交流群** |
| 说明 | 售后、到账、补货策略讨论；**不在群内发送 Admin Key / Token / 账号 JSON** |
| 卡片 | 可配置的群入口（链接来自运营配置或静态文案）；无链接时显示「请联系运营获取入群方式」 |
| 安全提示 | 客服不会私聊索要密码与 Hub Key |

无后端 API；纯展示。

---

## 7. Tab：订单与余额（`wallet`）

截图未给完整页；结合调研与本仓已实现：

### 7.1 余额三卡

- 账面余额 / 订单冻结 / 可用余额（fen→元）

### 7.2 充值

- 同概览「余额充值」条（兑换码 UI；无 API 则诚实提示）
- 说明人工加款走运营双人审批

### 7.3 订单表

列：订单、商品、数量、时间与截止、状态、结算（报价 / 实扣 / 释放）

分页：`GET /api/customer/orders/history?page&page_size&snapshot`
默认每页 20，可选 10/20/50；数字页码 + 首尾/前后图标 + 输入页码跳转。首次读取固定 snapshot，普通状态刷新不改变页码、每页条数和 snapshot。并发新单显示「N 笔新订单」，只有用户点击刷新或提示时才建立新快照并回到第 1 页。超时取消、已取消和已完成订单均保留在历史中。

### 7.4 账本

列：类型、金额、备注、时间  
类型展示名映射：充值、预扣、扣款、释放、调整…  
分页：`GET /api/customer/ledger?limit&cursor`

角标：实时待处理订单总数，不使用当前历史页数组长度。

---

## 8. 与本仓后端的诚实映射

| UI 能力 | 后端 | 状态 |
|---|---|---|
| 登录注册会话 | `/api/customer/*` | 已部署 |
| 余额/商品/库存/提货/take/cancel | 已部署 | 已部署 |
| API Token cfk_ | 已部署 | 已部署 |
| Hub 密存 + 本地 validate | hubs API | 已部署 |
| 自动补池策略保存 | settings | 已部署 shadow |
| 影子评估 | settings/evaluate | 已部署 |
| Hub 额度采样曲线 | — | **未部署** → 占位文案 |
| live 推送 / 读取分组出站 | — | **关闭** |
| 兑换码 redeem | — | **未部署** → UI 明示 |
| 并发触发 % 字段 | settings 扩展 | UI 先做；持久化能存则存 |
| 导入模型列表 | 扩展/本地 | UI 先做 |
| 交流群 | 静态 | UI only |

---

## 9. 无障碍与安全（实现约束）

1. Admin Key / Token 输入 `type=password`，保存后清空；列表只显示「已配置」。
2. 文档 curl 中的密码/Token 仅为占位符 `YOUR_*`。
3. 客户页不出现母号、代理、其他租户、内部 unit_id、供给 email。
4. 错误统一 `error` + `code` 展示给人读文案。
5. 移动端：KPI 2 列、表单单列、Tab 横滑。

---

## 10. 验收清单（UI）

- [ ] 六 Tab 名称与角标与截图一致（含 **交流群**）
- [ ] 顶栏品牌 **OAuth Supply / 客户控制台**，页题 **爆炸车 Team 补货运营台**
- [ ] 自动补池：Sub2/CPA 切换、Hub 字段、策略开关、商品卡、三限、三触发、模型标签、保存
- [ ] 手动提货：信息条、商品/数量/导出格式、查询、空态
- [ ] API 接入：Base URL、01–05 步骤、状态码表、结算公式、凭据管理
- [ ] 运营概览：四 KPI + 消耗区占位 + 计划条 + 充值条
- [ ] 深色为主，主题可切换
- [ ] `go test` 中门户字符串断言更新后通过

---

## 11. 修订

| 版本 | 说明 |
|---|---|
| 2026-07-30 | 首版：六图 OCR + 调研补全交流群/订单；作为客户台重构规格 |
