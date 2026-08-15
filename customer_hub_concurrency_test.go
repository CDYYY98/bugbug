package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSub2ConcurrencySnapshotUsesAdminAPIKeyAndStrictSchema(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != sub2ConcurrencyPath {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
		}
		if got := request.Header.Get("x-api-key"); got != "sub2-concurrency-test-key" {
			t.Fatalf("x-api-key=%q, want administrator API key", got)
		}
		if got := request.Header.Get("Authorization"); got != "" {
			t.Fatalf("sub2 concurrency must not use bearer login credentials, got %q", got)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"data":{"active":8,"capacity":10}}`))
	}))
	defer server.Close()

	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "sub2api", BaseURL: server.URL, APIKey: "sub2-concurrency-test-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := adapter.SnapshotConcurrency(t.Context(), time.Date(2026, time.August, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Active != 8 || snapshot.Capacity != 10 || snapshot.UtilizationPercent != 80 {
		t.Fatalf("concurrency snapshot=%+v, want active=8 capacity=10 utilization=80", snapshot)
	}
}

func TestParseSub2ConcurrencySnapshotRejectsAmbiguousOrInvalidShapes(t *testing.T) {
	for _, body := range [][]byte{
		[]byte(`{"data":{"concurrency":20}}`),
		[]byte(`{"data":{"active":8,"capacity":null}}`),
		[]byte(`{"data":[{"active":8,"capacity":10}]}`),
		[]byte(`not-json`),
	} {
		if _, _, ok := parseSub2ConcurrencySnapshot(body); ok {
			t.Fatalf("ambiguous concurrency response accepted: %s", body)
		}
	}
	if active, capacity, ok := parseSub2ConcurrencySnapshot([]byte(`{"data":{"used":2,"total":5}}`)); !ok || active != 2 || capacity != 5 {
		t.Fatalf("explicit used/total pair=%d/%d/%v, want 2/5/true", active, capacity, ok)
	}
}
