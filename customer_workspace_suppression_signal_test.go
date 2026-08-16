package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExplicitDisabledSignalRequiresDisabledAccountAndSupportedCode(t *testing.T) {
	workspaceID := "D4B5A19D-AAAA-4BBB-8CCC-DDDDEEEEFFFF"
	tests := []struct {
		name     string
		account  CustomerHubAccountHealth
		wantOK   bool
		wantCode string
	}{
		{
			name: "disabled 401 status",
			account: CustomerHubAccountHealth{
				ID: 101, Status: "disabled", WorkspaceID: workspaceID,
				LastHTTPStatus: http.StatusUnauthorized,
			},
			wantOK: true, wantCode: "401",
		},
		{
			name: "disabled 429 reason",
			account: CustomerHubAccountHealth{
				ID: 102, Disabled: true, WorkspaceID: workspaceID,
				DisabledReason: "upstream returned HTTP 429 too many requests",
			},
			wantOK: true, wantCode: "429",
		},
		{
			name: "transient management 401 is not an account signal",
			account: CustomerHubAccountHealth{
				ID: 103, Status: "active", WorkspaceID: workspaceID,
				LastHTTPStatus: http.StatusUnauthorized,
			},
		},
		{
			name: "disabled unsupported code",
			account: CustomerHubAccountHealth{
				ID: 104, Disabled: true, WorkspaceID: workspaceID,
				LastHTTPStatus: http.StatusForbidden,
			},
		},
		{
			name: "disabled without exact workspace",
			account: CustomerHubAccountHealth{
				ID: 105, Disabled: true, WorkspaceID: " ",
				LastHTTPStatus: http.StatusUnauthorized,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			signal, ok := test.account.explicitDisabledSignal()
			if ok != test.wantOK {
				t.Fatalf("ok=%v, want %v; signal=%+v", ok, test.wantOK, signal)
			}
			if !ok {
				return
			}
			if signal.ReasonCode != test.wantCode {
				t.Fatalf("reason code=%q, want %q", signal.ReasonCode, test.wantCode)
			}
			if signal.WorkspaceID != "d4b5a19d-aaaa-4bbb-8ccc-ddddeeeeffff" {
				t.Fatalf("workspace=%q, want normalized full id", signal.WorkspaceID)
			}
		})
	}
}

func TestExplicitDisabledReasonCodeDoesNotMatchEmbeddedNumbers(t *testing.T) {
	for _, value := range []string{
		"account 1401 failed",
		"retry after 4290ms",
		"workspace-4012",
	} {
		if got := explicitDisabledReasonCode(0, value); got != "" {
			t.Fatalf("reason %q matched unsupported embedded code %q", value, got)
		}
	}
}

func TestWorkspaceDisabledSignalDedupeIncludesRemoteReference(t *testing.T) {
	base := workspaceDisabledSignal{WorkspaceID: "workspace-same", ReasonCode: "401"}
	first := base
	first.RemoteReference = "remote-one"
	second := base
	second.RemoteReference = "remote-two"
	if workspaceDisabledSignalDedupeKey(first) == workspaceDisabledSignalDedupeKey(second) {
		t.Fatal("different remote references were collapsed into one disabled signal")
	}
	if workspaceDisabledSignalDedupeKey(first) != workspaceDisabledSignalDedupeKey(first) {
		t.Fatal("identical disabled signal key was not stable")
	}
}

func TestParseCPAExplicitDisabledSignalsKeepsRemoteReferenceOnly(t *testing.T) {
	body := []byte(`{
		"data": {
			"files": [
				{"name":"seat-one--a1b2c3d4.json","disabled":true,"status_code":401,"workspace_id":"d4b5a19d"},
				{"name":"seat-two--b1c2d3e4.json","status":"disabled","last_error":"HTTP 429 from upstream"},
				{"name":"healthy--c1d2e3f4.json","disabled":false,"status_code":401},
				{"name":"disabled-403--d1e2f3a4.json","disabled":true,"status_code":403}
			]
		}
	}`)
	signals := parseCPAExplicitDisabledSignals(body)
	if len(signals) != 2 {
		t.Fatalf("signals=%+v, want exactly two explicit disabled 401/429 signals", signals)
	}
	want := map[string]string{
		"seat-one--a1b2c3d4.json": "401",
		"seat-two--b1c2d3e4.json": "429",
	}
	for _, signal := range signals {
		if signal.WorkspaceID != "" {
			t.Fatalf("CPA parser trusted a non-exact workspace id: %+v", signal)
		}
		if code, ok := want[signal.RemoteReference]; !ok || code != signal.ReasonCode {
			t.Fatalf("unexpected CPA signal: %+v", signal)
		}
	}
}

