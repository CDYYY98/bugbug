package main

import (
	"strings"
	"testing"
)

func TestRedeemCodeFormatAndNormalization(t *testing.T) {
	seen := make(map[string]struct{})
	for index := 0; index < 100; index++ {
		code, err := newRedeemCode()
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := seen[code]; exists {
			t.Fatalf("duplicate generated code: %s", code)
		}
		seen[code] = struct{}{}
		parts := strings.Split(code, "-")
		if len(parts) != 9 || parts[0] != "CDK" {
			t.Fatalf("unexpected generated code format: %s", code)
		}
		canonical, err := normalizeRedeemCode(strings.ToLower(code))
		if err != nil || canonical != code {
			t.Fatalf("normalize code = %q, %v; want %q", canonical, err, code)
		}
	}
	for _, invalid := range []string{"", "CDK-1234", "CDK-IIII-IIII-IIII-IIII-IIII-IIII-IIII-IIII", "not-a-cdk"} {
		if _, err := normalizeRedeemCode(invalid); err == nil {
			t.Fatalf("normalizeRedeemCode(%q) unexpectedly succeeded", invalid)
		}
	}
}
