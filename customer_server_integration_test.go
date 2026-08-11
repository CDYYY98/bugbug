package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestCustomerServerPostgresLoginLifecycle(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	defer resetCustomerTestData(t, database)
	store := openTestStore(t)
	defer store.Close()
	t.Setenv("CODEXFLOW_ADMIN_USERNAME", "")
	t.Setenv("CODEXFLOW_ADMIN_PASSWORD_HASH", "")
	server, err := NewServer(store, database)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	onboardingBody := []byte(`{"organization_name":"Portal Test","email":"portal@example.test","display_name":"Portal Owner","password":"correct-horse-battery-staple"}`)
	onboarding := httptest.NewRequest(http.MethodPost, "/admin/api/customers", bytes.NewReader(onboardingBody))
	onboarding.Header.Set("Content-Type", "application/json")
	onboardingResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(onboardingResponse, onboarding)
	if onboardingResponse.Code != http.StatusCreated || bytes.Contains(onboardingResponse.Body.Bytes(), []byte("correct-horse")) {
		t.Fatalf("customer onboarding response = %d %s", onboardingResponse.Code, onboardingResponse.Body.String())
	}

	loginBody := []byte(`{"email":"portal@example.test","password":"correct-horse-battery-staple"}`)
	login := httptest.NewRequest(http.MethodPost, "/api/customer/login", bytes.NewReader(loginBody))
	login.Header.Set("Content-Type", "application/json")
	loginResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(loginResponse, login)
	if loginResponse.Code != http.StatusOK || bytes.Contains(loginResponse.Body.Bytes(), []byte("correct-horse")) {
		t.Fatalf("login response = %d %s", loginResponse.Code, loginResponse.Body.String())
	}
	cookies := loginResponse.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != customerSessionCookie || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("customer session cookie = %#v", cookies)
	}

	dashboard := httptest.NewRequest(http.MethodGet, "/api/customer/dashboard", nil)
	dashboard.AddCookie(cookies[0])
	dashboardResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(dashboardResponse, dashboard)
	if dashboardResponse.Code != http.StatusOK {
		t.Fatalf("dashboard response = %d %s", dashboardResponse.Code, dashboardResponse.Body.String())
	}
	var payload CustomerDashboard
	if err := json.Unmarshal(dashboardResponse.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Customer.Account != "portal@example.test" || payload.Customer.OrganizationPublic == "" || payload.Wallet.AvailableFen != 0 {
		t.Fatalf("unexpected dashboard payload: %#v", payload)
	}

	logout := httptest.NewRequest(http.MethodPost, "/api/customer/logout", nil)
	logout.AddCookie(cookies[0])
	logoutResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(logoutResponse, logout)
	if logoutResponse.Code != http.StatusNoContent {
		t.Fatalf("logout response = %d %s", logoutResponse.Code, logoutResponse.Body.String())
	}
	unauthenticated := httptest.NewRequest(http.MethodGet, "/api/customer/me", nil)
	unauthenticated.AddCookie(cookies[0])
	unauthenticatedResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthenticatedResponse, unauthenticated)
	if unauthenticatedResponse.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session response = %d %s", unauthenticatedResponse.Code, unauthenticatedResponse.Body.String())
	}
}

func TestCustomerServerPostgresRegistrationLifecycle(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	defer resetCustomerTestData(t, database)
	now := time.Now().UTC().Truncate(time.Microsecond)
	invite, err := NewCustomerRepository(database).CreatePlatformInviteCode(
		ctx, AdminActor{Username: "registration-admin", Role: adminRoleAdmin}, 1.0, now,
	)
	if err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t)
	defer store.Close()
	t.Setenv("CODEXFLOW_ADMIN_USERNAME", "")
	t.Setenv("CODEXFLOW_ADMIN_PASSWORD_HASH", "")
	t.Setenv("CODEXFLOW_EMAIL_OTP_DEV_CAPTURE", "1")
	server, err := NewServer(store, database)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	sendCodeBody := []byte(`{"email":"signup-owner@example.test","scene":"register"}`)
	sendCode := httptest.NewRequest(http.MethodPost, "/api/customer/auth/send-verify-code", bytes.NewReader(sendCodeBody))
	sendCode.Header.Set("Content-Type", "application/json")
	sendCodeResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(sendCodeResponse, sendCode)
	if sendCodeResponse.Code != http.StatusOK {
		t.Fatalf("send registration code response = %d %s", sendCodeResponse.Code, sendCodeResponse.Body.String())
	}
	otpEmail, otpCode := server.customers.DevLastEmailOTP()
	if otpEmail != "signup-owner@example.test" || otpCode == "" {
		t.Fatalf("captured registration OTP = email %q code length %d", otpEmail, len(otpCode))
	}
	body, err := json.Marshal(map[string]string{
		"username":              "signup-owner",
		"email":                 otpEmail,
		"password":              "correct-horse-battery-staple",
		"password_confirmation": "correct-horse-battery-staple",
		"verify_code":           otpCode,
		"invite_code":           invite.Code,
	})
	if err != nil {
		t.Fatal(err)
	}
	register := httptest.NewRequest(http.MethodPost, "/api/customer/register", bytes.NewReader(body))
	register.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, register)
	if response.Code != http.StatusCreated || bytes.Contains(response.Body.Bytes(), []byte("correct-horse")) {
		t.Fatalf("registration response = %d %s", response.Code, response.Body.String())
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != customerSessionCookie || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatalf("registration session cookie = %#v", cookies)
	}
	dashboard := httptest.NewRequest(http.MethodGet, "/api/customer/dashboard", nil)
	dashboard.AddCookie(cookies[0])
	dashboardResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(dashboardResponse, dashboard)
	if dashboardResponse.Code != http.StatusOK || !bytes.Contains(dashboardResponse.Body.Bytes(), []byte(`"account":"signup-owner"`)) {
		t.Fatalf("registration dashboard response = %d %s", dashboardResponse.Code, dashboardResponse.Body.String())
	}
	logout := httptest.NewRequest(http.MethodPost, "/api/customer/logout", nil)
	logout.AddCookie(cookies[0])
	logoutResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(logoutResponse, logout)
	if logoutResponse.Code != http.StatusNoContent {
		t.Fatalf("registration logout response = %d %s", logoutResponse.Code, logoutResponse.Body.String())
	}
	loginBody := []byte(`{"account":"signup-owner","password":"correct-horse-battery-staple"}`)
	login := httptest.NewRequest(http.MethodPost, "/api/customer/login", bytes.NewReader(loginBody))
	login.Header.Set("Content-Type", "application/json")
	loginResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(loginResponse, login)
	if loginResponse.Code != http.StatusOK {
		t.Fatalf("account login response = %d %s", loginResponse.Code, loginResponse.Body.String())
	}
	duplicate := httptest.NewRequest(http.MethodPost, "/api/customer/register", bytes.NewReader(body))
	duplicate.Header.Set("Content-Type", "application/json")
	duplicateResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(duplicateResponse, duplicate)
	if duplicateResponse.Code != http.StatusConflict {
		t.Fatalf("duplicate registration response = %d %s", duplicateResponse.Code, duplicateResponse.Body.String())
	}
}
