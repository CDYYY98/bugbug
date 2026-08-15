package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

func TestPublicStatusOmitsInternalRuntimeMetrics(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	config, err := pgxpool.ParseConfig("postgres://runtime-status:unused@127.0.0.1:1/runtime-status?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	server.customers = &CustomerRepository{database: &SupplyPostgres{
		oltp: pool, worker: pool, pool: pool,
	}}

	started := time.Now()
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/public/status", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("public status = %d %s", response.Code, response.Body.String())
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("public status touched the unavailable runtime database: %s", elapsed)
	}
	for _, internal := range []string{
		"oltp_acquired",
		"worker_acquired",
		"workspace_leases_held",
		"push_jobs_running",
		"worker_breaker_open",
	} {
		if strings.Contains(response.Body.String(), internal) {
			t.Fatalf("public status leaked %q: %s", internal, response.Body.String())
		}
	}
}

func TestAdminRuntimeStatusRequiresAuthAndDegradesWithoutDatabase(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	hash, err := bcrypt.GenerateFromPassword([]byte("runtime-status-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	server.auth = &serverBasicAuth{username: "runtime-admin", passwordHash: hash, customers: server.customers}

	unauthorized := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/admin/api/runtime/status", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized runtime status = %d, want 401", unauthorized.Code)
	}

	request := httptest.NewRequest(http.MethodGet, "/admin/api/runtime/status", nil)
	request.SetBasicAuth("runtime-admin", "runtime-status-password")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"status":"degraded"`) ||
		!strings.Contains(response.Body.String(), `"runtime_database"`) ||
		!strings.Contains(response.Body.String(), `"worker_breaker_open"`) {
		t.Fatalf("admin runtime status = %d %s", response.Code, response.Body.String())
	}
}
