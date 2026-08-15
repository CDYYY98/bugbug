package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var supplyMigrationFiles embed.FS

type SupplyPostgres struct {
	pool         *pgxpool.Pool
	deliveryOnce sync.Once
	delivery     *customerParallelDeliveryRuntime
}

var requiredSupplyMigrations = []string{
	"028_strict_agent_rate_ladder.sql",
	"029_product_price_governance.sql",
	"030_agent_rate_revaluation.sql",
	"031_parallel_supply_ingest.sql",
	"032_parallel_delivery.sql",
	"033_auto_replenish_run_fencing.sql",
	"034_customer_hub_credential_repush.sql",
	"035_ar_active_completed_at.sql",
	"036_cpa_delete_policy_flags.sql",
	"037_hub_workspace_probe.sql",
	"038_hub_workspace_probe_states.sql",
	"039_chatgpt_workspace_probe.sql",
	"040_auto_replenish_pipeline.sql",
	"041_auto_replenish_recovery_hardening.sql",
	"042_customer_order_aftercare.sql",
	"043_hub_account_priority.sql",
	"044_hub_monitor_group.sql",
	"045_customer_credential_recoveries.sql",
	"046_agent_uid_site_admin.sql",
	"047_customer_hub_status.sql",
	"048_sub2_account_binding.sql",
	"049_customer_pickup_push_jobs.sql",
	"050_customer_auto_replenish_triggers.sql",
	"051_agent_contact_info.sql",
	"052_agent_announcement.sql",
	"053_retail_401_recovery_probe.sql",
	"054_customer_hub_capacity_insights.sql",
}

type RequiredSupplySchemaError struct {
	Missing          []string
	ValidationFailed bool
}

func (err *RequiredSupplySchemaError) Error() string {
	const action = "run with CODEXFLOW_APPLY_MIGRATIONS=1 or use -migrate-only; if those migrations are already recorded, repair schema drift before starting the service"
	if err == nil || err.ValidationFailed {
		return "required PostgreSQL schema could not be verified; check database permissions and " + action
	}
	if len(err.Missing) == 0 {
		return "required PostgreSQL schema is incomplete; " + action
	}
	return "required PostgreSQL schema is incomplete (missing " + strings.Join(err.Missing, ", ") + "); " + action
}

func OpenSupplyPostgres(ctx context.Context, databaseURL string) (*SupplyPostgres, error) {
	config, err := pgxpool.ParseConfig(strings.TrimSpace(databaseURL))
	if err != nil {
		return nil, fmt.Errorf("parse supply database URL: %w", err)
	}
	config.MaxConns = int32(supplyEnvIntDefault("CODEXFLOW_PG_POOL_MAX_CONNS", 16))
	config.MinConns = int32(supplyEnvIntDefault("CODEXFLOW_PG_POOL_MIN_CONNS", 4))
	config.MaxConnLifetime = 30 * time.Minute
	config.MaxConnIdleTime = 5 * time.Minute
	config.HealthCheckPeriod = time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open supply database pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping supply database: %w", err)
	}
	return &SupplyPostgres{pool: pool}, nil
}

func (database *SupplyPostgres) Close() {
	if database != nil && database.pool != nil {
		database.pool.Close()
	}
}

