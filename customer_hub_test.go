package main

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestNormalizeHubBaseURL(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_ALLOW_INSECURE", "")
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "")
	got, err := normalizeHubBaseURL("https://hub.example.com/v1/")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://hub.example.com/v1" {
		t.Fatalf("got %q", got)
	}
	if _, err := normalizeHubBaseURL("http://insecure.example"); err == nil {
		t.Fatal("http accepted without insecure flag")
	}
	t.Setenv("CODEXFLOW_HUB_ALLOW_INSECURE", "1")
	gotHTTP, err := normalizeHubBaseURL("http://67.21.84.82:8317/")
	if err != nil {
		t.Fatalf("http should work with HUB_ALLOW_INSECURE: %v", err)
	}
	if gotHTTP != "http://67.21.84.82:8317" {
		t.Fatalf("got %q", gotHTTP)
	}
}

func TestBuildSub2ImportPayload(t *testing.T) {
	payload := BuildSub2ImportPayload(`{"email":"a@b.c"}`, "a@b.c", []int{8}, 20, 3, true)
	raw, _ := json.Marshal(payload)
	if !json.Valid(raw) {
		t.Fatal("invalid json")
	}
	if payload["confirm_mixed_channel_risk"] != true {
		t.Fatal("missing risk confirm")
	}
	if payload["content"] != `{"email":"a@b.c"}` {
		t.Fatalf("content = %#v", payload["content"])
	}
	if payload["concurrency"] != 20 {
		t.Fatalf("concurrency = %#v", payload["concurrency"])
	}
	if payload["priority"] != 3 {
		t.Fatalf("priority = %#v, must stay independent of concurrency", payload["priority"])
	}
	if payload["schedulable"] != true {
		t.Fatalf("schedulable = %#v, import must default to true", payload["schedulable"])
	}
}

func TestBuildSub2ImportPayloadDefaultsPriorityAndSchedulable(t *testing.T) {
	payload := BuildSub2ImportPayload(`{"email":"a@b.c"}`, "a@b.c", nil, 0, -8, false)
	if payload["concurrency"] != 20 {
		t.Fatalf("default concurrency = %#v", payload["concurrency"])
	}
	if payload["priority"] != 0 {
		t.Fatalf("negative priority should clamp to 0, got %#v", payload["priority"])
	}
	if payload["schedulable"] != true {
		t.Fatal("schedulable must stay true even when omitted from Hub settings")
	}
	high := BuildSub2ImportPayload("{}", "n", []int{}, 30, 5000, true)
	if high["priority"] != 1000 {
		t.Fatalf("priority above 1000 should clamp, got %#v", high["priority"])
	}
	if high["concurrency"] == high["priority"] {
		t.Fatal("priority must not copy concurrency")
	}
}

func TestNormalizeHubAccountPriority(t *testing.T) {
	if got := normalizeHubAccountPriority(-1); got != 0 {
		t.Fatalf("negative = %d", got)
	}
	if got := normalizeHubAccountPriority(0); got != 0 {
		t.Fatalf("zero = %d", got)
	}
	if got := normalizeHubAccountPriority(7); got != 7 {
		t.Fatalf("passthrough = %d", got)
	}
	if got := normalizeHubAccountPriority(1000); got != 1000 {
		t.Fatalf("max = %d", got)
	}
	if got := normalizeHubAccountPriority(1001); got != 1000 {
		t.Fatalf("clamp = %d", got)
	}
}

func TestCustomerHubLiveAllowedDefaultOff(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "")
	if customerHubLiveAllowed() {
		t.Fatal("live push must default off")
	}
	t.Setenv("CODEXFLOW_HUB_LIVE_PUSH", "1")
	if !customerHubLiveAllowed() {
		t.Fatal("live push flag ignored")
	}
}

func TestResolveCustomerHubLivePush(t *testing.T) {
	enabled := true
	disabled := false

	if got, err := resolveCustomerHubLivePush(true, nil, false); err != nil || !got {
		t.Fatalf("nil request must preserve stored setting: got=%v err=%v", got, err)
	}
	if got, err := resolveCustomerHubLivePush(true, &disabled, true); err != nil || got {
		t.Fatalf("customer disable failed: got=%v err=%v", got, err)
	}
	if got, err := resolveCustomerHubLivePush(false, &enabled, true); err != nil || !got {
		t.Fatalf("customer enable failed: got=%v err=%v", got, err)
	}
	if _, err := resolveCustomerHubLivePush(false, &enabled, false); !errors.Is(err, ErrCustomerHubLivePushDisabled) {
		t.Fatalf("live push enabled while global gate is closed: %v", err)
	}
}
