package main

import (
	"encoding/json"
	"testing"
)

func TestPickupPushGenerationRejectsRotatedSub2Destination(t *testing.T) {
	item := SupplyDeliveryItem{
		ID:          "item-1",
		Email:       "account@example.test",
		Sub2Account: json.RawMessage(`{"name":"Account","credentials":{"email":"account@example.test"}}`),
	}
	original := CustomerHubAdapterConfig{
		HubType:            "sub2api",
		BaseURL:            "https://hub.example.test/root/",
		APIKey:             "key-one",
		GroupIDs:           []int{8, 2},
		AccountConcurrency: 30,
		UpdateExisting:     true,
	}
	originalDigest := pickupPushRequestDigest(original, item)
	equivalent := original
	equivalent.BaseURL = " https://hub.example.test/root?ignored=1#ignored "
	if got := pickupPushRequestDigest(equivalent, item); got != originalDigest {
		t.Fatal("equivalent normalized endpoint changed the request digest")
	}

	rotations := map[string]CustomerHubAdapterConfig{
		"endpoint": func() CustomerHubAdapterConfig {
			rotated := original
			rotated.BaseURL = "https://replacement.example.test/root"
			return rotated
		}(),
		"api_key": func() CustomerHubAdapterConfig {
			rotated := original
			rotated.APIKey = "key-two"
			return rotated
		}(),
	}
	states := map[string]pickupPushGenerationAction{
		"running":   pickupPushGenerationFailClosed,
		"retryable": pickupPushGenerationFailClosed,
		"succeeded": pickupPushGenerationPreserveSucceeded,
	}
	for rotationName, rotated := range rotations {
		rotatedDigest := pickupPushRequestDigest(rotated, item)
		if rotatedDigest == originalDigest {
			t.Fatalf("%s rotation did not change the request digest", rotationName)
		}
		for state, want := range states {
			t.Run(rotationName+"/"+state, func(t *testing.T) {
				if got := pickupPushGenerationCompatibility(
					state, originalDigest, rotatedDigest, pickupPushLegacyRequestDigest(rotated, item),
				); got != want {
					t.Fatalf("generation action = %d, want %d", got, want)
				}
			})
		}
		if pickupPushIdempotencyKey(original, "order-1", item.ID) != pickupPushIdempotencyKey(rotated, "order-1", item.ID) {
			t.Fatalf("%s rotation changed the external idempotency key", rotationName)
		}
	}
}

func TestPickupPushGenerationBindsCPADestination(t *testing.T) {
	item := SupplyDeliveryItem{
		ID:          "item-cpa",
		CPAAuthFile: json.RawMessage(`{"type":"codex","email":"account@example.test","access_token":"secret"}`),
	}
	original := CustomerHubAdapterConfig{
		HubType: "cpa",
		BaseURL: "https://cpa.example.test/management/",
		APIKey:  "management-key-one",
	}
	originalDigest := pickupPushRequestDigest(original, item)
	for name, mutate := range map[string]func(*CustomerHubAdapterConfig){
		"endpoint": func(config *CustomerHubAdapterConfig) {
			config.BaseURL = "https://replacement-cpa.example.test/management"
		},
		"api_key": func(config *CustomerHubAdapterConfig) {
			config.APIKey = "management-key-two"
		},
	} {
		t.Run(name, func(t *testing.T) {
			rotated := original
			mutate(&rotated)
			rotatedDigest := pickupPushRequestDigest(rotated, item)
			if rotatedDigest == originalDigest {
				t.Fatal("CPA destination rotation did not change the request digest")
			}
			for _, state := range []string{"running", "retryable"} {
				if got := pickupPushGenerationCompatibility(
					state, originalDigest, rotatedDigest, pickupPushLegacyRequestDigest(rotated, item),
				); got != pickupPushGenerationFailClosed {
					t.Fatalf("CPA %s generation action = %d, want fail closed", state, got)
				}
			}
			if got := pickupPushGenerationCompatibility(
				"succeeded", originalDigest, rotatedDigest, pickupPushLegacyRequestDigest(rotated, item),
			); got != pickupPushGenerationPreserveSucceeded {
				t.Fatalf("CPA succeeded generation action = %d, want preserve succeeded", got)
			}
			if pickupPushIdempotencyKey(original, "order-1", item.ID) != pickupPushIdempotencyKey(rotated, "order-1", item.ID) {
				t.Fatal("CPA credential rotation changed the external idempotency key")
			}
		})
	}
}

