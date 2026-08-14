package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCustomerSessionPersistsUntilLogout(t *testing.T) {
	if customerSessionLifetime < 365*24*time.Hour {
		t.Fatalf("customerSessionLifetime=%s, want at least one year so login does not expire until logout", customerSessionLifetime)
	}
	if customerSessionIdle < customerSessionLifetime {
		t.Fatalf("customerSessionIdle=%s shorter than lifetime %s; idle must not kick a live login", customerSessionIdle, customerSessionLifetime)
	}
}

func TestCustomerResetPasswordRequiresRepository(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	server, err := NewServer(store)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/customer/auth/reset-password", bytes.NewReader([]byte(`{"email":"a@example.test","password":"correct-horse","password_confirmation":"correct-horse","verify_code":"123456"}`)))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("reset without customer repository = %d %s", response.Code, response.Body.String())
	}
}
