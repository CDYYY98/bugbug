# 生产发布与 migrations 012/013/014/015 检查清单

> 公开仓库脱敏版：本清单中的主机、域名、用户和路径都是 RFC 示例值，真实发布参数必须从受控运维配置注入。

> 日期：2026-07-31  
> 目标：发布真实 Sub2 上传/去重/交付版本，安全应用 `012_supply_uploads.sql`，由 `013_quarantine_legacy_test_inventory.sql` 隔离不可交付的 `owned.invalid` 测试库存，用 `014_admin_api_operator_binding.sql` 绑定 Key 操作员，并由 `015_admin_api_credential_scope.sql` 隔离 admin/supplier 接口 audience。  
> 适用节点：`example.com` / production node。  
> 原则：先备份和数据预检，再迁移，再切换二进制；私钥正文、数据库 URL、Admin 密码、Token 和 artifact 不得进入命令输出、日志、工单或本文。

---

## 0. 权限与停机门

本次发布需要两个角色，不能只靠一个临时账号完成：

| 角色 | 能做什么 | 不能做什么 |
|---|---|---|
| `deploy` 临时 SSH | 上传候选二进制，执行白名单部署脚本 | 读取生产 `.env`、访问 PG 凭据、运行任意 root 命令、执行数据库预检/备份 |
| root / 授权 DB 运维 | PG 备份、预检、运行候选二进制 `-migrate-only`、必要时恢复 | 不得把 secrets 输出给开发人员 |

2026-07-31 只读复核结果：`deploy` 的 sudo 白名单仅有 `/usr/local/sbin/deploy-codexflow`；无法读取 `/srv/codexflow/.env` 和 PG Compose `.env`；loopback `/api/public/status` 正常。因此下面“PG 备份/预检/迁移”必须由 root/DB 运维执行，不能伪装成 `deploy` 已完成。

发布窗口要求：

1. 发布开始后暂停运营人员上传账号。
2. 数据库备份完成到新版本冒烟完成之间，不执行客户加款、下单、take 或人工改库。
3. 未通过 migrations 012/013/014/015 数据预检时禁止运行迁移；013 会更新生产库存，014 会回填 Key 操作员，015 会把全部历史 Key 固定为 `scope=admin` 并增加 scope 约束，必须先备份并核对影响行。
4. 未通过真实交付只读冒烟前，不允许操作员上传生产凭据。

---

## 1. 本机构建门

在 `D:\path\to\bugteam`：

```powershell
go test ./...
go vet ./...
node --check .\static\app.js

$env:GOOS = 'linux'
$env:GOARCH = 'amd64'
$env:CGO_ENABLED = '0'
go build -buildvcs=false -trimpath -o .\codex-flow-linux .

Get-Item .\codex-flow-linux
Get-FileHash -Algorithm SHA256 .\codex-flow-linux
```

记录 SHA-256 到受控发布记录，只记录摘要，不附带 `.env`、私钥或测试账号 JSON。

---

## 2. 临时 SSH Key 核对

Windows 本机固定路径：

```powershell
$key = 'D:\secrets\deployment_key'
Get-Item -LiteralPath $key
ssh-keygen -lf $key
icacls $key
```

要求：

- 指纹必须与 `docs/development-vps-access.md` 一致。
- ACL 不得允许其他普通用户读取。
- 连接必须开启 host key 校验；禁止 `StrictHostKeyChecking=no`。
- 不运行 `Get-Content $key`、`type $key` 或任何会打印私钥正文的命令。

只读连接检查：

```powershell
ssh -i $key -o BatchMode=yes -o StrictHostKeyChecking=yes deploy@203.0.113.10 "id; sudo -n -l"
```

---

## 3. 上传候选二进制，但先不切换

```powershell
scp -i $key -o StrictHostKeyChecking=yes `
  .\codex-flow-linux `
  deploy@203.0.113.10:/srv/codexflow/releases/codex-flow-linux

ssh -i $key -o StrictHostKeyChecking=yes deploy@203.0.113.10 `
  "chmod 755 /srv/codexflow/releases/codex-flow-linux && file /srv/codexflow/releases/codex-flow-linux && sha256sum /srv/codexflow/releases/codex-flow-linux"
