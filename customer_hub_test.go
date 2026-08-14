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
	payload := BuildSub2ImportPayload(`{"email":"a@b.c"}`, "a@b.c", []int{8}, 20, true)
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
