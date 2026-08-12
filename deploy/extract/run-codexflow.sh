#!/usr/bin/env bash
# systemd ExecStart wrapper: .env uses `export KEY=...` which EnvironmentFile cannot parse.
set -euo pipefail
cd /www/wwwroot/codexflow
set -a
# shellcheck disable=SC1091
. ./.env
set +a
exec ./codex-flow-linux -host 127.0.0.1 -port 8000
