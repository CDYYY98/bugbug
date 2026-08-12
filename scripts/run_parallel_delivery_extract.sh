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
export CODEXFLOW_PARALLEL_DELIVERY=1
export CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT="${CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT:-4}"
export CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT="${CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT:-1}"
export CODEXFLOW_DELIVERY_BENCH_PROBE_WORKER="${CODEXFLOW_DELIVERY_BENCH_PROBE_WORKER:-4}"
export CODEXFLOW_DELIVERY_BENCH_PROBE_ADMISSION="${CODEXFLOW_DELIVERY_BENCH_PROBE_ADMISSION:-1}"
export CODEXFLOW_DELIVERY_BENCH=1
export CODEXFLOW_REDIS_PREFIX="codexflow-delivery-test-$stamp"
export CODEXFLOW_TEST_REDIS_URL="${CODEXFLOW_TEST_REDIS_URL:-redis://127.0.0.1:6379/14}"
export CODEXFLOW_DELIVERY_DESTRUCTIVE_TEST=1
unset CODEXFLOW_ADMIN_USERNAME CODEXFLOW_ADMIN_PASSWORD_HASH CODEXFLOW_R2_SECRET_ACCESS_KEY

cd "$ROOT"

echo "phase=migrate"
go run . -migrate-only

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
  TestCustomerParallelDeliveryAdmission
  TestCustomerParallelDeliveryAdmissionDisabledAndLazy
  TestCustomerParallelDeliveryPlanDocumentsEveryRaceID
)
listed_tests="$(go test -list 'TestCustomerParallelDelivery|TestConcurrentCustomersCannotReceiveSameSupplyAccount' .)"
for required_test in "${required_tests[@]}"; do
  [[ "$listed_tests" == *"$required_test"* ]] || {
    echo "required delivery test missing: $required_test" >&2
    exit 1
  }
done
go test -race -count=1 -timeout 30m \
  -run '^(TestCustomerParallelDeliveryRaceMatrix|TestConcurrentCustomersCannotReceiveSameSupplyAccount|TestCustomerParallelDeliveryAdmission|TestCustomerParallelDeliveryAdmissionDisabledAndLazy|TestCustomerParallelDeliveryPlanDocumentsEveryRaceID)$' .

echo "phase=repeat_races"
go test -count=20 -timeout 60m \
  -run '^(TestCustomerParallelDeliveryRaceMatrix|TestConcurrentCustomersCannotReceiveSameSupplyAccount)$' .

echo "phase=delivery_related_suite"
CODEXFLOW_DELIVERY_BENCH=0 go test -count=1 -timeout 30m \
  -run 'Pickup|Delivery|Shelf|AutoReplenish|Hub|SupplyArtifact' .

echo "phase=full_suite"
CODEXFLOW_DELIVERY_BENCH=0 go test -count=1 -timeout 60m ./...

echo "phase=benchmark_grid"
go test -v -count=1 -timeout 60m \
  -run '^TestCustomerParallelDeliveryBenchmarkGrid$' .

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
DO $$
DECLARE
  duplicate_units integer;
  negative_wallets integer;
  stuck_batches integer;
  count_mismatches integer;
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
  IF duplicate_units <> 0 OR negative_wallets <> 0 OR stuck_batches <> 0 OR count_mismatches <> 0 THEN
    RAISE EXCEPTION 'delivery invariants failed: duplicate_units=%, negative_wallets=%, stuck_batches=%, count_mismatches=%',
      duplicate_units, negative_wallets, stuck_batches, count_mismatches;
  END IF;
END $$;
SQL

echo "phase=resource_snapshot"
docker stats --no-stream "$PG_CONTAINER"
redis-cli INFO memory | grep -E 'used_memory_human|maxmemory_human' || true
echo "extract_delivery_matrix_complete=$(date -u +%Y%m%dT%H%M%SZ)"
echo "report=$report"
