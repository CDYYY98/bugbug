package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestParseAgentCDKBatchListQuery(t *testing.T) {
	ok, err := parseAgentCDKBatchListQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/cdk/batches?page=2&page_size=20", nil))
	if err != nil || ok.Page != 2 || ok.PageSize != 20 {
		t.Fatalf("got %+v err=%v", ok, err)
	}
	defaults, err := parseAgentCDKBatchListQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/cdk/batches", nil))
	if err != nil || defaults.Page != 1 || defaults.PageSize != 10 {
		t.Fatalf("defaults %+v err=%v", defaults, err)
	}
	if _, err := parseAgentCDKBatchListQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/cdk/batches?page_size=1000", nil)); err != ErrAgentListQueryInvalid {
		t.Fatalf("page_size=1000 want invalid, got %v", err)
	}
	if _, err := parseAgentCDKBatchListQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/cdk/batches?page=0", nil)); err != ErrAgentListQueryInvalid {
		t.Fatalf("page=0 want invalid, got %v", err)
	}
}

func TestAgentConsoleDownlinePaginationAndTotalTopup(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_AGENT_V1", "1")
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
	root := mustCreateSiteAdminOrg(t, repo, "console-root", 500000, now)
	branch := mustCreateAgentOrg(t, repo, "console-branch", 1.2, false, root.OrganizationID, 200000, now)
	grand := mustCreateAgentOrg(t, repo, "console-grand", 1.4, false, branch.OrganizationID, 0, now)
	peer := mustCreateAgentOrg(t, repo, "console-peer", 1.2, false, root.OrganizationID, 0, now)
	outsider := mustCreateAgentOrg(t, repo, "console-out", 1.2, false, peer.OrganizationID, 0, now)

	if _, err := repo.AgentTopup(ctx, root, strconv.FormatInt(grand.Uid, 10), 1400, "console-cross-grand", now.Add(time.Second)); err != nil {
		t.Fatalf("site admin topup grandchild: %v", err)
	}
	if _, err := repo.AgentTopup(ctx, branch, strconv.FormatInt(grand.Uid, 10), 1400, "console-direct-grand", now.Add(2*time.Second)); err != nil {
		t.Fatalf("branch topup grandchild: %v", err)
	}

	adminList, err := repo.ListAgentDownline(ctx, root, AgentChildListQuery{Page: 1, PageSize: 10}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if adminList.Total < 4 {
		t.Fatalf("site admin total=%d want >=4", adminList.Total)
	}
	var grandRow AgentChildSummary
	for _, child := range adminList.Children {
		if child.Uid == grand.Uid {
			grandRow = child
		}
		if child.Uid == outsider.Uid && child.ParentUid != nil && *child.ParentUid != peer.Uid {
			t.Fatalf("outsider parent mismatch: %+v", child)
		}
	}
	if grandRow.Uid == 0 || grandRow.Direct || grandRow.TotalTopupFen != 2800 {
		t.Fatalf("grandchild row=%+v want total_topup=2800", grandRow)
	}

	branchList, err := repo.ListAgentDownline(ctx, branch, AgentChildListQuery{Page: 1, PageSize: 10}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if branchList.Total != 1 || len(branchList.Children) != 1 || branchList.Children[0].Uid != grand.Uid {
		t.Fatalf("branch downline=%+v", branchList)
	}
	for _, child := range branchList.Children {
		if child.Uid == peer.Uid || child.Uid == outsider.Uid {
			t.Fatal("regular agent must not see collateral branch")
		}
	}

	page1, err := repo.ListAgentDownline(ctx, root, AgentChildListQuery{Page: 1, PageSize: 10}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if page1.Page != 1 || page1.PageSize != 10 || page1.LastPage < 1 {
		t.Fatalf("page1 meta=%+v", page1)
	}
	single, err := repo.ListAgentDownline(ctx, root, AgentChildListQuery{Page: 1, PageSize: 1}, now)
	if err != nil || single.PageSize != 1 {
		t.Fatalf("page_size=1 want ok, got %+v err=%v", single, err)
	}
	if _, err := repo.ListAgentDownline(ctx, root, AgentChildListQuery{Page: 1, PageSize: 1000}, now); err != ErrAgentListQueryInvalid {
		t.Fatalf("illegal page_size want invalid, got %v", err)
	}

	search, err := repo.ListAgentDownline(ctx, root, AgentChildListQuery{Page: 1, PageSize: 10, Type: "uid", Q: strconv.FormatInt(grand.Uid, 10)}, now)
	if err != nil {
		t.Fatal(err)
	}
	if search.Total != 1 || len(search.Children) != 1 || search.Children[0].Uid != grand.Uid {
		t.Fatalf("uid search=%+v", search)
	}

	history, err := repo.ListAgentTopupHistory(ctx, root, grand.Uid, 50)
	if err != nil || len(history) != 2 {
		t.Fatalf("admin history=%+v err=%v", history, err)
	}
	if history[0].CreditFen != 1400 || history[0].PayerUid == nil {
		t.Fatalf("history entry=%+v", history[0])
	}
	if _, err := repo.ListAgentTopupHistory(ctx, branch, outsider.Uid, 50); err != ErrAgentForbidden {
		t.Fatalf("branch reading outsider history want forbidden, got %v", err)
	}

	if _, err := repo.PreviewAgentTopup(ctx, branch, strconv.FormatInt(grand.Uid, 10), 1400); err != nil {
		t.Fatalf("direct grandchild? grand parent is branch so this is direct: %v", err)
	}
	if _, err := repo.PreviewChildRateChange(ctx, root, strconv.FormatInt(grand.Uid, 10), 1.6, now); err != ErrAgentNotDirectChild {
		t.Fatalf("site admin changing grandchild rate want not-direct, got %v", err)
	}

	token, err := repo.CreateSession(ctx, root, now)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/customer/agent/children?page=1&page_size=10", nil)
	request.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	response := httptest.NewRecorder()
	(&Server{customers: repo}).customerAgentChildren(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body CustomerAgentChildrenResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Page != 1 || body.PageSize != 10 || body.Total < 4 {
		t.Fatalf("http list=%+v", body)
	}

	okOne := httptest.NewRequest(http.MethodGet, "/api/customer/agent/children?page=1&page_size=1", nil)
	okOne.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	okRec := httptest.NewRecorder()
	(&Server{customers: repo}).customerAgentChildren(okRec, okOne)
	if okRec.Code != http.StatusOK {
		t.Fatalf("page_size=1 status=%d body=%s", okRec.Code, okRec.Body.String())
	}

	bad := httptest.NewRequest(http.MethodGet, "/api/customer/agent/children?page_size=1000", nil)
	bad.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	badRec := httptest.NewRecorder()
	(&Server{customers: repo}).customerAgentChildren(badRec, bad)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("illegal page_size status=%d body=%s", badRec.Code, badRec.Body.String())
	}
}
