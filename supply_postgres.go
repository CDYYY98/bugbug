package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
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
	oltp         *pgxpool.Pool
	worker       *pgxpool.Pool
	pool         *pgxpool.Pool // alias of oltp; HTTP and transitional callers
	ownsPools    bool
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
	"055_runtime_leases.sql",
	"056_customer_order_history_pagination.sql",
	"057_sub2_auto_replenish_proxy.sql",
	"058_sub2_proxy_failover.sql",
	"059_agent_deduct.sql",
	"060_customer_hub_forecast.sql",
	"061_agent_order_lookup.sql",
	"062_workspace_supply_suppression.sql",
	"063_workspace_supply_suppression_fencing.sql",
	"064_workspace_supply_suppression_trigger_repair.sql",
	"065_supply_allocation_pool.sql",
	"066_hub_openai_long_context_billing.sql",
	"067_wallet_ledger_reason.sql",
	"068_force_hub_update_existing_off.sql",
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

func pgPoolSize(name, fallbackName string, fallback int) int32 {
	if strings.TrimSpace(os.Getenv(name)) != "" {
		return int32(supplyEnvIntDefault(name, fallback))
	}
	if strings.TrimSpace(os.Getenv(fallbackName)) != "" {
		return int32(supplyEnvIntDefault(fallbackName, fallback))
	}
	return int32(fallback)
}

func oltpAcquireTimeout() time.Duration {
	return clampDuration(supplyEnvDurationDefault("CODEXFLOW_PG_OLTP_ACQUIRE_TIMEOUT", 200*time.Millisecond), 50*time.Millisecond, 2*time.Second)
}

func workerAcquireTimeout() time.Duration {
	return clampDuration(supplyEnvDurationDefault("CODEXFLOW_PG_WORKER_ACQUIRE_TIMEOUT", 2*time.Second), 200*time.Millisecond, 10*time.Second)
}

func openNamedSupplyPool(ctx context.Context, databaseURL, name string, maxConns, minConns int32) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(strings.TrimSpace(databaseURL))
	if err != nil {
		return nil, fmt.Errorf("parse %s database URL: %w", name, err)
	}
	if maxConns < 1 {
		maxConns = 1
	}
	if minConns < 0 {
		minConns = 0
	}
	if minConns > maxConns {
		minConns = maxConns
	}
	config.MaxConns = maxConns
	config.MinConns = minConns
	config.MaxConnLifetime = 30 * time.Minute
	config.MaxConnIdleTime = 5 * time.Minute
	config.HealthCheckPeriod = time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open %s database pool: %w", name, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping %s database: %w", name, err)
	}
	return pool, nil
}

func OpenSupplyPostgres(ctx context.Context, databaseURL string) (*SupplyPostgres, error) {
	oltpMax := pgPoolSize("CODEXFLOW_PG_OLTP_MAX_CONNS", "CODEXFLOW_PG_POOL_MAX_CONNS", 16)
	workerMax := pgPoolSize("CODEXFLOW_PG_WORKER_MAX_CONNS", "CODEXFLOW_PG_POOL_MAX_CONNS", 16)
	oltpMin := pgPoolSize("CODEXFLOW_PG_OLTP_MIN_CONNS", "CODEXFLOW_PG_POOL_MIN_CONNS", 0)
	workerMin := pgPoolSize("CODEXFLOW_PG_WORKER_MIN_CONNS", "CODEXFLOW_PG_POOL_MIN_CONNS", 0)
	oltp, err := openNamedSupplyPool(ctx, databaseURL, "oltp", oltpMax, oltpMin)
	if err != nil {
		return nil, err
	}
	worker, err := openNamedSupplyPool(ctx, databaseURL, "worker", workerMax, workerMin)
	if err != nil {
		oltp.Close()
		return nil, err
	}
	return &SupplyPostgres{oltp: oltp, worker: worker, pool: oltp, ownsPools: true}, nil
}

func (database *SupplyPostgres) OLTP() *pgxpool.Pool {
	if database == nil {
		return nil
	}
	if database.oltp != nil {
		return database.oltp
	}
	return database.pool
}

