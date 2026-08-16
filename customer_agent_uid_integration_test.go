package main

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestAgent_R_UID_KHCZ_REPARENT_SITEADMIN(t *testing.T) {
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
	repo := NewCustomerRepository(database)
	now := time.Now().UTC()

	root := mustCreateSiteAdminOrg(t, repo, "site-admin", 200000, now)
	branch := mustCreateAgentOrg(t, repo, "uid-branch", 1.2, false, root.OrganizationID, 50000, now)
	target := mustCreateAgentOrg(t, repo, "uid-target", 1.4, false, branch.OrganizationID, 0, now)
	peer := mustCreateAgentOrg(t, repo, "uid-peer", 1.2, false, root.OrganizationID, 0, now)
	loop := mustCreateAgentOrg(t, repo, "uid-loop", 1.2, false, branch.OrganizationID, 0, now)
	if root.Uid < 1001 || branch.Uid < 1001 || target.Uid < 1001 {
		t.Fatalf("R-UID-01 assigned uids root=%d branch=%d target=%d", root.Uid, branch.Uid, target.Uid)
	}

	listed, err := repo.ListAgentDownline(ctx, root, AgentChildListQuery{Page: 1, PageSize: 10}, now)
	if err != nil {
		t.Fatal(err)
	}
	if listed.Total != 4 || len(listed.Children) != 4 {
		t.Fatalf("site admin downline total=%d children=%d want 4", listed.Total, len(listed.Children))
	}
	if listed.Children[0].Uid == 0 || listed.Children[0].ParentUid == nil {
		t.Fatalf("child identity missing uid/parent_uid: %+v", listed.Children[0])
	}
	var sawGrandchild bool
	for _, child := range listed.Children {
		if child.Uid == target.Uid {
			sawGrandchild = true
			if child.Direct || child.Depth < 2 || child.ParentUid == nil || *child.ParentUid != branch.Uid {
				t.Fatalf("grandchild row=%+v", child)
			}
		}
	}
	if !sawGrandchild {
		t.Fatal("site admin list must include grandchild under branch")
	}

	if _, err := repo.PreviewAgentTopup(ctx, branch, strconv.FormatInt(peer.Uid, 10), 1400); err != ErrAgentNotDirectChild {
		t.Fatalf("R-KHCZ-01 preview want not-direct, got %v", err)
	}
	if err := repo.SetAgentCrossTopup(ctx, branch, peer.Uid, true, now); err != ErrAgentSiteAdminRequired {
		t.Fatalf("R-SITEADMIN-01 grant by non-admin want site-admin, got %v", err)
	}
	if err := repo.SetAgentCrossTopup(ctx, root, root.Uid, false, now); err != ErrAgentForbidden {
		t.Fatalf("cannot revoke site-admin cross flag via target self: %v", err)
	}
	if err := repo.SetAgentCrossTopup(ctx, root, branch.Uid, true, now.Add(time.Second)); err != nil {
		t.Fatalf("grant cross topup: %v", err)
	}
	if err := repo.SetAgentPermissions(ctx, root, branch.Uid, nil, boolPtr(true), now.Add(1500*time.Millisecond)); err != nil {
		t.Fatalf("grant order lookup: %v", err)
	}
	if err := repo.SetAgentCrossTopup(ctx, root, branch.Uid, true, now.Add(2*time.Second)); err != nil {
		t.Fatalf("re-grant cross must keep lookup: %v", err)
	}

	preview, err := repo.PreviewAgentTopup(ctx, branch, strconv.FormatInt(peer.Uid, 10), 1400)
	if err != nil {
		t.Fatalf("R-KHCZ-02 preview: %v", err)
	}
	if !preview.Cross || preview.Uid != peer.Uid || preview.Account == "" || preview.DebitFen != 1400 {
		t.Fatalf("R-KHCZ-02 preview=%+v", preview)
	}
	if _, err := repo.PreviewAgentTopup(ctx, branch, peer.OrganizationPublic, 1400); err != ErrAgentCrossTopupForbidden {
		t.Fatalf("cross topup by public_id want forbidden, got %v", err)
	}
	if _, err := repo.PreviewAgentTopup(ctx, branch, strconv.FormatInt(branch.Uid, 10), 1400); err != ErrAgentSelfTopup {
		t.Fatalf("R-KHCZ-03 self want self, got %v", err)
	}
	if _, err := repo.PreviewAgentTopup(ctx, branch, strconv.FormatInt(root.Uid, 10), 1400); err != ErrAgentForbidden {
		t.Fatalf("R-KHCZ-03 root want forbidden, got %v", err)
	}

	result, err := repo.AgentTopup(ctx, branch, strconv.FormatInt(peer.Uid, 10), 1400, "khcz-uid-ok-01", now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("R-KHCZ-02 topup: %v", err)
	}
	if !result.Cross || result.Uid != peer.Uid || result.DebitFen != 1400 || result.CreditFen != 1400 {
		t.Fatalf("R-KHCZ-02 result=%+v", result)
	}

	if _, err := repo.LookupAgentDirectory(ctx, branch, peer.Uid); err != ErrAgentSiteAdminRequired {
		t.Fatalf("directory by non-admin want site-admin, got %v", err)
	}
	item, err := repo.LookupAgentDirectory(ctx, root, peer.Uid)
	if err != nil || item.Uid != peer.Uid || item.Account == "" {
		t.Fatalf("directory item=%+v err=%v", item, err)
	}
	granted, err := repo.LookupAgentDirectory(ctx, root, branch.Uid)
	if err != nil || !granted.AllowCrossTopup || !granted.AllowOrderLookup {
		t.Fatalf("directory granted flags=%+v err=%v", granted, err)
	}

	if err := repo.ReparentAgentByUID(ctx, branch, peer.Uid, target.Uid, now.Add(3*time.Second)); err != ErrAgentSiteAdminRequired {
		t.Fatalf("reparent by non-admin want site-admin, got %v", err)
	}
	if err := repo.ReparentAgentByUID(ctx, root, root.Uid, branch.Uid, now.Add(3*time.Second)); err != ErrAgentForbidden {
		t.Fatalf("cannot reparent site admin, got %v", err)
	}
	if err := repo.ReparentAgentByUID(ctx, root, peer.Uid, target.Uid, now.Add(4*time.Second)); err != ErrAgentRateInvalid {
		t.Fatalf("R-REPARENT invert 1.2 under 1.4 want rate-invalid, got %v", err)
	}
	if err := repo.ReparentAgentByUID(ctx, root, branch.Uid, loop.Uid, now.Add(5*time.Second)); err != ErrAgentReparentInvalid {
		t.Fatalf("R-REPARENT cycle want invalid, got %v", err)
	}
	if err := repo.ReparentAgentByUID(ctx, root, peer.Uid, branch.Uid, now.Add(6*time.Second)); err != nil {
		t.Fatalf("R-REPARENT-01: %v", err)
	}
	var parentID string
	if err := database.pool.QueryRow(ctx, `SELECT parent_organization_id::text FROM customer_organizations WHERE id=$1`, peer.OrganizationID).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	if parentID != branch.OrganizationID {
		t.Fatalf("reparent parent=%s want %s", parentID, branch.OrganizationID)
	}
	if err := database.ValidateAgentRateInvariants(ctx); err != nil {
		t.Fatalf("invariants after reparent: %v", err)
	}
}

