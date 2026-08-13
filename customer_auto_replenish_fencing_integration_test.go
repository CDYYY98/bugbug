package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestAutoReplenishReclaimAdvancesRunVersion(t *testing.T) {
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "fence-claim", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings("auto-replenish-fence-claim", hub.PublicID, 500), now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, "auto-replenish-fence-claim", now)

	first := claimSingleAutoReplenishFencingRun(t, repository, now.Add(time.Second))
	expireAutoReplenishFencingLease(t, database, first.InternalID)
	second := claimSingleAutoReplenishFencingRun(t, repository, now.Add(time.Second+autoReplenishWorkerLease()))
	if first.RunVersion != 1 || second.RunVersion != 2 {
		t.Fatalf("claim versions first=%d second=%d, want 1/2", first.RunVersion, second.RunVersion)
	}
	if first.InternalID != second.InternalID {
		t.Fatalf("reclaim selected run %q, want %q", second.InternalID, first.InternalID)
	}
}

func TestStaleAutoReplenishLeaseCannotUpdateRunOrSettings(t *testing.T) {
	transitions := []struct {
		name string
		run  func(context.Context, *CustomerRepository, CustomerAutoReplenishRun, time.Time) error
	}{
		{
			name: "retry",
			run: func(ctx context.Context, repository *CustomerRepository, run CustomerAutoReplenishRun, now time.Time) error {
				return repository.retryAutoReplenishRun(ctx, run, "stale retry", now)
			},
		},
		{
			name: "block",
			run: func(ctx context.Context, repository *CustomerRepository, run CustomerAutoReplenishRun, now time.Time) error {
				return repository.blockAutoReplenishHub(ctx, run, "stale block", now)
			},
		},
		{
			name: "finish",
			run: func(ctx context.Context, repository *CustomerRepository, run CustomerAutoReplenishRun, now time.Time) error {
				return repository.finishAutoReplenishRun(ctx, run, "succeeded", "stale finish", now)
			},
		},
	}
	for _, transition := range transitions {
		t.Run(transition.name, func(t *testing.T) {
			suffix := "fence-" + transition.name
			productCode := "auto-replenish-" + suffix
			database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, suffix, 5000)
			ctx := context.Background()
			if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings(productCode, hub.PublicID, 500), now); err != nil {
				t.Fatal(err)
			}
			insertAutoReplenishFencingRun(t, database, principal, productCode, now)

			stale := claimSingleAutoReplenishFencingRun(t, repository, now.Add(time.Second))
			expireAutoReplenishFencingLease(t, database, stale.InternalID)
			current := claimSingleAutoReplenishFencingRun(t, repository, now.Add(time.Second+autoReplenishWorkerLease()))
			before := readAutoReplenishFencingState(t, database, principal.OrganizationID, current.InternalID)

			err := transition.run(ctx, repository, stale, now.Add(time.Second+autoReplenishWorkerLease()))
			if !errors.Is(err, ErrAutoReplenishLeaseLost) {
				t.Fatalf("stale transition error=%v, want ErrAutoReplenishLeaseLost", err)
			}
			after := readAutoReplenishFencingState(t, database, principal.OrganizationID, current.InternalID)
			if after != before {
				t.Fatalf("stale transition changed run/settings: before=%+v after=%+v", before, after)
			}
		})
	}
}

