# Codex Referral Risk Research

This repository contains research tooling for studying SSO-based workspace referral flows, invite quota behavior, token lifecycle handling, and activation telemetry patterns in a controlled anti-fraud research setting.

The project is intended to help security and risk teams reproduce referral-flow edge cases, measure concurrency behavior, and evaluate where abuse-resistant controls should be enforced.

## Research Focus

- SSO account creation paths in OAuth-based product onboarding.
- Workspace referral quota enforcement under concurrent invitation attempts.
- Differences between user-level and workspace-level referral limits.
- Token refresh and account activation behavior after referral acceptance.
- Batch-flow observability for fraud-risk analysis and control validation.

## Documentation Index

| Document | Role |
|---|---|
| `docs/README.md` | **Doc hub** — reading order and completion rules |
| `docs/glossary.md` | Glossary |
| `docs/data-classification.md` | Data classification baseline |
| `docs/threat-model.md` | Engineering threat model (STRIDE) |
| `docs/authorization-scope-register.md` | Authorization scope register (allow/deny/pending) |
| `docs/state-machine-test-vectors.md` | Pickup/wallet/inventory test vectors |
| `docs/customer-api-and-state-machine.md` | **Deployed** customer commerce API + state machine |
| `docs/openapi-customer-v0.yaml` | **Deployed** customer OpenAPI 3 draft |
| `docs/admin-operations-api.md` | **Deployed** full `/admin` route table |
| `docs/supplier-api.md` | **Deployed** supplier-scoped upload/list/detail/stats API and bulk client |
| `docs/operations-deployment-boundaries.md` | production node / BT Panel deploy, routes, release |
| `docs/environment-and-configuration.md` | All `CODEXFLOW_*` env vars and CLI flags |
| `docs/postgresql-schema-and-migrations.md` | Applied PG tables and migration ledger |
| `docs/customer-portal-gap-audit.md` | Verified portal capabilities and honest gaps |
| `docs/capacity-platform-development-plan.md` | Target architecture and phase gates |
| `docs/platform-boundary-and-decision-register.md` | Verified boundaries vs open business decisions |
| `docs/supply-adapter-and-artifact-knowledge-base.md` | Artifact/adapter target contracts (not live external delivery) |
| `docs/barrier-1000-concurrency.md` | Internal barrier join (Redis pool); not customer ledger |
| `docs/sogouedu-portal-ui-system-research.md` | External portal read-only product reference |
| `docs/cpa-protocol-pool-automation-research.md` | Offline cpa-protocol risk research |

Customer commerce uses **PostgreSQL**. Internal join jobs use **Redis**. Start at `docs/README.md`.

Admin API Keys have a mandatory audience boundary: `scope=admin` is only for `/admin/api/*`, while `scope=supplier` is only for `/api/supplier/v1/*`. External suppliers receive supplier scope Keys only; the two scopes cannot be reused across endpoint families.

## Repository Contents

- `codex_protocol_login.py`  
  Direct Codex OAuth + SSO login flow. Supports single-account and CSV batch modes.

- `codex_invitation_helper.py`  
  Single-account referral quota probing and invite request helper.

- `codex_invitation_batch.py`  
  Concurrent seed-account invitation runner for quota and race-condition research.

- `codex_activation_helper.py`  
  Single-account protocol activation simulator.

- `codex_activation_batch.py`  
  Concurrent activation runner for invited-account research.

- `sentinel.py`, `sentinel_quickjs.py`, `openai_sentinel_quickjs.js`  
  Sentinel token generation helpers used by the login flow.

- `codex_sso_login.py`  
  Browser-based fallback login helper.

## Data Safety

Runtime data is intentionally excluded from git. Do not commit:

- account auth files
- access tokens
- refresh tokens
- id tokens
- account IDs
- real email/password CSV files
- invite result exports
- local logs

The `.gitignore` blocks common runtime directories and sensitive file patterns such as:

- `accounts/`
- `runs/`
- `*.csv`
- `*auth*.json`
- `.venv/`
- `*.log`

Only sanitized examples should be committed under `examples/`.

## Setup

```bash
python3 -m venv .venv
.venv/bin/pip install -r requirements.txt
```

Windows PowerShell:

```powershell
py -3.12 -m venv .venv
.\.venv\Scripts\python.exe -m pip install -r requirements.txt
```

## Web Console

The primary service is implemented in Go and now serves two surfaces:

- **Customer portal** at `/` — registration/login, wallet, inventory quote, pickup orders, API tokens, shadow auto-replenish settings. Contract: `docs/customer-api-and-state-machine.md`.
- **Operations console** at `/admin/` — Basic Auth protected. Commerce tools at `/admin/customers/`; legacy Team/join jobs at `/admin/operations/`. Deploy boundaries: `docs/operations-deployment-boundaries.md`.

Internal join still accepts Free account access tokens, extracts email claims from JWT payloads, and submits workspace join requests using each account's own bearer token.

Build and start (local loopback):

```powershell
go build -o codex-flow-go.exe .
.\codex-flow-go.exe -host 127.0.0.1 -port 8000
```

Open `http://127.0.0.1:8000` for the customer portal, or `http://127.0.0.1:8000/admin/` for operations (Basic Auth required when configured).

Customer commerce (organizations, wallets, orders, ledger, products, API token digests) is stored in **PostgreSQL** when `CODEXFLOW_DATABASE_URL` is set. Redis remains the store for internal join accounts, tasks, logs, and encrypted proxies. Access tokens and proxies are encrypted with AES-GCM before Redis writes. The local encryption key defaults to `runs/go/.master-key` unless `CODEXFLOW_MASTER_KEY` is provided.

The default connection is `redis://127.0.0.1:6379/0`. Production settings can
be supplied through environment variables:

