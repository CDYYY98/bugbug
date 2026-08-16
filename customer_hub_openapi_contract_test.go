package main

import (
	"os"
	"strings"
	"testing"
)

func TestCustomerHubForecastOpenAPIContract(t *testing.T) {
	payload, err := os.ReadFile("docs/openapi-customer-v0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	source := strings.ReplaceAll(string(payload), "\r\n", "\n")
	for _, required := range []string{
		`usage:` + "\n" + `          $ref: "#/components/schemas/CustomerHubTokenTrend"`,
		`supply:` + "\n" + `          $ref: "#/components/schemas/CustomerHubSupplyForecast"`,
		`CustomerHubTokenTrend:`,
		`CustomerHubTokenTrendPoint:`,
		`CustomerHubSupplyForecast:`,
		`CustomerHubSupplyPoint:`,
		`minimum_schedulable_within_lead:`,
		`quota_accounts_predicted:`,
		`quota_next_exhaustion_at:`,
		`latest_bucket_stale`,
		`maxItems: 48`,
		`maxItems: 128`,
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("customer Hub forecast OpenAPI missing %q", required)
		}
	}
}
