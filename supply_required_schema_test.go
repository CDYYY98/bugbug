package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestHubMonitorGroupMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/044_hub_monitor_group.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"ADD COLUMN IF NOT EXISTS monitor_group_id",
		"ADD COLUMN IF NOT EXISTS monitor_group_name",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 044 missing %q", required)
		}
	}
}

func TestCustomerPickupPushJobsMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/049_customer_pickup_push_jobs.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS customer_pickup_push_jobs",
		"customer_pickup_push_jobs_order_hub_uq",
		"customer_pickup_push_jobs_due_idx",
		"customer_pickup_push_jobs_hub_idx",
		"last_auth_status",
		"'auto_replenish'",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 049 missing %q", required)
		}
	}
}

func TestSub2AccountBindingMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/048_sub2_account_binding.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"hub_sub2_account_id",
		"supply_adapter_operations_hub_sub2_account_idx",
		"customer_hub_credential_repush_state_check",
		"not_found_confirmations",
		"manual_requested",
		"customer_hub_credential_repush_not_found_confirmations_check",
		"'manual_review'",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 048 missing %q", required)
		}
	}
}

func TestAutoReplenishTriggersMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/050_customer_auto_replenish_triggers.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"replenish_minimum",
		"projected_interruption_enabled",
		"interruption_lead_minutes",
		"utilization_trigger_enabled",
		"utilization_threshold_percent",
		"account_load_factor",
		"import_models_json",
		"openai_passthrough",
		"monitor_interval_seconds",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 050 missing %q", required)
		}
	}
}

func TestAgentContactInfoMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/051_agent_contact_info.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"ADD COLUMN IF NOT EXISTS contact_info TEXT NOT NULL DEFAULT ''",
		"customer_organizations_contact_info_len",
		"char_length(contact_info) <= 2000",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 051 missing %q", required)
		}
	}
}

func TestAgentAnnouncementMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/052_agent_announcement.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"ADD COLUMN IF NOT EXISTS announcement TEXT NOT NULL DEFAULT ''",
		"customer_organizations_announcement_len",
		"char_length(announcement) <= 2000",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 052 missing %q", required)
		}
	}
}

func TestRetail401RecoveryProbeMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/053_retail_401_recovery_probe.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS customer_retail_401_probes",
		"'idle', 'suspected_401', 'repairing', 'healthy', 'manual_review'",
		"consecutive_unauthorized",
		"repair_count",
		"next_probe_at",
		"lease_until",
		"lease_token",
		"last_http_status",
		"last_error",
		"customer_retail_401_probes_due_idx",
		"customer_retail_401_probes_lease_idx",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 053 missing %q", required)
		}
	}
	for _, forbidden := range []string{"access_token", "refresh_token", "id_token"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("migration 053 must not persist %q", forbidden)
		}
	}
}

func TestCustomerHubCapacityInsightsMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/054_customer_hub_capacity_insights.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"expired_accounts",
		"expiry_override_accounts",
		"non_normal_accounts",
		"temporarily_unavailable_accounts",
		"unknown_expiry_accounts",
		"expiring_within_24_hours",
		"coverage_until_at",
		"coverage_watermark",
		"coverage_horizon_open_ended",
		"coverage_horizon_unknown",
		"coverage_below_watermark",
		"usage_checked_at",
		"usage_observed_at",
		"usage_window_start",
		"usage_window_end",
		"usage_request_count",
		"usage_token_consumed",
		"customer_hub_status_latest_breakdown_nonnegative_check",
		"customer_hub_status_latest_coverage_horizon_check",
		"customer_hub_status_latest_usage_window_check",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 054 missing %q", required)
		}
	}
	for _, forbidden := range []string{
		"base_url",
		"api_key",
		"admin_password",
		"workspace_id",
		"refresh_token",
		"monitor_group_id",
	} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("migration 054 must not persist %q", forbidden)
		}
	}
}

func TestCustomerOrderHistoryPaginationMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/056_customer_order_history_pagination.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"last_order_sequence",
		"order_sequence",
		"ROW_NUMBER() OVER",
		"PARTITION BY organization_id",
		"customer_pickup_orders_org_sequence_uq",
		"customer_pickup_orders_sequence_positive",
		"customer_pickup_orders_assign_sequence",
		"BEFORE INSERT ON customer_pickup_orders",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 056 missing %q", required)
		}
	}
	if strings.Contains(strings.ToUpper(source), "CREATE INDEX CONCURRENTLY") {
		t.Fatal("migration 056 runs in a transaction and must not use CREATE INDEX CONCURRENTLY")
	}

	validatorPayload, err := os.ReadFile("supply_postgres.go")
	if err != nil {
		t.Fatal(err)
	}
	validator := string(validatorPayload)
	for _, required := range []string{
		"AND convalidated",
		"AND index_row.indisvalid",
		"AND index_row.indisready",
		"AND tgenabled IN ('O','A')",
	} {
		if !strings.Contains(validator, required) {
			t.Fatalf("required schema gate missing %q", required)
		}
	}
}

func TestSub2AutoReplenishProxyMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/057_sub2_auto_replenish_proxy.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"sub2_proxy_mode",
		"sub2_proxy_id",
		"sub2_proxy_name",
		"sub2_proxy_fingerprint",
		"customer_auto_replenish_runs",
		"CHECK (sub2_proxy_id IS NULL OR sub2_proxy_id > 0)",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 057 missing %q", required)
		}
	}
}

func TestSub2ProxyFailoverMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/058_sub2_proxy_failover.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"customer_sub2_proxy_failovers",
		"primary_proxy_id",
		"fallback_mode",
		"failure_count",
		"lease_token",
		"customer_sub2_proxy_failovers_active_uq",
		"customer_sub2_proxy_failovers_due_idx",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 058 missing %q", required)
		}
	}
	for _, forbidden := range []string{"access_token", "refresh_token", "proxy_password", "api_key_cipher"} {
		if strings.Contains(strings.ToLower(source), forbidden) {
			t.Fatalf("migration 058 must not persist %q", forbidden)
		}
	}
}

func TestRequiredSupplyMigrationGateDefinition(t *testing.T) {
	want := []string{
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
	if len(requiredSupplyMigrations) != len(want) {
		t.Fatalf("required migrations=%v want %v", requiredSupplyMigrations, want)
	}
	for index := range want {
		if requiredSupplyMigrations[index] != want[index] {
			t.Fatalf("required migration[%d]=%q want %q", index, requiredSupplyMigrations[index], want[index])
		}
	}
}

func TestWorkspaceSuppressionMigrationContracts(t *testing.T) {
	payload, err := os.ReadFile("migrations/062_workspace_supply_suppression.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS workspace_supply_suppressions",
		"CREATE TABLE IF NOT EXISTS workspace_hub_cleanup_jobs",
		"workspace_supply_suppressions_active_idx",
		"workspace_hub_cleanup_jobs_due_idx",
		"customer_delivery_warranties_hub_account_workspace_idx",
		"supply_adapter_operations_hub_reference_success_idx",
		"workspace_suppression_generation",
		"workspace_suppression_previous_status",
		"supply_identities_workspace_suppression_check",
		"supply_units_workspace_suppression_check",
		"enforce_workspace_identity_suppression",
		"enforce_workspace_unit_suppression",
		"supply_identities_workspace_suppression_guard",
		"supply_units_workspace_suppression_guard",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 062 missing %q", required)
		}
	}
	payload, err = os.ReadFile("migrations/063_workspace_supply_suppression_fencing.sql")
	if err != nil {
		t.Fatal(err)
	}
	source = string(payload)
	for _, required := range []string{
		"ADD COLUMN IF NOT EXISTS rerun_requested BOOLEAN NOT NULL DEFAULT FALSE",
		"workspace_hub_cleanup_jobs_running_lease_idx",
		"WHERE state = 'running'",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 063 missing %q", required)
		}
	}
	payload, err = os.ReadFile("migrations/064_workspace_supply_suppression_trigger_repair.sql")
	if err != nil {
		t.Fatal(err)
	}
	source = string(payload)
	for _, required := range []string{
		"CREATE OR REPLACE FUNCTION enforce_workspace_identity_suppression",
		"CREATE OR REPLACE FUNCTION enforce_workspace_unit_suppression",
		"supply_identities_workspace_suppression_guard",
		"supply_units_workspace_suppression_guard",
		"suppression_state = 'cleared'",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 064 missing %q", required)
		}
	}
}

func TestSupplyAllocationPoolMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/065_supply_allocation_pool.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS supply_product_allocation_leases",
		"CREATE TABLE IF NOT EXISTS supply_product_allocation_waves",
		"customer_pickup_orders_unpinned_org_fulfill_idx",
		"PRIMARY KEY",
		"due_at",
		"lease_until",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 065 missing %q", required)
		}
	}
	if strings.Contains(source, "pg_advisory_lock(") || strings.Contains(source, "pg_try_advisory_lock(") {
		t.Fatal("allocation pool migration must not take session advisory locks")
	}
}

func TestHubOpenAILongContextBillingMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/066_hub_openai_long_context_billing.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"ADD COLUMN IF NOT EXISTS openai_long_context_billing_enabled",
		"BOOLEAN NOT NULL DEFAULT FALSE",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 066 missing %q", required)
		}
	}
	for _, forbidden := range []string{"pg_advisory_lock(", "pg_try_advisory_lock("} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("migration 066 must not take session advisory locks")
		}
	}
}

func TestWalletLedgerReasonMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/067_wallet_ledger_reason.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"ADD COLUMN IF NOT EXISTS reason TEXT NOT NULL DEFAULT 'legacy_unknown'",
		"ADD COLUMN IF NOT EXISTS counterparty_uid BIGINT NULL",
		"customer_wallet_ledger_reason_check",
		"customer_wallet_ledger_wallet_reason_idx",
		"SET reason = 'cdk_redeem' WHERE kind = 'redeem'",
		"SET reason = 'parent_topup' WHERE kind = 'agent_topup_credit'",
		"payer_uid=",
		"agent_topup uid=",
		"open_child (cus_[A-Za-z0-9_-]+)",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 067 missing %q", required)
		}
	}
	if strings.Contains(source, "pg_advisory_lock(") || strings.Contains(source, "pg_try_advisory_lock(") {
		t.Fatal("migration 067 must not take session advisory locks")
	}
}

func TestForceHubUpdateExistingOffMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/068_force_hub_update_existing_off.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"SET update_existing = FALSE",
		"ALTER COLUMN update_existing SET DEFAULT FALSE",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 068 missing %q", required)
		}
	}
	if strings.Contains(source, "pg_advisory_lock(") || strings.Contains(source, "pg_try_advisory_lock(") {
		t.Fatal("migration 068 must not take session advisory locks")
	}
}

func TestCustomerHubForecastMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/060_customer_hub_forecast.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"customer_hub_status_latest",
		"usage_json JSONB",
		"supply_json JSONB",
		"projection_checked_at TIMESTAMPTZ",
		"ADD COLUMN IF NOT EXISTS",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 060 missing %q", required)
		}
	}
	for _, forbidden := range []string{
		"base_url", "api_key", "api_key_cipher", "admin_password",
		"workspace_id", "refresh_token", "raw_response", "email",
	} {
		if strings.Contains(strings.ToLower(source), forbidden) {
			t.Fatalf("migration 060 must not persist %q", forbidden)
		}
	}
}

func TestCustomerHubStatusMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/047_customer_hub_status.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"customer_hub_status_latest",
		"schedulable_accounts",
		"configured_capacity",
		"error_code TEXT NOT NULL",
		"ON DELETE CASCADE",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 047 missing %q", required)
		}
	}
	for _, forbidden := range []string{"base_url", "api_key", "admin_password", "workspace_id", "refresh_token"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("migration 047 must not persist %q", forbidden)
		}
	}
}

func TestCustomerOrderAftercareMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/042_customer_order_aftercare.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"customer_pickup_order_aftercare_events",
		"'401_detected'",
		"'reauth_succeeded'",
		"'repush_succeeded'",
		"UNIQUE (event_kind, source_key)",
		"supply_adapter_operations_item_hub_idx",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 042 missing %q", required)
		}
	}
}

func TestHubAccountPriorityMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/043_hub_account_priority.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"customer_hub_connections",
		"account_priority",
		"DEFAULT 0",
		"account_priority >= 0",
		"account_priority <= 1000",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 043 missing %q", required)
		}
	}
}

func TestCustomerCredentialRecoveryMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/045_customer_credential_recoveries.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"customer_delivery_recoveries",
		"customer_delivery_recovery_tickets",
		"source_revision_id",
		"target_revision_id",
		"source_credential_fingerprint",
		"target_credential_fingerprint",
		"credential_version >= 2",
		"UNIQUE (delivery_item_id, credential_version)",
		"'repairing', 'claimable', 'claimed', 'resolved'",
		"'manual_review', 'expired', 'superseded'",
		"claim_idempotency_key_sha256",
		"claim_response_sha256",
		"claim_replay_until",
		"token_sha256 TEXT NOT NULL UNIQUE",
		"expires_at <= created_at + INTERVAL '1 hour'",
		"consumed_at",
		"consumed_idempotency_key_sha256",
		"customer_delivery_recoveries_one_active_item_uq",
		"WHERE state IN ('repairing', 'claimable')",
		"customer_delivery_recoveries_org_detected_idx",
		"(organization_id, detected_at DESC, id DESC)",
		"customer_delivery_recoveries_org_idempotency_uq",
		"WHERE claim_idempotency_key_sha256 IS NOT NULL",
		"customer_delivery_recovery_tickets_expiry_idx",
		"(expires_at, recovery_id)",
		"customer_delivery_recovery_tickets_one_consumed_uq",
		"WHERE consumed_at IS NOT NULL",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 045 missing %q", required)
		}
	}
	for _, forbidden := range []string{
		"token_plaintext",
		"access_token TEXT",
		"refresh_token TEXT",
	} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("migration 045 must not persist credential material %q", forbidden)
		}
	}
}

func TestParallelDeliveryMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/032_parallel_delivery.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"ADD COLUMN IF NOT EXISTS lease_until",
		"ADD COLUMN IF NOT EXISTS next_attempt_at",
		"ADD COLUMN IF NOT EXISTS operator_version",
		"ADD COLUMN IF NOT EXISTS wave_ordinal",
		"ADD COLUMN IF NOT EXISTS identity_id_snapshot",
		"ADD COLUMN IF NOT EXISTS account_sha256",
		"supply_delivery_batches_one_active_order_uq",
		"state IN ('reserved', 'preparing', 'retryable')",
		"supply_delivery_batches_due_idx",
		"ON supply_delivery_batches (next_attempt_at, created_at)",
		"'planned', 'allocating', 'rendering', 'delivering'",
		"'planned', 'allocated', 'rendered'",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 032 missing %q", required)
		}
	}
}

func TestAutoReplenishRecoveryMigrationContract(t *testing.T) {
	payload, err := os.ReadFile("migrations/041_auto_replenish_recovery_hardening.sql")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"customer_auto_replenish_settings_replenish_limit_check",
		"customer_auto_replenish_settings_schedule_quantity_check",
		"customer_auto_replenish_settings_target_watermark_check",
		"customer_pickup_orders_quantity_check",
		"replenish_limit >= 1 AND replenish_limit <= 3000",
		"schedule_quantity >= 1 AND schedule_quantity <= 3000",
		"target_watermark >= 1 AND target_watermark <= 3000",
		"quantity > 0 AND quantity <= 3000",
		"supply_adapter_operations_hub_item_import_idx",
		"supply_delivery_batches_commerce_order_idx",
		"customer_auto_replenish_runs_balance_blocked_idx",
		"schedule_debit_quantity",
		"schedule_restored_quantity",
		"customer_auto_replenish_runs_schedule_debit_check",
		"customer_auto_replenish_runs_schedule_restored_check",
		"latest_legacy_schedule_cycle",
		"legacy_schedule_debits",
		"settings.schedule_quantity-settings.schedule_remaining_quantity",
		"settings.next_schedule_at > settings.updated_at",
		"settings.next_schedule_at > clock_timestamp()",
		"settings.version=legacy.settings_version",
		"settings.last_order_public_id=legacy.pickup_order_public_id",
		"operation.state='cancelled'",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 041 missing %q", required)
		}
	}
	for _, fence := range []string{
		"settings.next_schedule_at IS NOT NULL",
		"settings.next_schedule_at > settings.updated_at",
		"settings.next_schedule_at > clock_timestamp()",
	} {
		if strings.Count(source, fence) < 2 {
			t.Fatalf("migration 041 must repeat final update fence %q", fence)
		}
	}
}

func TestRequiredSupplySchemaErrorIsSafeAndActionable(t *testing.T) {
	err := &RequiredSupplySchemaError{Missing: []string{
		"migration 030_agent_rate_revaluation.sql",
		"customer_redeem_batches.issuer_rate_snapshot",
	}}
	message := err.Error()
	for _, required := range []string{
		"030_agent_rate_revaluation.sql",
		"issuer_rate_snapshot",
		"CODEXFLOW_APPLY_MIGRATIONS=1",
		"-migrate-only",
	} {
		if !strings.Contains(message, required) {
			t.Fatalf("schema error missing %q: %q", required, message)
		}
	}
	for _, secret := range []string{"postgres://", "password=", "host=", "user="} {
		if strings.Contains(strings.ToLower(message), secret) {
			t.Fatalf("schema error leaked connection detail %q: %q", secret, message)
		}
	}

	var typed *RequiredSupplySchemaError
	if err := (*SupplyPostgres)(nil).ValidateRequiredSchema(context.Background()); !errors.As(err, &typed) || !typed.ValidationFailed {
		t.Fatalf("nil database error=%v want validation failure", err)
	}
}

