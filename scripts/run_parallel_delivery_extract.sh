#!/usr/bin/env bash
# Run only on the extract validation host. It creates and destroys an isolated
# PostgreSQL database and never points tests at the production database.
set -euo pipefail
set +x

ROOT="${DELIVERY_TEST_ROOT:-/opt/teambug-delivery-test}"
PROD_ENV="${CODEXFLOW_PROD_ENV:-/www/wwwroot/codexflow/.env}"
PG_CONTAINER="${CODEXFLOW_PG_CONTAINER:-codexflow-postgres}"
TEST_DB="${CODEXFLOW_DELIVERY_TEST_DB:-codexflow_delivery_test}"
REPORT_DIR="${DELIVERY_REPORT_DIR:-$ROOT/.delivery-reports}"

[[ "$(hostname)" == "ser232155548848" ]] || {
  echo "refusing to run: this harness is pinned to the extract validation host" >&2
  exit 2
}
[[ -d "$ROOT" && -f "$ROOT/go.mod" ]] || {
  echo "missing uploaded delivery test source at $ROOT" >&2
  exit 2
}
[[ -r "$PROD_ENV" ]] || {
  echo "production env is unavailable; cannot derive a local test connection" >&2
  exit 2
}
[[ "$TEST_DB" == "codexflow_delivery_test" ]] || {
  echo "refusing unexpected test database name" >&2
  exit 2
}

mkdir -p "$REPORT_DIR"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
report="$REPORT_DIR/matrix-$stamp.log"
exec > >(tee "$report") 2>&1

echo "extract_delivery_matrix_start=$stamp"
echo "host=$(hostname) cpus=$(nproc)"

# Use the container's own credentials without printing them.
docker exec "$PG_CONTAINER" sh -lc \
  'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '\''codexflow_delivery_test'\'' AND pid <> pg_backend_pid();" >/dev/null &&
   dropdb --if-exists -U "$POSTGRES_USER" codexflow_delivery_test &&
   createdb -U "$POSTGRES_USER" codexflow_delivery_test'

set -a
# shellcheck disable=SC1090
source "$PROD_ENV"
set +a
[[ -n "${CODEXFLOW_DATABASE_URL:-}" ]] || {
  echo "CODEXFLOW_DATABASE_URL missing" >&2
  exit 2
}
export CODEXFLOW_TEST_DATABASE_URL="$(
  python3 - "$CODEXFLOW_DATABASE_URL" "$TEST_DB" <<'PY'
import sys
from urllib.parse import parse_qsl, urlsplit, urlunsplit
u = urlsplit(sys.argv[1])
if u.scheme not in ("postgres", "postgresql"):
    raise SystemExit("refusing non-PostgreSQL CODEXFLOW_DATABASE_URL")
if (u.hostname or "").lower() not in ("127.0.0.1", "localhost", "::1", "codexflow-postgres"):
    raise SystemExit("refusing non-local PostgreSQL host for destructive delivery tests")
route_keys = {"host", "hostaddr", "port", "user", "password", "dbname", "service"}
if route_keys.intersection(key.lower() for key, _ in parse_qsl(u.query, keep_blank_values=True)):
    raise SystemExit("refusing PostgreSQL routing overrides in destructive delivery test URL")
print(urlunsplit((u.scheme, u.netloc, "/" + sys.argv[2], u.query, u.fragment)))
PY
)"
export CODEXFLOW_DATABASE_URL="$CODEXFLOW_TEST_DATABASE_URL"
export CODEXFLOW_REDIS_URL="$(
  python3 - "${CODEXFLOW_TEST_REDIS_URL:-redis://127.0.0.1:6379/14}" <<'PY'
import sys
from urllib.parse import urlsplit
u = urlsplit(sys.argv[1])
if u.scheme not in ("redis", "rediss"):
    raise SystemExit("refusing non-Redis CODEXFLOW_TEST_REDIS_URL")
