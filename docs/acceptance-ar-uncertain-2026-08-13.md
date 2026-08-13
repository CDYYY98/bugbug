# Acceptance record — AR uncertain latch fix (2026-08-13)

## Releases

| Component | Ref | Notes |
|---|---|---|
| teambug / extract | [#28](https://github.com/35844493/teambug/pull/28)→[#36](https://github.com/35844493/teambug/pull/36)+[#38](https://github.com/35844493/teambug/pull/38) **`c8981d5`** | Deployed extract `DEPLOYED_GIT_SHA=c8981d5077474f4b82a19e99b040e358e211eedf` |
| cpa-fail-deleter | [v0.2.0](https://github.com/35844493/cpa-fail-deleter/releases/tag/v0.2.0) | `status_429_strikes=3`, `local_unlink=true`, `base_url=http://127.0.0.1:8318`, `dry_run=false` |

> `CDYYY98/bugbug` has no writable PR path from this account. Production track is `35844493/teambug`.

## Fresh gate audit (2026-08-13T01:27Z → post-#38 deploy)

| Gate | Result | Evidence |
|---|---|---|
| A1 Hub `:8317` | PASS | `hub_zelemfdbka5as6sb\|cpa\|http://67.21.84.82:8317` |
| A2 push vs delivered | PASS | `ar_drg` 500/500; `ar_pc8` 500/500; `ar_nash` 300/300 |
| A3 fake timeout → succeeded | PASS | `TestCPAHTTPAdapterTransportPresentBecomesSucceeded` + live storm reclaim; `TestUncertainPickupReconcileOutcomeMatrix` (`reconcile_present`) |
| A4 true miss → retryable | PASS | `TestCPAHTTPAdapterTransportAbsentIsRetryable` + `reconcile_absent` outcome matrix (#38). Live `result_redacted` markers overwritten after reclaim (expected). |
| A5 multi-wave / no latch | PASS | classify tests; manual_review stuck orgs = 0 |
| A6 / B3 | PASS | `one_active_org_uq` uses `completed_at IS NULL`; active uncertain runs = **0** |
| A7 W3 | N/A | out of scope |
| B1 / B2 | PASS | reclaim paths #35/#36; active AR runs = 0 |
| C1–C5 deleter | PASS | config verified; control enabled after window |
| D1 bugbug | FAIL as written | teambug merge path instead |
| D2–D4 | PASS | deleter v0.2.0 active; extract `c8981d5` online |
| E1 succeeded rate | PASS | ops 24h **0.9902** (7082/7152); post-01:00Z **1.0** (500/500) |
| E2 fault / storm | PASS | live `ar_drg` 275 uncertain → 500/500 after #34–#36 (management list storm + digest reclaim) |
| E3 latch | PASS | active uncertain = 0 |
| E4 deleter enable/disable | PASS | p50 ratio **0.848** (≤2×) |
| E5 extract vs CPA | PASS | `ar_drg` missing **0/500**; earlier `ar_pc8` missing 1/500 (0.2%) |
| F1 / F2 | PASS | hub-deleter contract + this file |

## Follow-up fixes during acceptance

| Issue | Fix |
|---|---|
| Partial-wave `pushing` busy loop | #30 / #31 |
| Caught-up `pushing` + cancel persist | #32 |
| Auth-files GET-per-seat storm | #34 |
| uncertain never reclaimed | #35 |
| `request_digest_changed` strand | #36 |
| Durable A3/A4 reconcile matrix | #38 |
| Live proof | `ar_drg23fvrb-ithd4p` → succeeded 500/500 |

## Race / concurrency matrix (re-run)

Extract `go test -race` (Go 1.26.5) on current tree:

- `TestClassifyPickupPushStateConcurrentMatrix` PASS  
- `TestCpaAuthFileNameInListConcurrent` PASS  
- `TestCPAHTTPAdapterAuthFilePresentCachesListGET` PASS  
- `TestCPAHTTPAdapterTransportPresent/Absent` PASS  
- `TestAutoReplenishPersistContextSurvivesCancel` / `CaughtUpSkipsHeavyPush` PASS  
- `TestUncertainPickupReconcileOutcomeMatrix` PASS (32-way)  
- `TestDigestFailClosedStillReclaimsRetryableUncertain` / `UncertainPickupPushOpsAreReclaimable` PASS  
- `TestMockPresenceAdapterConcurrentImport` PASS  
- `TestPickupPushGeneration*` PASS  

Local `cpa-fail-deleter`: `go test ./internal/pipeline ./internal/delete` PASS (CPA host no longer has `go` on PATH; prior `-race ./...` PASS recorded earlier).

## Runbook

See [`hub-deleter-url-contract.md`](./hub-deleter-url-contract.md).
