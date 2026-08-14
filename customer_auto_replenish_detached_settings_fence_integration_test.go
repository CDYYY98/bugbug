package main

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestDetachedAutoReplenishTransitionsDoNotOverwriteSavedSettings(t *testing.T) {
	transitions := []struct {
		name          string
		saveMode      string
		wantRunState  string
		wantCompleted bool
		apply         func(context.Context, *CustomerRepository, CustomerAutoReplenishRun, time.Time) error
	}{
		{
			name: "retry_after_disable", saveMode: "disabled", wantRunState: "retryable",
			apply: func(ctx context.Context, repository *CustomerRepository, run CustomerAutoReplenishRun, now time.Time) error {
				return repository.retryAutoReplenishRun(ctx, run, "stale detached retry", now)
			},
		},
		{
			name: "block_after_budget_change", saveMode: "budget", wantRunState: "blocked_hub",
			apply: func(ctx context.Context, repository *CustomerRepository, run CustomerAutoReplenishRun, now time.Time) error {
				return repository.blockAutoReplenishHub(ctx, run, "stale detached block", now)
			},
		},
		{
			name: "finish_after_product_change", saveMode: "product", wantRunState: "succeeded", wantCompleted: true,
			apply: func(ctx context.Context, repository *CustomerRepository, run CustomerAutoReplenishRun, now time.Time) error {
				return repository.finishAutoReplenishRun(ctx, run, "succeeded", "stale detached finish", now)
			},
		},
	}

	for _, transition := range transitions {
		t.Run(transition.name, func(t *testing.T) {
			suffix := "detached-fence-" + transition.name
			productCode := "auto-replenish-" + suffix
			database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, suffix, 5000)
			ctx := context.Background()
			settings, run := prepareDetachedAutoReplenishSettingsRun(
				t, database, repository, principal, hub, productCode, now,
			)

			switch transition.saveMode {
			case "disabled":
				settings.Enabled = false
			case "budget":
				settings.MaxBudgetFen += 700
			case "product":
				newProduct := productCode + "-new"
				if _, err := repository.UpsertProduct(ctx, AdminProductInput{
					Code: newProduct, Name: newProduct, FulfillmentKind: supplyFormatSub2,
					PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
				}, now.Add(3*time.Second)); err != nil {
					t.Fatal(err)
				}
				settings.ProductCode = newProduct
			default:
				t.Fatalf("unknown save mode %q", transition.saveMode)
			}
			if _, err := repository.SaveAutoReplenishSettings(
				ctx, principal, settings, now.Add(4*time.Second),
			); err != nil {
				t.Fatal(err)
			}
			before := readDetachedSettingsFenceSnapshot(t, database, principal.OrganizationID)
			if before.Version == run.SettingsVersion {
				t.Fatalf("saved settings version=%d did not advance past detached run generation", before.Version)
			}

			if err := transition.apply(ctx, repository, run, now.Add(5*time.Second)); err != nil {
				t.Fatal(err)
			}
			after := readDetachedSettingsFenceSnapshot(t, database, principal.OrganizationID)
			if after != before {
				t.Fatalf("stale detached transition overwrote saved settings:\nbefore=%+v\nafter=%+v", before, after)
			}

			var runState, runError string
			var completedAt *time.Time
			var runSettingsVersion int64
			if err := database.pool.QueryRow(ctx, `
				SELECT state, last_error, completed_at, settings_version
				FROM customer_auto_replenish_runs
				WHERE id=$1`, run.InternalID).Scan(
				&runState, &runError, &completedAt, &runSettingsVersion,
			); err != nil {
				t.Fatal(err)
			}
			if runState != transition.wantRunState || (completedAt != nil) != transition.wantCompleted {
				t.Fatalf("historical run state=%q completed=%v, want %q/%v", runState, completedAt, transition.wantRunState, transition.wantCompleted)
			}
			if runError == "" {
				t.Fatal("historical run transition did not persist its diagnostic")
			}
			if runSettingsVersion != run.SettingsVersion {
				t.Fatalf("CAS miss changed historical run settings_version=%d, want %d", runSettingsVersion, run.SettingsVersion)
			}
		})
	}
}