if (u.hostname or "").lower() not in ("127.0.0.1", "localhost", "::1"):
    raise SystemExit("refusing non-local Redis host for destructive delivery tests")
if u.path not in ("/14", "/15"):
    raise SystemExit("refusing Redis database outside isolated test DB 14/15")
print(sys.argv[1])
PY
)"
export CODEXFLOW_PARALLEL_DELIVERY=1
export CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT="${CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT:-4}"
export CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT="${CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT:-1}"
export CODEXFLOW_DELIVERY_BENCH_PROBE_WORKER="${CODEXFLOW_DELIVERY_BENCH_PROBE_WORKER:-4}"
export CODEXFLOW_DELIVERY_BENCH_PROBE_ADMISSION="${CODEXFLOW_DELIVERY_BENCH_PROBE_ADMISSION:-1}"
export CODEXFLOW_DELIVERY_BENCH=1
export CODEXFLOW_REDIS_PREFIX="codexflow-delivery-test-$stamp"
export CODEXFLOW_TEST_REDIS_URL="$CODEXFLOW_REDIS_URL"
export CODEXFLOW_DELIVERY_DESTRUCTIVE_TEST=1
unset CODEXFLOW_ADMIN_USERNAME CODEXFLOW_ADMIN_PASSWORD_HASH CODEXFLOW_R2_SECRET_ACCESS_KEY

cd "$ROOT"

echo "phase=migrate"
go run . -migrate-only

if [[ -n "${DELIVERY_TEST_RUN:-}" ]]; then
  echo "phase=targeted"
  target_race=()
  if [[ "${DELIVERY_TEST_RACE:-0}" == "1" ]]; then
    target_race=(-race)
  fi
  CODEXFLOW_DELIVERY_BENCH=0 go test "${target_race[@]}" -v -count="${DELIVERY_TEST_COUNT:-1}" -timeout 30m \
    -run "$DELIVERY_TEST_RUN" .
  echo "extract_delivery_matrix_complete=$(date -u +%Y%m%dT%H%M%SZ)"
  echo "report=$report"
  exit 0
fi
if [[ "${DELIVERY_ONLY_BENCH:-0}" == "1" ]]; then
  echo "phase=benchmark_grid"
  go test -v -count="${CODEXFLOW_DELIVERY_BENCH_REPEAT:-1}" -timeout 60m -run '^TestCustomerParallelDeliveryBenchmarkGrid$' .
  echo "extract_delivery_matrix_complete=$(date -u +%Y%m%dT%H%M%SZ)"
  echo "report=$report"
  exit 0
fi
if [[ "${DELIVERY_ONLY_FULL:-0}" == "1" ]]; then
  echo "phase=full_suite"
  CODEXFLOW_DELIVERY_BENCH=0 go test -count=1 -timeout 60m ./...
  echo "extract_delivery_matrix_complete=$(date -u +%Y%m%dT%H%M%SZ)"
  echo "report=$report"
  exit 0
fi

echo "phase=race_detector"
required_tests=(
  TestCustomerParallelDeliveryRaceMatrix
  TestConcurrentCustomersCannotReceiveSameSupplyAccount
  TestCustomerParallelDeliveryAuditRetryClaimsRespectDatabaseSchedule
  TestCustomerParallelDeliveryAuditImmediateShelfRaceIsAllOrNothing
  TestCustomerParallelDeliveryAuditLegacyTakeDefersActiveBatch
  TestParallelIngestFinaliseRacesHundredTakes
  TestAutomaticPickupWorkerDoesNotStarveLaterStockedProduct
  TestAutomaticPickupWorkerPacksRemainingAdmissionCapacity
  TestPickupOrderPersistsAutomaticFulfillmentMetadata
  TestAutoReplenishRetryScheduleUsesDatabaseClock
  TestStaleAutoReplenishLeaseCannotUpdateRunOrSettings
  TestPickupPushGenerationRejectsRotatedSub2Destination
)
for required_test in "${required_tests[@]}"; do
  listed_test="$(go test -list "^${required_test}$" .)"
  [[ "$listed_test" == *"$required_test"* ]] || {
    echo "required delivery test missing: $required_test" >&2
    exit 1
  }
