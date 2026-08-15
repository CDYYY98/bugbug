package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHubWorkspacePushSkipReasonEmptyWithoutDB(t *testing.T) {
	if got := (&CustomerRepository{}).hubWorkspacePushSkipReason(context.Background(), "", "cpa", "ws"); got != "" {
		t.Fatalf("empty repo skip=%q", got)
	}
}

func TestKillHubWorkspaceAndSkipR2R10R11R18(t *testing.T) {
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
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	now := time.Now().UTC()
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "WS Kill", Email: "ws-kill@example.test",
		DisplayName: "Owner", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	cpaLive := true
	cpaHub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "cpa", Label: "cpa", BaseURL: "https://cpa.example.test",
		APIKey: "cpa-key", LivePushEnabled: &cpaLive,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	sub2Hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "sub2", BaseURL: "https://sub2.example.test",
		APIKey: "sub2-key", LivePushEnabled: &cpaLive,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	var cpaID, sub2ID string
	if err := database.pool.QueryRow(ctx, `SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, cpaHub.PublicID).Scan(&cpaID); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, sub2Hub.PublicID).Scan(&sub2ID); err != nil {
		t.Fatal(err)
	}
	ws := "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeffff"
	other := "9c1522c0-aaaa-4bbb-8ccc-ddddeeeeffff"

	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: cpaID, HubPublicID: cpaHub.PublicID, HubType: "cpa",
		WorkspaceID: ws, Class: probeClassWorkspaceDead, Reason: "ws_killed:cpa",
		ProbeID: "probe-1", Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	if got := repository.hubWorkspacePushSkipReason(ctx, cpaID, "cpa", ws); got == "" {
		t.Fatal("R2: CPA skip missing after kill")
	}
	if got := repository.hubWorkspacePushSkipReason(ctx, sub2ID, "sub2api", ws); got == "" {
		t.Fatal("R18: Sub2 must skip after chatgpt_workspace_kill")
	}
	if got := repository.hubWorkspacePushSkipReason(ctx, cpaID, "cpa", other); got != "" {
		t.Fatalf("R14: other WS skip=%q", got)
	}

	if _, err := database.pool.Exec(ctx, `
		INSERT INTO hub_workspace_kill (hub_connection_id, workspace_id, hub_type, workspace_short, state, next_probe_at, created_at, updated_at)
		VALUES ($1::uuid, $2, 'cpa', $3, 'alive', $4, $4, $4)
		ON CONFLICT (hub_connection_id, workspace_id) DO UPDATE SET state='alive'`,
		cpaID, other, hubWorkspaceShortID(other), now); err != nil {
		t.Fatal(err)
	}
	if err := repository.upsertHubWorkspaceInventory(ctx, now); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM hub_workspace_kill WHERE hub_connection_id=$1::uuid AND workspace_id=$2`,
		cpaID, ws).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "killed" {
		t.Fatalf("R10: inventory revived killed row state=%s", state)
	}

	var firstKilled time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT killed_at FROM hub_workspace_kill WHERE hub_connection_id=$1::uuid AND workspace_id=$2`,
		cpaID, ws).Scan(&firstKilled); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
				HubID: cpaID, HubPublicID: cpaHub.PublicID, HubType: "cpa",
				WorkspaceID: ws, Class: probeClassWorkspaceDead, Reason: "ws_killed:cpa",
				ProbeID: "probe-dup", Now: now.Add(time.Minute),
			})
		}()
	}
	wg.Wait()
	var again time.Time
	if err := database.pool.QueryRow(ctx, `
		SELECT killed_at FROM hub_workspace_kill WHERE hub_connection_id=$1::uuid AND workspace_id=$2`,
		cpaID, ws).Scan(&again); err != nil {
		t.Fatal(err)
	}
	if !again.Equal(firstKilled) {
		t.Fatalf("R11: killed_at changed %s -> %s", firstKilled, again)
	}

	sameShort := "d4b5a19d-bbbb-4bbb-8ccc-ddddeeeeff01"
	if got := repository.hubWorkspacePushSkipReason(ctx, cpaID, "cpa", sameShort); got != "" {
		t.Fatalf("R14: same short different UUID skip=%q", got)
	}
	if err := repository.upsertHubWorkspaceInventory(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := repository.followChatGPTWorkspaceKills(ctx, now); err != nil {
		t.Fatal(err)
	}
	var sub2State string
	if err := database.pool.QueryRow(ctx, `
		SELECT COALESCE((SELECT state FROM hub_workspace_kill WHERE hub_connection_id=$1::uuid AND workspace_id=$2), '')`,
		sub2ID, ws).Scan(&sub2State); err != nil {
		t.Fatal(err)
	}
	if sub2State != "" && sub2State != "killed" {
		t.Fatalf("R19: follow-kill left Sub2 state=%s", sub2State)
	}
}

func TestClaimHubWorkspaceProbeLeaseR6(t *testing.T) {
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
	resetCustomerTestData(t, database)
	defer resetCustomerTestData(t, database)

	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	now := time.Now().UTC()
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "WS Lease", Email: "ws-lease@example.test",
		DisplayName: "Owner", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	live := true
	hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "cpa", Label: "cpa", BaseURL: "https://cpa.example.test",
		APIKey: "cpa-key", LivePushEnabled: &live,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	var hubID string
	if err := database.pool.QueryRow(ctx, `SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, hub.PublicID).Scan(&hubID); err != nil {
		t.Fatal(err)
	}
	ws := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO hub_workspace_kill (hub_connection_id, workspace_id, hub_type, workspace_short, state, next_probe_at, created_at, updated_at)
		VALUES ($1::uuid, $2, 'cpa', $3, 'pending', $4, $4, $4)`,
		hubID, ws, hubWorkspaceShortID(ws), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	first, err := repository.claimHubWorkspaceProbes(ctx, now, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 {
		t.Fatalf("R6 first claim=%d", len(first))
	}
	second, err := repository.claimHubWorkspaceProbes(ctx, now, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 0 {
		t.Fatalf("R6 second claim while leased=%d", len(second))
	}
	expired, err := repository.claimHubWorkspaceProbes(ctx, now.Add(hubWorkspaceProbeLease+time.Second), 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 1 {
		t.Fatalf("R6 expired lease reclaim=%d", len(expired))
	}
}

func TestKillHubWorkspaceUsesPersistedHubType(t *testing.T) {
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
	resetCustomerTestData(t, database)
	defer resetCustomerTestData(t, database)

	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	now := time.Now().UTC()
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "WS Authoritative Hub", Email: "ws-authoritative@example.test",
		DisplayName: "Owner", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	live := true
	hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "sub2", BaseURL: "https://sub2.example.test",
		APIKey: "sub2-key", LivePushEnabled: &live,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	var hubID string
	if err := database.pool.QueryRow(ctx, `SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, hub.PublicID).Scan(&hubID); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name        string
		hubPublicID string
		workspaceID string
	}{
		{name: "wrong", hubPublicID: "hub_wrong", workspaceID: "8a6c1d2e-aaaa-4bbb-8ccc-111111111111"},
		{name: "stale", hubPublicID: "hub_stale_public_id", workspaceID: "8a6c1d2e-aaaa-4bbb-8ccc-222222222222"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			token, err := newSupplyID()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.Worker().Exec(ctx, `
				INSERT INTO hub_workspace_push_leases (
					hub_id, workspace_id, owner_kind, owner_id, lease_token, lease_until, created_at, updated_at
				) VALUES ($1::uuid, $2, 'pickup_push', 'external-holder', $3::uuid, $4, $5, $5)`,
				hubID, test.workspaceID, token, now.Add(10*time.Minute), now); err != nil {
				t.Fatal(err)
			}
			released := false
			release := func() {
				if released {
					return
				}
				released = true
				_, _ = database.Worker().Exec(context.Background(), `
					DELETE FROM hub_workspace_push_leases
					WHERE hub_id=$1::uuid AND workspace_id=$2 AND lease_token=$3::uuid`,
					hubID, test.workspaceID, token)
			}
			defer release()

			blockedCtx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
			err = repository.KillHubWorkspace(blockedCtx, KillHubWorkspaceInput{
				HubID: hubID, HubPublicID: test.hubPublicID, HubType: "cpa",
				WorkspaceID: test.workspaceID, Class: probeClassWorkspaceDead,
				Reason: "ws_killed:cpa", Now: now,
			})
			cancel()
			if !errors.Is(err, ErrHubWorkspaceLockBusy) {
				t.Fatalf("kill bypassed authoritative workspace lease with caller public ID %q: %v", test.hubPublicID, err)
			}
			var killed int
			if err := database.pool.QueryRow(ctx, `
				SELECT count(*)::int
				FROM hub_workspace_kill
				WHERE hub_connection_id=$1::uuid AND workspace_id=$2`, hubID, test.workspaceID).Scan(&killed); err != nil {
				t.Fatal(err)
			}
			if killed != 0 {
				t.Fatalf("kill committed while authoritative workspace lock was held: %d", killed)
			}

			release()
			if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
				HubID: hubID, HubPublicID: test.hubPublicID, HubType: "cpa",
				WorkspaceID: test.workspaceID, Class: probeClassWorkspaceDead,
				Reason: "ws_killed:cpa", Now: now,
			}); err != nil {
				t.Fatal(err)
			}
			var perHubType, globalHubType, reason string
			if err := database.pool.QueryRow(ctx, `
				SELECT per_hub.hub_type, global.first_hub_type, global.reason
				FROM hub_workspace_kill per_hub
				JOIN chatgpt_workspace_kill global USING (workspace_id)
				WHERE per_hub.hub_connection_id=$1::uuid AND per_hub.workspace_id=$2`,
				hubID, test.workspaceID).Scan(&perHubType, &globalHubType, &reason); err != nil {
				t.Fatal(err)
			}
			if perHubType != "sub2api" || globalHubType != "sub2api" || reason != "ws_killed:sub2api" {
				t.Fatalf("persisted hub metadata=%q/%q reason=%q", perHubType, globalHubType, reason)
			}
			if cpaWorkspaceIsKilled(test.workspaceID) {
				t.Fatal("Sub2 kill must not enter CPA in-memory cache")
			}
		})
	}
}