func (database *SupplyPostgres) ApplyMigrations(ctx context.Context) error {
	if database == nil || database.pool == nil {
		return errors.New("supply database is not open")
	}
	migrations, err := embeddedSupplyMigrations()
	if err != nil {
		return err
	}

	tx, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin supply migration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS supply_schema_migrations (
			name TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL
		)`); err != nil {
		return fmt.Errorf("create supply migration ledger: %w", err)
	}
	for _, migration := range migrations {
		var applied bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM supply_schema_migrations WHERE name = $1)`, migration.Name).Scan(&applied); err != nil {
			return fmt.Errorf("check supply migration %s: %w", migration.Name, err)
		}
		if applied {
			continue
		}
		if _, err := tx.Exec(ctx, migration.SQL); err != nil {
			return fmt.Errorf("apply supply migration %s: %w", migration.Name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO supply_schema_migrations(name, applied_at) VALUES ($1, $2)`, migration.Name, time.Now().UTC()); err != nil {
			return fmt.Errorf("record supply migration %s: %w", migration.Name, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit supply migrations: %w", err)
	}
	return nil
}

func (database *SupplyPostgres) ValidateRequiredSchema(ctx context.Context) error {
	if database == nil || database.pool == nil {
		return &RequiredSupplySchemaError{ValidationFailed: true}
	}
	return validateRequiredSchema(ctx, database.pool)
}

type requiredSchemaQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func validateRequiredSchema(ctx context.Context, queryer requiredSchemaQueryer) error {
	var migrationLedgerExists bool
	if err := queryer.QueryRow(ctx, `
		SELECT to_regclass('supply_schema_migrations') IS NOT NULL`).Scan(&migrationLedgerExists); err != nil {
		return &RequiredSupplySchemaError{ValidationFailed: true}
	}
	if !migrationLedgerExists {
		return &RequiredSupplySchemaError{Missing: []string{"migration ledger"}}
	}

	missing := make([]string, 0, len(requiredSupplyMigrations)+16)
	for _, migration := range requiredSupplyMigrations {
		var applied bool
		if err := queryer.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM supply_schema_migrations WHERE name=$1
			)`, migration).Scan(&applied); err != nil {
			return &RequiredSupplySchemaError{ValidationFailed: true}
		}
		if !applied {
			missing = append(missing, "migration "+migration)
		}
	}

	checks := []struct {
		label string
		query string
	}{
		{
			label: "customer_products.version",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_products' AND column_name='version'
			)`,
		},
		{
			label: "customer_redeem_batches.issuer_rate_snapshot",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_redeem_batches' AND column_name='issuer_rate_snapshot'
			)`,
		},
		{
			label: "customer_auto_replenish_runs.run_version",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_auto_replenish_runs' AND column_name='run_version'
			)`,
		},
		{
			label: "customer_auto_replenish_runs.procurement_completed_at",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_auto_replenish_runs'
				  AND column_name='procurement_completed_at'
			)`,
		},
		{
			label: "customer_auto_replenish_runs schedule debit accounting",
			query: `SELECT count(*)=2
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_auto_replenish_runs'
				  AND column_name IN ('schedule_debit_quantity','schedule_restored_quantity')`,
		},
		{
			label: "customer_auto_replenish_settings.next_schedule_at",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_auto_replenish_settings'
				  AND column_name='next_schedule_at'
			)`,
		},
		{
			label: "customer_auto_replenish_settings independent triggers",
			query: `SELECT count(*)=5
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_auto_replenish_settings'
				  AND column_name IN (
				    'replenish_minimum', 'projected_interruption_enabled',
				    'interruption_lead_minutes', 'utilization_trigger_enabled',
				    'utilization_threshold_percent'
				  )`,
		},
		{
			label: "customer_auto_replenish_settings 3000 quantity limits",
			query: `SELECT
				pg_get_constraintdef(replenish.oid) LIKE '%3000%'
				AND pg_get_constraintdef(schedule.oid) LIKE '%3000%'
				AND pg_get_constraintdef(target.oid) LIKE '%3000%'
			FROM pg_constraint replenish, pg_constraint schedule, pg_constraint target
			WHERE replenish.conrelid='customer_auto_replenish_settings'::regclass
			  AND replenish.conname='customer_auto_replenish_settings_replenish_limit_check'
			  AND schedule.conrelid='customer_auto_replenish_settings'::regclass
			  AND schedule.conname='customer_auto_replenish_settings_schedule_quantity_check'
			  AND target.conrelid='customer_auto_replenish_settings'::regclass
			  AND target.conname='customer_auto_replenish_settings_target_watermark_check'`,
		},
		{
			label: "customer_pickup_orders 3000 quantity limit",
			query: `SELECT EXISTS(
				SELECT 1 FROM pg_constraint
				WHERE conrelid='customer_pickup_orders'::regclass
				  AND conname='customer_pickup_orders_quantity_check'
				  AND pg_get_constraintdef(oid) LIKE '%3000%'
			)`,
		},
		{
			label: "customer_pickup_order_aftercare_events",
			query: `SELECT to_regclass('customer_pickup_order_aftercare_events') IS NOT NULL`,
		},
		{
			label: "customer_delivery_warranties.lease_token",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_delivery_warranties' AND column_name='lease_token'
			)`,
		},
		{
			label: "customer_hub_credential_repush.lease_token",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_hub_credential_repush' AND column_name='lease_token'
			)`,
		},
		{
			label: "customer_hub_connections.account_priority",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_hub_connections' AND column_name='account_priority'
			)`,
		},
		{
			label: "customer_hub_connections import controls",
			query: `SELECT count(*)=4
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_hub_connections'
				  AND column_name IN (
				    'account_load_factor', 'import_models_json',
				    'openai_passthrough', 'monitor_interval_seconds'
				  )`,
		},
		{
			label: "customer_hub_status_latest",
			query: `SELECT to_regclass('customer_hub_status_latest') IS NOT NULL`,
		},
		{
			label: "customer_hub_status_latest capacity insights",
			query: `SELECT count(*)=17
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_hub_status_latest'
				  AND column_name IN (
				    'expired_accounts', 'expiry_override_accounts',
				    'non_normal_accounts', 'temporarily_unavailable_accounts',
				    'unknown_expiry_accounts', 'expiring_within_24_hours',
				    'coverage_until_at', 'coverage_watermark',
				    'coverage_horizon_open_ended', 'coverage_horizon_unknown',
				    'coverage_below_watermark', 'usage_checked_at',
				    'usage_observed_at', 'usage_window_start', 'usage_window_end',
				    'usage_request_count', 'usage_token_consumed'
				  )`,
		},
		{
			label: "customer_hub_status_latest capacity insight constraints",
			query: `SELECT count(*)=3
				FROM pg_constraint
				WHERE conrelid='customer_hub_status_latest'::regclass
				  AND conname IN (
				    'customer_hub_status_latest_breakdown_nonnegative_check',
				    'customer_hub_status_latest_coverage_horizon_check',
				    'customer_hub_status_latest_usage_window_check'
				  )`,
		},
		{
			label: "agent_rate_change_audits",
			query: `SELECT to_regclass('agent_rate_change_audits') IS NOT NULL`,
		},
		{
			label: "customer_organizations strict-rate constraint",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.table_constraints
				WHERE constraint_schema=current_schema()
				  AND table_name='customer_organizations'
				  AND constraint_name='customer_organizations_strict_rate_ladder'
			)`,
		},
		{
			label: "customer_organizations top-agent constraint",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.table_constraints
				WHERE constraint_schema=current_schema()
				  AND table_name='customer_organizations'
				  AND constraint_name='customer_organizations_top_agent_shape'
			)`,
		},
		{
			label: "customer_redeem_batches issuer-rate constraint",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.table_constraints
				WHERE constraint_schema=current_schema()
				  AND table_name='customer_redeem_batches'
				  AND constraint_name='customer_redeem_batches_issuer_rate_shape'
			)`,
		},
		{
			label: "customer_wallet_ledger rate-revaluation kind",
			query: `SELECT EXISTS(
				SELECT 1
				FROM pg_constraint constraint_record
				JOIN pg_class table_record ON table_record.oid=constraint_record.conrelid
				JOIN pg_namespace namespace_record ON namespace_record.oid=table_record.relnamespace
				WHERE namespace_record.nspname=current_schema()
				  AND table_record.relname='customer_wallet_ledger'
				  AND constraint_record.conname='customer_wallet_ledger_kind_check'
				  AND pg_get_constraintdef(constraint_record.oid) LIKE '%agent_rate_revaluation_burn%'
			)`,
		},
		{
			label: "supply_upload_staging",
			query: `SELECT to_regclass('supply_upload_staging') IS NOT NULL`,
		},
		{
			label: "supply_upload_shards",
			query: `SELECT to_regclass('supply_upload_shards') IS NOT NULL`,
		},
		{
			label: "supply_identities.owner_operator",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='supply_identities' AND column_name='owner_operator'
			)`,
		},
		{
			label: "supply_delivery_batches.lease_until",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='supply_delivery_batches' AND column_name='lease_until'
			)`,
		},
		{
			label: "supply_delivery_batches.operator_version",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='supply_delivery_batches' AND column_name='operator_version'
			)`,
		},
		{
			label: "supply_delivery_batches.wave_ordinal",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='supply_delivery_batches' AND column_name='wave_ordinal'
			)`,
		},
		{
			label: "supply_delivery_items.identity_id_snapshot",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='supply_delivery_items' AND column_name='identity_id_snapshot'
			)`,
		},
		{
			label: "supply_delivery_items.account_sha256",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='supply_delivery_items' AND column_name='account_sha256'
			)`,
		},
		{
			label: "supply_delivery_batches active-order index",
			query: `SELECT to_regclass('supply_delivery_batches_one_active_order_uq') IS NOT NULL`,
		},
		{
			label: "supply_delivery_batches due index",
			query: `SELECT to_regclass('supply_delivery_batches_due_idx') IS NOT NULL`,
		},
		{
			label: "hub_workspace_kill",
			query: `SELECT to_regclass('hub_workspace_kill') IS NOT NULL`,
		},
		{
			label: "chatgpt_workspace_kill",
			query: `SELECT to_regclass('chatgpt_workspace_kill') IS NOT NULL`,
		},
		{
			label: "supply_delivery_batches parallel state constraint",
			query: `SELECT EXISTS(
				SELECT 1
				FROM pg_constraint constraint_record
				JOIN pg_class table_record ON table_record.oid=constraint_record.conrelid
				JOIN pg_namespace namespace_record ON namespace_record.oid=table_record.relnamespace
				WHERE namespace_record.nspname=current_schema()
				  AND table_record.relname='supply_delivery_batches'
				  AND constraint_record.conname='supply_delivery_batches_state_check'
				  AND pg_get_constraintdef(constraint_record.oid) LIKE '%retryable%'
				  AND pg_get_constraintdef(constraint_record.oid) LIKE '%dead%'
			)`,
		},
		{
			label: "customer_delivery_recoveries",
			query: `SELECT to_regclass('customer_delivery_recoveries') IS NOT NULL`,
		},
		{
			label: "customer_delivery_recoveries recovery claim columns",
			query: `SELECT count(*)=11
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_delivery_recoveries'
				  AND column_name IN (
				      'source_revision_id', 'target_revision_id',
				      'source_credential_fingerprint', 'target_credential_fingerprint',
				      'credential_version', 'recovery_expires_at',
				      'detected_at', 'repaired_at',
				      'claim_idempotency_key_sha256', 'claim_response_sha256',
				      'claim_replay_until'
				  )`,
		},
		{
			label: "customer_delivery_recoveries active item index",
			query: `SELECT to_regclass('customer_delivery_recoveries_one_active_item_uq') IS NOT NULL`,
		},
		{
			label: "customer_delivery_recoveries organization idempotency index",
			query: `SELECT to_regclass('customer_delivery_recoveries_org_idempotency_uq') IS NOT NULL`,
		},
		{
			label: "customer_delivery_recovery_tickets",
			query: `SELECT to_regclass('customer_delivery_recovery_tickets') IS NOT NULL`,
		},
		{
			label: "customer_delivery_recovery_tickets claim columns",
			query: `SELECT count(*)=6
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_delivery_recovery_tickets'
				  AND column_name IN (
				      'recovery_id', 'credential_version', 'token_sha256',
				      'expires_at', 'consumed_at', 'consumed_idempotency_key_sha256'
				  )`,
		},
		{
			label: "customer_delivery_recovery_tickets consumed index",
			query: `SELECT to_regclass('customer_delivery_recovery_tickets_one_consumed_uq') IS NOT NULL`,
		},
		{
			label: "customer_organizations.contact_info",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_organizations' AND column_name='contact_info'
			)`,
		},
		{
			label: "customer_organizations.announcement",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_organizations' AND column_name='announcement'
			)`,
		},
		{
			label: "customer_retail_401_probes",
			query: `SELECT to_regclass('customer_retail_401_probes') IS NOT NULL`,
		},
		{
			label: "customer_retail_401_probes due index",
			query: `SELECT to_regclass('customer_retail_401_probes_due_idx') IS NOT NULL`,
		},
		{
			label: "customer_retail_401_probes lease index",
			query: `SELECT to_regclass('customer_retail_401_probes_lease_idx') IS NOT NULL`,
		},
	}
	for _, check := range checks {
		var present bool
		if err := queryer.QueryRow(ctx, check.query).Scan(&present); err != nil {
			return &RequiredSupplySchemaError{ValidationFailed: true}
		}
		if !present {
			missing = append(missing, check.label)
		}
	}
	if len(missing) > 0 {
		return &RequiredSupplySchemaError{Missing: missing}
	}
	return nil
}

func (database *SupplyPostgres) ValidateAgentRateInvariants(ctx context.Context) error {
	if database == nil || database.pool == nil {
		return errors.New("supply database is not open")
	}
	rows, err := database.pool.Query(ctx, `
		SELECT rate::float8
		FROM agent_rate_tiers
		WHERE status='active'
		ORDER BY rate`)
	if err != nil {
		return fmt.Errorf("load active agent rate tiers: %w", err)
	}
	activeRates := make([]float64, 0, 11)
	for rows.Next() {
		var rate float64
		if err := rows.Scan(&rate); err != nil {
			rows.Close()
			return fmt.Errorf("scan active agent rate tier: %w", err)
		}
		activeRates = append(activeRates, rate)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("load active agent rate tiers: %w", err)
	}
	expectedRates := agentRateLadder()
	if len(activeRates) != len(expectedRates) {
		return fmt.Errorf("agent rate invariant: got %d active tiers, want %d", len(activeRates), len(expectedRates))
	}
	for index := range expectedRates {
		if rateToMicros(activeRates[index]) != rateToMicros(expectedRates[index]) {
			return fmt.Errorf("agent rate invariant: active tier %.6f at index %d, want %.1f", activeRates[index], index, expectedRates[index])
		}
	}

	checks := []struct {
		name  string
		query string
	}{
		{
			name: "organization rate outside active tiers",
			query: `SELECT EXISTS(
				SELECT 1 FROM customer_organizations organization
				WHERE organization.status='active' AND NOT EXISTS (
					SELECT 1 FROM agent_rate_tiers tier
					WHERE tier.status='active' AND tier.rate=organization.rate
				)
			)`,
		},
		{
			name: "top agent is not rate 1.0",
			query: `SELECT EXISTS(
				SELECT 1 FROM customer_organizations
				WHERE status='active' AND is_top_agent
				  AND rate<>1.0
			)`,
		},
		{
			name: "site admin is not the unique root at rate 1.0",
			query: `SELECT EXISTS(
				SELECT 1 FROM customer_organizations
				WHERE status='active' AND is_site_admin
				  AND (rate<>1.0 OR parent_organization_id IS NOT NULL OR NOT is_top_agent)
			)`,
		},
		{
			name: "more than one tree root when site admin exists",
			query: `SELECT EXISTS(
				SELECT 1 FROM customer_organizations
				WHERE status='active' AND is_site_admin
			) AND (
				SELECT COUNT(*) FROM customer_organizations
				WHERE status='active' AND parent_organization_id IS NULL
			) <> 1`,
		},
		{
			name: "agent tree rate inversion",
			query: `SELECT EXISTS(
				SELECT 1
				FROM customer_organizations child
				JOIN customer_organizations parent ON parent.id=child.parent_organization_id
				WHERE child.status='active' AND parent.status='active'
				  AND child.rate < parent.rate
			)`,
		},
		{
			name: "agent tree cycle",
			query: `WITH RECURSIVE walk(start_id, id, parent_id, path, cycle) AS (
				SELECT id, id, parent_organization_id, ARRAY[id], FALSE
				FROM customer_organizations WHERE status='active'
				UNION ALL
				SELECT walk.start_id, parent.id, parent.parent_organization_id,
					walk.path || parent.id, parent.id = ANY(walk.path)
				FROM walk
				JOIN customer_organizations parent ON parent.id=walk.parent_id
				WHERE parent.status='active' AND NOT walk.cycle
			)
			SELECT EXISTS(SELECT 1 FROM walk WHERE cycle)`,
		},
	}
	for _, check := range checks {
		var violated bool
		if err := database.pool.QueryRow(ctx, check.query).Scan(&violated); err != nil {
			return fmt.Errorf("validate %s: %w", check.name, err)
		}
		if violated {
			return fmt.Errorf("agent rate invariant: %s", check.name)
		}
	}
	return nil
}

type supplyMigration struct {
	Name string
	SQL  string
}

func embeddedSupplyMigrations() ([]supplyMigration, error) {
	entries, err := fs.ReadDir(supplyMigrationFiles, "migrations")
	if err != nil {
		return nil, fmt.Errorf("list supply migrations: %w", err)
	}
	migrations := make([]supplyMigration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		payload, err := supplyMigrationFiles.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read supply migration %s: %w", entry.Name(), err)
		}
		if strings.TrimSpace(string(payload)) == "" {
			return nil, fmt.Errorf("supply migration %s is empty", entry.Name())
		}
		migrations = append(migrations, supplyMigration{Name: entry.Name(), SQL: string(payload)})
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].Name < migrations[j].Name })
	if len(migrations) == 0 {
		return nil, errors.New("no embedded supply migrations")
	}
	return migrations, nil
}
