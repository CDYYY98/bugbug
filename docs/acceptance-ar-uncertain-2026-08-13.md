# Acceptance record — AR uncertain latch fix (2026-08-13)

## Releases

| Component | Ref | Notes |
|---|---|---|
| teambug / extract | [PR #28](https://github.com/35844493/teambug/pull/28) merge `4bce7c4a44913d5dd8313e831a5a3d967fc562ce` | Deployed to extract `/www/wwwroot/codexflow`; `DEPLOYED_GIT_SHA` matches |
| cpa-fail-deleter | [v0.2.0](https://github.com/35844493/cpa-fail-deleter/releases/tag/v0.2.0) | `status_429_strikes=3`, `local_unlink=true`, `base_url=http://127.0.0.1:8318`, `dry_run=false` |

> `CDYYY98/bugbug` has no writable PR path from this account (not a fork; no push). Production track is `35844493/teambug`.

## Deploy window

1. Deleter `control/disable` → extract migrate/restart → health 200  
2. T1 probes → deleter binary/config deploy → T2 latch sample → `control/enable`

## Gate results (T1)

| Gate | Result |
|---|---|
| A1 Hub `http://67.21.84.82:8317` (not `/8318` path) | PASS |
| A6 / B3 `one_active_org_uq` uses `completed_at IS NULL`; active uncertain runs = 0 | PASS |
| D3 extract SHA + `/api/public/status` online | PASS |
| E1 ops 24h succeeded rate | **0.9894** (6552/6622; 69 retryable W3 residual, 1 uncertain) |

## T2 / deleter

- Latch sample (60s): `max_active_uncertain = 0`, health always 200  
- `go test ./internal/app -run TestStressPipeline` PASS  
- `TestOffer429RequiresConsecutiveStrikes` PASS  
- CPA `auths/*.json` count at enable: **1353**

## Runbook

See [`hub-deleter-url-contract.md`](./hub-deleter-url-contract.md).
