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
	gotHTTP, err := normalizeHubBaseURL("http://hub.example.com:8317/")
	if err != nil {
		t.Fatalf("public http hub must be accepted: %v", err)
	}
	if gotHTTP != "http://hub.example.com:8317" {
		t.Fatalf("got %q", gotHTTP)
	}
	t.Setenv("CODEXFLOW_HUB_ALLOW_INSECURE", "true")
	gotPrivate, err := normalizeHubBaseURL("http://10.0.0.8:8317/")
	if err != nil {
		t.Fatalf("private http should work with HUB_ALLOW_INSECURE: %v", err)
	}
	if gotPrivate != "http://10.0.0.8:8317" {
		t.Fatalf("got %q", gotPrivate)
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
	if payload["load_factor"] != defaultCustomerHubAccountLoadFactor {
		t.Fatalf("load_factor = %#v", payload["load_factor"])
	}
	extra := payload["extra"].(map[string]any)
	if extra["openai_passthrough"] != false {
		t.Fatalf("default passthrough extra = %#v", extra)
	}
	if extra["openai_long_context_billing_enabled"] != false {
		t.Fatalf("default long-context billing extra = %#v", extra)
	}
	credentialExtras := payload["credential_extras"].(map[string]any)
	if mapping := credentialExtras["model_mapping"].(map[string]string); len(mapping) != 0 {
		t.Fatalf("default model mapping = %#v", mapping)
	}
	if _, exists := payload["schedulable"]; exists {
		t.Fatalf("B-S2-06: import JSON must not send schedulable: %#v", payload)
	}
	if payload["update_existing"] != false {
		t.Fatalf("Sub2 import must force update_existing=false, got %#v", payload["update_existing"])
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
	if _, exists := payload["schedulable"]; exists {
		t.Fatal("B-S2-06: import JSON must not send schedulable")
	}
	high := BuildSub2ImportPayload("{}", "n", []int{}, 30, 5000, true)
	if high["priority"] != 1000 {
		t.Fatalf("priority above 1000 should clamp, got %#v", high["priority"])
	}
	if high["concurrency"] == high["priority"] {
		t.Fatal("priority must not copy concurrency")
	}
}

func TestBuildSub2ImportPayloadWithHubSettings(t *testing.T) {
	payload := BuildSub2ImportPayloadWithHubSettings(
		`{"email":"a@b.c"}`, "a@b.c", []int{9}, 33, 7, true,
		81, []string{"gpt-5.6-sol", " GPT-5.6-sol ", "gpt-5.4"}, true, true,
	)
	if payload["load_factor"] != 81 {
		t.Fatalf("load factor = %#v", payload["load_factor"])
	}
	extra := payload["extra"].(map[string]any)
	if extra["openai_passthrough"] != true {
		t.Fatalf("passthrough extra = %#v", extra)
	}
	if extra["openai_long_context_billing_enabled"] != true {
		t.Fatalf("long-context billing extra = %#v", extra)
	}
	credentialExtras := payload["credential_extras"].(map[string]any)
	mapping := credentialExtras["model_mapping"].(map[string]string)
	if len(mapping) != 2 || mapping["gpt-5.6-sol"] != "gpt-5.6-sol" || mapping["gpt-5.4"] != "gpt-5.4" {
		t.Fatalf("model mapping = %#v", mapping)
	}
	if payload["update_existing"] != false {
		t.Fatalf("Sub2 import must force update_existing=false even when caller passes true, got %#v", payload["update_existing"])
	}
}

func TestCustomerHubImportSettingsValidation(t *testing.T) {
	if got := normalizeCustomerHubAccountLoadFactor(0); got != defaultCustomerHubAccountLoadFactor {
		t.Fatalf("default load factor = %d", got)
	}
	if got := normalizeCustomerHubAccountLoadFactor(maxCustomerHubAccountLoadFactor + 1); got != maxCustomerHubAccountLoadFactor {
		t.Fatalf("max load factor = %d", got)
	}
	invalidLoad := 0
	if _, err := resolveCustomerHubAccountLoadFactor(10, &invalidLoad); !errors.Is(err, ErrCustomerHub) {
		t.Fatalf("zero load factor err = %v", err)
	}
	if got := normalizeCustomerHubMonitorInterval(0); got != defaultCustomerHubMonitorIntervalSeconds {
		t.Fatalf("default monitor interval = %d", got)
	}
	if got := normalizeCustomerHubMonitorInterval(1); got != minCustomerHubMonitorIntervalSeconds {
		t.Fatalf("minimum monitor interval = %d", got)
	}
	invalidInterval := minCustomerHubMonitorIntervalSeconds - 1
	if _, err := resolveCustomerHubMonitorInterval(5, &invalidInterval); !errors.Is(err, ErrCustomerHub) {
		t.Fatalf("too-small monitor interval err = %v", err)
	}
	models, err := normalizeCustomerHubImportModels([]string{"gpt-5.6-sol", " GPT-5.6-sol ", "gpt-5.4", ""})
	if err != nil || len(models) != 2 || models[0] != "gpt-5.6-sol" || models[1] != "gpt-5.4" {
		t.Fatalf("normalized models = %#v err=%v", models, err)
	}
	if _, err := normalizeCustomerHubImportModels([]string{"gpt-5.6-sol\nforbidden"}); !errors.Is(err, ErrCustomerHub) {
		t.Fatalf("control character model err = %v", err)
	}
}

func TestCustomerHubUpsertInputDecodesImportSettings(t *testing.T) {
	var input CustomerHubUpsertInput
	if err := json.Unmarshal([]byte(`{
        "hub_type":"sub2api",
        "account_load_factor":17,
        "import_models":["gpt-5.6-sol"],
        "openai_passthrough":true,
        "openai_long_context_billing_enabled":true,
        "monitor_interval_seconds":15
    }`), &input); err != nil {
		t.Fatal(err)
	}
	if input.AccountLoadFactor == nil || *input.AccountLoadFactor != 17 ||
		input.OpenAIPassthrough == nil || !*input.OpenAIPassthrough ||
		input.OpenAILongContextBillingEnabled == nil || !*input.OpenAILongContextBillingEnabled ||
		input.MonitorIntervalSeconds == nil || *input.MonitorIntervalSeconds != 15 ||
		len(input.ImportModels) != 1 || input.ImportModels[0] != "gpt-5.6-sol" {
		t.Fatalf("decoded Hub import settings = %#v", input)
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
