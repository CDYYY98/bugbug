package main

import (
	"os"
	"strings"
	"testing"
)

func TestAdminSupplyDryRunAllowsAccountErrorsButCommitBlocks(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`errors:[],fatalErrors:[],accountsPayload:null`,
		`summary.fatalErrors.push('文件超过 256 MiB')`,
		`summary.fatalErrors.push('JSON 格式无效')`,
		"summary.errors.push(`#${index+1} ${err.message}`)",
		`const fatal=inspection.find(item=>item.fatalErrors.length)`,
		`if(fatal)return setStatus('#supply-upload-status'`,
		`const invalid=inspection.find(item=>item.errors.length)`,
		`if(!dryRun&&invalid)return setStatus('#supply-upload-status'`,
		`application/x-ndjson`,
		`waitSupplyBatchReady`,
		`loadSupplyBatchItems`,
		`firstValue(item,'reject_reason','error','reason')`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin supply dry-run UI missing %q", fragment)
		}
	}
	if strings.Contains(page, `if(invalid)return setStatus('#supply-upload-status'`) {
		t.Fatal("account-level local errors still block dry-run submission")
	}
	if strings.Contains(page, `data.set('dry_run',String(dryRun))`) {
		t.Fatal("admin supply UI must not keep multipart dry_run upload path")
	}
}
