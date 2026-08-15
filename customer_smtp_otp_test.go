package main

import (
	"os"
	"testing"
)

func TestLoadSMTPMailerConfigDefaults(t *testing.T) {
	t.Setenv("CODEXFLOW_SMTP_ENABLED", "1")
	t.Setenv("CODEXFLOW_SMTP_HOST", "smtp.resend.com")
	t.Setenv("CODEXFLOW_SMTP_PORT", "465")
	t.Setenv("CODEXFLOW_SMTP_FROM", "")
	t.Setenv("CODEXFLOW_SMTP_FROM_NAME", "")
	_ = os.Unsetenv("CODEXFLOW_SMTP_SSL")
	cfg := loadSMTPMailerConfig()
	if !cfg.Enabled || cfg.Host != "smtp.resend.com" || cfg.Port != 465 {
		t.Fatalf("unexpected cfg %#v", cfg)
	}
	if cfg.From != "noreply@akkkkk.top" || cfg.FromName != "BugTeam" {
		t.Fatalf("unexpected from %#v", cfg)
	}
	if !cfg.SSL {
		t.Fatal("expected SSL default true")
	}
}

func TestHashEmailOTPStable(t *testing.T) {
	t.Setenv("CODEXFLOW_EMAIL_OTP_PEPPER", "test-pepper")
	if hashEmailOTP("123456") == "" || hashEmailOTP("123456") != hashEmailOTP("123456") {
		t.Fatal("otp hash unstable")
	}
	if hashEmailOTP("123456") == hashEmailOTP("654321") {
		t.Fatal("otp hash collision")
	}
}

func TestCustomerRegisterEmailOTPRequiredPolicy(t *testing.T) {
	t.Setenv("CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP", "")
	if !customerRegisterEmailOTPRequired() {
		t.Fatal("register email OTP must stay required by default")
	}
	t.Setenv("CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP", "1")
	if !customerRegisterEmailOTPRequired() {
		t.Fatal("explicit 1 must keep register email OTP required")
	}
	t.Setenv("CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP", "0")
	if customerRegisterEmailOTPRequired() {
		t.Fatal("0 must disable register email OTP")
	}
	t.Setenv("CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP", "false")
	if customerRegisterEmailOTPRequired() {
		t.Fatal("false must disable register email OTP")
	}
}
