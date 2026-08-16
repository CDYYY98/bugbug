package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestDeleteCPAAuthFilesBatchesNames(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	var batches [][]string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != cpaAuthFilesPath {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer cpa-secret" {
			t.Fatalf("missing bearer")
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("content-type=%s", r.Header.Get("Content-Type"))
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Names []string `json:"names"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if n := len(payload.Names); n < 1 || n > 50 {
			t.Fatalf("batch size %d want 1-50", n)
		}
		batches = append(batches, append([]string(nil), payload.Names...))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, 45)
	for i := 0; i < 45; i++ {
		names = append(names, "seat"+strconv.Itoa(i)+".deadbeef.json")
	}
	if _, err := adapter.DeleteCPAAuthFiles(t.Context(), names); err != nil {
		t.Fatal(err)
	}
	if len(batches) != 2 {
		t.Fatalf("batches=%d want 2", len(batches))
	}
	if len(batches[0]) != cpaAuthFilesDeleteBatchSize || len(batches[1]) != 5 {
		t.Fatalf("sizes=%d,%d", len(batches[0]), len(batches[1]))
	}
}

func TestEnsureCPAAuthFileEnabledStillDisabledIsRetryable(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	filename := "still@example.com.ab12cd34.json"
	patches := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == cpaAuthFilesPath:
			if r.URL.Query().Get("name") != filename {
				t.Fatalf("name=%q want %q", r.URL.Query().Get("name"), filename)
			}
			_, _ = w.Write([]byte(`{"files":[{"name":"` + filename + `","disabled":true}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == cpaAuthFilesStatusPath:
			patches++
			_, _ = w.Write([]byte(`{"disabled":true}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	err = adapter.ensureCPAAuthFileEnabled(t.Context(), filename)
	if !errors.Is(err, errCPAAuthFileStillDisabled) {
		t.Fatalf("err=%v", err)
	}
	if patches != 1 {
		t.Fatalf("patches=%d want 1 re-PATCH", patches)
	}
}

func TestCPAWorkspaceCollapsedFromStats(t *testing.T) {
	if cpaWorkspaceCollapsedFromStats(29, 29) {
		t.Fatal("below min count")
	}
	if cpaWorkspaceCollapsedFromStats(30, 100) {
		t.Fatal("below ratio")
	}
	if !cpaWorkspaceCollapsedFromStats(40, 100) {
		t.Fatal("want collapsed")
	}
}

func TestCpaTTLDeleteBlockedByNewerFingerprint(t *testing.T) {
	if cpaTTLDeleteBlockedByNewerFingerprint("", "abc") {
		t.Fatal("empty warranty fp must not block")
	}
	if cpaTTLDeleteBlockedByNewerFingerprint("abc", "") {
		t.Fatal("empty identity fp must not block")
	}
	if cpaTTLDeleteBlockedByNewerFingerprint("abc", "ABC") {
		t.Fatal("same fp case-insensitive must not block")
	}
	if !cpaTTLDeleteBlockedByNewerFingerprint("oldfp", "newfp") {
		t.Fatal("newer identity fp must block TTL delete")
	}
}

func TestCpaAccountHealthSkipReason(t *testing.T) {
	if got := cpaAccountHealthSkipReason("healthy", 0, 0, ""); got != "" {
		t.Fatalf("healthy=%q", got)
	}
	if got := cpaAccountHealthSkipReason("unauthorized", 2, 401, ""); got != "" {
		t.Fatalf("below consecutive=%q", got)
	}
	if got := cpaAccountHealthSkipReason("unauthorized", 3, 401, ""); !strings.Contains(got, "unauthorized") {
		t.Fatalf("unauthorized=%q", got)
	}
	if got := cpaAccountHealthSkipReason("healthy", 0, 402, ""); got != "" {
		t.Fatalf("single-seat 402 must not skip the workspace: %q", got)
	}
	if got := cpaAccountHealthSkipReason("transient", 0, 0, "workspace_collapsed_deactivated"); !strings.Contains(got, "collapsed") {
		t.Fatalf("collapsed=%q", got)
	}
	if cpaWorkspaceSkipShouldComplementDelete("supply account health unauthorized") {
		t.Fatal("unauthorized must not complement-delete the workspace")
	}
	if !cpaWorkspaceSkipShouldComplementDelete("cpa workspace payment required") {
		t.Fatal("usage-402 killed workspace should complement-delete")
	}
}

func TestSingleSeatHealth402DoesNotSkipSiblingCPARepush(t *testing.T) {
	t.Cleanup(func() {
		cpaWorkspaceCooldownMu.Lock()
		cpaWorkspaceKilled = map[string]struct{}{}
		cpaWorkspaceCooldownMu.Unlock()
	})
	got := (&CustomerRepository{}).cpaWorkspacePushSkipReason(t.Context(), nil, "", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	if got != "" {
		t.Fatalf("live workspace skip=%q", got)
	}
}

func TestDisabledRatioDoesNotSkipRestoreWhenUsage200(t *testing.T) {
	t.Cleanup(func() {
		cpaWorkspaceCooldownMu.Lock()
		cpaWorkspaceKilled = map[string]struct{}{}
		cpaWorkspaceCooldownMu.Unlock()
	})
	if cpaWorkspaceCollapsedFromStats(40, 100) == false {
		t.Fatal("ratio helper still marks collapsed")
	}
	got := (&CustomerRepository{}).cpaWorkspacePushSkipReason(t.Context(), nil, "", "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff")
	if got != "" {
		t.Fatalf("disabled ratio must not skip restore when usage is not 402: %q", got)
	}
}

func TestUsage402AllowsComplementDelete(t *testing.T) {
	if !cpaWorkspaceSkipShouldComplementDelete("cpa workspace payment required") {
		t.Fatal("killed workspace complement delete")
	}
	if cpaWorkspaceSkipShouldComplementDelete("cpa workspace cooling after disabled readback") {
		t.Fatal("cooldown must not complement-delete")
	}
}

func TestClearCPAWorkspaceKilledAllowsPush(t *testing.T) {
	ws := "cccccccc-dddd-4eee-8fff-000000000000"
	t.Cleanup(func() { clearCPAWorkspaceKilled(ws) })
	markCPAWorkspaceKilled(ws)
	if (&CustomerRepository{}).cpaWorkspacePushSkipReason(t.Context(), nil, "", ws) == "" {
		t.Fatal("killed workspace must skip")
	}
	clearCPAWorkspaceKilled(ws)
	if got := (&CustomerRepository{}).cpaWorkspacePushSkipReason(t.Context(), nil, "", ws); got != "" {
		t.Fatalf("cleared killed must allow push: %q", got)
	}
}

func TestCPAWorkspaceKilledStopsPush(t *testing.T) {
	t.Cleanup(func() {
		cpaWorkspaceCooldownMu.Lock()
		delete(cpaWorkspaceKilled, "f5b4fccd-0f36-419f-82f3-8acc4d95adfd")
		cpaWorkspaceCooldownMu.Unlock()
	})
	markCPAWorkspaceKilled("f5b4fccd-0f36-419f-82f3-8acc4d95adfd")
	if !cpaWorkspaceIsKilled("f5b4fccd-0f36-419f-82f3-8acc4d95adfd") {
		t.Fatal("full workspace id should match killed short")
	}
	got := (&CustomerRepository{}).cpaWorkspacePushSkipReason(t.Context(), nil, "", "f5b4fccd-0f36-419f-82f3-8acc4d95adfd")
	if got != "cpa workspace payment required" {
		t.Fatalf("skip=%q", got)
	}
}

func TestCPADeadWorkspaceShortIsAdapterScoped(t *testing.T) {
	dead := cpaDeadWorkspaceShortsFromList([]byte(`{"files":[
		{"name":"a@x.com.28a86359.json","status_message":"deactivated_workspace"},
		{"name":"b@x.com.d4b5a19d.json","status_message":""}
	]}`))
	adapterA := &CustomerHubHTTPAdapter{authDeadShort: dead}
	adapterB := &CustomerHubHTTPAdapter{}
	if !adapterA.cpaWorkspaceDead("28a86359-1111-4111-8111-111111111111") {
		t.Fatal("deactivated list entry must be remembered by the source adapter")
	}
	if adapterA.cpaWorkspaceDead("d4b5a19d-aaaa-4bbb-8ccc-111111111111") {
		t.Fatal("healthy list entry must not kill live workspace")
	}
	if adapterB.cpaWorkspaceDead("28a86359-2222-4222-8222-222222222222") {
		t.Fatal("CPA filename short must not leak to another hub adapter")
	}
	if cpaWorkspaceIsKilled("28a86359-1111-4111-8111-111111111111") {
		t.Fatal("CPA filename short must not enter the process-global full-id kill cache")
	}
}

func TestEnsureCPAAuthFileEnabledMissingIsUncertain(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	filename := "missing@example.com.ab12cd34.json"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == cpaAuthFilesPath {
			if r.URL.Query().Get("name") != filename {
				t.Fatalf("name=%q want %q", r.URL.Query().Get("name"), filename)
			}
			_, _ = w.Write([]byte(`{"files":[]}`))
			return
		}
		t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	err = adapter.ensureCPAAuthFileEnabled(t.Context(), filename)
	if !errors.Is(err, ErrSupplyOperationUncertain) {
		t.Fatalf("err=%v want uncertain", err)
	}
}

func TestDeleteCPAAuthFilesPartialBatchDropsSucceededCache(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	batches := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != cpaAuthFilesPath {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		batches++
		if batches == 1 {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = w.Write([]byte(`timeout`))
	}))
	defer server.Close()
	adapter, err := NewCustomerHubHTTPAdapter(CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-secret"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, 45)
	for i := 0; i < 45; i++ {
		names = append(names, "seat"+strconv.Itoa(i)+".deadbeef.json")
	}
	adapter.rememberCPAAuthFile(names[0])
	adapter.rememberCPAAuthFile(names[40])
	deleted, err := adapter.DeleteCPAAuthFiles(t.Context(), names)
	if err == nil {
		t.Fatal("want second-batch error")
	}
	if len(deleted) != cpaAuthFilesDeleteBatchSize {
		t.Fatalf("deleted=%d want %d", len(deleted), cpaAuthFilesDeleteBatchSize)
	}
	if _, ok := adapter.authNames[normalizeCPAAuthFileName(names[0])]; ok {
		t.Fatal("first batch should drop from cache")
	}
	if _, ok := adapter.authNames[normalizeCPAAuthFileName(names[40])]; !ok {
		t.Fatal("failed batch should remain in cache")
	}
}

func TestCpaWorkspaceShortIDMatchesFilename(t *testing.T) {
	cases := []struct {
		workspace string
		email     string
		wantShort string
	}{
		{"857b84f8-da4a-400e-b5da-4c6b50461a5a", "a@b.com", "857b84f8"},
		{"workspace-one", "a@b.com", "workspace"},
		{"abcdefghijklmnop", "a@b.com", "abcdefghijklmnop"},
	}
	for _, tc := range cases {
		if got := cpaWorkspaceShortID(tc.workspace); got != tc.wantShort {
			t.Fatalf("short(%s)=%q want %q", tc.workspace, got, tc.wantShort)
		}
		item := SupplyDeliveryItem{IdentityID: "identity-" + tc.wantShort, ProductName: "团队套餐", EffectiveSeconds: 3600}
		gotFile := cpaFilename([]byte(`{"email":"`+tc.email+`","account_id":"`+tc.workspace+`"}`), item)
		wantFile := "团队套餐--1小时--" + tc.wantShort + "--" + cpaAccountDiscriminator(item) + ".json"
		if gotFile != wantFile {
			t.Fatalf("filename(%s)=%q want %q", tc.workspace, gotFile, wantFile)
		}
		if got := cpaWorkspaceShortFromFilename(gotFile); got != tc.wantShort {
			t.Fatalf("fromFilename(%s)=%q want %q", gotFile, got, tc.wantShort)
		}
		legacyFile := tc.email + "." + tc.wantShort + ".json"
		if got := cpaWorkspaceShortFromFilename(legacyFile); got != tc.wantShort {
			t.Fatalf("legacy fromFilename(%s)=%q want %q", legacyFile, got, tc.wantShort)
		}
	}
	if got, want := cpaWorkspaceShortFromFilename("套餐--升级版--abc12345.json"), "abc12345"; got != want {
		t.Fatalf("delimiter fromFilename=%q want %q", got, want)
	}
	if got, want := cpaWorkspaceShortFromFilename("套餐--升级版--abc12345--seat-0123456789.json"), "abc12345"; got != want {
		t.Fatalf("seat fromFilename=%q want %q", got, want)
	}
}

func TestUniqueCPAAuthFileNames(t *testing.T) {
	got := uniqueCPAAuthFileNames([]string{" A.JSON ", "a.json", "", "b.json"})
	if len(got) != 2 || got[0] != "a.json" || got[1] != "b.json" {
		t.Fatalf("got=%v", got)
	}
}

func TestRememberCPAAuthFileClearsDisabledCache(t *testing.T) {
	adapter := &CustomerHubHTTPAdapter{
		authNames: map[string]struct{}{},
		authLookups: map[string]cpaAuthFileLookup{
			"seat.ab12cd34.json": {present: true, disabled: true},
		},
	}
	adapter.rememberCPAAuthFile("seat.ab12cd34.json")
	if adapter.authLookups["seat.ab12cd34.json"].disabled {
		t.Fatal("remembered import must not stay cached disabled")
	}
}
