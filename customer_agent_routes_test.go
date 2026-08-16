package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRegisterAgentRoutes(t *testing.T) {
	publicMux := http.NewServeMux()
	adminMux := http.NewServeMux()
	registerAgentRoutes(&Server{}, publicMux, adminMux)

	tests := []struct {
		name    string
		mux     *http.ServeMux
		method  string
		path    string
		pattern string
	}{
		{name: "list children", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/children", pattern: "GET /api/customer/agent/children"},
		{name: "open child", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/children", pattern: "POST /api/customer/agent/children"},
		{name: "top up child", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/topup", pattern: "POST /api/customer/agent/topup"},
		{name: "preview top up", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/topup/preview", pattern: "POST /api/customer/agent/topup/preview"},
		{name: "deduct child", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/deduct", pattern: "POST /api/customer/agent/deduct"},
		{name: "preview deduct", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/deduct/preview", pattern: "POST /api/customer/agent/deduct/preview"},
		{name: "disabled legacy rate protocol", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/rate", pattern: "POST /api/customer/agent/rate"},
		{name: "preview rate", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/rate/preview", pattern: "POST /api/customer/agent/rate/preview"},
		{name: "commit rate", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/rate/commit", pattern: "POST /api/customer/agent/rate/commit"},
		{name: "reset password", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/reset-password", pattern: "POST /api/customer/agent/reset-password"},
		{name: "create invite", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/invite", pattern: "POST /api/customer/agent/invite"},
		{name: "set contact", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/contact", pattern: "POST /api/customer/agent/contact"},
		{name: "set announcement", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/announcement", pattern: "POST /api/customer/agent/announcement"},
		{name: "list tiers", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/tiers", pattern: "GET /api/customer/agent/tiers"},
		{name: "mint CDK", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/cdk/mint", pattern: "POST /api/customer/agent/cdk/mint"},
		{name: "list CDK batches", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/cdk/batches", pattern: "GET /api/customer/agent/cdk/batches"},
		{name: "revoke CDK batch", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/cdk/revoke", pattern: "POST /api/customer/agent/cdk/revoke"},
		{name: "topup history", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/topup-history", pattern: "GET /api/customer/agent/topup-history"},
		{name: "directory", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/directory", pattern: "GET /api/customer/agent/directory"},
		{name: "permissions", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/permissions", pattern: "POST /api/customer/agent/permissions"},
		{name: "reparent", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/reparent", pattern: "POST /api/customer/agent/reparent"},
		{name: "lookup orders", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/orders", pattern: "GET /api/customer/agent/orders"},
		{name: "download lookup order json", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/orders/cus_0123456789abcdef/download", pattern: "GET /api/customer/agent/orders/{id}/download"},
		{name: "refund lookup order", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/orders/cus_0123456789abcdef/refund", pattern: "POST /api/customer/agent/orders/{id}/refund"},
		{name: "set top agent", mux: adminMux, method: http.MethodPost, path: "/api/agent/top-agent", pattern: "POST /api/agent/top-agent"},
		{name: "list admin tiers", mux: adminMux, method: http.MethodGet, path: "/api/agent/tiers", pattern: "GET /api/agent/tiers"},
		{name: "save admin tier", mux: adminMux, method: http.MethodPost, path: "/api/agent/tiers", pattern: "POST /api/agent/tiers"},
		{name: "list platform invites", mux: adminMux, method: http.MethodGet, path: "/api/agent/platform-invites", pattern: "GET /api/agent/platform-invites"},
		{name: "create platform invite", mux: adminMux, method: http.MethodPost, path: "/api/agent/platform-invites", pattern: "POST /api/agent/platform-invites"},
		{name: "revoke platform invite", mux: adminMux, method: http.MethodDelete, path: "/api/agent/platform-invites/seed-code", pattern: "DELETE /api/agent/platform-invites/{code}"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, pattern := test.mux.Handler(httptest.NewRequest(test.method, test.path, nil))
			if pattern != test.pattern {
				t.Fatalf("route pattern = %q, want %q", pattern, test.pattern)
			}
		})
	}
}

func TestLegacyAgentRateProtocolRequiresUpgrade(t *testing.T) {
	t.Setenv("CODEXFLOW_AGENT_V1", "1")
	publicMux := http.NewServeMux()
	registerAgentRoutes(&Server{}, publicMux, http.NewServeMux())

	response := httptest.NewRecorder()
	publicMux.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/customer/agent/rate", strings.NewReader(
		`{"child_organization_id":"org_legacy","rate":1.2}`,
	)))
	if response.Code != http.StatusUpgradeRequired {
		t.Fatalf("status=%d want %d; body=%q", response.Code, http.StatusUpgradeRequired, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "/rate/preview") || !strings.Contains(response.Body.String(), "/rate/commit") {
		t.Fatalf("upgrade response must name the safe protocol: %q", response.Body.String())
	}
}

func TestCustomerAgentChildrenResponseIncludesOnlySelfPortalMeta(t *testing.T) {
	rate := 1.4
	parentAgentName := "直属代理"
	response := CustomerAgentChildrenResponse{
		Children: []AgentChildSummary{{
			OrganizationPublic: "org_child",
			Account:            "child",
			Rate:               1.6,
		}},
		AgentOrganizationPortalMeta: AgentOrganizationPortalMeta{
			Rate:               1.2,
			IsTopAgent:         true,
			InviteCode:         "INV-SELF",
			InviteDefaultRate:  &rate,
			ParentAgentName:    &parentAgentName,
			ContactInfo:        "wx:self",
			ParentContactInfo:  "wx:parent",
			Announcement:       "self-notice",
			ParentAnnouncement: "parent-notice",
		},
	}
	payload, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatal(err)
	}
	if body["invite_code"] != "INV-SELF" || body["invite_default_rate"] != 1.4 {
		t.Fatalf("self invite metadata missing: %s", payload)
	}
	if body["parent_agent_name"] != parentAgentName {
		t.Fatalf("parent agent name missing from response root: %s", payload)
	}
	if body["contact_info"] != "wx:self" || body["parent_contact_info"] != "wx:parent" {
		t.Fatalf("contact metadata missing from response root: %s", payload)
	}
	if body["announcement"] != "self-notice" || body["parent_announcement"] != "parent-notice" {
		t.Fatalf("announcement metadata missing from response root: %s", payload)
	}
	children, ok := body["children"].([]any)
	if !ok || len(children) != 1 {
		t.Fatalf("children = %#v", body["children"])
	}
	child, ok := children[0].(map[string]any)
	if !ok {
		t.Fatalf("child = %#v", children[0])
	}
	if _, exposed := child["invite_code"]; exposed {
		t.Fatalf("child invite code leaked in response: %s", payload)
	}
	if _, exposed := child["parent_agent_name"]; exposed {
		t.Fatalf("parent agent name leaked into child item: %s", payload)
	}
	if _, exposed := child["contact_info"]; exposed {
		t.Fatalf("child contact leaked in response: %s", payload)
	}
	if _, exposed := child["parent_contact_info"]; exposed {
		t.Fatalf("parent contact leaked into child item: %s", payload)
	}
	if _, exposed := child["announcement"]; exposed {
		t.Fatalf("child announcement leaked in response: %s", payload)
	}
	if _, exposed := child["parent_announcement"]; exposed {
		t.Fatalf("parent announcement leaked into child item: %s", payload)
	}
	if strings.Count(string(payload), `"invite_code"`) != 1 {
		t.Fatalf("invite_code must appear only at self-response root: %s", payload)
	}
	if strings.Count(string(payload), `"parent_agent_name"`) != 1 {
		t.Fatalf("parent_agent_name must appear only at response root: %s", payload)
	}
	if strings.Count(string(payload), `"contact_info"`) != 1 {
		t.Fatalf("contact_info must appear only at self-response root: %s", payload)
	}
	if strings.Count(string(payload), `"parent_contact_info"`) != 1 {
		t.Fatalf("parent_contact_info must appear only at response root: %s", payload)
	}
	if strings.Count(string(payload), `"announcement"`) != 1 {
		t.Fatalf("announcement must appear only at self-response root: %s", payload)
	}
	if strings.Count(string(payload), `"parent_announcement"`) != 1 {
		t.Fatalf("parent_announcement must appear only at response root: %s", payload)
	}

	rootPayload, err := json.Marshal(CustomerAgentChildrenResponse{})
	if err != nil {
		t.Fatal(err)
	}
	var rootBody map[string]any
	if err := json.Unmarshal(rootPayload, &rootBody); err != nil {
		t.Fatal(err)
	}
	if value, exists := rootBody["parent_agent_name"]; !exists || value != nil {
		t.Fatalf("root organization parent_agent_name must be explicit null: %s", rootPayload)
	}
}

func TestNewServerExposesCustomerAgentChildren(t *testing.T) {
	t.Setenv("CODEXFLOW_AGENT_V1", "0")
	store := openTestStore(t)
	defer store.Close()

	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/customer/agent/children", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d; body=%q", response.Code, http.StatusServiceUnavailable, response.Body.String())
	}

	orderResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(orderResponse, httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders", nil))
	if orderResponse.Code != http.StatusServiceUnavailable {
		t.Fatalf("orders status = %d, want %d; body=%q", orderResponse.Code, http.StatusServiceUnavailable, orderResponse.Body.String())
	}

	downloadResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(downloadResponse, httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders/cus_0123456789abcdef/download", nil))
	if downloadResponse.Code != http.StatusServiceUnavailable {
		t.Fatalf("download status = %d, want %d; body=%q", downloadResponse.Code, http.StatusServiceUnavailable, downloadResponse.Body.String())
	}

	refundResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(refundResponse, httptest.NewRequest(http.MethodPost, "/api/customer/agent/orders/cus_0123456789abcdef/refund", strings.NewReader("{}")))
	if refundResponse.Code != http.StatusServiceUnavailable {
		t.Fatalf("refund status = %d, want %d; body=%q", refundResponse.Code, http.StatusServiceUnavailable, refundResponse.Body.String())
	}
}
