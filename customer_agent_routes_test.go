package main

import (
	"net/http"
	"net/http/httptest"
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
		{name: "change rate", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/rate", pattern: "POST /api/customer/agent/rate"},
		{name: "reset password", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/reset-password", pattern: "POST /api/customer/agent/reset-password"},
		{name: "create invite", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/invite", pattern: "POST /api/customer/agent/invite"},
		{name: "list tiers", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/tiers", pattern: "GET /api/customer/agent/tiers"},
		{name: "mint CDK", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/cdk/mint", pattern: "POST /api/customer/agent/cdk/mint"},
		{name: "list CDK batches", mux: publicMux, method: http.MethodGet, path: "/api/customer/agent/cdk/batches", pattern: "GET /api/customer/agent/cdk/batches"},
		{name: "revoke CDK batch", mux: publicMux, method: http.MethodPost, path: "/api/customer/agent/cdk/revoke", pattern: "POST /api/customer/agent/cdk/revoke"},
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
}