```powershell
$env:CODEXFLOW_REDIS_URL = 'redis://127.0.0.1:6379/0'
$env:CODEXFLOW_REDIS_PREFIX = 'codexflow'
$env:CODEXFLOW_REDIS_POOL_SIZE = '128'
$env:CODEXFLOW_MASTER_KEY = '<64-character hex key>'
```

All service replicas must use the same `CODEXFLOW_MASTER_KEY` so that encrypted
tokens and proxies can be decrypted by every instance.

The console supports:

- Batch access-token input with automatic email extraction.
- Reusing all accounts already stored in Redis.
- Batch proxy pools in `host:port`, `host:port:user:pass`, or URL format.
- Encrypted proxy persistence and reuse across later jobs.
- Two join modes for `POST /backend-api/accounts/{workspaceID}/invites/request`:
  - **batch** (稳健批处理): worker pool, optional retries, optional membership wait, seat-full stops remaining work. Concurrency **1–200**.
  - **barrier** (齐射): warm connections, then fire all shots at one barrier; **no retry**, no membership wait, seat-full does **not** stop other shots; hot path does **not** write Redis. Concurrency / shot count **1–1000** (UI-selectable). See `docs/barrier-1000-concurrency.md`.
- Optional membership polling through `accounts/check` (**batch only**).
- Persistent task history, live logs, cancellation, and per-account results.

Accounts are assigned to proxies in input order. When there are fewer proxies
than accounts, the proxy pool is reused in round-robin order. With an empty
proxy pool, requests use a direct connection.

### Deploy on production node (提链服务器 / 宝塔)

> Public-repository redaction: hosts, domains, users, paths, and fingerprints in
> deployment examples are placeholders. Replace them through a private release
> runbook before using any command.

Host: **`203.0.113.10`**. Public site: **`https://example.com`**.

Production layout (do **not** run a second foreground binary outside BT):

```text
binary:  /srv/codexflow/codex-flow-linux
env:     /srv/codexflow/.env          # mode 600
listen:  127.0.0.1:8000                      # BT Go Project
PG:      127.0.0.1:5432                      # codexflow-postgres
Redis:   127.0.0.1:6379
```

Release sketch:

```bash
# on Windows dev machine
set GOOS=linux
set GOARCH=amd64
set CGO_ENABLED=0
go test ./...
go build -buildvcs=false -trimpath -o codex-flow-linux .
scp codex-flow-linux root@203.0.113.10:/srv/codexflow/.codex-flow-linux.new

# on server: atomic replace + BT Go Project restart (see docs/operations-deployment-boundaries.md)
chmod 755 /srv/codexflow/.codex-flow-linux.new
mv -f /srv/codexflow/.codex-flow-linux.new /srv/codexflow/codex-flow-linux
# then restart project "codexflow" via BT panel / goModel.restart_project
# optional: ./codex-flow-linux -migrate-only
```

Full route, secret, and smoke checklist: `docs/operations-deployment-boundaries.md`.

## Example Research Workflow

Create a local CSV in the format shown by `examples/accounts.example.csv`:

```text
user1@example.com,YourPassword
user2@example.com,YourPassword
```

Log in seed accounts:

```bash
.venv/bin/python codex_protocol_login.py \
  --csv runs/example/seed_accounts.csv \
  --out-dir runs/example/seeds \
  --proxy http://127.0.0.1:7897 \
  --concurrency 10 \
  --retries 2 \
  --skip-existing
```

Probe and send referral invites from seed accounts:

```bash
.venv/bin/python codex_invitation_batch.py \
  --auth-dir runs/example/seeds \
  --domain example.com \
  --per-account 5 \
  --concurrency 10 \
  --proxy http://127.0.0.1:7897 \
  --save-back \
  --out runs/example/invite_results.json
```

Extract only successfully invited emails:

```bash
jq -r '.[].invites[]?.email | . + ",YourPassword"' \
  runs/example/invite_results.json > runs/example/invitee_accounts.csv
```

Log in invited accounts:

```bash
.venv/bin/python codex_protocol_login.py \
  --csv runs/example/invitee_accounts.csv \
  --out-dir runs/example/invitees \
  --proxy http://127.0.0.1:7897 \
  --concurrency 10 \
  --retries 2 \
  --skip-existing
```

### Outlook OTP + Team Workspace + sub2

The mailbox credential file uses one account per line:

```text
email----password----client_id----mail_refresh_token
```

To receive the OpenAI OTP from Outlook, force the Codex OAuth result to a
specific Team workspace, and aggregate successful results into sub2 format:

```powershell
python .\codex_protocol_login.py `
  --mail-credentials "C:\path\to\emails.txt" `
  --out-dir .\runs\team-auth `
  --team-workspace-id "full-team-workspace-id" `
  --sub2-out .\runs\team-sub2.json `
  --concurrency 5 `
  --retries 2
```

When `--csv` and `--mail-credentials` are both provided, mailbox credentials
are matched to login accounts by normalized email address. A missing match is
rejected before the login request. The Team workspace ID is also verified
against the returned access/id token before any auth JSON is saved.

Run activation telemetry simulation:

```bash
.venv/bin/python codex_activation_batch.py \
  --auth-dir runs/example/invitees \
  --concurrency 10 \
  --proxy http://127.0.0.1:7897 \
  --save-back
```

## Notes for Researchers

- Treat all generated auth files and CSVs as sensitive.
- Use isolated research tenants and domains.
- Validate results from server responses, not only from locally generated inputs.
- For invite analysis, count only `invites[].email` entries returned by the service.
- Keep raw artifacts under ignored runtime directories such as `runs/`.

## License

No license is currently specified. Add one before redistributing or accepting external contributions.
