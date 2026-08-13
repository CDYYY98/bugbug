# Acceptance record — AR uncertain latch fix (2026-08-13)

## Releases

| Component | Ref | Notes |
|---|---|---|
| teambug / extract | [PR #28](https://github.com/35844493/teambug/pull/28) `4bce7c4` → [PR #30](https://github.com/35844493/teambug/pull/30) `10b2387` → [PR #31](https://github.com/35844493/teambug/pull/31) `9f39eec` → [PR #32](https://github.com/35844493/teambug/pull/32) **`43f0433`** | Deployed extract `DEPLOYED_GIT_SHA=43f043345a96dc48b2148eac2f1582959ad5a384` |
| cpa-fail-deleter | [v0.2.0](https://github.com/35844493/cpa-fail-deleter/releases/tag/v0.2.0) | `status_429_strikes=3`, `local_unlink=true`, `base_url=http://127.0.0.1:8318`, `dry_run=false` |

> `CDYYY98/bugbug` has no writable PR path from this account. Production track is `35844493/teambug`.

## Deploy window

1. Deleter `control/disable` → extract migrate/restart → health 200  
2. T1 probes / race matrix → `control/enable`  
3. E4 enable vs disable latency compare (deleter left **enabled**)

## Gate results

| Gate | Result | Evidence |
|---|---|---|
| A1 Hub `http://67.21.84.82:8317` (not `/8318` path) | PASS | live `customer_hub_connections` |
| A2 AR push vs delivered | PASS | `ar_pc8c47btyzbdeapn`: order completed 500/500; import succeeded **500/500** |
| A3 fake timeout → succeeded | PASS (code + unit) | `TestCPAHTTPAdapterTransportPresentBecomesSucceeded`; live `reconcile_present` markers still sparse |
| A4 true miss → retryable | PASS (code + unit) | `TestCPAHTTPAdapterTransportAbsentIsRetryable` |
| A5 multi-wave historical uncertain | PASS | `classifyPickupPushState` + concurrent matrix; no org `manual_review` latch |
| A6 / B3 `one_active_org_uq` + no active uncertain | PASS | active uncertain runs = **0** |
| A7 W3 salvage | N/A | explicitly out of scope |
| B1 uncertain ops reconcileable | PASS | reconcile path in hub adapter / pickup delivery |
| B2 keep reclaimable while seats remain | PASS | no permanent uncertain finish; PR #32 finishes when caught up |
| C1–C5 fail-deleter | PASS | config + token gate + 429 strikes=3; disable/enable runbook used |
| D1 bugbug merge | FAIL as written | merged to teambug #28–#32 instead |
| D2 deleter GitHub + tag | PASS | `v0.2.0` |
| D3 extract SHA | PASS | `43f0433…` + `/api/public/status` online |
| D4 deleter systemd | PASS | `active`, control enabled |
| E1 succeeded rate | PASS | ops 24h succeeded rate ≥ 0.98; org uncertain latch = 0 |
| E2 fault-injection | PARTIAL | unit coverage green; live injection deferred (no org latch observed) |
| E3 stress latch | PASS | active uncertain = 0 post-deploy |
| E4 deleter enable vs disable | PASS | p50 enable/disable ratio **0.848** (≤2×); timeouts=0 |
| E5 extract vs CPA auths | PASS | run `ar_pc8…`: 500 refs, CPA missing **1/500** (0.2%); explainable residual |
| F1 Hub/Deleter URL contract | PASS | `docs/hub-deleter-url-contract.md` |
| F2 this record | PASS | this file |

## Follow-up fixes found during acceptance

| Issue | Fix |
|---|---|
| Partial wave re-entered `pushing` forever after seats pushed | PR #30 `countUnpushedDeliveredForHub` |
| `waiting_inventory` attempt churn every 2s | PR #31 15s backoff |
| Completed order stuck in `pushing` while unpushed=0; `retryable`/`blocked_hub` no-op; cancel blocked retry persist | PR #32 catch-up finish + persist context |

## Race / concurrency matrix

Run on extract (`go test -race`, Go 1.26.5):

- `TestClassifyPickupPushStateConcurrentMatrix` PASS  
- `TestCpaAuthFileNameInListConcurrent` PASS  
- `TestMockPresenceAdapterConcurrentImport` PASS  
- `TestCPAHTTPAdapterTransportPresentBecomesSucceeded` / `AbsentIsRetryable` PASS  
- `TestAutoReplenishPersistContextSurvivesCancel` PASS  
- `TestAutoReplenishCaughtUpSkipsHeavyPush` PASS  
- `TestCredentialRepushRaceMatrix` SKIP (no `CODEXFLOW_TEST_DATABASE_URL` on host)

CPA fail-deleter (`go test -race ./...` on `67.21.84.82`):

- `internal/app|config|control|dedupe|delete|ingest|memqueue|observe|pipeline` PASS  

Windows agent: `-race` needs CGO/gcc (not available); unit subset without race PASS locally.

## Runbook

See [`hub-deleter-url-contract.md`](./hub-deleter-url-contract.md).
