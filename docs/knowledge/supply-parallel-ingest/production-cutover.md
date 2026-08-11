# Production cutover checklist

## Preflight backups

- [ ] Binary SHA backup
- [ ] PostgreSQL dump / snapshot
- [ ] Redis RDB/AOF snapshot
- [ ] Nginx site config backup
- [ ] Confirm maintenance window with teampro deploy

## Apply config (clone first, then prod)

PostgreSQL targets:

```
shared_buffers=1GB
effective_cache_size=4GB
work_mem=8MB
maintenance_work_mem=256MB
max_wal_size=2GB
min_wal_size=512MB
checkpoint_timeout=15min
checkpoint_completion_target=0.9
wal_compression=on
max_connections=100
synchronous_commit=on
```

Redis targets:

```
appendonly yes
appendfsync everysec
aof-use-rdb-preamble yes
maxmemory 3gb
maxmemory-policy noeviction
```

Nginx targets:

```
client_max_body_size 260m;
proxy_request_buffering off;
proxy_http_version 1.1;
client_body_timeout 120s;
proxy_send_timeout 120s;
proxy_read_timeout 120s;
```

## Deploy order

1. Apply migration 031 (additive).
2. Deploy teambug with parallel ingest enabled.
3. Deploy teampro client that streams NDJSON and polls 202.
4. Canary sizes: 100 → 1k → 10k/64MiB → 10k/256MiB.
5. Reconcile each canary: batch counts, items pages, identity owner, one sellable unit, Redis secret present.

## Rollback

```
CODEXFLOW_SUPPLY_PARALLEL_INGEST=0
```

Drain processing shards, keep migration 031 data, restore previous binary only after no active ingest batches remain.