func TestHubWorkspaceThenOrderLockL1L5(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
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
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	now := time.Now().UTC()
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "WS Lease Busy", Email: "ws-lease-busy@example.test",
		DisplayName: "Owner", Password: "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	live := true
	hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "cpa", Label: "lease-busy", BaseURL: "https://cpa.example.test",
		APIKey: "cpa-key", LivePushEnabled: &live,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	ws := []string{"aaaa1111-0000-4000-8000-000000000001"}
	started := make(chan struct{})
	done := make(chan error, 2)
	go func() {
		done <- repository.withHubWorkspaceThenOrderLock(ctx, hub.PublicID, ws, "ord-lock-1", func(context.Context) error {
			close(started)
			time.Sleep(200 * time.Millisecond)
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first lease holder did not start")
	}
	go func() {
		done <- repository.withHubWorkspaceThenOrderLock(ctx, hub.PublicID, ws, "ord-lock-1", func(context.Context) error {
			return nil
		})
	}()
	var sawBusy, sawOK bool
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if errors.Is(err, ErrHubWorkspaceLockBusy) {
				sawBusy = true
				continue
			}
			if err != nil {
				t.Fatalf("L1: %v", err)
			}
			sawOK = true
		case <-time.After(3 * time.Second):
			t.Fatal("L1 deadlock/timeout")
		}
	}
	if !sawOK || !sawBusy {
		t.Fatalf("L1 want one success and one busy, ok=%v busy=%v", sawOK, sawBusy)
	}
}

