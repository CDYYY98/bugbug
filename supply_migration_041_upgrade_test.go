package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestMigration041BackfillsLegacyScheduleDebitForCancellation(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "migration-041-schedule", 5000)
	ctx := context.Background()
	productCode := "auto-replenish-migration-041-schedule"
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 1500)
	settings.TriggerMode = ""
	settings.ReplenishOnETA = true
	settings.ReplenishOnSchedule = true
	settings.LowWatermark = 0
	settings.TargetWatermark = 3
	settings.ScheduleIntervalMinutes = 40
	settings.ScheduleQuantity = 1
	settings.ReplenishLimit = 3
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
	if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
		t.Fatal(err)
	}

	var orderPublicID string
	var cycleStarted time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT pickup_order_public_id, schedule_cycle_started_at
		FROM customer_auto_replenish_runs
		WHERE organization_id=$1`, principal.OrganizationID).Scan(
		&orderPublicID, &cycleStarted,
	); err != nil {
		t.Fatal(err)
	}
	for index := range 3 {
		seedRealSub2Inventory(
			t, database, repository.store, productCode,
			fmt.Sprintf("41000000-0000-4000-8000-%012d", index+1),
			fmt.Sprintf("migration-041-%d@example.test", index+1),
			3600, now.Add(2*time.Second),
		)
	}
	if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
		t.Fatalf("automatic pickup progressed=%d err=%v", progressed, err)
	}
	order, err := repository.PickupOrder(ctx, principal, orderPublicID)
	if err != nil {
		t.Fatal(err)
	}
	if order.State != "completed" || order.DeliveredQuantity != 3 {
		t.Fatalf("pickup state=%q delivered=%d, want completed/3", order.State, order.DeliveredQuantity)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	claimed, err := repository.claimDueAutoReplenishRuns(ctx, now.Add(4*time.Second), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed runs=%d, want 1", len(claimed))
	}
	if _, err := repository.completeAutoReplenishProcurement(ctx, claimed[0], order); err != nil {
		t.Fatal(err)
	}
	assertScheduleDebitState(t, database, principal.OrganizationID, cycleStarted, 0, 1, 0)

	// Recreate the exact pre-041 state: the old executor had debited the one-seat
	// schedule, cleared the fulfilled cycle, and had no per-run debit columns.
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_settings
		SET schedule_cycle_started_at=NULL,
		    schedule_remaining_quantity=0
		WHERE organization_id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	// A non-schedule save advances the settings generation but preserves the
	// future planned slot. Migration 041 must still recover this legacy debit.
	settings.MaxBudgetFen += 500
	saved, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if saved.ScheduleCycleStartedAt != nil || saved.ScheduleRemaining != 0 {
		t.Fatalf(
			"budget-only save cycle=%v remaining=%d, want nil/0",
			saved.ScheduleCycleStartedAt, saved.ScheduleRemaining,
		)
	}
	if saved.NextScheduleAt == nil || !saved.NextScheduleAt.After(saved.UpdatedAt) {
		t.Fatalf(
			"budget-only save next_schedule/updated_at=%v/%s, want preserved future slot",
			saved.NextScheduleAt, saved.UpdatedAt,
		)
	}
	if saved.LastOrderID != orderPublicID || saved.LastTriggerReason != "settings_saved_live" {
		t.Fatalf(
			"budget-only save last_order/reason=%q/%q, want %q/settings_saved_live",
			saved.LastOrderID, saved.LastTriggerReason, orderPublicID,
		)
	}
	resetMigration041SchemaToPreUpgrade(t, database)
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatalf("upgrade through migration 041: %v", err)
	}
	assertScheduleDebitState(t, database, principal.OrganizationID, cycleStarted, 0, 1, 0)

	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hub.PublicID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := database.pool.Query(ctx, `
		SELECT item.id::text
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id=item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		WHERE pickup.public_id=$1
		  AND item.state='delivered'
		ORDER BY item.ordinal`, orderPublicID)
	if err != nil {
		t.Fatal(err)
	}
	itemIDs := make([]string, 0, 3)
	for rows.Next() {
		var itemID string
		if err := rows.Scan(&itemID); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		itemIDs = append(itemIDs, itemID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if len(itemIDs) != 3 {
		t.Fatalf("delivered items=%d, want 3", len(itemIDs))
	}
	for index, itemID := range itemIDs {
		operationID, err := newSupplyID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO supply_adapter_operations(
				id, hub_id, delivery_item_id, operation, idempotency_key,
				request_digest, state, attempt, result_redacted, created_at, updated_at
			) VALUES ($1,$2::uuid,$3::uuid,'import',$4,$5,'cancelled',1,'{}'::jsonb,$6,$6)`,
			operationID, config.InternalID, itemID,
			fmt.Sprintf("migration-041-cancel-%d", index+1),
			sha256Hex([]byte(fmt.Sprintf("migration-041-cancel-digest-%d", index+1))),
			now.Add(time.Duration(5+index)*time.Second),
		); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreScheduleDeficitForCancelledItems(
		ctx, tx, itemIDs, "migration_041_upgrade_cancelled",
	); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertScheduleDebitState(t, database, principal.OrganizationID, cycleStarted, 1, 1, 1)

	// Operational retries or a repaired migration ledger must not erase the
	// restored marker or add the same historical deficit twice.
	if _, err := database.pool.Exec(ctx, `
		DELETE FROM supply_schema_migrations
		WHERE name='041_auto_replenish_recovery_hardening.sql'`); err != nil {
		t.Fatal(err)
	}
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatalf("idempotent migration 041 rerun: %v", err)
	}
	assertScheduleDebitState(t, database, principal.OrganizationID, cycleStarted, 1, 1, 1)
}

