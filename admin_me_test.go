package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestAdminMeReturnsOnlySafeCurrentActorFields(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	customers := &CustomerRepository{}
	server := &Server{
		auth:      &serverBasicAuth{username: "owner", passwordHash: hash, customers: customers},
		customers: customers,
		mux:       http.NewServeMux(),
	}
	server.mux.HandleFunc("GET /admin/api/me", server.adminMe)

	request := httptest.NewRequest(http.MethodGet, "/admin/api/me", nil)
	request.SetBasicAuth("owner", "password")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("admin me status = %d, want %d: %s", response.Code, http.StatusOK, response.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["username"] != "owner" || payload["role"] != adminRoleAdmin || payload["can_supply"] != true {
		t.Fatalf("unexpected admin me payload: %#v", payload)
	}
	if len(payload) != 3 {
		t.Fatalf("admin me exposed unexpected fields: %#v", payload)
	}
	for key := range payload {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "password") || strings.Contains(lower, "hash") || strings.Contains(lower, "token") {
			t.Fatalf("admin me exposed sensitive field %q", key)
		}
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("admin me Cache-Control = %q, want no-store", got)
	}
}

func TestAdminMeRequiresAuthentication(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	customers := &CustomerRepository{}
	server := &Server{
		auth:      &serverBasicAuth{username: "owner", passwordHash: hash, customers: customers},
		customers: customers,
		mux:       http.NewServeMux(),
	}
	server.mux.HandleFunc("GET /admin/api/me", server.adminMe)

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/api/me", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated admin me status = %d, want %d", response.Code, http.StatusUnauthorized)
	}
}

func TestAdminPagesDisplayCurrentActorAndExplainSupplyRoles(t *testing.T) {
	checks := map[string][]string{
		"templates/admin_customers.html": {
			`id="current-username"`,
			`id="current-role"`,
			`api('/admin/api/me')`,
			"admin 后台账号可直接网页供货 · supplier Key 仅限 viewer/operator",
		},
		"templates/index.html": {
			`id="current-username"`,
			`id="current-role"`,
		},
		"static/app.js": {
			`requestJson("/api/me")`,
			"admin 后台账号可直接网页供货 · supplier Key 仅限 viewer/operator",
		},
	}
	for filename, fragments := range checks {
		data, err := webAssets.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		page := string(data)
		for _, fragment := range fragments {
			if !strings.Contains(page, fragment) {
				t.Fatalf("%s missing %q", filename, fragment)
			}
		}
	}
}
