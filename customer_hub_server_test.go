package main

import (
	"net/http"
	"testing"
)

func TestCustomerHubProbeHTTPStatusSeparatesUpstreamConfigErrors(t *testing.T) {
	tests := []struct {
		name   string
		probe  CustomerHubProbeResult
		status int
	}{
		{name: "ok", probe: CustomerHubProbeResult{OK: true, StatusCode: http.StatusOK}, status: http.StatusOK},
		{name: "upstream unauthorized", probe: CustomerHubProbeResult{Status: "invalid", StatusCode: http.StatusUnauthorized}, status: http.StatusBadRequest},
		{name: "upstream rate limited", probe: CustomerHubProbeResult{Status: "invalid", StatusCode: http.StatusTooManyRequests}, status: http.StatusServiceUnavailable},
		{name: "upstream gateway", probe: CustomerHubProbeResult{Status: "invalid", StatusCode: http.StatusBadGateway}, status: http.StatusServiceUnavailable},
		{name: "transport uncertain", probe: CustomerHubProbeResult{Status: "uncertain"}, status: http.StatusServiceUnavailable},
		{name: "cpa groups not applicable", probe: CustomerHubProbeResult{Status: "not_applicable"}, status: http.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := customerHubProbeHTTPStatus(test.probe); got != test.status {
				t.Fatalf("status=%d, want %d", got, test.status)
			}
		})
	}
}
