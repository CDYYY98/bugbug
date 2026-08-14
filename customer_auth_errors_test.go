package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClassifyCustomerRegisterErrorCoversKnownFailures(t *testing.T) {
	cases := []struct {
		err   error
		field string
		code  string
		want  string
	}{
		{ErrCustomerLoginChars, "username", "customer_username_chars", "不能用中文"},
		{ErrCustomerLoginLength, "username", "customer_username_length", "3–64"},
		{ErrCustomerEmailInvalid, "email", "customer_email_invalid", "邮箱格式"},
		{ErrWeakPassword, "password", "customer_password_invalid", "8–72"},
		{ErrEmailOTPInvalid, "verify_code", "customer_otp_invalid", "验证码错误"},
		{ErrEmailOTPExhausted, "verify_code", "customer_otp_exhausted", "重新发送"},
		{ErrAgentInviteRequired, "invite_code", "customer_invite_required", "邀请码"},
		{ErrAgentInviteInvalid, "invite_code", "customer_invite_invalid", "邀请码无效"},
		{errCustomerUsernameTaken, "username", "customer_username_taken", "用户名已被注册"},
		{errCustomerEmailTaken, "email", "customer_email_taken", "邮箱已注册"},
	}
	for _, test := range cases {
		got := classifyCustomerRegisterError(test.err)
		if got.Field != test.field || got.Code != test.code || !strings.Contains(got.Message, test.want) {
			t.Fatalf("register error %v = %#v, want field %q code %q containing %q", test.err, got, test.field, test.code, test.want)
		}
		if strings.Contains(got.Message, "注册信息无效") {
			t.Fatalf("generic register message for %v: %q", test.err, got.Message)
		}
	}
}

func TestClassifyCustomerLoginErrorCoversKnownFailures(t *testing.T) {
	cases := []struct {
		err   error
		field string
		want  string
	}{
		{ErrCustomerAccountRequired, "account", "请填写邮箱或用户名"},
		{ErrCustomerPasswordRequired, "password", "请填写密码"},
		{ErrCustomerLoginChars, "account", "不能用中文"},
		{ErrCustomerEmailInvalid, "account", "邮箱格式"},
		{ErrCustomerCredentials, "password", "邮箱/用户名或密码错误"},
	}
	for _, test := range cases {
		got := classifyCustomerLoginError(test.err)
		if got.Field != test.field || !strings.Contains(got.Message, test.want) {
			t.Fatalf("login error %v = %#v, want field %q containing %q", test.err, got, test.field, test.want)
		}
	}
}

func TestRegisterRejectsChineseUsernameBeforeRepository(t *testing.T) {
	_, err := (*CustomerRepository)(nil).RegisterWithEmailOTP(t.Context(), "owner@example.test", "天天亏本", "correct-horse", "123456", "INV-1", "", time.Now())
	if !errors.Is(err, ErrCustomerLoginChars) {
		t.Fatalf("chinese username error = %v, want %v", err, ErrCustomerLoginChars)
	}
	got := classifyCustomerRegisterError(err)
	if got.Field != "username" || !strings.Contains(got.Message, "不能用中文") {
		t.Fatalf("classified chinese username = %#v", got)
	}
}

func TestAuthenticateRejectsChineseAccount(t *testing.T) {
	_, err := (&CustomerRepository{}).Authenticate(t.Context(), "天天亏本", "correct-horse")
	if !errors.Is(err, ErrCustomerLoginChars) {
		t.Fatalf("chinese login error = %v, want %v", err, ErrCustomerLoginChars)
	}
}

func TestCustomerSessionTokenPrefersHeader(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/api/customer/me", nil)
	request.Header.Set("X-Customer-Session", "header-session")
	request.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: "cookie-session"})
	got, err := customerSessionToken(request)
	if err != nil || got != "header-session" {
		t.Fatalf("session token = %q %v, want header-session", got, err)
	}
}

func TestRequireCustomerSessionDoesNotClearCookieOnUnauthorized(t *testing.T) {
	server := &Server{customers: &CustomerRepository{}}
	request := httptest.NewRequest(http.MethodGet, "/api/customer/me", nil)
	request.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: "stale-token"})
	response := httptest.NewRecorder()
	server.customerMe(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("stale session status = %d %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "客户登录已失效") {
		t.Fatalf("stale session still uses login-expired copy: %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "请先登录") {
		t.Fatalf("stale session body = %s", response.Body.String())
	}
	if cookies := response.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("unauthorized session must not Set-Cookie, got %#v", cookies)
	}
}
