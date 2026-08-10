package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestAdminCustomersInlineJavaScriptSyntax(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	start := strings.LastIndex(page, "<script>")
	end := strings.LastIndex(page, "</script>")
	if start < 0 || end <= start {
		t.Fatal("admin template inline script was not found")
	}
	command := exec.Command(node, "--check", "-")
	command.Stdin = strings.NewReader(page[start+len("<script>") : end])
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("admin template JavaScript syntax failed: %v\n%s", err, output)
	}
}

func TestAdminSupplyHealthUIHasManualWorkflowAndSafePolling(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	required := []string{
		`id="supply-health-rows"`,
		`id="supply-health-select-all"`,
		`id="check-supply-health"`,
		`id="repair-supply-credentials"`,
		`id="propagate-supply-accounts"`,
		`workspace_id`,
		`首次供货员`,
		`凭据更新时间`,
		`最近推送`,
		`发现 401 后账号进入 unauthorized`,
		`/admin/api/supply/accounts/health`,
		`/admin/api/supply/accounts/scan`,
		`/admin/api/supply/accounts/${encodeURIComponent(workspaceID)}/credentials`,
		`/admin/api/supply/accounts/propagate`,
		`JSON.stringify({workspace_ids:workspaceIDs})`,
		`setInterval(()=>loadSupplyAccounts({quiet:true})`,
		`60000`,
	}
	for _, fragment := range required {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin supply health UI missing %q", fragment)
		}
	}
	for _, unsafe := range []string{
		`setInterval(()=>postSelectedSupplyAccounts`,
		`setInterval(()=>api('/admin/api/supply/accounts/scan`,
		`setInterval(()=>api('/admin/api/supply/accounts/propagate`,
	} {
		if strings.Contains(page, unsafe) {
			t.Fatalf("admin supply health polling must not trigger upstream action: %q", unsafe)
		}
	}
}

func TestAdminSupplyHealthUIBlocksEmptySelectionAndTokens(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`if(!workspaceIDs.length)return setStatus('#supply-health-status','请先勾选账号，不会执行全池操作',false)`,
		`$('#check-supply-health').disabled=count===0`,
		`$('#propagate-supply-accounts').disabled=count===0`,
		`body:JSON.stringify({account})`,
		`不展示 token`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin supply health safety marker missing %q", fragment)
		}
	}
	if strings.Contains(page, `row.append(selectCell,td(workspaceID),td(firstValue(account,'credentials'))`) {
		t.Fatal("admin supply health table renders credential data")
	}
}