func TestPickupPushGenerationAllowsRetryablePrimaryProxyFallback(t *testing.T) {
	item := SupplyDeliveryItem{
		ID:          "fallback-item",
		Email:       "account@example.test",
		Sub2Account: json.RawMessage(`{"credentials":{"email":"account@example.test"}}`),
	}
	primaryID := int64(77)
	primary := CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: "https://hub.example.test", APIKey: "key",
		GroupIDs: []int{2}, AccountConcurrency: 20, Sub2ProxyID: &primaryID,
	}
	direct := primary
	direct.Sub2ProxyID = nil
	direct.Sub2ProxyFallbackFromID = &primaryID
	primaryDigest := pickupPushRequestDigest(primary, item)
	directDigest := pickupPushRequestDigest(direct, item)
	if primaryDigest == directDigest {
		t.Fatal("proxy fallback did not change request digest")
	}
	legacy := pickupPushLegacyRequestDigest(direct, item)
	for _, state := range []string{"queued", "running", "retryable"} {
		if got := pickupPushGenerationCompatibilityWithProxyFallback(state, primaryDigest, directDigest, legacy, pickupPushFallbackDigest(direct, item)); got != pickupPushGenerationCompatible {
			t.Fatalf("state %s action=%d, want compatible", state, got)
		}
	}
	if got := pickupPushGenerationCompatibilityWithProxyFallback("uncertain", primaryDigest, directDigest, legacy, pickupPushFallbackDigest(direct, item)); got != pickupPushGenerationFailClosed {
		t.Fatalf("uncertain action=%d, want fail-closed", got)
	}
	if got := pickupPushGenerationCompatibilityWithProxyFallback("succeeded", primaryDigest, directDigest, legacy, pickupPushFallbackDigest(direct, item)); got != pickupPushGenerationPreserveSucceeded {
		t.Fatalf("succeeded action=%d, want preserve", got)
	}
	// Recovery may switch the same retryable operation back to the primary
	// proxy. The direct-route digest must be accepted in that direction too.
	if got := pickupPushGenerationCompatibilityWithProxyFallback("retryable", directDigest, primaryDigest, legacy, pickupPushFallbackDigest(primary, item)); got != pickupPushGenerationCompatible {
		t.Fatalf("recovery retry action=%d, want compatible", got)
	}
}

func TestPickupPushGenerationFailsClosedForLegacyDigest(t *testing.T) {
	item := SupplyDeliveryItem{
		ID:          "legacy-item",
		Email:       "legacy@example.test",
		Sub2Account: json.RawMessage(`{"credentials":{"email":"legacy@example.test"}}`),
	}
	config := CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: "https://hub.example.test",
		APIKey: "rotated-secret", GroupIDs: []int{2}, AccountConcurrency: 20,
		UpdateExisting: true,
	}
	current := pickupPushRequestDigest(config, item)
	legacy := pickupPushLegacyRequestDigest(config, item)
	if current == legacy {
		t.Fatal("legacy and destination-bound digests unexpectedly match")
	}
	for state, want := range map[string]pickupPushGenerationAction{
		"queued":    pickupPushGenerationFailClosed,
		"running":   pickupPushGenerationFailClosed,
		"retryable": pickupPushGenerationFailClosed,
		"uncertain": pickupPushGenerationFailClosed,
		"succeeded": pickupPushGenerationPreserveSucceeded,
		"cancelled": pickupPushGenerationPreserveSucceeded,
	} {
		t.Run(state, func(t *testing.T) {
			if got := pickupPushGenerationCompatibility(state, legacy, current, legacy); got != want {
				t.Fatalf("legacy %s compatibility=%d, want %d", state, got, want)
			}
		})
	}
}

func TestPickupPushGenerationBindsPayloadOptions(t *testing.T) {
	item := SupplyDeliveryItem{
		ID:          "item-1",
		Email:       "account@example.test",
		Sub2Account: json.RawMessage(`{"credentials":{"email":"account@example.test"}}`),
	}
	original := CustomerHubAdapterConfig{
		HubType:            "sub2api",
		BaseURL:            "https://hub.example.test",
		APIKey:             "key",
		GroupIDs:           []int{2, 8},
		AccountConcurrency: 30,
		UpdateExisting:     true,
	}
	originalDigest := pickupPushRequestDigest(original, item)
	defaultedConcurrency := original
	defaultedConcurrency.AccountConcurrency = 0
	explicitDefaultConcurrency := original
	explicitDefaultConcurrency.AccountConcurrency = 20
	if pickupPushRequestDigest(defaultedConcurrency, item) != pickupPushRequestDigest(explicitDefaultConcurrency, item) {
		t.Fatal("defaulted and explicit adapter concurrency produced different digests")
	}
	for name, mutate := range map[string]func(*CustomerHubAdapterConfig){
		"hub_type": func(config *CustomerHubAdapterConfig) { config.HubType = "cpa" },
		"groups": func(config *CustomerHubAdapterConfig) {
			config.GroupIDs = []int{2, 9}
		},
		"account_concurrency": func(config *CustomerHubAdapterConfig) {
			config.AccountConcurrency = 31
		},
		"account_priority": func(config *CustomerHubAdapterConfig) {
			config.AccountPriority = 9
		},
		"update_existing": func(config *CustomerHubAdapterConfig) {
			config.UpdateExisting = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := original
			mutate(&changed)
			if pickupPushRequestDigest(changed, item) == originalDigest {
				t.Fatal("payload-affecting option did not change the request digest")
			}
		})
	}
}