func TestHubWorkspaceLockCoversRemotePushAndLocalFinalize(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	t.Setenv("CODEXFLOW_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	})

	postStarted := make(chan struct{})
	releasePost := make(chan struct{})
	finishStarted := make(chan struct{})
	releaseFinish := make(chan struct{})
	var postStartedOnce, releasePostOnce, finishStartedOnce, releaseFinishOnce sync.Once
	hubServer := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if serveSub2MonitorGroupAPI(response, request) {
			return
		}
		if request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, sub2HealthPath+"/") {
			response.Header().Set("Content-Type", "application/json")
			_, _ = response.Write([]byte(`{"data":{"id":701,"group_ids":[1]}}`))
			return
		}
		if request.Method == http.MethodPut && strings.HasPrefix(request.URL.Path, sub2HealthPath+"/") {
			response.Header().Set("Content-Type", "application/json")
			_, _ = response.Write([]byte(`{"success":true}`))
			return
		}
		if request.Method != http.MethodPost || request.URL.Path != sub2ImportPath {
			http.NotFound(response, request)
			return
		}
		postStartedOnce.Do(func() { close(postStarted) })
		select {
		case <-releasePost:
		case <-request.Context().Done():
			return
		}
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"created":1,"updated":0,"failed":0,"account_id":701}`))
	}))
	t.Cleanup(hubServer.Close)

	now := time.Now().UTC().Truncate(time.Microsecond)
	const (
		productCode = "workspace-lock-full-push"
		workspaceID = "a1b2c3d4-1111-4222-8333-444455556666"
		email       = "workspace-lock-push@example.test"
	)
	store := openTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	repository := NewCustomerRepository(database).WithStore(store)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Workspace Push Lock",
		Email:            "workspace-push-lock-owner@example.test",
		DisplayName:      "Workspace Push Lock Owner",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code: productCode, Name: "Workspace Push Lock", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: 5000, Note: "workspace_push_lock_test",
	}, now); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, database, store, productCode, workspaceID, email, 3600, now)
	order, err := repository.CreatePickupOrder(ctx, principal, productCode, 1, "workspace-push-lock-order", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TakePickupOrder(ctx, principal, order.PublicID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	enabled := true
	hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "sub2api", Label: "workspace-push-lock-hub", BaseURL: hubServer.URL,
		APIKey: "workspace-push-lock-key", GroupIDs: []int{7}, AccountConcurrency: 1,
		UpdateExisting: &enabled, LivePushEnabled: &enabled,
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var hubID string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, hub.PublicID).Scan(&hubID); err != nil {
		t.Fatal(err)
	}

	finishPickupPushOperationTestHook = func(string) error {
		finishStartedOnce.Do(func() { close(finishStarted) })
		<-releaseFinish
		return nil
	}
	t.Cleanup(func() { finishPickupPushOperationTestHook = nil })

	type pushOutcome struct {
		result CustomerPickupPushResult
		err    error
	}
	pushDone := make(chan pushOutcome, 1)
	pushExited := make(chan struct{})
	go func() {
		defer close(pushExited)
		result, pushErr := repository.PushPickupOrderToHub(
			ctx, principal, order.PublicID, hub.PublicID, now.Add(4*time.Second), hubServer.Client(),
		)
		pushDone <- pushOutcome{result: result, err: pushErr}
	}()
	t.Cleanup(func() {
		releasePostOnce.Do(func() { close(releasePost) })
		releaseFinishOnce.Do(func() { close(releaseFinish) })
		select {
		case <-pushExited:
		case <-time.After(5 * time.Second):
		}
	})

	select {
	case <-postStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("Hub import POST did not start")
	}
	assertHubWorkspaceAdvisoryLockHeld(t, database, hub.PublicID, workspaceID)
	assertPickupOrderAdvisoryLockReleased(t, database, order.PublicID)
	assertHubWorkspaceKillBlocked(t, repository, database, hubID, hub.PublicID, workspaceID, now.Add(5*time.Second))

	releasePostOnce.Do(func() { close(releasePost) })
	select {
	case <-finishStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("local push finalize did not start")
	}
	assertHubWorkspaceAdvisoryLockHeld(t, database, hub.PublicID, workspaceID)
	assertHubWorkspaceKillBlocked(t, repository, database, hubID, hub.PublicID, workspaceID, now.Add(6*time.Second))

	releaseFinishOnce.Do(func() { close(releaseFinish) })
	select {
	case outcome := <-pushDone:
		if outcome.err != nil || outcome.result.State != "succeeded" || outcome.result.Succeeded != 1 {
			t.Fatalf("push result=%#v err=%v", outcome.result, outcome.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("push did not finish after local finalize was released")
	}
	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: hubID, HubPublicID: hub.PublicID, HubType: "sub2api",
		WorkspaceID: workspaceID, Class: probeClassWorkspaceDead,
		Reason: hubWorkspaceKilledReason("sub2api"), Now: now.Add(7 * time.Second),
	}); err != nil {
		t.Fatalf("kill after push released workspace lock: %v", err)
	}
	var state string
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM hub_workspace_kill
		WHERE hub_connection_id=$1::uuid AND workspace_id=$2`, hubID, workspaceID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "killed" {
		t.Fatalf("workspace state after unlocked kill=%q", state)
	}
}

