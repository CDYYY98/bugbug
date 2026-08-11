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
		`/admin/api/supply/accounts/${encodeURIComponent(target.workspace_id)}/credentials?email=${encodeURIComponent(target.email)}`,
		`/admin/api/supply/accounts/propagate`,
		`body:JSON.stringify({targets})`,
		`body:JSON.stringify({account,email:target.email})`,
		`postSelectedSupplyAccounts('/admin/api/supply/accounts/scan',5000,'检测')`,
		`postSelectedSupplyAccounts('/admin/api/supply/accounts/propagate',5000,'推送')`,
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
		`if(!targets.length)return setStatus('#supply-health-status','请先勾选账号，不会执行全池操作',false)`,
		`$('#check-supply-health').disabled=count===0`,
		`$('#propagate-supply-accounts').disabled=count===0`,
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

func TestAdminSupplyHealthUIUsesWorkspaceEmailCompositeSelection(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`const selectedSupplyAccounts=new Map()`,
		`function supplyAccountKey(workspaceID,email)`,
		`checkbox.dataset.supplyKey=key`,
		`checkbox.dataset.workspaceId=workspaceID`,
		`checkbox.dataset.email=email`,
		`selectedSupplyAccounts.set(key,supplyTargetFromCheckbox(checkbox))`,
		`input[data-supply-key]`,
		`文件中没有与当前勾选项匹配的 (workspace_id, email)`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin supply health composite selection missing %q", fragment)
		}
	}
	for _, obsolete := range []string{
		`selectedSupplyWorkspaces`,
		`selectedSupplyWorkspaceIDs`,
		`JSON.stringify({workspace_ids:workspaceIDs})`,
	} {
		if strings.Contains(page, obsolete) {
			t.Fatalf("admin supply health still uses workspace-only selection %q", obsolete)
		}
	}
}

func TestAdminSupplyUploadUIUsesCompositeDedupeAnd64MiBLimit(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`function supplyAccountEmail(account)`,
		`const target=supplyAccountTarget(account)`,
		`if(seen.has(target.key))summary.duplicates++`,
		`file.size>256*1024*1024`,
		`文件超过 256 MiB`,
		`按 (workspace_id, email) 去重`,
		`复合键重复`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin supply upload composite preview missing %q", fragment)
		}
	}
	if strings.Contains(page, `file.size>16*1024*1024`) {
		t.Fatal("admin supply upload UI still enforces the obsolete 16 MiB limit")
	}
}