func TestAgent_R_CDK_hangingTopStillRedeemsPlatform(t *testing.T) {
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
	repo := NewCustomerRepository(database)
	now := time.Now().UTC()

	root := mustCreateSiteAdminOrg(t, repo, "cdk-root", 0, now)
	hanging := mustCreateAgentOrg(t, repo, "cdk-hanging-top", 1.0, true, root.OrganizationID, 0, now)
	low := mustCreateAgentOrg(t, repo, "cdk-hanging-low", 1.2, false, hanging.OrganizationID, 0, now)
	if hanging.IsTopAgent != true {
		t.Fatal("hanging former top must keep is_top_agent")
	}
	gen, err := repo.CreateRedeemCodes(ctx, AdminActor{Username: "admin", Role: adminRoleAdmin}, AdminRedeemCodeInput{AmountFen: 1000, Quantity: 1, Label: "hanging-top"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RedeemCode(ctx, low, gen.Codes[0], now); err != ErrAgentNotTopAgent {
		t.Fatalf("1.2 hanging child must not redeem platform code, got %v", err)
	}
	result, err := repo.RedeemCode(ctx, hanging, gen.Codes[0], now.Add(time.Second))
	if err != nil {
		t.Fatalf("hanging top redeem: %v", err)
	}
	if result.AmountFen != 1000 || result.RateAdjusted {
		t.Fatalf("hanging top redeem result=%+v", result)
	}
	if err := database.ValidateAgentRateInvariants(ctx); err != nil {
		t.Fatalf("invariants after hanging top redeem: %v", err)
	}

	invite, err := repo.CreatePlatformInviteCode(ctx, AdminActor{Username: "admin", Role: adminRoleAdmin}, 1.0, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	resolution, err := repo.resolveInviteCode(ctx, tx, invite.Code)
	if err != nil {
		t.Fatal(err)
	}
	if !resolution.IsTopAgent || resolution.ParentOrganizationID != root.OrganizationID {
		t.Fatalf("platform invite must hang under site admin and stay top: %+v", resolution)
	}
}

func mustCreateSiteAdminOrg(t *testing.T, repo *CustomerRepository, login string, balance int64, now time.Time) CustomerPrincipal {
	t.Helper()
	principal := mustCreateAgentOrg(t, repo, login, 1.0, true, "", balance, now)
	if _, err := repo.database.pool.Exec(context.Background(), `
		UPDATE customer_organizations
		SET is_site_admin=TRUE, allow_cross_topup=TRUE, parent_organization_id=NULL, rate=1.0, is_top_agent=TRUE
		WHERE id=$1`, principal.OrganizationID); err != nil {
		t.Fatal(err)
	}
	principal.IsSiteAdmin = true
	principal.AllowCrossTopup = true
	principal.IsTopAgent = true
	return principal
}
