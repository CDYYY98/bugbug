package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestLoadServerBasicAuth(t *testing.T) {
	t.Setenv("CODEXFLOW_ADMIN_USERNAME", "")
	t.Setenv("CODEXFLOW_ADMIN_PASSWORD_HASH", "")
	auth, err := loadServerBasicAuth()
	if err != nil || auth != nil {
		t.Fatalf("empty auth config = %#v, %v", auth, err)
	}
	t.Setenv("CODEXFLOW_ADMIN_USERNAME", "operator")
	if _, err := loadServerBasicAuth(); err == nil {
		t.Fatal("partial auth config was accepted")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("correct horse battery staple"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEXFLOW_ADMIN_PASSWORD_HASH", string(hash))
	auth, err = loadServerBasicAuth()
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.SetBasicAuth("operator", "correct horse battery staple")
	if !auth.authorize(request) {
		t.Fatal("correct credentials were rejected")
	}
	request.SetBasicAuth("operator", "wrong")
	if auth.authorize(request) {
		t.Fatal("wrong password was accepted")
	}
}

func TestServerBasicAuthHandler(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{auth: &serverBasicAuth{username: "operator", passwordHash: hash}, mux: http.NewServeMux()}
	server.mux.HandleFunc("GET /admin/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	server.mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("missing authorization status = %d, want %d", response.Code, http.StatusUnauthorized)
	}
	if response.Header().Get("WWW-Authenticate") == "" {
		t.Fatal("authentication challenge is missing")
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/", nil)
	request.SetBasicAuth("operator", "password")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("authenticated status = %d, want %d", response.Code, http.StatusNoContent)
	}
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("public route status = %d, want %d", response.Code, http.StatusNoContent)
	}
}
