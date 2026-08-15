package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProductionSourceBansSessionAdvisoryLocks(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		payload, readErr := os.ReadFile(name)
		if readErr != nil {
			t.Fatal(readErr)
		}
		source := string(payload)
		if strings.Contains(source, "pg_advisory_lock(") || strings.Contains(source, "pg_try_advisory_lock(") {
			t.Fatalf("%s still uses session advisory locks", name)
		}
	}
}

func TestRuntimeLeaseMigrationContract(t *testing.T) {
	payload, err := os.ReadFile(filepath.Join("migrations", "055_runtime_leases.sql"))
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	for _, required := range []string{
		"hub_workspace_push_leases",
		"supply_account_mutation_leases",
		"hub_status_sampler_lease",
		"PRIMARY KEY (hub_id, workspace_id)",
		"customer_pickup_push_jobs_running_order_hub_uq",
		"(pickup_order_id, hub_id)",
		"ttl_delete_next_attempt_at",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("migration 055 missing %q", required)
		}
	}
}

func TestWorkerPoolSaturationLeavesOLTPAlive(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_PG_OLTP_MAX_CONNS", "4")
	t.Setenv("CODEXFLOW_PG_WORKER_MAX_CONNS", "1")
	t.Setenv("CODEXFLOW_PG_OLTP_MIN_CONNS", "0")
	t.Setenv("CODEXFLOW_PG_WORKER_MIN_CONNS", "0")
	t.Setenv("CODEXFLOW_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ApplyMigrations(ctx); err != nil {
		database.Close()
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		database.Close()
	})

	holder, err := database.Worker().Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	repository := NewCustomerRepository(database)
	now := time.Now().UTC()
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "OLTP Isolation", Email: "oltp-isolation@example.test",
		DisplayName: "Owner", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Authenticate(ctx, principal.Email, "correct-horse-battery-staple"); err != nil {
		t.Fatalf("login must survive a saturated worker pool: %v", err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: "oltp-iso", Name: "OLTP Isolation", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 100, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := repository.ListInventoryShelves(ctx, "oltp-iso", now); err != nil {
		t.Fatalf("shelves must survive a saturated worker pool: %v", err)
	}
	if time.Since(started) > 200*time.Millisecond {
		t.Fatalf("shelves took %s while worker pool was full", time.Since(started))
	}
}

func TestOLTPSaturationReturnsBusyAndWorkerStillRuns(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_PG_OLTP_MAX_CONNS", "1")
	t.Setenv("CODEXFLOW_PG_WORKER_MAX_CONNS", "2")
	t.Setenv("CODEXFLOW_PG_OLTP_MIN_CONNS", "0")
	t.Setenv("CODEXFLOW_PG_WORKER_MIN_CONNS", "0")
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	holder, err := database.OLTP().Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	acquireCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_, err = database.OLTP().Acquire(acquireCtx)
	cancel()
	if err == nil {
		t.Fatal("second oltp acquire should fail when the pool is full")
	}
	if _, err := database.Worker().Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("worker pool must keep running while oltp is full: %v", err)
	}
}

