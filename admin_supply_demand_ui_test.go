package main

import (
	"os"
	"strings"
	"testing"
)

func TestAdminSupplyDemandPanelUsesDemandContract(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`id="supply-demand" data-min-role="admin" data-role-sensitive`,
		`id="supply-demand-total"`,
		`id="supply-demand-auto"`,
		`id="supply-demand-manual"`,
		`id="supply-demand-earliest"`,
		`api('/admin/api/supply/demand')`,
		`total_recommended_supply`,
		`total_confirmed_outstanding`,
		`total_auto_replenish_outstanding`,
		`total_manual_outstanding`,
		`active_order_count`,
		`allocated_in_flight`,
		`sellable_ready`,
		`expiring_within_10m`,
		`earliest_reservation_expires_at`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin supply demand UI missing contract fragment %q", fragment)
		}
	}
}

func TestAdminSupplyDemandRefreshLifecycle(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`async function loadSupplyDemand(options={}){if(!isAdminRole())return null;`,
		`async function loadSupplyData(){const tasks=[loadSupplyBatches(),loadSupplyStats(),loadSupplyAccounts()];if(isAdminRole())tasks.unshift(loadSupplyDemand().catch(handleSupplyDemandError));`,
		`const tasks=[loadAdminHomeData()];if(isAdminRole())tasks.push(loadSupplyDemand().catch(handleSupplyDemandError));`,
		`$('#reload-supply-demand').onclick=()=>loadSupplyDemand()`,
		`if(isAdminRole()&&$('#supply').classList.contains('active'))loadSupplyDemand({quiet:true})`,
		`},5000);`,
		`function handleSupplyDemandError(error)`,
		`function supplyDemandTotal(payload,products,totalKey,productKey)`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin supply demand refresh lifecycle missing %q", fragment)
		}
	}
	for _, fragment := range []string{
		`await Promise.all([loadAdminHomeData(),loadSupplyDemand()`,
		`async function loadSupplyData(){await Promise.all([loadSupplyDemand()`,
	} {
		if strings.Contains(page, fragment) {
			t.Fatalf("admin supply demand refresh lifecycle contains unguarded request %q", fragment)
		}
	}
}
