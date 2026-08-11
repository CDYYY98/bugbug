package main

import (
	"os"
	"strings"
	"testing"
)

func TestCustomerAgentRateUIOnlyOffersMonotonicRates(t *testing.T) {
	payload, err := os.ReadFile("templates/customer.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	if !strings.Contains(page, `fillRateOptions($('#agent-rate-value'),Number(c.rate))`) {
		t.Fatal("agent rate dialog must filter tiers from the child's current rate")
	}
	if strings.Contains(page, `fillRateOptions($('#agent-rate-value'),agentMyRate); openAgentModal('#modal-agent-rate')`) {
		t.Fatal("agent rate dialog still offers rates below the child's current rate")
	}
	if !strings.Contains(page, "只能保持或提高数值费率，不能直接降低费率") {
		t.Fatal("agent rate dialog is missing the monotonic-rate safety notice")
	}
}