func TestWorkspaceLeaseMutexAndShortIDCollision(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ApplyMigrations(ctx); err != nil {
		database.Close()
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		database.Close()
	})
	repository := NewCustomerRepository(database)
	now := time.Now().UTC()
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Lease Mutex", Email: "lease-mutex@example.test",
		DisplayName: "Owner", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	live := true
	first, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "cpa", Label: "lease-a", BaseURL: "https://a.example.test",
		APIKey: "a-key", LivePushEnabled: &live,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "cpa", Label: "lease-b", BaseURL: "https://b.example.test",
		APIKey: "b-key", LivePushEnabled: &live,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	var firstID, secondID string
	if err := database.Worker().QueryRow(ctx, `SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, first.PublicID).Scan(&firstID); err != nil {
		t.Fatal(err)
	}
	if err := database.Worker().QueryRow(ctx, `SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, second.PublicID).Scan(&secondID); err != nil {
		t.Fatal(err)
	}
	sameWorkspace := "0bab50e0-1111-4222-8333-444455556666"
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var firstErr, secondErr error
	go func() {
		defer wg.Done()
		firstErr = repository.withHubWorkspaceLeases(ctx, firstID, []string{sameWorkspace}, workspaceLeaseOwnerPush, "job-a", func(context.Context) error {
			close(started)
			time.Sleep(150 * time.Millisecond)
			return nil
		})
	}()
	<-started
	go func() {
		defer wg.Done()
		secondErr = repository.withHubWorkspaceLeases(ctx, firstID, []string{sameWorkspace}, workspaceLeaseOwnerPush, "job-b", func(context.Context) error {
			return nil
		})
	}()
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("holder err=%v", firstErr)
	}
	if !errors.Is(secondErr, ErrHubWorkspaceLockBusy) {
		t.Fatalf("same workspace must be busy, got %v", secondErr)
	}

	wsA := "aaaaaaaa-1111-4222-8333-000000000001"
	wsB := "aaaaaaaa-2222-4222-8333-000000000002"
	var parallel sync.WaitGroup
	parallel.Add(2)
	errs := make(chan error, 2)
	go func() {
		defer parallel.Done()
		errs <- repository.withHubWorkspaceLeases(ctx, firstID, []string{wsA}, workspaceLeaseOwnerPush, "job-c", func(context.Context) error {
			time.Sleep(50 * time.Millisecond)
			return nil
		})
	}()
	go func() {
		defer parallel.Done()
		errs <- repository.withHubWorkspaceLeases(ctx, secondID, []string{wsB}, workspaceLeaseOwnerPush, "job-d", func(context.Context) error {
			time.Sleep(50 * time.Millisecond)
			return nil
		})
	}()
	parallel.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("full workspace IDs with the same prefix must run in parallel: %v", err)
		}
	}
}

func TestWorkerBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	breaker := newWorkerBreaker("test")
	for i := 0; i < workerBreakerTripAfter; i++ {
		if !breaker.allow() {
			t.Fatal("breaker opened too early")
		}
		breaker.failure()
	}
	if breaker.allow() {
		t.Fatal("breaker should be open after consecutive failures")
	}
	breaker.success()
	if !breaker.allow() {
		t.Fatal("success should close the breaker")
	}
}

func TestClaimPickupPushJobsSkipsSiblingRunningOnSameHub(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_push_queue.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "running.pickup_order_id = job.pickup_order_id") ||
		!strings.Contains(source, "running.hub_id = job.hub_id") ||
		!strings.Contains(source, `running.state = 'running'`) {
		t.Fatal("claim must skip an order+hub that already has a running job")
	}
}

func TestMutationLeaseHeartbeatRetriesTransientErrors(t *testing.T) {
	heartbeatCtx, stopHeartbeat := context.WithCancel(context.Background())
	var calls atomic.Int32
	renewed := make(chan struct{})
	lost := make(chan error, 1)
	done := runMutationLeaseHeartbeat(
		heartbeatCtx,
		200*time.Millisecond,
		10*time.Millisecond,
		func(context.Context) error {
			attempt := calls.Add(1)
			if attempt <= 2 {
				return errors.New("temporary database failure")
			}
			if attempt == 3 {
				close(renewed)
			}
			return nil
		},
		func(err error) { lost <- err },
	)
	select {
	case <-renewed:
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not recover from transient failures")
	}
	stopHeartbeat()
	<-done
	select {
	case err := <-lost:
		t.Fatalf("transient failures lost the lease: %v", err)
	default:
	}
}

func TestMutationLeaseHeartbeatCancelsBeforeUnconfirmedLeaseExpires(t *testing.T) {
	lossCtx, recordLoss := context.WithCancelCause(context.Background())
	done := runMutationLeaseHeartbeat(
		context.Background(),
		80*time.Millisecond,
		5*time.Millisecond,
		func(context.Context) error { return errors.New("database unavailable") },
		recordLoss,
	)
	select {
	case <-lossCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not cancel before the unconfirmed lease could expire")
	}
	<-done
	if !errors.Is(context.Cause(lossCtx), ErrRuntimeLeaseLost) {
		t.Fatalf("loss cause = %v, want ErrRuntimeLeaseLost", context.Cause(lossCtx))
	}
}

