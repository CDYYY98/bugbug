# 10 — 竞态 / 并发矩阵

实现测试名须带矩阵 ID。集成用例需 `CODEXFLOW_TEST_DATABASE_URL`。

| ID | 场景 | 期望 | 锁 / 约束 |
|----|------|------|-----------|
| S-RACE-01 | 两路上传**同 WS + 同 email** | 至多 1 个非 retired unit；不双 ready | `pg_advisory_xact_lock(ws\|email)` + `(ws,email)` UQ |
| S-RACE-02 | 两路上传**同 WS + 不同 email**，且均为该 WS 首插 | 两 unit；**同一** `expires_at` 锚点；锚点行仅 1 | `pg_advisory_xact_lock(ttl\|ws)` + anchor PK `ON CONFLICT` |
| S-RACE-03 | 一路首插定锚，一路几乎同时补号（新 email） | 补号继承锚点；不出现第二锚点 | 同上 |
| S-RACE-04 | 同 email 并发：一路 insert、一路 fingerprint 变更 update | 最终 1 unit；TTL pinned；1 活跃 session revision | identity 锁 |
| S-RACE-05 | person secret_ref 读路径遇 legacy WS 键且 email 不符 | **拒绝**回落（不串号） | `pickAuthorizedSub2Fields` |
| **S-RACE-07** | `workspace_ids=[good, typo]` scan/propagate | **拒绝**整批；提示 typo，不静默只扫 good | `missingRequestedWorkspaces` |

## 已知非目标（不在本矩阵）

- Redis 与 PG 跨存储两阶段提交（上传成功路径：PG 行先写，Redis 后写；item savepoint 失败回滚 PG）。
- scan 与 PUT 交错的供应商侧最终一致（各自 advisory；PUT 要求 `unauthorized`）。
