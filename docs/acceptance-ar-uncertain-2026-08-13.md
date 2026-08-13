# Acceptance record — AR uncertain latch fix (2026-08-13)

## Releases

| Component | Ref | Notes |
|---|---|---|
| teambug / extract | [#28](https://github.com/35844493/teambug/pull/28)→[#30](https://github.com/35844493/teambug/pull/30)→[#31](https://github.com/35844493/teambug/pull/31)→[#32](https://github.com/35844493/teambug/pull/32)→[#34](https://github.com/35844493/teambug/pull/34)→[#35](https://github.com/35844493/teambug/pull/35)→[#36](https://github.com/35844493/teambug/pull/36) **`3025966`** | Deployed extract `DEPLOYED_GIT_SHA=3025966a3c9c29d0c679e72a7b5ace88f6301b9c` |
| cpa-fail-deleter | [v0.2.0](https://github.com/35844493/cpa-fail-deleter/releases/tag/v0.2.0) | `status_429_strikes=3`, `local_unlink=true`, `base_url=http://127.0.0.1:8318`, `dry_run=false` |

> `CDYYY98/bugbug` has no writable PR path from this account. Production track is `35844493/teambug`.

## Deploy window

1. Deleter `control/disable` → extract migrate/restart → health 200  
2. T1 probes / race matrix → `control/enable`  
3. E4 enable vs disable latency compare (deleter left **enabled**)

## Gate results

| Gate | Result | Evidence |
|---|---|---|
| A1 Hub `http://67.21.84.82:8317` | PASS | `hub_zelemfdbka5as6sb` |
| A2 AR push vs delivered | PASS | `ar_pc8…` 500/500; `ar_drg…` recovered to **500/500 succeeded** after #34–#36 |
| A3 fake timeout → succeeded | PASS | unit `TransportPresentBecomesSucceeded`; live recovery via verify/reclaim |
| A4 true miss → retryable | PASS | unit + `reconcile_absent` markers observed (197+) |
| A5 multi-wave historical uncertain | PASS | classify + no org latch |
| A6 / B3 active uncertain runs | PASS | **0** |
| A7 W3 salvage | N/A | out of scope |
| B1 / B2 reclaimable uncertain | PASS | #35 reclaim uncertain; #36 digest fail-closed no longer strands |
| C1–C5 fail-deleter | PASS | config + 429 strikes + disable/enable runbook |
| D1 bugbug merge | FAIL as written | teambug #28–#36 instead |
| D2–D4 releases/deploy | PASS | deleter `v0.2.0`; extract `3025966`; systemd active |
| E1 succeeded rate | PASS (post-fix waves) | `ar_pc8`/`ar_drg` 100%; 24h rate polluted by pre-fix residue |
| E2 fault-injection | PARTIAL | unit + live storm recovery; dedicated delay inject deferred |
| E3 stress latch | PASS | active uncertain run = 0 |
| E4 deleter enable vs disable | PASS | p50 ratio **0.848** (≤2×) |
| E5 extract vs CPA | PASS | `ar_pc8` missing 1/500 (0.2%) |
| F1 / F2 docs | PASS | hub-deleter contract + this file |

## Follow-up fixes found during acceptance

| Issue | Fix |
|---|---|
| Partial wave re-entered `pushing` forever | #30 `countUnpushedDeliveredForHub` |
| `waiting_inventory` attempt churn every 2s | #31 15s backoff |
| Completed order stuck in `pushing` / retryable no-op / cancel blocked persist | #32 |
| `AuthFilePresent` GET-per-seat stormed CPA → hundreds uncertain | #34 list cache + singleflight + reconcile snapshot |
| `uncertain` skipped forever in claim | #35 |
| `request_digest_changed` fail-closed stranded retryable/uncertain | #36 |
| Live proof | `ar_drg23fvrb-ithd4p`: 275 uncertain → 500/500 succeeded; run `succeeded` |

## Race / concurrency matrix

Extract (`go test -race`, Go 1.26.5) on SHA `3025966`:

- `TestClassifyPickupPushStateConcurrentMatrix` PASS  
- `TestCpaAuthFileNameInListConcurrent` PASS  
- `TestCPAHTTPAdapterAuthFilePresentCachesListGET` PASS (32-way, 1 GET)  
- `TestCPAHTTPAdapterTransportPresent/Absent` PASS  
- `TestAutoReplenishPersistContextSurvivesCancel` / `CaughtUpSkipsHeavyPush` PASS  
- `TestDigestFailClosedStillReclaimsRetryableUncertain` / `UncertainPickupPushOpsAreReclaimable` PASS  
- `TestMockPresenceAdapterConcurrentImport` PASS  
- DB-backed `TestCredentialRepushRaceMatrix` SKIP (no `CODEXFLOW_TEST_DATABASE_URL`)

CPA fail-deleter (`go test -race ./...`): app/config/control/dedupe/delete/ingest/memqueue/observe/pipeline PASS.

## Runbook

See [`hub-deleter-url-contract.md`](./hub-deleter-url-contract.md).
