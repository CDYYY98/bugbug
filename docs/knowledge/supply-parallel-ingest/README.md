# Parallel supply ingest (10k / 60s)

## Protocol

- `POST /admin/api/supply/uploads` and `POST /api/supplier/v1/uploads`
- Content-Type: `application/x-ndjson`
- Optional `Content-Encoding: zstd`
- Required: `Idempotency-Key`, `X-Declared-Count`, `X-Declared-Bytes`
- Query: `product_code`, `service_expires_at`, `source_filename`
- Response: `202` + `{batch, location}`
- Progress: `GET .../uploads/{id}`
- Items: `GET .../uploads/{id}/items?cursor=&limit=`

Multipart / sync 201 completion is rejected with `supply_upload_protocol_upgrade_required`.

## Tunables

| Env | Default |
|---|---|
| `CODEXFLOW_SUPPLY_PARALLEL_INGEST` | `1` |
| `CODEXFLOW_SUPPLY_PARSE_WORKERS` | `8` |
| `CODEXFLOW_SUPPLY_REDIS_WORKERS` | `4` |
| `CODEXFLOW_SUPPLY_COPY_WRITERS` | `2` |
| `CODEXFLOW_SUPPLY_FINALISER_WORKERS` | `4` |
| `CODEXFLOW_SUPPLY_SHARD_COUNT` | `8` |
| `CODEXFLOW_SUPPLY_COPY_CHUNK_ROWS` | `1000` |
| `CODEXFLOW_SUPPLY_REDIS_PIPELINE_ITEMS` | `250` |
| `CODEXFLOW_SUPPLY_REDIS_PIPELINE_BYTES` | `8388608` |
| `CODEXFLOW_SUPPLY_ADMISSION_MAX_WEIGHT` | `4` |
| `CODEXFLOW_PG_POOL_MAX_CONNS` | `16` |
| `CODEXFLOW_PG_POOL_MIN_CONNS` | `4` |
| `CODEXFLOW_REDIS_POOL_SIZE` | `64` |

Set `CODEXFLOW_SUPPLY_PARALLEL_INGEST=0` to stop new admits and drain staged shards.

## Benchmark grid

On a production-shaped clone, run:

```bash
go test -run TestParallelSupplyIngestBenchmarkGrid -count=1 -timeout 45m
```

Grid covers finaliser workers `{1,2,4,6,8}`, shards `{4,8,16}`, copy chunks `{500,1000,2000}`, redis workers `{1,2,4,8}`.

Hard gates:

- first-byte → ready p95 ≤ 60s for 10k / 256 MiB (requires ≥ ~64 Mbit/s inbound)
- last-byte → ready p95 ≤ 10s, p99 ≤ 20s
- PG pool acquire p95 < 50ms
- Redis memory < 75% of 3gb
- customer quote/take p95 degradation < 20%

## Production cutover

1. Backup PG / Redis / Nginx / binary.
2. Apply migration `031_parallel_supply_ingest.sql`.
3. Redis: AOF everysec, `aof-use-rdb-preamble yes`, `maxmemory 3gb`, `maxmemory-policy noeviction`.
4. Nginx: `client_max_body_size 260m`, `proxy_request_buffering off`, send/read timeouts ≥ 120s.
5. Deploy teambug + teampro in one maintenance window.
6. Canary 100 → 1k → 10k/64MiB → 10k/256MiB with batch/items/identity/unit/secret reconcile.
7. Rollback: `CODEXFLOW_SUPPLY_PARALLEL_INGEST=0`, keep migration data, restore previous binary only after drain.

## Race matrix

`TestParallelSupplyIngestRaceMatrix` covers R-INGEST-01/02/03/06/12 plus:

| ID | 场景 |
|---|---|
| R-INGEST-17 | 拒绝更旧 credential `expires_at` 的回放（stale credential replay） |
| R-INGEST-18 | 文件内部分条目 rejected，其余仍可 ready |

Also covers protocol upgrade (`415`) and admission (`429` + `Retry-After`) codes.
Full matrix should be re-run on clone with:

```bash
CODEXFLOW_TEST_DATABASE_URL=... go test -race -run '^TestParallelSupplyIngestRaceMatrix$' -count=1 .
```