func TestMigration041DoesNotReattachLegacyCycleAfterScheduleSettingsReset(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*CustomerAutoReplenishSettings)
	}{
		{
			name: "schedule_quantity",
			mutate: func(settings *CustomerAutoReplenishSettings) {
				settings.ScheduleQuantity = 2
			},
		},
		{
			name: "schedule_interval",
			mutate: func(settings *CustomerAutoReplenishSettings) {
				settings.ScheduleIntervalMinutes = 45
			},
		},
	}

	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			suffix := "migration-041-reset-" + test.name
			database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, suffix, 5000)
			ctx := context.Background()
			productCode := "auto-replenish-" + suffix
			settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 1500)
			settings.TriggerMode = ""
			settings.ReplenishOnETA = true
			settings.ReplenishOnSchedule = true
			settings.LowWatermark = 0
			settings.TargetWatermark = 1
			settings.ScheduleIntervalMinutes = 40
			settings.ScheduleQuantity = 1
			settings.ReplenishLimit = 3
			if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
				t.Fatal(err)
			}
			forceAutoReplenishScheduleDue(t, database, principal.OrganizationID, now)
			if _, err := repository.ProcessAutoReplenishRound(ctx, now.Add(time.Second), 50, hub.Client()); err != nil {
				t.Fatal(err)
			}

			var orderPublicID string
			var legacyCycle time.Time
			if err := database.pool.QueryRow(ctx, `
				SELECT pickup_order_public_id, schedule_cycle_started_at
				FROM customer_auto_replenish_runs
				WHERE organization_id=$1`, principal.OrganizationID).Scan(
				&orderPublicID, &legacyCycle,
			); err != nil {
				t.Fatal(err)
			}
			seedRealSub2Inventory(
				t, database, repository.store, productCode,
				fmt.Sprintf("42000000-0000-4000-8000-%012d", index+1),
				fmt.Sprintf("migration-041-reset-%d@example.test", index+1),
				3600, now.Add(2*time.Second),
			)
			if progressed, err := repository.ProcessAutomaticPickupRound(ctx, now.Add(3*time.Second), 50); err != nil || progressed != 1 {
				t.Fatalf("automatic pickup progressed=%d err=%v", progressed, err)
			}
			order, err := repository.PickupOrder(ctx, principal, orderPublicID)
			if err != nil {
				t.Fatal(err)
			}
			if order.State != "completed" || order.DeliveredQuantity != 1 {
				t.Fatalf("pickup state=%q delivered=%d, want completed/1", order.State, order.DeliveredQuantity)
			}
			if _, err := database.pool.Exec(ctx, `
				UPDATE customer_auto_replenish_runs
				SET next_attempt_at=clock_timestamp()-interval '1 second'
				WHERE organization_id=$1`, principal.OrganizationID); err != nil {
				t.Fatal(err)
			}
			claimed, err := repository.claimDueAutoReplenishRuns(ctx, now.Add(4*time.Second), 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(claimed) != 1 {
				t.Fatalf("claimed runs=%d, want 1", len(claimed))
			}
			if _, err := repository.completeAutoReplenishProcurement(ctx, claimed[0], order); err != nil {
				t.Fatal(err)
			}

			test.mutate(&settings)
			resetAt := time.Now().UTC().Add(-time.Second)
			saved, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, resetAt)
			if err != nil {
				t.Fatal(err)
			}
			if saved.ScheduleCycleStartedAt != nil || saved.ScheduleRemaining != 0 {
				t.Fatalf(
					"saved reset cycle=%v remaining=%d, want nil/0",
					saved.ScheduleCycleStartedAt, saved.ScheduleRemaining,
				)
			}
			interval := time.Duration(saved.ScheduleIntervalMinutes) * time.Minute
			if saved.NextScheduleAt == nil || !saved.NextScheduleAt.After(saved.UpdatedAt) ||
				saved.NextScheduleAt.Sub(saved.UpdatedAt) < interval-time.Second ||
				saved.NextScheduleAt.Sub(saved.UpdatedAt) > interval+time.Second {
				t.Fatalf(
					"saved reset next_schedule/updated_at=%v/%s, want one full %s interval",
					saved.NextScheduleAt, saved.UpdatedAt, interval,
				)
			}
			if saved.LastOrderID != orderPublicID || saved.LastTriggerReason != "settings_saved_live" {
				t.Fatalf(
					"saved reset last_order/reason=%q/%q, want %q/settings_saved_live",
					saved.LastOrderID, saved.LastTriggerReason, orderPublicID,
				)
			}

			resetMigration041SchemaToPreUpgrade(t, database)
			if err := database.ApplyMigrations(ctx); err != nil {
				t.Fatalf("upgrade through migration 041 after settings reset: %v", err)
			}

			var migratedCycle *time.Time
			var remaining, debit, restored int
			var lastOrderID, reason string
			if err := database.pool.QueryRow(ctx, `
				SELECT settings.schedule_cycle_started_at,
				       settings.schedule_remaining_quantity,
				       COALESCE(settings.last_order_public_id, ''),
				       settings.last_trigger_reason,
				       run.schedule_debit_quantity,
				       run.schedule_restored_quantity
				FROM customer_auto_replenish_settings settings
				JOIN customer_auto_replenish_runs run
				  ON run.organization_id=settings.organization_id
				WHERE settings.organization_id=$1`, principal.OrganizationID).Scan(
				&migratedCycle, &remaining, &lastOrderID, &reason, &debit, &restored,
			); err != nil {
				t.Fatal(err)
			}
			if migratedCycle != nil || remaining != 0 || debit != 0 || restored != 0 {
				t.Fatalf(
					"migration reattached reset cycle=%v remaining/debit/restored=%d/%d/%d; legacy cycle was %s",
					migratedCycle, remaining, debit, restored, legacyCycle,
				)
			}
			if lastOrderID != orderPublicID || reason != "settings_saved_live" {
				t.Fatalf(
					"migration changed reset generation last_order/reason=%q/%q, want %q/settings_saved_live",
					lastOrderID, reason, orderPublicID,
				)
			}
		})
	}
}

func resetMigration041SchemaToPreUpgrade(t *testing.T, database *SupplyPostgres) {
	t.Helper()
	if _, err := database.pool.Exec(context.Background(), `
		ALTER TABLE customer_auto_replenish_runs
		  DROP CONSTRAINT IF EXISTS customer_auto_replenish_runs_schedule_restored_check;
		ALTER TABLE customer_auto_replenish_runs
		  DROP CONSTRAINT IF EXISTS customer_auto_replenish_runs_schedule_debit_check;
		ALTER TABLE customer_auto_replenish_runs
		  DROP COLUMN schedule_restored_quantity;
		ALTER TABLE customer_auto_replenish_runs
		  DROP COLUMN schedule_debit_quantity;
		DELETE FROM supply_schema_migrations
		WHERE name='041_auto_replenish_recovery_hardening.sql'`); err != nil {
		t.Fatal(err)
	}
}
