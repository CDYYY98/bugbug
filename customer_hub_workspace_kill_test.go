package main

import (
	"context"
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
	workspaceID := "8a6c1d2e-aaaa-4bbb-8ccc-111111111111"
	if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
		HubID: hubID, HubPublicID: "hub_wrong", HubType: "cpa",
		WorkspaceID: workspaceID, Class: probeClassWorkspaceDead,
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
		hubID, workspaceID).Scan(&perHubType, &globalHubType, &reason); err != nil {
		t.Fatal(err)
	}
	if perHubType != "sub2api" || globalHubType != "sub2api" || reason != "ws_killed:sub2api" {
		t.Fatalf("persisted hub metadata=%q/%q reason=%q", perHubType, globalHubType, reason)
	}
	if cpaWorkspaceIsKilled(workspaceID) {
		t.Fatal("Sub2 kill must not enter CPA in-memory cache")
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
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	repository := NewCustomerRepository(database)
	ws := []string{"aaaa1111-0000-4000-8000-000000000001"}
	done := make(chan error, 2)
	go func() {
		done <- repository.withHubWorkspaceThenOrderLock(ctx, "hub_lock1", ws, "ord-lock-1", func(context.Context) error {
			time.Sleep(50 * time.Millisecond)
			return nil
		})
	}()
	go func() {
		done <- repository.withHubWorkspaceThenOrderLock(ctx, "hub_lock1", ws, "ord-lock-1", func(context.Context) error {
			return nil
		})
	}()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("L1: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("L1 deadlock/timeout")
		}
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