func (database *SupplyPostgres) Worker() *pgxpool.Pool {
	if database == nil {
		return nil
	}
	if database.worker != nil {
		return database.worker
	}
	return database.pool
}

func (database *SupplyPostgres) ForWorker() *SupplyPostgres {
	if database == nil {
		return nil
	}
	return &SupplyPostgres{
		oltp:      database.oltp,
		worker:    database.worker,
		pool:      database.Worker(),
		ownsPools: false,
		delivery:  database.delivery,
	}
}

func (database *SupplyPostgres) PoolMetrics() map[string]any {
	metrics := map[string]any{
		"oltp_acquired":   0,
		"oltp_idle":       0,
		"oltp_max":        0,
		"worker_acquired": 0,
		"worker_idle":     0,
		"worker_max":      0,
	}
	if database == nil {
		return metrics
	}
	if oltp := database.OLTP(); oltp != nil {
		stat := oltp.Stat()
		metrics["oltp_acquired"] = int(stat.AcquiredConns())
		metrics["oltp_idle"] = int(stat.IdleConns())
		metrics["oltp_max"] = int(stat.MaxConns())
	}
	if worker := database.Worker(); worker != nil {
		stat := worker.Stat()
		metrics["worker_acquired"] = int(stat.AcquiredConns())
		metrics["worker_idle"] = int(stat.IdleConns())
		metrics["worker_max"] = int(stat.MaxConns())
	}
	return metrics
}