```

服务器摘要必须与本机构建摘要一致，`file` 必须显示 Linux x86-64 ELF。此时**不要**先执行受限部署脚本；migrations 012/013/014/015 的预检和备份尚未完成。

---

## 4. root：数据库容器和备份

以下命令在生产服务器 root shell 执行。先关闭 shell tracing，避免 secrets 被展开到日志：

```bash
set +x
set -euo pipefail

pg_container="$(docker ps --filter 'name=codexflow-postgres' --format '{{.ID}}' | head -n 1)"
test -n "$pg_container"

backup_dir=/srv/backups/codexflow
install -d -m 700 "$backup_dir"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
backup_file="$backup_dir/pre-012-015-$stamp.dump"

docker exec "$pg_container" sh -lc '
  export PGPASSWORD="$POSTGRES_PASSWORD"
  exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc --no-owner --no-privileges
' > "$backup_file"

test -s "$backup_file"
chmod 600 "$backup_file"
sha256sum "$backup_file" > "$backup_file.sha256"
chmod 600 "$backup_file.sha256"

docker exec -i "$pg_container" pg_restore --list < "$backup_file" > /dev/null
echo "backup_verified=$backup_file"
```

`backup_verified` 只输出备份路径，不输出数据库 URL 或密码。若容器发现、`pg_dump`、摘要或 `pg_restore --list` 任一步失败，立即停止发布。

---

## 5. root：migrations 012/013/014/015 生产数据预检

此检查是只读的，唯一的 `DO` 块只用于在不满足条件时抛错，不修改数据；同内容已保存为 `.build/production-precheck-012-015.sql`：

```bash
docker exec -i "$pg_container" sh -lc '
  export PGPASSWORD="$POSTGRES_PASSWORD"
  exec psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"
' <<'SQL'
SELECT current_database() AS database_name, current_user AS database_user;

SELECT name, applied_at
FROM supply_schema_migrations
ORDER BY name;

SELECT
  to_regclass('public.supply_upload_batches') AS upload_batches,
  to_regclass('public.supply_upload_items') AS upload_items,
  to_regclass('public.supply_identities_workspace_global_uq') AS workspace_uq,
  to_regclass('public.supply_units_one_sellable_identity_uq') AS sellable_unit_uq,
  to_regclass('public.admin_api_credentials_operator_active_idx') AS admin_key_operator_idx,
  to_regclass('public.admin_api_credentials_scope_active_idx') AS admin_key_scope_idx;

SELECT column_name, is_nullable, column_default, data_type
FROM information_schema.columns
WHERE table_schema = 'public'
  AND table_name = 'admin_api_credentials'
  AND column_name IN ('created_by', 'operator_username', 'scope')
ORDER BY column_name;

SELECT constraint_name, check_clause
FROM information_schema.check_constraints
WHERE constraint_schema = 'public'
  AND constraint_name = 'admin_api_credentials_scope_check';

-- 015 尚未应用时，记录将被固定回填为 scope=admin 的历史 Key 总数。
SELECT count(*) AS legacy_keys_to_admin_scope
FROM admin_api_credentials
WHERE NOT EXISTS (
  SELECT 1 FROM supply_schema_migrations
  WHERE name = '015_admin_api_credential_scope.sql'
);

-- 014 回填盘点：发布窗口内冻结 Key 创建后，记录每个 created_by 将回填到哪个操作员。
SELECT
  lower(btrim(credential.created_by)) AS backfill_operator_username,
  count(*) AS total_keys,
  count(*) FILTER (
    WHERE credential.revoked_at IS NULL AND credential.expires_at > now()
  ) AS active_keys,
  COALESCE(operator.role, '<missing>') AS operator_role,
  COALESCE(operator.enabled, FALSE) AS operator_enabled
FROM admin_api_credentials AS credential
LEFT JOIN admin_operators AS operator
  ON operator.username = lower(btrim(credential.created_by))
GROUP BY lower(btrim(credential.created_by)), operator.role, operator.enabled
ORDER BY backfill_operator_username;

