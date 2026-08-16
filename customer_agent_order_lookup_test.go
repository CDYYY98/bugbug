package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAgent_R_AGENT_ORDER_AuthMatrix(t *testing.T) {
	cases := []struct {
		name                     string
		isSiteAdmin, allowLookup bool
		want                     bool
	}{
		{"R-AGENT-ORDER-01 site admin", true, false, true},
		{"R-AGENT-ORDER-02 ungated top agent", false, false, false},
		{"R-AGENT-ORDER-02b granted uid", false, true, true},
		{"R-AGENT-ORDER-03 second level ungated", false, false, false},
		{"R-AGENT-ORDER-05 cross only", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := agentCanLookupAllPickupOrders(tc.isSiteAdmin, tc.allowLookup)
			if got != tc.want {
				t.Fatalf("can_lookup=%t want %t", got, tc.want)
			}
		})
	}
}

func TestAgent_R_AGENT_ORDER_ParseQuery(t *testing.T) {
	validID := "cus_0123456789abcdef"
	request := httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id="+validID+"&uid=1002&page=2&page_size=50", nil)
	query, err := parseAgentOrderLookupQuery(request)
	if err != nil {
		t.Fatal(err)
	}
	if query.OrderID != validID || query.UID == nil || *query.UID != 1002 || query.Page != 2 || query.PageSize != 50 {
		t.Fatalf("query=%+v", query)
	}

	if _, err := parseAgentOrderLookupQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id=cus_short", nil)); err != ErrAgentOrderIDInvalid {
		t.Fatalf("invalid order id want ErrAgentOrderIDInvalid got %v", err)
	}
	if _, err := parseAgentOrderLookupQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?page_size=101", nil)); err != ErrAgentListQueryInvalid {
		t.Fatalf("page_size 101 want invalid got %v", err)
	}
	if _, err := parseAgentOrderLookupQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?uid=abc", nil)); err != ErrAgentListQueryInvalid {
		t.Fatalf("uid abc want invalid got %v", err)
	}
	defaults, err := parseAgentOrderLookupQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders", nil))
	if err != nil || defaults.Page != 1 || defaults.PageSize != defaultAgentOrderPageSize {
		t.Fatalf("defaults=%+v err=%v", defaults, err)
	}
}

func TestAgent_R_AGENT_ORDER_AuthorizeBeforeParse(t *testing.T) {
	invalid := httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id=cus_short&page_size=101", nil)
	if _, err := parseAuthorizedAgentOrderLookupQuery(false, invalid); err != ErrAgentOrderLookupForbidden {
		t.Fatalf("unauthorized invalid query want forbidden got %v", err)
	}
	if _, err := parseAuthorizedAgentOrderLookupQuery(true, httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id=cus_short", nil)); err != ErrAgentOrderIDInvalid {
		t.Fatalf("authorized invalid order_id want invalid got %v", err)
	}
	if _, err := parseAuthorizedAgentOrderLookupQuery(true, httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?page_size=101", nil)); err != ErrAgentListQueryInvalid {
		t.Fatalf("authorized page_size=101 want invalid got %v", err)
	}
}

func TestAgent_R_AGENT_ORDER_ExactIDIgnoresPage(t *testing.T) {
	query := AgentOrderLookupQuery{OrderID: "cus_0123456789abcdef", Page: 9, PageSize: 50}
	page, limit, offset, ok := agentOrderLookupListWindow(query)
	if !ok || page != 1 || limit != 1 || offset != 0 {
		t.Fatalf("exact id window page=%d limit=%d offset=%d ok=%t", page, limit, offset, ok)
	}
	listPage, listLimit, listOffset, listOK := agentOrderLookupListWindow(AgentOrderLookupQuery{Page: 2, PageSize: 20})
	if !listOK || listPage != 2 || listLimit != 20 || listOffset != 20 {
		t.Fatalf("list window page=%d limit=%d offset=%d ok=%t", listPage, listLimit, listOffset, listOK)
	}
	if _, _, _, overflowOK := agentOrderLookupListWindow(AgentOrderLookupQuery{Page: int(^uint(0) >> 1), PageSize: 100}); overflowOK {
		t.Fatal("overflow page must not run OFFSET")
	}
	if strings.Contains(agentOrderLookupBaseFrom, "LATERAL") {
		t.Fatal("count FROM must not join customer_users")
	}
	if !strings.Contains(agentOrderLookupOwnerJoin, "LATERAL") {
		t.Fatal("list FROM must join owner account")
	}
}