func (database *SupplyPostgres) Close() {
	if database == nil || !database.ownsPools {
		return
	}
	if database.worker != nil && database.worker != database.oltp {
		database.worker.Close()
	}
	if database.oltp != nil {
		database.oltp.Close()
		return
	}
	if database.pool != nil {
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
			label: "customer_auto_replenish_settings Sub2 proxy binding",
			query: `SELECT count(*)=4
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_auto_replenish_settings'
				  AND column_name IN (
				    'sub2_proxy_mode', 'sub2_proxy_id',
				    'sub2_proxy_name', 'sub2_proxy_fingerprint'
				  )`,
		},
		{
			label: "customer_auto_replenish_runs.sub2_proxy_id",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_auto_replenish_runs'
				  AND column_name='sub2_proxy_id'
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
			label: "customer_wallets.last_order_sequence",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_wallets' AND column_name='last_order_sequence'
				  AND data_type='bigint' AND is_nullable='NO'
				  AND column_default LIKE '0%'
			)`,
		},
		{
			label: "customer_pickup_orders.order_sequence",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_pickup_orders' AND column_name='order_sequence'
				  AND data_type='bigint' AND is_nullable='NO'
			)`,
		},
		{
			label: "customer_pickup_orders sequence constraint",
			query: `SELECT EXISTS(
				SELECT 1 FROM pg_constraint
				WHERE conrelid='customer_pickup_orders'::regclass
				  AND conname='customer_pickup_orders_sequence_positive'
				  AND convalidated
				  AND pg_get_constraintdef(oid) LIKE '%order_sequence > 0%'
			)`,
		},
		{
			label: "customer_pickup_orders organization sequence index",
			query: `SELECT EXISTS(
				SELECT 1
				FROM pg_index index_row
				JOIN pg_class index_class ON index_class.oid=index_row.indexrelid
				WHERE index_row.indrelid='customer_pickup_orders'::regclass
				  AND index_class.relname='customer_pickup_orders_org_sequence_uq'
				  AND index_row.indisunique
				  AND index_row.indisvalid
				  AND index_row.indisready
				  AND pg_get_indexdef(index_row.indexrelid)
				      LIKE '%(organization_id, order_sequence)%'
			)`,
		},
		{
			label: "customer_pickup_orders sequence trigger",
			query: `SELECT EXISTS(
				SELECT 1 FROM pg_trigger
				WHERE tgrelid='customer_pickup_orders'::regclass
				  AND tgname='customer_pickup_orders_assign_sequence_trg'
				  AND NOT tgisinternal
				  AND tgenabled IN ('O','A')
				  AND (tgtype::integer & 7)=7
				  AND pg_get_triggerdef(oid) LIKE '%customer_pickup_orders_assign_sequence()%'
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
			query: `SELECT count(*)=5
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_hub_connections'
				  AND column_name IN (
				    'account_load_factor', 'import_models_json',
				    'openai_passthrough', 'openai_long_context_billing_enabled',
				    'monitor_interval_seconds'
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
			label: "customer_hub_status_latest forecast JSON",
			query: `SELECT count(*)=2
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_hub_status_latest'
				  AND column_name IN ('usage_json', 'supply_json')
				  AND data_type='jsonb'`,
		},
		{
			label: "hub_workspace_push_leases",
			query: `SELECT to_regclass('hub_workspace_push_leases') IS NOT NULL`,
		},
		{
			label: "supply_product_allocation_leases",
			query: `SELECT to_regclass('supply_product_allocation_leases') IS NOT NULL`,
		},
		{
			label: "supply_product_allocation_waves",
			query: `SELECT to_regclass('supply_product_allocation_waves') IS NOT NULL`,
		},
		{
			label: "supply_account_mutation_leases",
			query: `SELECT to_regclass('supply_account_mutation_leases') IS NOT NULL`,
		},
		{
			label: "hub_status_sampler_lease",
			query: `SELECT to_regclass('hub_status_sampler_lease') IS NOT NULL`,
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
			label: "agent_deduct_idempotency",
			query: `SELECT to_regclass('agent_deduct_idempotency') IS NOT NULL`,
		},
		{
			label: "customer_wallet_ledger deduct kinds",
			query: `SELECT EXISTS(
				SELECT 1
				FROM pg_constraint constraint_record
				JOIN pg_class table_record ON table_record.oid=constraint_record.conrelid
				JOIN pg_namespace namespace_record ON namespace_record.oid=table_record.relnamespace
				WHERE namespace_record.nspname=current_schema()
				  AND table_record.relname='customer_wallet_ledger'
				  AND constraint_record.conname='customer_wallet_ledger_kind_check'
				  AND pg_get_constraintdef(constraint_record.oid) LIKE '%agent_deduct_debit%'
				  AND pg_get_constraintdef(constraint_record.oid) LIKE '%agent_deduct_credit%'
			)`,
		},
		{
			label: "customer_wallet_ledger.reason",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_wallet_ledger' AND column_name='reason'
			)`,
		},
		{
			label: "customer_wallet_ledger.counterparty_uid",
			query: `SELECT EXISTS(
				SELECT 1 FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='customer_wallet_ledger' AND column_name='counterparty_uid'
			)`,
		},
		{
			label: "customer_wallet_ledger reason check",
			query: `SELECT EXISTS(
				SELECT 1
				FROM pg_constraint constraint_record
				JOIN pg_class table_record ON table_record.oid=constraint_record.conrelid
				JOIN pg_namespace namespace_record ON namespace_record.oid=table_record.relnamespace
				WHERE namespace_record.nspname=current_schema()
				  AND table_record.relname='customer_wallet_ledger'
				  AND constraint_record.conname='customer_wallet_ledger_reason_check'
				  AND pg_get_constraintdef(constraint_record.oid) LIKE '%cdk_redeem%'
				  AND pg_get_constraintdef(constraint_record.oid) LIKE '%legacy_unknown%'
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
		{
			label: "customer_sub2_proxy_failovers",
			query: `SELECT to_regclass('customer_sub2_proxy_failovers') IS NOT NULL`,
		},
		{
			label: "customer_sub2_proxy_failovers active index",
			query: `SELECT to_regclass('customer_sub2_proxy_failovers_active_uq') IS NOT NULL`,
		},
		{
			label: "customer_sub2_proxy_failovers due index",
			query: `SELECT to_regclass('customer_sub2_proxy_failovers_due_idx') IS NOT NULL`,
		},
		{
			label: "workspace_supply_suppressions core columns",
			query: `SELECT count(*)=15
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='workspace_supply_suppressions'
				  AND column_name IN (
				    'workspace_id','state','reason_code','reason','source_hub_id',
				    'source_hub_type','source_reference','generation','detected_at',
				    'last_signal_at','cleared_at','cleared_by_identity_id',
				    'cleared_fingerprint','updated_at','version'
				  )`,
		},
		{
			label: "workspace_supply_suppressions key column shapes",
			query: `SELECT count(*)=7
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='workspace_supply_suppressions'
				  AND (
				    (column_name='workspace_id' AND data_type='text' AND is_nullable='NO')
				    OR (column_name='state' AND data_type='text' AND is_nullable='NO')
				    OR (column_name='reason_code' AND data_type='text' AND is_nullable='NO')
				    OR (column_name='generation' AND data_type='bigint' AND is_nullable='NO')
				    OR (column_name='detected_at' AND data_type='timestamp with time zone' AND is_nullable='NO')
				    OR (column_name='last_signal_at' AND data_type='timestamp with time zone' AND is_nullable='NO')
				    OR (column_name='version' AND data_type='bigint' AND is_nullable='NO')
				  )`,
		},
		{
			label: "workspace_hub_cleanup_jobs core columns",
			query: `SELECT count(*)=15
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='workspace_hub_cleanup_jobs'
				  AND column_name IN (
				    'workspace_id','hub_connection_id','suppression_generation','state',
				    'rerun_requested','attempt_count','next_attempt_at','lease_until',
				    'lease_token','last_error','deleted_count','created_at','updated_at',
				    'completed_at','version'
				  )`,
		},
		{
			label: "workspace_hub_cleanup_jobs fencing column shapes",
			query: `SELECT count(*)=5
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name='workspace_hub_cleanup_jobs'
				  AND (
				    (column_name='suppression_generation' AND data_type='bigint' AND is_nullable='NO')
				    OR (column_name='rerun_requested' AND data_type='boolean' AND is_nullable='NO' AND column_default='false')
				    OR (column_name='lease_until' AND data_type='timestamp with time zone' AND is_nullable='YES')
				    OR (column_name='lease_token' AND data_type='uuid' AND is_nullable='YES')
				    OR (column_name='version' AND data_type='bigint' AND is_nullable='NO')
				  )`,
		},
		{
			label: "workspace suppression marker columns",
			query: `SELECT count(*)=4
				FROM information_schema.columns
				WHERE table_schema=current_schema()
				  AND table_name IN ('supply_identities','supply_units')
				  AND (
				    (column_name='workspace_suppression_generation' AND data_type='bigint' AND is_nullable='YES')
				    OR (column_name='workspace_suppression_previous_status' AND data_type='text' AND is_nullable='YES')
				  )`,
		},
		{
			label: "workspace suppression primary and marker constraints",
			query: `SELECT count(*)=4
				FROM pg_constraint constraint_record
				WHERE constraint_record.convalidated
				  AND (
				    (constraint_record.conrelid=to_regclass('workspace_supply_suppressions')
				      AND constraint_record.conname='workspace_supply_suppressions_pkey'
				      AND constraint_record.contype='p')
				    OR (constraint_record.conrelid=to_regclass('workspace_hub_cleanup_jobs')
				      AND constraint_record.conname='workspace_hub_cleanup_jobs_pkey'
				      AND constraint_record.contype='p')
				    OR (constraint_record.conrelid=to_regclass('supply_identities')
				      AND constraint_record.conname='supply_identities_workspace_suppression_check'
				      AND constraint_record.contype='c')
				    OR (constraint_record.conrelid=to_regclass('supply_units')
				      AND constraint_record.conname='supply_units_workspace_suppression_check'
				      AND constraint_record.contype='c')
				  )`,
		},
		{
			label: "workspace suppression state constraints",
			query: `SELECT count(*)=4
				FROM pg_constraint constraint_record
				WHERE constraint_record.conrelid=to_regclass('workspace_supply_suppressions')
				  AND constraint_record.convalidated
				  AND constraint_record.conname IN (
				    'workspace_supply_suppressions_check',
				    'workspace_supply_suppressions_state_check',
				    'workspace_supply_suppressions_reason_code_check',
				    'workspace_supply_suppressions_source_hub_type_check'
				  )`,
		},
		{
			label: "workspace cleanup state constraints",
			query: `SELECT count(*)=5
				FROM pg_constraint constraint_record
				WHERE constraint_record.conrelid=to_regclass('workspace_hub_cleanup_jobs')
				  AND constraint_record.convalidated
				  AND constraint_record.conname IN (
				    'workspace_hub_cleanup_jobs_suppression_generation_check',
				    'workspace_hub_cleanup_jobs_state_check',
				    'workspace_hub_cleanup_jobs_attempt_count_check',
				    'workspace_hub_cleanup_jobs_deleted_count_check',
				    'workspace_hub_cleanup_jobs_version_check'
				  )`,
		},
		{
			label: "workspace cleanup cascade foreign keys",
			query: `SELECT count(*)=2
				FROM pg_constraint constraint_record
				WHERE constraint_record.conrelid=to_regclass('workspace_hub_cleanup_jobs')
				  AND constraint_record.contype='f'
				  AND constraint_record.confdeltype='c'
				  AND constraint_record.conname IN (
				    'workspace_hub_cleanup_jobs_workspace_id_fkey',
				    'workspace_hub_cleanup_jobs_hub_connection_id_fkey'
				  )`,
		},
		{
			label: "workspace suppression guard triggers",
			query: `SELECT count(*)=2
				FROM pg_trigger trigger_record
				JOIN pg_proc function_record ON function_record.oid=trigger_record.tgfoid
				WHERE NOT trigger_record.tgisinternal
				  AND trigger_record.tgenabled IN ('O','A')
				  AND trigger_record.tgtype::integer=23
				  AND (
				    (trigger_record.tgrelid=to_regclass('supply_identities')
				      AND trigger_record.tgname='supply_identities_workspace_suppression_guard'
				      AND function_record.proname='enforce_workspace_identity_suppression')
				    OR (trigger_record.tgrelid=to_regclass('supply_units')
				      AND trigger_record.tgname='supply_units_workspace_suppression_guard'
				      AND function_record.proname='enforce_workspace_unit_suppression')
				  )`,
		},
		{
			label: "workspace suppression partial indexes",
			query: `SELECT count(*)=6
				FROM (VALUES
				  ('workspace_supply_suppressions_active_idx','(last_signal_at, workspace_id)'),
				  ('workspace_hub_cleanup_jobs_due_idx','(next_attempt_at, workspace_id, hub_connection_id)'),
				  ('customer_delivery_warranties_hub_account_workspace_idx','(hub_id, lower(btrim(hub_account_id)))'),
				  ('supply_adapter_operations_hub_reference_success_idx','(hub_id, lower(btrim(external_reference)))'),
				  ('supply_identities_workspace_suppression_idx','(workspace_suppression_generation, workspace_external_id)'),
				  ('supply_units_workspace_suppression_idx','(workspace_suppression_generation, identity_id)')
				) AS expected(index_name,key_shape)
				JOIN pg_class index_class ON index_class.relname=expected.index_name
				JOIN pg_namespace index_namespace ON index_namespace.oid=index_class.relnamespace
				JOIN pg_index index_record ON index_record.indexrelid=index_class.oid
				WHERE index_namespace.nspname=current_schema()
				  AND index_record.indisvalid AND index_record.indisready
				  AND index_record.indpred IS NOT NULL
				  AND position(expected.key_shape in pg_get_indexdef(index_record.indexrelid))>0`,
		},
		{
			label: "workspace cleanup running lease index",
			query: `SELECT EXISTS(
				SELECT 1
				FROM pg_class index_class
				JOIN pg_namespace index_namespace ON index_namespace.oid=index_class.relnamespace
				JOIN pg_index index_record ON index_record.indexrelid=index_class.oid
				WHERE index_namespace.nspname=current_schema()
				  AND index_class.relname='workspace_hub_cleanup_jobs_running_lease_idx'
				  AND index_record.indisvalid AND index_record.indisready
				  AND index_record.indpred IS NOT NULL
				  AND position('(lease_until, workspace_id, hub_connection_id)' in pg_get_indexdef(index_record.indexrelid))>0
				  AND position('running' in pg_get_expr(index_record.indpred,index_record.indrelid))>0
			)`,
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