done
go test -race -count=1 -timeout 30m \
  -run '^(TestCustomerParallelDeliveryRaceMatrix|TestConcurrentCustomersCannotReceiveSameSupplyAccount|TestCustomerParallelDeliveryAdmission|TestCustomerParallelDeliveryAdmissionDisabledAndLazy|TestCustomerParallelDeliveryPlanDocumentsEveryRaceID|TestCustomerParallelDeliveryAudit.*|TestParallelIngestFinaliseRacesHundredTakes|TestAutomaticPickupWorker.*|TestPickupOrderPersistsAutomaticFulfillmentMetadata|TestAutoReplenishReclaimAdvancesRunVersion|TestStaleAutoReplenish.*|TestPickupPushGeneration.*)$' .

echo "phase=repeat_races"
go test -count=20 -timeout 60m \
  -run '^(TestCustomerParallelDeliveryRaceMatrix|TestConcurrentCustomersCannotReceiveSameSupplyAccount)$' .

echo "phase=audit_race_repeats"
go test -count=10 -timeout 60m \
  -run '^(TestCustomerParallelDeliveryAuditImmediateShelfRaceIsAllOrNothing|TestCustomerParallelDeliveryAuditLegacyTakeDefersActiveBatch|TestAutomaticPickupWorkerPacksRemainingAdmissionCapacity|TestPickupOrderPersistsAutomaticFulfillmentMetadata|TestStaleAutoReplenishLeaseCannotUpdateRunOrSettings|TestPickupPushGenerationRejectsRotatedSub2Destination)$' .

echo "phase=ingest_delivery_race_repeats"
go test -count=3 -timeout 30m \
  -run '^TestParallelIngestFinaliseRacesHundredTakes$' .

echo "phase=delivery_related_suite"
CODEXFLOW_DELIVERY_BENCH=0 go test -count=1 -timeout 30m \
  -run 'Pickup|Delivery|Shelf|AutoReplenish|Hub|SupplyArtifact' .

echo "phase=full_suite"
CODEXFLOW_DELIVERY_BENCH=0 go test -count=1 -timeout 60m ./...

echo "phase=benchmark_grid"
go test -v -count=1 -timeout 60m \
  -run '^TestCustomerParallelDeliveryBenchmarkGrid$' .

echo "phase=invariant_evidence"
CODEXFLOW_DELIVERY_BENCH=0 CODEXFLOW_DELIVERY_PRESERVE_EVIDENCE=1 \
  go test -count=1 -timeout 10m -run '^TestCustomerParallelDeliveryInvariantEvidence$' .

echo "phase=invariants"
docker exec -i "$PG_CONTAINER" sh -lc \
  'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d codexflow_delivery_test -At' <<'SQL'
SELECT 'active_unit_duplicates=' || count(*)
FROM (
  SELECT supply_unit_id
  FROM supply_allocations
  WHERE state='active'
  GROUP BY supply_unit_id
  HAVING count(*) > 1
) d;
SELECT 'negative_wallets=' || count(*) FROM customer_wallets WHERE posted_balance_fen < 0;
SELECT 'stuck_batches=' || count(*)
FROM supply_delivery_batches
WHERE state IN ('reserved','preparing','retryable')
  AND COALESCE(lease_until, next_attempt_at, created_at) < now() - interval '5 minutes';
SELECT 'completed_count_mismatch=' || count(*)
FROM supply_delivery_batches batch
WHERE batch.state='completed'
  AND batch.requested_quantity <> (
    SELECT count(*) FROM supply_delivery_items item
    WHERE item.batch_id=batch.id AND item.state='delivered'
  );