func TestStaleAutoReplenishOrderingLeaseCannotPublishOrderToRunOrSettings(t *testing.T) {
	const productCode = "auto-replenish-fence-ordering"
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "fence-ordering", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(ctx, principal, liveAutoReplenishTestSettings(productCode, hub.PublicID, 500), now); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)

	stale := claimSingleAutoReplenishFencingRun(t, repository, now.Add(time.Second))
	expireAutoReplenishFencingLease(t, database, stale.InternalID)
	current := claimSingleAutoReplenishFencingRun(t, repository, now.Add(time.Second+autoReplenishWorkerLease()))
	before := readAutoReplenishFencingState(t, database, principal.OrganizationID, current.InternalID)

	err := repository.advanceAutoReplenishRun(ctx, stale, now.Add(time.Second+autoReplenishWorkerLease()), hub.Client())
	if !errors.Is(err, ErrAutoReplenishLeaseLost) {
		t.Fatalf("stale ordering transition error=%v, want ErrAutoReplenishLeaseLost", err)
	}
	after := readAutoReplenishFencingState(t, database, principal.OrganizationID, current.InternalID)
	if after != before {
		t.Fatalf("stale ordering transition changed run/settings: before=%+v after=%+v", before, after)
	}
	var orphanOrders int
	if err := database.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM customer_pickup_orders
		WHERE organization_id=$1 AND source=$2`,
		principal.OrganizationID, pickupSourceAutoReplenish).Scan(&orphanOrders); err != nil {
		t.Fatal(err)
	}
	if orphanOrders != 0 {
		t.Fatalf("stale ordering worker created %d pickup orders", orphanOrders)
	}
}

func TestAutoReplenishRetryScheduleUsesDatabaseClock(t *testing.T) {
	const productCode = "auto-replenish-fence-clock"
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "fence-clock", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(
		ctx, principal, liveAutoReplenishTestSettings(productCode, hub.PublicID, 500), now,
	); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	run := claimSingleAutoReplenishFencingRun(t, repository, now)
	if err := repository.retryAutoReplenishRun(
		ctx, run, "clock skew test", now.Add(-24*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	var scheduledInFuture bool
	if err := database.pool.QueryRow(ctx, `
		SELECT next_attempt_at > clock_timestamp()
		FROM customer_auto_replenish_runs
		WHERE id=$1`, run.InternalID).Scan(&scheduledInFuture); err != nil {
		t.Fatal(err)
	}
	if !scheduledInFuture {
		t.Fatal("retry schedule followed stale application clock")
	}
	runs, err := repository.claimDueAutoReplenishRuns(ctx, now.Add(24*time.Hour), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("database-future retry was reclaimed early: %#v", runs)
	}
}

func TestStalePushingHealerFencesPreviousWorker(t *testing.T) {
	const productCode = "auto-replenish-fence-pushing-healer"
	database, repository, principal, hub, now := setupAutoReplenishIntegrationTest(t, "fence-pushing-healer", 5000)
	ctx := context.Background()
	if _, err := repository.SaveAutoReplenishSettings(
		ctx, principal, liveAutoReplenishTestSettings(productCode, hub.PublicID, 500), now,
	); err != nil {
		t.Fatal(err)
	}
	insertAutoReplenishFencingRun(t, database, principal, productCode, now)
	stale := claimSingleAutoReplenishFencingRun(t, repository, now)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_auto_replenish_runs
		SET state='pushing',
		    updated_at=clock_timestamp()-($2::double precision * interval '1 second'),
		    next_attempt_at=clock_timestamp()+interval '1 hour'
		WHERE id=$1`, stale.InternalID, (autoReplenishWorkerLease() + time.Minute).Seconds()); err != nil {
		t.Fatal(err)
	}
	if err := repository.healStaleAutoReplenishPushing(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	var runVersion int64
	var due bool
	var lastError string
	if err := database.pool.QueryRow(ctx, `
		SELECT run_version, next_attempt_at <= clock_timestamp(), last_error
		FROM customer_auto_replenish_runs
		WHERE id=$1`, stale.InternalID).Scan(&runVersion, &due, &lastError); err != nil {
		t.Fatal(err)
	}
	if runVersion != stale.RunVersion+1 || !due || lastError != "pushing lease expired" {
		t.Fatalf("healed version=%d due=%t error=%q, want version=%d due=true", runVersion, due, lastError, stale.RunVersion+1)
	}
	if err := repository.retryAutoReplenishRun(ctx, stale, "stale pushing worker", now); !errors.Is(err, ErrAutoReplenishLeaseLost) {
		t.Fatalf("stale pushing worker error=%v, want ErrAutoReplenishLeaseLost", err)
	}
}

type autoReplenishFencingState struct {
	RunState        string
	RunVersion      int64
	RunError        string
	PolicyState     string
	PolicyReason    string
	SettingsError   string
	SettingsVersion int64
}

func insertAutoReplenishFencingRun(t *testing.T, database *SupplyPostgres, principal CustomerPrincipal, productCode string, now time.Time) {
	t.Helper()
	id, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	publicSeed, err := newCustomerPublicID()
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.pool.Exec(context.Background(), `
		INSERT INTO customer_auto_replenish_runs(
			id, public_id, organization_id, settings_version, hub_connection_id,
			product_code, trigger_reason, idempotency_key_sha256, hub_available_before,
			requested_quantity, quoted_total_fen, max_budget_fen, auto_push_enabled,
			state, next_attempt_at, created_at, updated_at
		)
		SELECT $1,$2,$3,settings.version,hub.id,$4,'fencing_test',$5,0,
		       1,500,500,TRUE,'queued',$6,$6,$6
		FROM customer_auto_replenish_settings settings
		JOIN customer_hub_connections hub ON hub.id=settings.hub_connection_id
		WHERE settings.organization_id=$3`,
		id, "ar_"+publicSeed[4:], principal.OrganizationID, productCode,
		sha256Hex([]byte(fmt.Sprintf("fencing:%s", id))), now)
	if err != nil {
		t.Fatal(err)
	}
}

func claimSingleAutoReplenishFencingRun(t *testing.T, repository *CustomerRepository, now time.Time) CustomerAutoReplenishRun {
	t.Helper()
	runs, err := repository.claimDueAutoReplenishRuns(context.Background(), now, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("claimed runs=%d, want 1", len(runs))
	}
	return runs[0]
}

func expireAutoReplenishFencingLease(t *testing.T, database *SupplyPostgres, runID string) {
	t.Helper()
	if _, err := database.pool.Exec(context.Background(), `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp()-interval '1 second'
		WHERE id=$1`, runID); err != nil {
		t.Fatal(err)
	}
}

func readAutoReplenishFencingState(t *testing.T, database *SupplyPostgres, organizationID, runID string) autoReplenishFencingState {
	t.Helper()
	var state autoReplenishFencingState
	err := database.pool.QueryRow(context.Background(), `
		SELECT run.state, run.run_version, run.last_error,
		       settings.policy_state, settings.last_trigger_reason,
		       settings.last_error, settings.version
		FROM customer_auto_replenish_runs run
		JOIN customer_auto_replenish_settings settings
		  ON settings.organization_id=run.organization_id
		WHERE run.organization_id=$1 AND run.id=$2`,
		organizationID, runID,
	).Scan(
		&state.RunState, &state.RunVersion, &state.RunError,
		&state.PolicyState, &state.PolicyReason, &state.SettingsError,
		&state.SettingsVersion,
	)
	if err != nil {
		t.Fatal(err)
	}
	return state
}
