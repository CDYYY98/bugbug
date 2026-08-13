package main

import (
	"os"
	"strings"
	"testing"
)

func TestAdminProductPriceUIUsesGovernedPatchAndPersistentErrors(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`编辑价格`,
		`id="product-price-dialog"`,
		`name="expected_version"`,
		`name="reason"`,
		`name="new_price_yuan" type="number" min="0.01" max="1000000" step="0.01"`,
		`只影响新订单`,
		`method:'PATCH'`,
		`/admin/api/products/${encodeURIComponent(form.code.value)}/price`,
		`body:JSON.stringify({price_fen:newFen,expected_version:Number(form.expected_version.value),reason})`,
		`const maximumProductPriceFen=100000000`,
		`function productYuanToFen(raw)`,
		`Number.isSafeInteger(fen)`,
		`fen>maximumProductPriceFen`,
		`error.code=p?.code||(r.status>=502&&r.status<=504?'gateway_error':'error')`,
		`error.status=r.status`,
		`setActionError('#product-price-status',err)`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin product price UI missing %q", fragment)
		}
	}
}

func TestAdminRoleGateAvoidsSensitiveLoadsAndButtons(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`:root:not(.actor-admin) [data-admin-only]`,
		`const isAdminRole=()=>currentActorRole==='admin'`,
		`if(!isAdminRole())return;const data=await api('/admin/api/admin-keys')`,
		`if(!isAdminRole())return;setStatus('#agent-invite-status','加载中…')`,
		`if(isAdminRole())tasks.push(loadKeys()`,
		`if(isAdminRole())loadAgentInvites()`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin role gate missing %q", fragment)
		}
	}
}

func TestAdminAgentUIUsesTierAPIAndUnlimitedFixedSeedRate(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`固定 1.0–3.0，步长 0.2`,
		`<select name="rate" required>`,
		`function renderAdminRateOptions(items)`,
		`platformSeedRate=active.find(item=>Number(item.rate)===1)?.rate??null`,
		`body:JSON.stringify({default_rate:Number(platformSeedRate)})`,
		`种子码不限兑换次数`,
		`组织必须为根且费率 1.0`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin agent UI missing %q", fragment)
		}
	}
	if strings.Contains(page, `name="max_redemptions"`) || strings.Contains(page, `max_redemptions:Number`) {
		t.Fatal("admin platform seed UI still submits redemption caps")
	}
}

func TestProductPriceGovernanceMigrationAddsVersion(t *testing.T) {
	payload, err := supplyMigrationFiles.ReadFile("migrations/029_product_price_governance.sql")
	if err != nil {
		t.Fatal(err)
	}
	migration := string(payload)
	for _, fragment := range []string{
		`ALTER TABLE customer_products`,
		`ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1`,
		`customer_products_version_positive`,
		`CHECK (version > 0)`,
	} {
		if !strings.Contains(migration, fragment) {
			t.Fatalf("product price governance migration missing %q", fragment)
		}
	}
}