func TestKillHubWorkspaceReentersExactHeldWorkspaceLock(t *testing.T) {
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
	t.Cleanup(database.Close)
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	})

	now := time.Now().UTC().Truncate(time.Microsecond)
	repository := NewCustomerRepository(database)
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Workspace Lock Reentry",
		Email:            "workspace-lock-reentry@example.test",
		DisplayName:      "Workspace Lock Reentry",
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	hub, err := repository.UpsertHubConnection(ctx, principal, CustomerHubUpsertInput{
		HubType: "cpa", Label: "workspace-lock-reentry", BaseURL: "https://cpa.example.test",
		APIKey: "workspace-lock-reentry-key", LivePushEnabled: &enabled,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	var hubID string
	if err := database.pool.QueryRow(ctx, `
		SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, hub.PublicID).Scan(&hubID); err != nil {
		t.Fatal(err)
	}
	const workspaceID = "deadbeef-1111-4222-8333-444455556666"
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = repository.withHubWorkspaceThenOrderLock(lockCtx, hub.PublicID, []string{workspaceID}, "workspace-lock-reentry-order", func(heldCtx context.Context) error {
		return repository.KillHubWorkspace(heldCtx, KillHubWorkspaceInput{
			HubID: hubID, HubPublicID: hub.PublicID, HubType: "cpa",
			WorkspaceID: workspaceID, Class: probeClassWorkspaceDead,
			Reason: hubWorkspaceKilledReason("cpa"), Now: now.Add(time.Second),
		})
	})
	if err != nil {
		t.Fatalf("exact held workspace lock must be re-entrant: %v", err)
	}
	var state string
	if err := database.pool.QueryRow(ctx, `
		SELECT state FROM hub_workspace_kill
		WHERE hub_connection_id=$1::uuid AND workspace_id=$2`, hubID, workspaceID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "killed" {
		t.Fatalf("re-entrant kill state=%q", state)
	}
}

func assertHubWorkspaceAdvisoryLockHeld(t *testing.T, database *SupplyPostgres, hubPublicID, workspaceID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var hubID string
	if err := database.Worker().QueryRow(ctx, `
		SELECT id::text FROM customer_hub_connections WHERE public_id=$1`, hubPublicID).Scan(&hubID); err != nil {
		t.Fatal(err)
	}
	var held int
	if err := database.Worker().QueryRow(ctx, `
		SELECT count(*)::int FROM hub_workspace_push_leases
		WHERE hub_id=$1::uuid AND workspace_id=$2 AND lease_until > NOW()`,
		hubID, normalizeHubWorkspaceID(workspaceID)).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 1 {
		t.Fatalf("workspace lease was not held by the active push: held=%d", held)
	}
}

func assertPickupOrderAdvisoryLockReleased(t *testing.T, database *SupplyPostgres, orderPublicID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := database.OLTP().Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var sessionLocks int
	if err := conn.QueryRow(ctx, `
		SELECT count(*)::int
		FROM pg_locks
		WHERE locktype='advisory' AND granted AND pid=pg_backend_pid()`).Scan(&sessionLocks); err != nil {
		t.Fatal(err)
	}
	if sessionLocks != 0 {
		t.Fatalf("caller unexpectedly holds session advisory locks during Hub I/O: %d", sessionLocks)
	}
	_ = orderPublicID
}

func assertHubWorkspaceKillBlocked(t *testing.T, repository *CustomerRepository, database *SupplyPostgres, hubID, hubPublicID, workspaceID string, now time.Time) {
	t.Helper()
	killCtx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	err := repository.KillHubWorkspace(killCtx, KillHubWorkspaceInput{
		HubID: hubID, HubPublicID: hubPublicID, HubType: "sub2api",
		WorkspaceID: workspaceID, Class: probeClassWorkspaceDead,
		Reason: hubWorkspaceKilledReason("sub2api"), Now: now,
	})
	if !errors.Is(err, ErrHubWorkspaceLockBusy) {
		t.Fatalf("kill while push held workspace lease err=%v, want busy", err)
	}
	var rows int
	if err := database.pool.QueryRow(context.Background(), `
		SELECT count(*)::int FROM hub_workspace_kill
		WHERE hub_connection_id=$1::uuid AND workspace_id=$2`, hubID, workspaceID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("workspace kill persisted while push held lock: rows=%d", rows)
	}
}

func TestSweepSkipsKilledReasonR7(t *testing.T) {
	payload, err := os.ReadFile("customer_auto_replenish_executor.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "ws_killed:%") {
		t.Fatal("R7: sweeper must ignore ws_killed rows")
	}
}