func TestDetachedAutoReplenishSettingsCASAdvancesRunGeneration(t *testing.T) {
	const suffix = "detached-fence-current"
	const productCode = "auto-replenish-" + suffix
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, suffix, 5000)
	ctx := context.Background()
	_, run := prepareDetachedAutoReplenishSettingsRun(
		t, database, repository, principal, hub, productCode, now,
	)
	before := readDetachedSettingsFenceSnapshot(t, database, principal.OrganizationID)
	if before.Version != run.SettingsVersion {
		t.Fatalf("prepared settings/run versions=%d/%d, want equal", before.Version, run.SettingsVersion)
	}

	const retryMessage = "current detached retry"
	if err := repository.retryAutoReplenishRun(ctx, run, retryMessage, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	after := readDetachedSettingsFenceSnapshot(t, database, principal.OrganizationID)
	if after.Version != before.Version+1 || after.Trigger != "detached_push_retry" || after.LastError != retryMessage {
		t.Fatalf("detached settings CAS result=%+v, before=%+v", after, before)
	}
	var runState string
	var runSettingsVersion int64
	if err := database.pool.QueryRow(ctx, `
		SELECT state, settings_version
		FROM customer_auto_replenish_runs
		WHERE id=$1`, run.InternalID).Scan(&runState, &runSettingsVersion); err != nil {
		t.Fatal(err)
	}
	if runState != "retryable" || runSettingsVersion != after.Version {
		t.Fatalf("run state/version=%q/%d, want retryable/%d", runState, runSettingsVersion, after.Version)
	}
}

func prepareDetachedAutoReplenishSettingsRun(
	t *testing.T,
	database *SupplyPostgres,
	repository *CustomerRepository,
	principal CustomerPrincipal,
	hub *autoReplenishTestHub,
	productCode string,
	now time.Time,
) (CustomerAutoReplenishSettings, CustomerAutoReplenishRun) {
	t.Helper()
	ctx := context.Background()
	settings := liveAutoReplenishTestSettings(productCode, hub.PublicID, 500)
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, settings, now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	ordering := claimSingleAutoReplenishFencingRun(t, repository, now.Add(time.Second))
	if err := repository.advanceAutoReplenishRun(ctx, ordering, now.Add(time.Second), hub.Client()); err != nil {
		t.Fatal(err)
	}
	command, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET state='retryable',
		    procurement_completed_at=$2,
		    delivered_quantity=1,
		    next_attempt_at=clock_timestamp()-interval '1 second',
		    completed_at=NULL,
		    updated_at=$2
		WHERE id=$1
		  AND pickup_order_public_id IS NOT NULL`,
		ordering.InternalID, now.Add(2*time.Second),
	)
	if err != nil {
		t.Fatal(err)
	}
	if command.RowsAffected() != 1 {
		t.Fatalf("prepared detached run rows=%d, want 1", command.RowsAffected())
	}
	run := claimSingleAutoReplenishFencingRun(t, repository, now.Add(2*time.Second))
	if run.ProcurementCompletedAt == nil || run.PickupOrderID == "" || run.State != "pushing" {
		t.Fatalf("prepared run=%+v, want detached pushing run", run)
	}
	return settings, run
}

type detachedSettingsFenceSnapshot struct {
	Enabled      bool
	ProductCode  string
	HubPublicID  string
	AutoPush     bool
	MaxBudgetFen int64
	PolicyState  string
	Trigger      string
	LastError    string
	LastOrderID  string
	Version      int64
}

func readDetachedSettingsFenceSnapshot(t *testing.T, database *SupplyPostgres, organizationID string) detachedSettingsFenceSnapshot {
	t.Helper()
	var snapshot detachedSettingsFenceSnapshot
	if err := database.pool.QueryRow(context.Background(), `
		SELECT settings.enabled, settings.product_code, COALESCE(hub.public_id, ''),
		       settings.auto_push_enabled, settings.max_budget_fen,
		       settings.policy_state, settings.last_trigger_reason, settings.last_error,
		       COALESCE(settings.last_order_public_id, ''), settings.version
		FROM customer_auto_replenish_settings settings
		LEFT JOIN customer_hub_connections hub ON hub.id=settings.hub_connection_id
		WHERE settings.organization_id=$1`, organizationID).Scan(
		&snapshot.Enabled, &snapshot.ProductCode, &snapshot.HubPublicID,
		&snapshot.AutoPush, &snapshot.MaxBudgetFen, &snapshot.PolicyState,
		&snapshot.Trigger, &snapshot.LastError, &snapshot.LastOrderID,
		&snapshot.Version,
	); err != nil {
		t.Fatal(fmt.Errorf("read detached settings snapshot: %w", err))
	}
	return snapshot
}