func TestScanCPAExplicitDisabledWorkspaceSignalsUsesOnlyNamedGETs(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	wants := map[string]int{
		"seat-one--a1b2c3d4.json": http.StatusUnauthorized,
		"seat-two--b1c2d3e4.json": http.StatusTooManyRequests,
	}
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requests++
		if request.Method != http.MethodGet || request.URL.Path != cpaAuthFilesPath {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.String())
		}
		if request.URL.Query().Has("limit") {
			t.Fatalf("CPA disabled scan used an unbounded list query: %s", request.URL.RawQuery)
		}
		name := normalizeCPAAuthFileName(request.URL.Query().Get("name"))
		status, ok := wants[name]
		if !ok || name == "" {
			t.Fatalf("CPA disabled scan omitted or changed exact name: %q", name)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"files": []map[string]any{{
			"name": name, "disabled": true, "status_code": status,
		}}}})
	}))
	defer server.Close()

	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		InternalID: "11111111-1111-4111-8111-111111111111",
		HubType:    "cpa", BaseURL: server.URL, APIKey: "test-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	bindings := []customerHubCPAAuthFileBinding{
		{Filename: "seat-one--a1b2c3d4.json", WorkspaceID: "11111111-aaaa-4bbb-8ccc-111111111111"},
		{Filename: "seat-two--b1c2d3e4.json", WorkspaceID: "22222222-aaaa-4bbb-8ccc-222222222222"},
	}
	signals := make([]workspaceDisabledSignal, 0, len(bindings))
	for _, binding := range bindings {
		found, err := adapter.scanCPAAuthFileExplicitDisabledSignalsByBinding(t.Context(), binding)
		if err != nil {
			t.Fatal(err)
		}
		signals = append(signals, found...)
	}
	if requests != len(bindings) || len(signals) != len(bindings) {
		t.Fatalf("requests=%d signals=%+v, want %d named reads", requests, signals, len(bindings))
	}
	got := map[string]workspaceDisabledSignal{}
	for _, signal := range signals {
		got[signal.RemoteReference] = signal
	}
	if got[bindings[0].Filename].ReasonCode != "401" ||
		got[bindings[0].Filename].WorkspaceID != bindings[0].WorkspaceID ||
		got[bindings[1].Filename].ReasonCode != "429" ||
		got[bindings[1].Filename].WorkspaceID != bindings[1].WorkspaceID {
		t.Fatalf("signals=%+v, want exact named 401/429", signals)
	}
}

