#!/usr/bin/env bash
# Zero-ish-downtime extract deploy: migrate while live, then systemd restart + health wait.
set -euo pipefail
APP_DIR=/www/wwwroot/codexflow
SRC_BIN="${1:-/tmp/dist_ops_codex-flow-linux}"
WANT_SHA="${2:-}"
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
LOG="$APP_DIR/codex-flow.deploy-$STAMP.log"

cd "$APP_DIR"
[[ -x "$SRC_BIN" ]] || { echo "missing binary: $SRC_BIN" >&2; exit 1; }

install -m 755 deploy/extract/run-codexflow.sh "$APP_DIR/run-codexflow.sh" 2>/dev/null || true
if [[ -f /tmp/run-codexflow.sh ]]; then
  install -m 755 /tmp/run-codexflow.sh "$APP_DIR/run-codexflow.sh"
fi
if [[ -f /tmp/codexflow.service ]]; then
  install -m 644 /tmp/codexflow.service /etc/systemd/system/codexflow.service
  systemctl daemon-reload
  systemctl enable codexflow.service >/dev/null
fi

cp -a codex-flow-linux "codex-flow-linux.bak.deploy-$STAMP"
install -m 755 "$SRC_BIN" codex-flow-linux.new
mv -f codex-flow-linux.new codex-flow-linux

set -a
# shellcheck disable=SC1091
. ./.env
set +a
./codex-flow-linux -migrate-only

# Prefer systemd; fall back to supervised nohup if unit missing.
if systemctl cat codexflow.service >/dev/null 2>&1; then
  # Clear any stray nohup process before systemd start.
  mapfile -t STRAY < <(pgrep -f '/www/wwwroot/codexflow/codex-flow-linux -host 127.0.0.1 -port 8000' || true)
  systemctl stop codexflow.service || true
  for PID in "${STRAY[@]:-}"; do
    [[ -z "${PID:-}" ]] && continue
    kill "$PID" 2>/dev/null || true
  done
  for _ in $(seq 1 40); do
    pgrep -f '/www/wwwroot/codexflow/codex-flow-linux -host 127.0.0.1 -port 8000' >/dev/null || break
    sleep 0.25
  done
  mapfile -t LEFT < <(pgrep -f '/www/wwwroot/codexflow/codex-flow-linux -host 127.0.0.1 -port 8000' || true)
  for PID in "${LEFT[@]:-}"; do
    [[ -z "${PID:-}" ]] && continue
    kill -9 "$PID" 2>/dev/null || true
  done
  # Drop ExecStartPre port check race after stop.
  systemctl reset-failed codexflow.service || true
  systemctl start codexflow.service
else
  mapfile -t PIDS < <(pgrep -f '/www/wwwroot/codexflow/codex-flow-linux -host 127.0.0.1 -port 8000' || true)
  for PID in "${PIDS[@]:-}"; do
    [[ -z "${PID:-}" ]] && continue
    kill "$PID" || true
  done
  for _ in $(seq 1 40); do
    pgrep -f '/www/wwwroot/codexflow/codex-flow-linux -host 127.0.0.1 -port 8000' >/dev/null || break
    sleep 0.25
  done
  nohup ./codex-flow-linux -host 127.0.0.1 -port 8000 >>"$LOG" 2>&1 &
fi

ok=0
for _ in $(seq 1 60); do
  code="$(curl -sS -m 2 -o /tmp/codexflow-health.json -w '%{http_code}' http://127.0.0.1:8000/api/public/status || true)"
  if [[ "$code" == "200" ]]; then
    ok=1
    break
  fi
  sleep 0.5
done
[[ "$ok" == "1" ]] || { echo "health check failed after deploy" >&2; systemctl status codexflow.service --no-pager || true; exit 1; }

if [[ -n "$WANT_SHA" ]]; then
  printf '%s\n' "$WANT_SHA" >DEPLOYED_GIT_SHA
fi
echo "DEPLOYED=$(cat DEPLOYED_GIT_SHA 2>/dev/null || echo unknown) health=200"
head -c 240 /tmp/codexflow-health.json; echo
systemctl is-active codexflow.service 2>/dev/null || true
