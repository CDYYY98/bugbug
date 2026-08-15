package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestArrivalMailEnabledDefaultOn(t *testing.T) {
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_ENABLED", "")
	if !arrivalMailEnabled() {
		t.Fatal("arrival mail should default on")
	}
}

func TestArrivalMailEnabledOff(t *testing.T) {
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_ENABLED", "0")
	if arrivalMailEnabled() {
		t.Fatal("arrival mail should honor explicit off")
	}
}

func TestArrivalMailRecipientIntervalDefaultAndClamp(t *testing.T) {
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_INTERVAL_MIN", "")
	if got := arrivalMailRecipientInterval(); got != 30*time.Minute {
		t.Fatalf("default interval = %s, want 30m", got)
	}
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_INTERVAL_MIN", "0")
	if got := arrivalMailRecipientInterval(); got != 30*time.Minute {
		t.Fatalf("zero interval = %s, want default 30m", got)
	}
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_INTERVAL_MIN", "60")
	if got := arrivalMailRecipientInterval(); got != time.Hour {
		t.Fatalf("interval = %s, want 1h", got)
	}
}

func TestFormatArrivalMailSingleAndDigest(t *testing.T) {
	subject, body := formatArrivalMail([]arrivalMailOrder{{
		PublicID: "cus_one", Delivered: 3, Quantity: 3,
	}})
	if subject != "【BugTeam】提货已全部到货" {
		t.Fatalf("single subject = %q", subject)
	}
	if !strings.Contains(body, "订单 cus_one 已全部到货（3/3）") || !strings.Contains(body, "/cus_one/download") {
		t.Fatalf("single body = %q", body)
	}

	subject, body = formatArrivalMail([]arrivalMailOrder{
		{PublicID: "cus_a", Delivered: 2, Quantity: 2},
		{PublicID: "cus_b", Delivered: 10, Quantity: 10},
	})
	if subject != "【BugTeam】提货到货汇总（2 单）" {
		t.Fatalf("digest subject = %q", subject)
	}
	if !strings.Contains(body, "- cus_a  2/2") || !strings.Contains(body, "- cus_b  10/10") {
		t.Fatalf("digest body = %q", body)
	}
	if strings.Contains(body, "部分到货") {
		t.Fatal("digest must not mention partial arrival")
	}
}

func TestUniqueArrivalMailOrdersDedupesWaves(t *testing.T) {
	orders := uniqueArrivalMailOrders([]arrivalMailTake{
		{TakeID: "t1", PublicID: "cus_a", Delivered: 1, Quantity: 3},
		{TakeID: "t2", PublicID: "cus_a", Delivered: 3, Quantity: 3},
		{TakeID: "t3", PublicID: "cus_b", Delivered: 1, Quantity: 1},
	})
	if len(orders) != 2 || orders[0].PublicID != "cus_a" || orders[0].Delivered != 3 || orders[1].PublicID != "cus_b" {
		t.Fatalf("orders = %#v", orders)
	}
}

func TestSMTPArrivalMailBackoffDetectsQuota(t *testing.T) {
	after, ok := smtpArrivalMailBackoff(errors.New("552 Main Account Daily sending quota exceeded"))
	if !ok || after != arrivalMailBackoffBase {
		t.Fatalf("quota backoff = %s ok=%v", after, ok)
	}
	after, ok = smtpArrivalMailBackoff(errors.New("421 Service not available"))
	if !ok || after != arrivalMailBackoffShort {
		t.Fatalf("421 backoff = %s ok=%v", after, ok)
	}
	if _, ok := smtpArrivalMailBackoff(errors.New("dial tcp timeout")); ok {
		t.Fatal("timeout should not trigger global backoff")
	}
	if _, ok := smtpArrivalMailBackoff(errors.New("sha256=...552abc...")); ok {
		t.Fatal("hash containing 552 must not look like quota")
	}
}

func TestArrivalMailWorkerBackoffDoublesThenCaps(t *testing.T) {
	server := &Server{}
	now := time.Date(2026, 8, 16, 1, 0, 0, 0, time.UTC)
	server.noteArrivalMailBackoff(now, 15*time.Minute)
	if got := server.arrivalMailBackoffRemaining(now); got != 15*time.Minute {
		t.Fatalf("first backoff remaining = %s", got)
	}
	server.noteArrivalMailBackoff(now, 15*time.Minute)
	if got := server.arrivalMailBackoffRemaining(now); got != 30*time.Minute {
		t.Fatalf("second backoff remaining = %s", got)
	}
	server.noteArrivalMailBackoff(now, 15*time.Minute)
	if got := server.arrivalMailBackoffRemaining(now); got != time.Hour {
		t.Fatalf("third backoff remaining = %s", got)
	}
	server.noteArrivalMailBackoff(now, 15*time.Minute)
	if got := server.arrivalMailBackoffRemaining(now); got != time.Hour {
		t.Fatalf("capped backoff remaining = %s", got)
	}
	if server.arrivalMailBackoffRemaining(now.Add(time.Hour)) != 0 {
		t.Fatal("backoff should expire")
	}
	server.clearArrivalMailBackoff()
	if server.arrivalMailBackoffRemaining(now) != 0 || server.arrivalMailBackoffLevel != 0 {
		t.Fatal("clear should reset backoff")
	}
}

func newTestSMTPMailer(sendFn func(to, subject, body string) error) *SMTPMailer {
	return &SMTPMailer{
		config: SMTPMailerConfig{Enabled: true, Host: "localhost", From: "noreply@example.test", FromName: "BugTeam"},
		sendFn: sendFn,
	}
}