func TestParseCPAExplicitDisabledSignalsByBindingRejectsIgnoredFilterAndMalformedJSON(t *testing.T) {
	binding := customerHubCPAAuthFileBinding{
		Filename:    "wanted.json",
		WorkspaceID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
	}
	for name, body := range map[string][]byte{
		"wrong name":     []byte(`{"files":[{"name":"other.json","disabled":true,"status_code":401}]}`),
		"multiple names": []byte(`{"files":[{"name":"wanted.json"},{"name":"other.json"}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCPAExplicitDisabledSignalsByBinding(body, binding); !errors.Is(err, errCPAAuthNameFilterIgnored) {
				t.Fatalf("err=%v want name-filter rejection", err)
			}
		})
	}
	if _, err := parseCPAExplicitDisabledSignalsByBinding([]byte(`{"files":`), binding); err == nil {
		t.Fatal("malformed named response was accepted")
	}
	for _, body := range [][]byte{[]byte(`{"unexpected":true}`), []byte(`{"data":"garbage"}`)} {
		if _, err := parseCPAExplicitDisabledSignalsByBinding(body, binding); err == nil {
			t.Fatalf("unknown named response schema was accepted: %s", body)
		}
	}
	for _, body := range [][]byte{[]byte(`{}`), []byte(`{"files":[]}`)} {
		if signals, err := parseCPAExplicitDisabledSignalsByBinding(body, binding); err != nil || len(signals) != 0 {
			t.Fatalf("missing file body=%s signals=%+v err=%v", body, signals, err)
		}
	}
}

func TestScanCPAAuthFileExplicitDisabledSignalsHandlesMissingAndManagementErrors(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != cpaAuthFilesPath || request.URL.Query().Get("name") == "" {
			t.Fatalf("unexpected request %s %s", request.Method, request.URL.String())
		}
		if request.URL.Query().Has("limit") {
			t.Fatalf("named scan added list limit: %s", request.URL.RawQuery)
		}
		switch request.URL.Query().Get("name") {
		case "missing.json":
			http.NotFound(w, request)
		case "management-401.json":
			http.Error(w, "management key rejected", http.StatusUnauthorized)
		case "ignored-filter.json":
			_, _ = w.Write([]byte(`{"files":[{"name":"other.json","disabled":true,"status_code":401}]}`))
		default:
			t.Fatalf("unexpected named lookup %q", request.URL.Query().Get("name"))
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "cpa", BaseURL: server.URL, APIKey: "test-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	workspaceID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	if signals, err := adapter.scanCPAAuthFileExplicitDisabledSignalsByBinding(t.Context(), customerHubCPAAuthFileBinding{
		Filename: "missing.json", WorkspaceID: workspaceID,
	}); err != nil || len(signals) != 0 {
		t.Fatalf("missing signals=%+v err=%v", signals, err)
	}
	if _, err := adapter.scanCPAAuthFileExplicitDisabledSignalsByBinding(t.Context(), customerHubCPAAuthFileBinding{
		Filename: "management-401.json", WorkspaceID: workspaceID,
	}); err == nil {
		t.Fatal("management 401 was accepted as an account signal")
	}
	if _, err := adapter.scanCPAAuthFileExplicitDisabledSignalsByBinding(t.Context(), customerHubCPAAuthFileBinding{
		Filename: "ignored-filter.json", WorkspaceID: workspaceID,
	}); !errors.Is(err, errCPAAuthNameFilterIgnored) {
		t.Fatalf("ignored filter err=%v", err)
	}
}

func TestCustomerHubCPADisabledScanCursorRotatesPerHub(t *testing.T) {
	resetCustomerHubCPADisabledScanCursorForTest()
	if got := nextCustomerHubCPADisabledScanStart("hub-a", 45); got != 0 {
		t.Fatalf("initial start=%d want 0", got)
	}
	advanceCustomerHubCPADisabledScanCursor("hub-a", 0, cpaDisabledScanNameLimit, 45)
	if got := nextCustomerHubCPADisabledScanStart("hub-a", 45); got != 20 {
		t.Fatalf("second start=%d want 20", got)
	}
	advanceCustomerHubCPADisabledScanCursor("hub-a", 20, cpaDisabledScanNameLimit, 45)
	if got := nextCustomerHubCPADisabledScanStart("hub-a", 45); got != 40 {
		t.Fatalf("third start=%d want 40", got)
	}
	advanceCustomerHubCPADisabledScanCursor("hub-a", 40, 5, 45)
	if got := nextCustomerHubCPADisabledScanStart("hub-a", 45); got != 0 {
		t.Fatalf("wrapped start=%d want 0", got)
	}
	if got := nextCustomerHubCPADisabledScanStart("hub-b", 45); got != 0 {
		t.Fatalf("other hub start=%d want 0", got)
	}
}

func TestDirectCPADisabledScanNeverFallsBackToFullList(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requests++
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{
		HubType: "cpa", BaseURL: server.URL, APIKey: "test-key",
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	signals, err := adapter.ScanExplicitDisabledWorkspaceSignals(t.Context())
	if err != nil || len(signals) != 0 || requests != 0 {
		t.Fatalf("signals=%+v err=%v requests=%d; direct CPA scan must stay local", signals, err, requests)
	}
}