-- 迁移将创建全局唯一 workspace 索引；现有重复会导致 DDL 失败。
SELECT workspace_external_id, count(*) AS identities
FROM supply_identities
WHERE workspace_external_id IS NOT NULL
GROUP BY workspace_external_id
HAVING count(*) > 1;

-- 同 identity 只能存在一个未 retired 单元。
SELECT identity_id, count(*) AS non_retired_units
FROM supply_units
WHERE status <> 'retired'
GROUP BY identity_id
HAVING count(*) > 1;

-- 013 将隔离的旧测试库存；先按商品核对影响数量。
SELECT unit.capability_code, count(*) AS legacy_ready_units
FROM supply_units AS unit
JOIN supply_identities AS identity ON identity.id = unit.identity_id
WHERE identity.provider_code = 'owned'
  AND unit.status = 'ready'
GROUP BY unit.capability_code
ORDER BY unit.capability_code;

-- 如果 owned ready 单元不是旧 seeder 的 owned.invalid 形态，禁止自动迁移。
SELECT count(*) AS suspicious_owned_ready
FROM supply_units AS unit
JOIN supply_identities AS identity ON identity.id = unit.identity_id
WHERE identity.provider_code = 'owned'
  AND unit.status = 'ready'
  AND COALESCE(identity.canonical_email_normalized, '') !~ '^unit-.+@owned[.]invalid$';

-- 展示可能受库存下降影响的未完成订单数量，不输出客户身份。
SELECT product.code, pickup.state, count(*) AS orders
FROM customer_pickup_orders AS pickup
JOIN customer_products AS product ON product.id = pickup.product_id
WHERE pickup.state IN ('waiting_inventory', 'ready')
GROUP BY product.code, pickup.state
ORDER BY product.code, pickup.state;

-- 上传接口要求至少一个已启用 Sub2 商品。
SELECT code, price_fen, billing_base_seconds, enabled
FROM customer_products
WHERE fulfillment_kind = 'sub2_bundle_v1'
ORDER BY code;

DO $precheck$
DECLARE
  migration_012_applied boolean;
  migration_013_applied boolean;
  migration_014_applied boolean;
  migration_015_applied boolean;
  operator_username_blank boolean;
  invalid_scope_count bigint;
  historical_non_admin_scope_count bigint;
  invalid_supplier_role_count bigint;