func TestAgent_R_AGENT_ORDER_08_ForbiddenFields(t *testing.T) {
	completed := time.Date(2026, 8, 16, 4, 0, 0, 0, time.UTC)
	rate := 1.2
	catalog := int64(100)
	view := AgentPickupOrderView{
		OrderID:               "cus_0123456789abcdef",
		Product:               "team_1h",
		ProductName:           "Team 1h",
		Quantity:              1,
		Source:                "manual",
		State:                 "completed",
		QuotedTotalFen:        120,
		CreatedAt:             completed,
		CompletedAt:           &completed,
		ReservationExpiresAt:  completed,
		HubPushSummaries:      redactAgentHubPushSummaries([]CustomerHubPushSummary{{HubID: "hub_public", JobError: "secret-upstream"}}),
		AftercareTargets:      []CustomerAftercareTarget{{HubID: "hub_public", State: "succeeded"}},
		OwnerUID:              1003,
		OwnerAccount:          "child@example.com",
		OwnerOrganizationName: "child 的组织",
		AccountEmails:         []string{"team-user@example.com"},
		HasJSONFile:           true,
		CanRefund:             false,
		RateSnapshot:          &rate,
		CatalogUnitPriceFen:   &catalog,
		UnitPriceFen:          120,
	}
	payload, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if found := agentPickupOrderViewHasForbiddenJSON(payload); len(found) > 0 {
		t.Fatalf("forbidden keys %v in %s", found, payload)
	}
	if strings.Contains(string(payload), "secret-upstream") {
		t.Fatalf("job_error leaked: %s", payload)
	}
	if !strings.Contains(string(payload), `"hub_id":"hub_public"`) {
		t.Fatalf("hub public id missing: %s", payload)
	}
	if !strings.Contains(string(payload), `"owner_account":"child@example.com"`) || !strings.Contains(string(payload), `"has_json_file":true`) {
		t.Fatalf("email/json flags missing: %s", payload)
	}
}

func TestAgentOwnerDisplayAccountPrefersEmail(t *testing.T) {
	if got := agentOwnerDisplayAccount("hasuri", "hasuri@example.com"); got != "hasuri@example.com" {
		t.Fatalf("got %q", got)
	}
	if got := agentOwnerDisplayAccount("admin", "admin@customer.invalid"); got != "admin" {
		t.Fatalf("placeholder email got %q", got)
	}
	if !agentOrderCanRefund("waiting_inventory") || agentOrderCanRefund("completed") || agentOrderCanRefund("cancelled") {
		t.Fatal("refundable states mismatch")
	}
}

func TestCustomerAgentChildrenResponseIncludesLookupFlag(t *testing.T) {
	payload, err := json.Marshal(CustomerAgentChildrenResponse{})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatal(err)
	}
	value, exists := body["can_lookup_all_orders"]
	if !exists || value != false {
		t.Fatalf("can_lookup_all_orders=%v exists=%t payload=%s", value, exists, payload)
	}
}

func TestPickupOrderSQLRemainsOrganizationScoped(t *testing.T) {
	payload, err := os.ReadFile("customer_pickup_repository.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "WHERE pickup.public_id=$1 AND pickup.organization_id=$2") {
		t.Fatal("customer PickupOrder must keep organization_id=$2 isolation")
	}
}