func TestMutationLeaseHeartbeatCancelsImmediatelyWhenRenewalRejectsToken(t *testing.T) {
	lossCtx, recordLoss := context.WithCancelCause(context.Background())
	done := runMutationLeaseHeartbeat(
		context.Background(),
		200*time.Millisecond,
		5*time.Millisecond,
		func(context.Context) error { return ErrRuntimeLeaseLost },
		recordLoss,
	)
	select {
	case <-lossCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not cancel after the lease token was rejected")
	}
	<-done
	if !errors.Is(context.Cause(lossCtx), ErrRuntimeLeaseLost) {
		t.Fatalf("loss cause = %v, want ErrRuntimeLeaseLost", context.Cause(lossCtx))
	}
}

func TestDetachedOAuthContextStillObservesMutationLeaseLoss(t *testing.T) {
	lossCtx, recordLoss := context.WithCancelCause(context.Background())
	sourceBase := context.WithValue(context.Background(), mutationLeaseLossContextKey{}, lossCtx)
	source, cancelSource := context.WithCancel(sourceBase)
	detached := context.WithoutCancel(source)
	guarded, stopGuard := withMutationLeaseLossCancellation(detached, source)
	defer stopGuard()

	cancelSource()
	select {
	case <-guarded.Done():
		t.Fatal("detached OAuth context followed the caller cancellation")
	case <-time.After(25 * time.Millisecond):
	}
	recordLoss(ErrRuntimeLeaseLost)
	select {
	case <-guarded.Done():
	case <-time.After(time.Second):
		t.Fatal("detached OAuth context ignored mutation lease loss")
	}
	if !errors.Is(context.Cause(guarded), ErrRuntimeLeaseLost) {
		t.Fatalf("guarded cause = %v, want ErrRuntimeLeaseLost", context.Cause(guarded))
	}

	alreadyLost, recordEarlierLoss := context.WithCancelCause(context.Background())
	recordEarlierLoss(ErrRuntimeLeaseLost)
	alreadyLostSource := context.WithValue(context.Background(), mutationLeaseLossContextKey{}, alreadyLost)
	alreadyGuarded, stopAlreadyGuarded := withMutationLeaseLossCancellation(context.Background(), alreadyLostSource)
	defer stopAlreadyGuarded()
	select {
	case <-alreadyGuarded.Done():
	default:
		t.Fatal("detached OAuth context missed a lease lost before it was created")
	}
}

func TestWorkerBreakersRecordSuccessAndFailure(t *testing.T) {
	files := []string{"commerce_outbox.go", "customer_hub_credential_repush.go", "customer_hub_workspace_probe.go"}
	needles := []string{"Breaker.success()", "Breaker.failure()"}
	for _, name := range files {
		payload, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		source := string(payload)
		for _, needle := range needles {
			if !strings.Contains(source, needle) {
				t.Fatalf("%s must call %s", name, needle)
			}
		}
	}
}

func TestHeartbeatAbortsOnlyOnLostLease(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_delivery.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if !strings.Contains(source, "errors.Is(err, ErrRuntimeLeaseLost)") {
		t.Fatal("push heartbeat must cancel Hub I/O only when the workspace lease is lost")
	}
}

func TestMutationLeaseDoesNotStealLiveOwner(t *testing.T) {
	payload, err := os.ReadFile("runtime_lease.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	if strings.Contains(source, "supply_account_mutation_leases.owner_id=EXCLUDED.owner_id") {
		t.Fatal("mutation lease must not let the same owner steal a live token")
	}
	if strings.Contains(source, "hub_workspace_push_leases.owner_id=EXCLUDED.owner_id") {
		t.Fatal("workspace lease must not let the same owner steal a live token")
	}
	if strings.Contains(source, "defaultMutationLeaseWait") {
		t.Fatal("mutation lease must follow the caller deadline instead of a fixed wait cap")
	}
	if !strings.Contains(source, "clock_timestamp()") {
		t.Fatal("mutation lease operations must use the database clock")
	}
}

func TestPushSourceDoesNotHoldAcquireAcrossImport(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_delivery.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(payload)
	importAt := strings.Index(source, "RunSupplyImportBatch")
	if importAt < 0 {
		t.Fatal("missing RunSupplyImportBatch")
	}
	window := source[:importAt]
	if strings.Contains(window, "pool.Acquire") && !strings.Contains(window[strings.LastIndex(window, "pool.Acquire"):], "Release") {
		t.Fatal("RunSupplyImportBatch appears while a pool.Acquire is still unreleased")
	}
}