BEGIN
  SELECT EXISTS (
    SELECT 1 FROM supply_schema_migrations WHERE name = '012_supply_uploads.sql'
  ) INTO migration_012_applied;
  SELECT EXISTS (
    SELECT 1 FROM supply_schema_migrations WHERE name = '013_quarantine_legacy_test_inventory.sql'
  ) INTO migration_013_applied;
  SELECT EXISTS (
    SELECT 1 FROM supply_schema_migrations WHERE name = '014_admin_api_operator_binding.sql'
  ) INTO migration_014_applied;
  SELECT EXISTS (
    SELECT 1 FROM supply_schema_migrations WHERE name = '015_admin_api_credential_scope.sql'
  ) INTO migration_015_applied;

  IF EXISTS (
    SELECT 1
    FROM supply_identities
    WHERE workspace_external_id IS NOT NULL
    GROUP BY workspace_external_id
    HAVING count(*) > 1
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: duplicate supply_identities.workspace_external_id';
  END IF;

  IF EXISTS (
    SELECT 1
    FROM supply_units
    WHERE status <> 'retired'
    GROUP BY identity_id
    HAVING count(*) > 1
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: identity has multiple non-retired supply_units';
  END IF;

  IF EXISTS (
    SELECT 1 FROM supply_identities
    WHERE workspace_external_id IS NOT NULL
      AND btrim(workspace_external_id) = ''
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: blank workspace_external_id exists';
  END IF;

  IF NOT EXISTS (
    SELECT 1 FROM customer_products
    WHERE fulfillment_kind = 'sub2_bundle_v1' AND enabled
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: no enabled sub2_bundle_v1 product';
  END IF;

  IF NOT migration_012_applied AND (
    to_regclass('public.supply_upload_batches') IS NOT NULL
    OR to_regclass('public.supply_upload_items') IS NOT NULL
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: upload tables exist but migration ledger is missing 012';
  END IF;

  IF migration_012_applied AND (
    to_regclass('public.supply_upload_batches') IS NULL
    OR to_regclass('public.supply_upload_items') IS NULL
    OR to_regclass('public.supply_identities_workspace_global_uq') IS NULL
    OR to_regclass('public.supply_units_one_sellable_identity_uq') IS NULL
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: 012 ledger exists but schema objects are incomplete';
  END IF;

  IF EXISTS (
    SELECT 1
    FROM supply_units AS unit
    JOIN supply_identities AS identity ON identity.id = unit.identity_id
    WHERE identity.provider_code = 'owned'
      AND unit.status = 'ready'
      AND COALESCE(identity.canonical_email_normalized, '') !~ '^unit-.+@owned[.]invalid$'
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: 013 would quarantine non-placeholder owned inventory';
  END IF;

  IF EXISTS (
    SELECT 1
    FROM supply_units AS unit
    JOIN supply_identities AS identity ON identity.id = unit.identity_id
    JOIN supply_credential_revisions AS revision
      ON revision.identity_id = identity.id
     AND revision.kind = 'session'
     AND revision.revoked_at IS NULL
    WHERE identity.provider_code = 'owned'
      AND unit.status = 'ready'
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: 013 target has active session credential';
  END IF;

  IF EXISTS (
    SELECT 1
    FROM supply_units AS unit
    JOIN supply_identities AS identity ON identity.id = unit.identity_id
    JOIN supply_allocations AS allocation
      ON allocation.supply_unit_id = unit.id
     AND allocation.state = 'active'
    WHERE identity.provider_code = 'owned'
      AND unit.status = 'ready'
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: 013 target has active allocation';
  END IF;

  IF migration_013_applied AND EXISTS (
    SELECT 1
    FROM supply_units AS unit
    JOIN supply_identities AS identity ON identity.id = unit.identity_id
    WHERE identity.provider_code = 'owned'
      AND unit.status = 'ready'
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: 013 is recorded but owned ready inventory still exists';
  END IF;

  IF NOT migration_014_applied AND EXISTS (
    SELECT 1
    FROM admin_api_credentials AS credential
    LEFT JOIN admin_operators AS operator
      ON operator.username = lower(btrim(credential.created_by))
    WHERE credential.revoked_at IS NULL
      AND credential.expires_at > now()
      AND (
        btrim(COALESCE(credential.created_by, '')) = ''
        OR operator.username IS NULL
        OR NOT operator.enabled
      )
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: active legacy Admin API Key cannot bind to an enabled created_by operator';
  END IF;

  IF migration_014_applied AND (
    NOT EXISTS (
      SELECT 1
      FROM information_schema.columns
      WHERE table_schema = 'public'
        AND table_name = 'admin_api_credentials'
        AND column_name = 'operator_username'
        AND is_nullable = 'NO'
    )
    OR to_regclass('public.admin_api_credentials_operator_active_idx') IS NULL
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: 014 ledger exists but operator binding schema is incomplete';
  END IF;

  IF migration_014_applied THEN
    EXECUTE 'SELECT EXISTS (
      SELECT 1 FROM admin_api_credentials
      WHERE btrim(operator_username) = ''''
    )' INTO operator_username_blank;
    IF operator_username_blank THEN
      RAISE EXCEPTION 'PRECHECK FAILED: 014 is recorded but blank operator_username exists';
    END IF;
  END IF;

  IF NOT migration_015_applied AND (
    EXISTS (
      SELECT 1 FROM information_schema.columns
      WHERE table_schema = 'public'
        AND table_name = 'admin_api_credentials'
        AND column_name = 'scope'
    )
    OR to_regclass('public.admin_api_credentials_scope_active_idx') IS NOT NULL
    OR EXISTS (
      SELECT 1
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
      JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
      WHERE namespace.nspname = 'public'
        AND relation.relname = 'admin_api_credentials'
        AND constraint_row.conname = 'admin_api_credentials_scope_check'
    )
  ) THEN
    RAISE EXCEPTION 'PRECHECK FAILED: 015 scope schema exists without migration ledger';
  END IF;

  IF migration_015_applied THEN
    IF NOT EXISTS (
      SELECT 1
      FROM information_schema.columns
      WHERE table_schema = 'public'
        AND table_name = 'admin_api_credentials'
        AND column_name = 'scope'
        AND data_type = 'text'
        AND is_nullable = 'NO'
        AND position('admin' IN COALESCE(column_default, '')) > 0
    )
      OR to_regclass('public.admin_api_credentials_scope_active_idx') IS NULL
      OR NOT EXISTS (
        SELECT 1
        FROM pg_constraint AS constraint_row
        JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
        JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
        WHERE namespace.nspname = 'public'
          AND relation.relname = 'admin_api_credentials'
          AND constraint_row.conname = 'admin_api_credentials_scope_check'
          AND position('admin' IN pg_get_constraintdef(constraint_row.oid)) > 0
          AND position('supplier' IN pg_get_constraintdef(constraint_row.oid)) > 0
      ) THEN
      RAISE EXCEPTION 'PRECHECK FAILED: 015 ledger exists but scope column/default/check/index is incomplete';
    END IF;

    EXECUTE 'SELECT count(*) FROM admin_api_credentials
      WHERE btrim(scope) = '''' OR scope NOT IN (''admin'', ''supplier'')'
      INTO invalid_scope_count;
    IF invalid_scope_count <> 0 THEN
      RAISE EXCEPTION 'PRECHECK FAILED: invalid Admin API Key scope rows=%', invalid_scope_count;
    END IF;

    EXECUTE 'SELECT count(*)
      FROM admin_api_credentials AS credential
      JOIN supply_schema_migrations AS migration
        ON migration.name = ''015_admin_api_credential_scope.sql''
      WHERE credential.created_at <= migration.applied_at
        AND credential.scope <> ''admin'''
      INTO historical_non_admin_scope_count;
    IF historical_non_admin_scope_count <> 0 THEN
      RAISE EXCEPTION 'PRECHECK FAILED: historical Admin API Keys not preserved as admin scope rows=%', historical_non_admin_scope_count;
    END IF;

    EXECUTE 'SELECT count(*) FROM admin_api_credentials
      WHERE scope = ''supplier'' AND role NOT IN (''viewer'', ''operator'')'
      INTO invalid_supplier_role_count;
    IF invalid_supplier_role_count <> 0 THEN
      RAISE EXCEPTION 'PRECHECK FAILED: supplier scope has invalid role rows=%', invalid_supplier_role_count;
    END IF;
  END IF;
END
$precheck$;
SQL
```

通过标准：命令退出码为 0；两条重复查询返回 0 行；至少有一条 enabled `sub2_bundle_v1` 商品；不存在 ledger 与 schema 不一致；013 目标均为安全占位库存；旧 Key 能映射到已启用操作员。记录 `legacy_ready_units`、014 操作员回填和 `legacy_keys_to_admin_scope`，迁移后逐项核对；若 015 已应用，则 scope 必须为非空 `admin/supplier`、历史 Key 全部为 admin、supplier scope 的非法 role 数量为 0。

**旧客户端 breaking change：**候选版本创建 Key 应同时提交 `operator_username` 和明确的 `scope`；响应中的调用身份读取 `operator_username`，接口 audience 读取 `scope`。历史 Key 经 015 保留为 admin scope，不会自动获得 Supplier API 权限。外部供货必须另发 supplier scope Key；错误 scope 调用另一接口族返回 `401`。

---

## 6. root：用候选二进制执行 migration

`-migrate-only` 需要生产 `CODEXFLOW_DATABASE_URL`，同时启动阶段会初始化 Redis Store。不要直接 `source .env`：bcrypt hash 等值可能含 `$`，被 shell 二次展开。使用下面的 allowlist loader，只载入候选命令需要的变量，并保持 `set +x`：

```bash
set +x
cd /srv/codexflow

eval "$(/usr/bin/python3 - <<'PY'
import shlex
from pathlib import Path

allowed = {
    'CODEXFLOW_DATABASE_URL',
    'CODEXFLOW_REDIS_URL',
    'CODEXFLOW_REDIS_PREFIX',
    'CODEXFLOW_REDIS_POOL_SIZE',
    'CODEXFLOW_MASTER_KEY',
}
values = {}
for raw in Path('/srv/codexflow/.env').read_text(encoding='utf-8').splitlines():
    line = raw.strip()
    if not line or line.startswith('#') or '=' not in line:
        continue
    key, value = line.split('=', 1)
    key = key.strip()
    if key in allowed:
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in {'\"', "'"}:
            value = value[1:-1]
        values[key] = value
for key in sorted(values):
    print(f'export {key}={shlex.quote(values[key])}')
PY
)"

test -n "${CODEXFLOW_DATABASE_URL:-}"
test -x /srv/codexflow/releases/codex-flow-linux
/srv/codexflow/releases/codex-flow-linux -migrate-only
```

迁移器将所有尚未应用的 SQL 与 ledger 写入放在同一个 PostgreSQL 事务中。012/013/014/015 任一步失败时事务整体回滚，不应留下新的表、索引、数据更新或 ledger 行。

迁移完成后清理当前 root shell 的敏感环境变量：

```bash
unset CODEXFLOW_DATABASE_URL CODEXFLOW_REDIS_URL CODEXFLOW_REDIS_PREFIX
unset CODEXFLOW_REDIS_POOL_SIZE CODEXFLOW_MASTER_KEY
```

---

## 7. root：迁移后结构和隔离结果验证

可直接使用 `.build/production-verify-012-015.sql` 执行下列验证：

```bash
docker exec -i "$pg_container" sh -lc '
  export PGPASSWORD="$POSTGRES_PASSWORD"
  exec psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"
' <<'SQL'
SELECT name, applied_at
FROM supply_schema_migrations
WHERE name IN (
  '012_supply_uploads.sql',
  '013_quarantine_legacy_test_inventory.sql',
  '014_admin_api_operator_binding.sql',
  '015_admin_api_credential_scope.sql'
)
ORDER BY name;

SELECT
  to_regclass('public.supply_upload_batches') AS upload_batches,
  to_regclass('public.supply_upload_items') AS upload_items,
  to_regclass('public.supply_identities_workspace_global_uq') AS workspace_uq,
  to_regclass('public.supply_units_one_sellable_identity_uq') AS sellable_unit_uq,
  to_regclass('public.admin_api_credentials_operator_active_idx') AS admin_key_operator_idx,
  to_regclass('public.admin_api_credentials_scope_active_idx') AS admin_key_scope_idx;

SELECT column_name, is_nullable, column_default, data_type
FROM information_schema.columns
WHERE table_schema = 'public'
  AND table_name = 'admin_api_credentials'
  AND column_name IN ('operator_username', 'scope')
ORDER BY column_name;

SELECT constraint_name, check_clause
FROM information_schema.check_constraints
WHERE constraint_schema = 'public'
  AND constraint_name = 'admin_api_credentials_scope_check';

SELECT count(*) AS blank_operator_username
FROM admin_api_credentials
WHERE btrim(operator_username) = '';

SELECT count(*) AS invalid_scope_rows
FROM admin_api_credentials
WHERE btrim(scope) = '' OR scope NOT IN ('admin', 'supplier');

SELECT count(*) AS historical_keys_not_admin_scope
FROM admin_api_credentials AS credential
JOIN supply_schema_migrations AS migration
  ON migration.name = '015_admin_api_credential_scope.sql'
WHERE credential.created_at <= migration.applied_at
  AND credential.scope <> 'admin';

SELECT count(*) AS invalid_supplier_role_rows
FROM admin_api_credentials
WHERE scope = 'supplier' AND role NOT IN ('viewer', 'operator');

SELECT count(*) AS active_keys_with_unusable_operator
FROM admin_api_credentials AS credential
LEFT JOIN admin_operators AS operator
  ON operator.username = credential.operator_username
WHERE credential.revoked_at IS NULL
  AND credential.expires_at > now()
  AND (operator.username IS NULL OR NOT operator.enabled);

-- 与第 5 节快照核对：旧 Key 应以 lower(btrim(created_by)) 完成回填。
SELECT
  lower(btrim(created_by)) AS legacy_creator,
  count(*) AS total_keys,
  count(*) FILTER (
    WHERE operator_username = lower(btrim(created_by))
  ) AS matching_backfill
FROM admin_api_credentials
GROUP BY lower(btrim(created_by))
ORDER BY legacy_creator;

SELECT count(*) AS upload_batches FROM supply_upload_batches;
SELECT count(*) AS upload_items FROM supply_upload_items;

SELECT count(*) AS owned_ready_after_013
FROM supply_units AS unit
JOIN supply_identities AS identity ON identity.id = unit.identity_id
WHERE identity.provider_code = 'owned'
  AND unit.status = 'ready';

SELECT unit.capability_code, count(*) AS quarantined_legacy_units
FROM supply_units AS unit
JOIN supply_identities AS identity ON identity.id = unit.identity_id
WHERE identity.provider_code = 'owned'
  AND unit.status = 'quarantined'
  AND unit.quality_snapshot->>'inventory_class' = 'legacy_test_seed'
  AND unit.quality_snapshot->>'deliverable' = 'false'
GROUP BY unit.capability_code
ORDER BY unit.capability_code;
SQL
```

期望：ledger 同时存在 012/013/014/015；六个 `to_regclass` 均非空；`operator_username` 为 `NOT NULL`；`scope` 为 text、`NOT NULL`、默认 `admin`，且 check 只允许 `admin/supplier`。`blank_operator_username`、`invalid_scope_rows`、`historical_keys_not_admin_scope`、`invalid_supplier_role_rows`、`active_keys_with_unusable_operator` 均为 0；旧 Key 的 `matching_backfill` 与第 5 节盘点一致。首次上线时两张上传表通常为 0 行，`owned_ready_after_013 = 0`。

---

## 8. 切换二进制并重启

迁移成功后，回到开发机执行受限部署：

```powershell
ssh -i $key -o StrictHostKeyChecking=yes deploy@203.0.113.10 `
  "sudo /usr/local/sbin/deploy-codexflow"
```

脚本负责备份旧二进制、原子替换和通过宝塔 Go Project 重启。不要手工启动第二个 Go 进程。

---

## 9. 发布后只读冒烟

无凭据冒烟：

```powershell
curl.exe -fsS https://example.com/api/public/status
curl.exe -sS -o NUL -w "%{http_code}`n" https://example.com/
curl.exe -sS -o NUL -w "%{http_code}`n" https://example.com/admin/
curl.exe -sS -o NUL -w "%{http_code}`n" https://example.com/api/customer/balance
```

期望依次为：公开状态成功、`200`、`401`、`401`。

供货接口只读冒烟使用临时 Admin API Token，交互式输入且不回显：

```powershell
$secure = Read-Host 'Admin API token' -AsSecureString
$ptr = [IntPtr]::Zero
$ptr = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secure)
try {
  $adminToken = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($ptr)
  $headers = @{ 'X-Admin-Token' = $adminToken }
  Invoke-RestMethod -Headers $headers -Uri 'https://example.com/admin/api/supply/uploads'
  Invoke-RestMethod -Headers $headers -Uri 'https://example.com/admin/api/supply/operators/stats'
} finally {
  if ($ptr -ne [IntPtr]::Zero) { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($ptr) }
  Remove-Variable adminToken,headers,secure,ptr -ErrorAction SilentlyContinue
}
```

这里只执行 GET。不要为了冒烟上传真实生产 Token；`POST /admin/api/supply/uploads` 会同时写 Redis 凭据和 PostgreSQL 库存，不是无副作用健康检查。

服务器只读数据检查：

```sql
SELECT status, count(*) FROM supply_units GROUP BY status ORDER BY status;
SELECT count(*) FROM supply_upload_batches;
SELECT count(*) FROM supply_upload_items;
SELECT count(*) FROM supply_allocations WHERE state = 'active';
```

---

## 10. 回滚

### 10.1 migration 命令失败

不切换二进制。`ApplyMigrations` 把 012/013/014/015 与 ledger 放在同一事务；先重新运行第 5 节预检，修复数据冲突后再发布。禁止手工插入 ledger、只建一半 schema、单独执行 013 UPDATE、手工回填 014，或绕过 015 的 scope check。

### 10.2 migration 成功，但新二进制冒烟失败

首选**只回滚应用二进制，保留 012 schema、013 隔离结果、014 绑定字段和 015 scope 约束**。未适配 `operator_username/scope` 的旧二进制不能安全创建或轮换 Key；回滚期间冻结 Key 创建，不能删除列、取消 NOT NULL/check 或伪造默认值，应优先向前修复。历史 Key 已固定为 admin scope，不得在回滚时批量改成 supplier。

由 root 先定位部署脚本生成的最新备份，并验证绝对路径：

```bash
set -euo pipefail
previous="$(find /srv/codexflow -maxdepth 1 -type f -name 'codex-flow-linux.bak.*' -printf '%T@ %p\n' | sort -nr | head -n 1 | cut -d' ' -f2-)"
test -n "$previous"
previous="$(readlink -f "$previous")"
case "$previous" in
  /srv/codexflow/codex-flow-linux.bak.*) ;;
  *) echo 'refusing unexpected rollback path' >&2; exit 1 ;;
esac
install -m 755 "$previous" /srv/codexflow/.codex-flow-linux.rollback
mv -f /srv/codexflow/.codex-flow-linux.rollback /srv/codexflow/codex-flow-linux
```

然后只通过宝塔 Go Project 重启 `codexflow`，重复第 9 节冒烟。

### 10.3 需要恢复数据库

只允许在以下条件全部满足时执行整库恢复：

- 迁移后尚无客户加款、下单、take、上传账号或其他合法写入；
- 已停止 `codexflow`，没有应用连接继续写库；
- 已验证第 4 节备份摘要和 `pg_restore --list`；
- 运维明确接受恢复会删除备份时间点之后的全部 PG 变更。

确认后由 root 执行：

```bash
test -n "$pg_container"
test -s "$backup_file"
sha256sum -c "$backup_file.sha256"

docker exec -i "$pg_container" sh -lc '
  export PGPASSWORD="$POSTGRES_PASSWORD"
  exec pg_restore -v --clean --if-exists --no-owner --no-privileges \
    -U "$POSTGRES_USER" -d "$POSTGRES_DB"
' < "$backup_file"
```

恢复后再启动旧二进制并执行只读检查。不要单独 DROP 012 表/索引或删除 ledger 行。

如果 migration 后已经发生真实账号上传，Redis 已出现 AES-GCM credential；单独恢复 PostgreSQL 会留下 Redis 孤儿数据。如果已经有任何生产写入，停止整库回滚，改用向前修复或经过审计的 PG+Redis 协调恢复。

---

## 11. 发布完成判定

- 本地 test/vet/build 通过，服务器二进制摘要一致。
- pre-012 数据无重复 workspace、无同 identity 多个未 retired unit。
- pre-013 目标仅为无凭据、无 active allocation 的 `unit-...@owned.invalid` 占位库存，迁移后 owned ready 为 0。
- 备份可被 `pg_restore --list` 读取。
- ledger 已记录 012/013/014/015，四个 012 schema 对象存在，013 quarantine 标记完整，014/015 的非空列、check 和 active index 存在。
- 旧 Key 的 `created_by -> operator_username` 回填与预检盘点一致，所有 active Key 都绑定到已启用操作员。
- 015 前创建的历史 Key 全部为 admin scope；非法 supplier role 数量为 0。
- 所有客户端已提交/读取 `operator_username/scope`，supplier Key 与 admin Key 不跨接口族使用。
- 公网 `/` 与 status 为 200；未认证 admin/customer 为 401。
- 供货批次和操作员统计 GET 成功，未执行有副作用的假上传。
- 日志中没有 Token、account JSON、artifact、数据库 URL 或 Web 密码。
- 旧二进制备份路径和 PG 备份路径已记录在受控运维记录中。
