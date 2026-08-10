# 07 — 验收矩阵

实现测试名须带矩阵 ID，便于 CI/联调对表。

| # | ID | 场景 | 期望 | 建议测试名 |
|---|-----|------|------|------------|
| 1 | S-ID-01 | 同 WS 上传 800 个不同邮箱 | **800** ready unit | `TestSupply_Identity_S_ID_01_ManyEmailsOneWS` |
| 2 | S-ID-02 | 再 uploads 同 800、同指纹 | 800×`duplicate`，unit 数不变 | `TestSupply_Identity_S_ID_02_DuplicateFingerprint` |
| 3 | S-TTL-01 | 同 WS 第 801 个新邮箱 | +1 unit；`expires_at` = 锚点（与前 800 相同） | `TestSupply_TTL_S_TTL_01_TopUpInheritsAnchor` |
| 4 | S-TTL-02 | 补号表单 `service_expires_at` ≠ 锚点 | **不**刷新已有/新 unit 钟（继承锚点） | `TestSupply_TTL_S_TTL_02_IgnoreFormOnTopUp` |
| 5 | S-TTL-03 | PUT 售后换 RT/AT | 指纹变；`expires_at` 不变 | `TestSupply_TTL_S_TTL_03_PutPinsExpiry` |
| 6 | S-ID-03 | 并发两路 uploads 同邮箱 | 串行/唯一约束；不出现两 ready unit | `TestSupply_Identity_S_ID_03_ConcurrentSameEmail` |
| 7 | S-API-01 | exists(ws,email) | 与 PG 一致 | `TestSupply_API_S_API_01_Exists` |
| 8 | S-API-02 | dry_run | 无 PG/Redis 副作用 | `TestSupply_API_S_API_02_DryRun` |
| 9 | S-API-03 | scan/propagate 带 email | 只影响目标成品号 | `TestSupply_API_S_API_03_TargetsEmail` |
| 10 | S-E2E-01 | teampro Live 小车联调 | 面板 Auto 开、Live 开；推送后 ready 增量 = 本地首供成功数 | 手工/联调清单（提链后） |
| 11 | S-RACE-02 | 同 WS 两邮箱并发首插 | 两 unit 共一锚点 | `TestSupply_Race_S_RACE_02_ConcurrentFirstInsertDifferentEmails` |
| 12 | S-RACE-05 | legacy 双读 email 不符 | 拒绝串号 | `TestSupply_Race_S_RACE_05_DualReadRejectsForeignEmail` |

## 首传锚点专项

| ID | 场景 | 期望 |
|----|------|------|
| S-TTL-04 | WS 首次 inserted | 锚点行创建；`expires_at = service_expires_at` |
| S-TTL-05 | 跨 WS | 各自独立锚点 |

## 迁移专项

| ID | 场景 | 期望 |
|----|------|------|
| S-MIG-01 | 旧纯 WS identity + 可解析 email | 迁写后 `(ws,email)` 可 uploads duplicate/update |
| S-MIG-02 | 旧 secret 无 email | retired / manual；不造 unit |
| S-MIG-03 | 读路径 legacy secret_ref | 双读窗口内仍可 take/decrypt |

## Phase 出门标准

| Phase | 必须绿 |
|-------|--------|
| B | S-ID-01（可用缩小 N=2）、S-TTL-04、S-TTL-01 |
| C | S-TTL-03、S-API-03 |
| D | S-API-01、S-API-02、S-ID-02、S-ID-03、S-TTL-02 |
| E | S-E2E-01 + 回传摘要 |

## 回归注意

现有「同邮箱跨两 WS → 两 identity」用例保留。  
现有「同 WS 两账号被压成 1」用例须改写为「两邮箱 → 两 unit」。