func TestMainRequiredSchemaGatePrecedesAgentFlag(t *testing.T) {
	payload, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	applyMigrations := strings.Index(source, "supplyDatabase.ApplyMigrations")
	requiredGate := strings.Index(source, "supplyDatabase.ValidateRequiredSchema")
	agentGate := strings.Index(source, "if agentSystemEnabled()")
	migrateOnlyReturn := strings.LastIndex(source, "if *migrateOnly {")
	if applyMigrations < 0 || requiredGate < 0 || agentGate < 0 || migrateOnlyReturn < 0 ||
		applyMigrations > requiredGate || requiredGate > agentGate || requiredGate > migrateOnlyReturn {
		t.Fatalf("main must apply migrations, validate required schema, then run optional agent checks or migrate-only exit")
	}
}

func TestRequiredSupplySchemaGatePostgres(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEXFLOW_AGENT_V1", "0")
	if err := database.ValidateRequiredSchema(ctx); err != nil {
		t.Fatalf("required schema must validate with agent flag disabled: %v", err)
	}

	for _, migration := range requiredSupplyMigrations {
		t.Run(migration, func(t *testing.T) {
			tx, err := database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `DELETE FROM supply_schema_migrations WHERE name=$1`, migration); err != nil {
				t.Fatal(err)
			}
			err = validateRequiredSchema(ctx, tx)
			var schemaErr *RequiredSupplySchemaError
			if !errors.As(err, &schemaErr) {
				t.Fatalf("missing %s error=%v want RequiredSupplySchemaError", migration, err)
			}
			if !strings.Contains(schemaErr.Error(), migration) {
				t.Fatalf("missing migration diagnostic=%q want %q", schemaErr.Error(), migration)
			}
		})
	}

	t.Run("missing key column", func(t *testing.T) {
		tx, err := database.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `
			ALTER TABLE customer_products RENAME COLUMN version TO version_schema_gate_test`); err != nil {
			t.Fatal(err)
		}
		err = validateRequiredSchema(ctx, tx)
		var schemaErr *RequiredSupplySchemaError
		if !errors.As(err, &schemaErr) {
			t.Fatalf("missing version error=%v want RequiredSupplySchemaError", err)
		}
		if !strings.Contains(schemaErr.Error(), "customer_products.version") {
			t.Fatalf("missing column diagnostic=%q", schemaErr.Error())
		}
	})

	structuralChecks := []struct {
		name    string
		alter   string
		missing string
	}{
		{
			name:    "recorded migrations with missing suppression column",
			alter:   `ALTER TABLE workspace_supply_suppressions RENAME COLUMN generation TO generation_schema_gate_test`,
			missing: "workspace_supply_suppressions core columns",
		},
		{
			name:    "recorded migrations with disabled suppression trigger",
			alter:   `ALTER TABLE supply_units DISABLE TRIGGER supply_units_workspace_suppression_guard`,
			missing: "workspace suppression guard triggers",
		},
		{
			name:    "recorded migrations with missing running lease index",
			alter:   `DROP INDEX workspace_hub_cleanup_jobs_running_lease_idx`,
			missing: "workspace cleanup running lease index",
		},
		{
			name:    "recorded migrations with missing marker constraint",
			alter:   `ALTER TABLE supply_units DROP CONSTRAINT supply_units_workspace_suppression_check`,
			missing: "workspace suppression primary and marker constraints",
		},
	}
	for _, check := range structuralChecks {
		check := check
		t.Run(check.name, func(t *testing.T) {
			tx, err := database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, check.alter); err != nil {
				t.Fatal(err)
			}
			err = validateRequiredSchema(ctx, tx)
			var schemaErr *RequiredSupplySchemaError
			if !errors.As(err, &schemaErr) {
				t.Fatalf("structural drift error=%v want RequiredSupplySchemaError", err)
			}
			if !strings.Contains(schemaErr.Error(), check.missing) {
				t.Fatalf("structural drift diagnostic=%q want %q", schemaErr.Error(), check.missing)
			}
		})
	}
}