SELECT 'evidence_completed_batches=' || count(*)
FROM supply_delivery_batches WHERE state='completed';
SELECT 'evidence_delivered_units=' || count(*)
FROM supply_units WHERE status='delivered';
DO $$
DECLARE
  duplicate_units integer;
  negative_wallets integer;
  stuck_batches integer;
  count_mismatches integer;
  completed_batches integer;
  delivered_units integer;
BEGIN
  SELECT count(*) INTO duplicate_units FROM (
    SELECT supply_unit_id
    FROM supply_allocations
    WHERE state='active'
    GROUP BY supply_unit_id
    HAVING count(*) > 1
  ) d;
  SELECT count(*) INTO negative_wallets FROM customer_wallets WHERE posted_balance_fen < 0;
  SELECT count(*) INTO stuck_batches
  FROM supply_delivery_batches
  WHERE state IN ('reserved','preparing','retryable')
    AND COALESCE(lease_until,next_attempt_at,created_at) < now() - interval '5 minutes';
  SELECT count(*) INTO count_mismatches
  FROM supply_delivery_batches batch
  WHERE batch.state='completed'
    AND batch.requested_quantity <> (
      SELECT count(*) FROM supply_delivery_items item
      WHERE item.batch_id=batch.id AND item.state='delivered'
    );
  SELECT count(*) INTO completed_batches FROM supply_delivery_batches WHERE state='completed';
  SELECT count(*) INTO delivered_units FROM supply_units WHERE status='delivered';
  IF duplicate_units <> 0 OR negative_wallets <> 0 OR stuck_batches <> 0 OR count_mismatches <> 0
     OR completed_batches = 0 OR delivered_units = 0 THEN
    RAISE EXCEPTION 'delivery invariants failed: duplicate_units=%, negative_wallets=%, stuck_batches=%, count_mismatches=%, completed_batches=%, delivered_units=%',
      duplicate_units, negative_wallets, stuck_batches, count_mismatches, completed_batches, delivered_units;
  END IF;
END $$;
SQL

echo "phase=resource_snapshot"
docker stats --no-stream "$PG_CONTAINER"
pg_memory="$(docker stats --no-stream --format '{{.MemUsage}}' "$PG_CONTAINER")"
python3 - "$pg_memory" "${CODEXFLOW_DELIVERY_PG_MEMORY_LIMIT_BYTES:-1073741824}" <<'PY'
import re
import sys
raw, limit = sys.argv[1], int(sys.argv[2])
value = raw.split("/", 1)[0].strip()
match = re.fullmatch(r"([0-9.]+)([KMGTP]i?B)", value)
if not match:
    raise SystemExit(f"cannot parse PostgreSQL memory usage: {raw}")
units = {"KB": 1000, "KiB": 1024, "MB": 1000**2, "MiB": 1024**2,
         "GB": 1000**3, "GiB": 1024**3, "TB": 1000**4, "TiB": 1024**4}
used = int(float(match.group(1)) * units[match.group(2)])
print(f"postgres_memory_bytes={used} limit={limit}")
if used > limit:
    raise SystemExit("PostgreSQL memory gate exceeded")
PY
redis_memory="$(redis-cli --raw INFO memory | python3 -c 'import sys
for line in sys.stdin:
    if line.startswith("used_memory:"):
        print(line.split(":", 1)[1].strip())
        break')"
redis_limit="${CODEXFLOW_DELIVERY_REDIS_MEMORY_LIMIT_BYTES:-536870912}"
echo "redis_memory_bytes=$redis_memory limit=$redis_limit"
[[ "$redis_memory" =~ ^[0-9]+$ && "$redis_memory" -le "$redis_limit" ]] || {
  echo "Redis memory gate exceeded or unavailable" >&2
  exit 1
}
echo "extract_delivery_matrix_complete=$(date -u +%Y%m%dT%H%M%SZ)"
echo "report=$report"
