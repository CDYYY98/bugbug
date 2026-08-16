package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRewriteSub2DocumentAccountTypeCodexToOAuth(t *testing.T) {
	raw := []byte(`{"accounts":[{"name":"a@example.test","type":"codex","platform":"openai","credentials":{"email":"a@example.test","access_token":"tok"}}],"exported_at":"2026-08-12T00:00:00Z","proxies":[]}`)
	out, err := rewriteSub2DocumentAccountType(raw, "oauth")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Accounts []struct {
			Type string `json:"type"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Accounts) != 1 || doc.Accounts[0].Type != "oauth" {
		t.Fatalf("rewritten type = %#v, want oauth", doc.Accounts)
	}
}

func TestNormalizePickupSub2ArtifactStripsOrderMetadata(t *testing.T) {
	fallback := time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC)
	raw := json.RawMessage(`{
		"order_id":"cus_legacy",
		"charged_fen":417,
		"billing_items":[{"charged_fen":417}],
		"accounts":[{"credentials":{"email":"sub2@example.test"}}],
		"exported_at":"",
		"proxies":null
	}`)
	document, payload, err := normalizePickupSub2Artifact(raw, fallback)
	if err != nil {
		t.Fatal(err)
	}
	if document.ExportedAt != fallback.Format(time.RFC3339) || len(document.Accounts) != 1 || document.Proxies == nil {
		t.Fatalf("normalized document = %#v", document)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		t.Fatal(err)
	}
	if len(top) != 3 || top["accounts"] == nil || top["exported_at"] == nil || top["proxies"] == nil {
		t.Fatalf("download keys = %v, want accounts/exported_at/proxies only", top)
	}
	if top["order_id"] != nil || top["billing_items"] != nil || top["charged_fen"] != nil {
		t.Fatalf("legacy metadata survived normalization: %s", payload)
	}
}

func TestStrictSub2EnvelopeRequiresExactlyThreeUniqueKeys(t *testing.T) {
	valid := json.RawMessage(`{"accounts":[{"credentials":{"email":"a@example.test"}}],"exported_at":"2026-08-12T00:00:00Z","proxies":[]}`)
	if err := strictSub2Envelope(valid); err != nil {
		t.Fatalf("strict envelope rejected canonical payload: %v", err)
	}
	for name, raw := range map[string]json.RawMessage{
		"extra":     json.RawMessage(`{"accounts":[],"exported_at":"x","proxies":[],"order_id":"internal"}`),
		"missing":   json.RawMessage(`{"accounts":[],"exported_at":"x"}`),
		"duplicate": json.RawMessage(`{"accounts":[],"accounts":[],"exported_at":"x","proxies":[]}`),
	} {
		if err := strictSub2Envelope(raw); err == nil {
			t.Errorf("%s envelope unexpectedly accepted", name)
		}
	}
}

func TestCustomerPickupOrderJSONIncludesDisplayMetadataOnly(t *testing.T) {
	deadline := time.Date(2026, 7, 31, 11, 0, 0, 0, time.UTC)
	order := CustomerPickupOrder{
		PublicID:             "cus_display",
		ProductCode:          "team-sub2-1h",
		ProductName:          "Team Sub2 一小时",
		Quantity:             2,
		QuotedTotalFen:       1000,
		State:                "waiting_inventory",
		RequestedBy:          "internal-user-uuid",
		CreatedAt:            deadline.Add(-time.Hour),
		ReservationExpiresAt: deadline,
	}
	payload, err := json.Marshal(order)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(payload, &document); err != nil {
		t.Fatal(err)
	}
	var productName string
	if err := json.Unmarshal(document["product_name"], &productName); err != nil || productName != order.ProductName {
		t.Fatalf("product_name = %q, err=%v; payload=%s", productName, err, payload)
	}
	if _, exists := document["reservation_expires_at"]; !exists {
		t.Fatalf("reservation_expires_at missing: %s", payload)
	}
	if _, exists := document["requested_by"]; exists || strings.Contains(string(payload), order.RequestedBy) {
		t.Fatalf("internal RequestedBy leaked: %s", payload)
	}
}

func TestCustomerPickupTakeResultDoesNotSerializeArtifact(t *testing.T) {
	result := CustomerPickupTakeResult{
		Status:      "completed",
		Artifact:    json.RawMessage(`{"accounts":[{"secret":"must-not-leak"}]}`),
		DownloadURL: "/api/customer/pickup/orders/cus_x/download",
	}
	payload, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if string(payload) == "" || json.Valid(payload) == false {
		t.Fatalf("invalid response payload: %q", payload)
	}
	if containsJSONKey(payload, "artifact") || string(payload) == string(result.Artifact) {
		t.Fatalf("take response leaked inline artifact: %s", payload)
	}
}

func TestApplyCurrentPickupCredentialsReplacesOnlyMatchingDeliveredIdentity(t *testing.T) {
	const workspaceID = "workspace-current-download"
	const email = "current@example.test"
	token := supplyUploadTestJWT(t, map[string]any{
		"email":                       email,
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspaceID},
	})
	oldAccount := json.RawMessage(`{"credentials":{"access_token":"old","email":"` + email + `"}}`)
	currentAccount := json.RawMessage(`{"credentials":{"access_token":"` + token + `","refresh_token":"new-refresh","email":"` + email + `"}}`)
	delivery := pickupSub2Delivery{
		Document: Sub2Document{Accounts: []json.RawMessage{oldAccount}, Proxies: []any{}},
		Items: []SupplyDeliveryItem{{
			Ordinal:     1,
			WorkspaceID: workspaceID,
			Email:       email,
			Sub2Account: oldAccount,
		}},
	}
	secrets := []AuthorizedSub2Secret{{
		WorkspaceID: workspaceID,
		Email:       email,
		Account:     currentAccount,
	}}
	if err := applyCurrentPickupCredentials(&delivery, secrets); err != nil {
		t.Fatal(err)
	}
	if string(delivery.Document.Accounts[0]) != string(currentAccount) ||
		string(delivery.Items[0].Sub2Account) != string(currentAccount) ||
		!json.Valid(delivery.Payload) {
		t.Fatalf("current credential was not applied: %#v", delivery)
	}

	mismatched := secrets
	mismatched[0].Email = "other@example.test"
	if err := applyCurrentPickupCredentials(&delivery, mismatched); err == nil {
		t.Fatal("mismatched current credential was accepted")
	}
}

func TestPickupPushRequestDigestNormalizesGroupOrder(t *testing.T) {
	item := SupplyDeliveryItem{Sub2Account: json.RawMessage(`{"credentials":{"email":"a@example.test"}}`)}
	left := CustomerHubAdapterConfig{GroupIDs: []int{8, 2}, AccountConcurrency: 30, UpdateExisting: true}
	right := CustomerHubAdapterConfig{GroupIDs: []int{2, 8}, AccountConcurrency: 30, UpdateExisting: true}
	if pickupPushRequestDigest(left, item) != pickupPushRequestDigest(right, item) {
		t.Fatal("group ordering changed the push request digest")
	}
	withMonitor := left
	withMonitor.MonitorGroupID = 12
	if pickupPushRequestDigest(left, item) == pickupPushRequestDigest(withMonitor, item) {
		t.Fatal("monitor group id must change the push request digest")
	}
}

func TestPickupPushRequestDigestBindsSub2Proxy(t *testing.T) {
	item := SupplyDeliveryItem{Sub2Account: json.RawMessage(`{"credentials":{"email":"a@example.test"}}`)}
	without := CustomerHubAdapterConfig{HubType: "sub2api", AccountConcurrency: 20}
	id := int64(42)
	with := without
	with.Sub2ProxyID = &id
	if pickupPushRequestDigest(without, item) == pickupPushRequestDigest(with, item) {
		t.Fatal("changing Sub2 proxy must change the push request digest")
	}
	if pickupPushRequestDigest(without, item) != pickupPushRequestDigest(CustomerHubAdapterConfig{HubType: "sub2api", AccountConcurrency: 20}, item) {
		t.Fatal("nil proxy must preserve the unbound digest")
	}
}

func TestAutoReplenishProxyBindingIsScopedToBoundHub(t *testing.T) {
	id := int64(42)
	if got := autoReplenishProxyForHub(&id, "hub_sub2", "hub_cpa"); got != nil {
		t.Fatalf("proxy leaked to a different Hub: %v", *got)
	}
	got := autoReplenishProxyForHub(&id, "hub_sub2", "HUB_SUB2")
	if got == nil || *got != id {
		t.Fatalf("proxy was not retained for its bound Hub: %v", got)
	}
	if got := autoReplenishProxyForHub(nil, "hub_sub2", "hub_sub2"); got != nil {
		t.Fatalf("nil proxy unexpectedly became bound: %v", got)
	}
}

func TestPickupHubAdapterKeepsConfiguredProxyWithoutHealthProbe(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("adapter must not probe proxy health: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	proxyID := int64(42)
	adapter, config, fallbackDirect, err := newPickupHubAdapterWithProxyFallback(
		context.Background(),
		CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: server.URL, APIKey: "proxy-health-key"},
		server.Client(),
		&proxyID,
	)
	if err != nil {
		t.Fatal(err)
	}
	if adapter == nil || fallbackDirect {
		t.Fatalf("adapter=%v fallback_direct=%v", adapter != nil, fallbackDirect)
	}
	if config.Sub2ProxyID == nil || *config.Sub2ProxyID != proxyID {
		t.Fatalf("proxy_id not bound: %#v", config.Sub2ProxyID)
	}
	payload := BuildSub2ImportPayload(`{"access_token":"x"}`, "account", nil, 1, 0, false, config.Sub2ProxyID)
	if payload["proxy_id"] != proxyID {
		t.Fatalf("import payload proxy_id = %#v", payload["proxy_id"])
	}
}

func TestPickupHubAdapterDoesNotProbeProxyHealth(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("untrustworthy probe must not run: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	proxyID := int64(42)
	adapter, config, fallback, err := newPickupHubAdapterWithProxyFallback(
		context.Background(),
		CustomerHubAdapterConfig{HubType: "sub2api", BaseURL: server.URL, APIKey: "admin-key"},
		server.Client(), &proxyID,
	)
	if err != nil || fallback || adapter == nil || config.Sub2ProxyID == nil || *config.Sub2ProxyID != proxyID {
		t.Fatalf("expected bound proxy without probe, adapter=%v fallback=%v err=%v proxy=%v", adapter != nil, fallback, err, config.Sub2ProxyID)
	}
}

func TestPickupHubAdapterIgnoresProxyOnCPA(t *testing.T) {
	t.Setenv("CODEXFLOW_ALLOW_PRIVATE_HUB_TEST", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("CPA adapter must not probe Sub2 proxy: %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	proxyID := int64(42)
	adapter, config, fallback, err := newPickupHubAdapterWithProxyFallback(
		context.Background(),
		CustomerHubAdapterConfig{HubType: "cpa", BaseURL: server.URL, APIKey: "cpa-key"},
		server.Client(), &proxyID,
	)
	if err != nil || fallback || adapter == nil {
		t.Fatalf("CPA with leftover Sub2 proxy must still build adapter: adapter=%v fallback=%v err=%v", adapter != nil, fallback, err)
	}
	if config.Sub2ProxyID != nil {
		t.Fatalf("CPA must not bind Sub2 proxy_id: %#v", config.Sub2ProxyID)
	}
}

func TestNormalizePickupDownloadFormat(t *testing.T) {
	for input, want := range map[string]string{
		"":       pickupDownloadSub2,
		" sub2 ": pickupDownloadSub2,
		"CPA":    pickupDownloadCPA,
	} {
		got, err := normalizePickupDownloadFormat(input)
		if err != nil || got != want {
			t.Fatalf("normalize %q = %q, %v; want %q", input, got, err, want)
		}
	}
	if _, err := normalizePickupDownloadFormat("raw"); err == nil {
		t.Fatal("unsupported download format was accepted")
	}
}

func TestConvertSub2AccountToCPAAuthFile(t *testing.T) {
	now := time.Date(2026, time.July, 31, 12, 30, 0, 0, time.UTC)
	token := supplyUploadTestJWT(t, map[string]any{
		"email": "stock@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "857b84f8-da4a-400e-b5da-4c6b50461a5a",
		},
	})
	raw := json.RawMessage(`{
		"name":"Stock Account",
		"disabled":true,
		"credentials":{
			"access_token":"Bearer ` + token + `",
			"refresh_token":"refresh-secret",
			"id_token":"id-secret",
			"session_token":"session-secret",
			"email":"Stock@Example.com",
			"organization_id":"org-must-not-be-used-as-workspace",
			"plan_type":"self_serve_business_usage_based"
		}
	}`)
	encoded, err := ConvertSub2AccountToCPAAuthFile(raw, "stock@example.com", now)
	if err != nil {
		t.Fatal(err)
	}
	var file CPAAuthFile
	if err := json.Unmarshal(encoded, &file); err != nil {
		t.Fatal(err)
	}
	if file.Type != "codex" || file.AccountID != "857b84f8-da4a-400e-b5da-4c6b50461a5a" || file.ChatGPTAccountID != file.AccountID {
		t.Fatalf("unexpected CPA identity fields: %#v", file)
	}
	if file.AccountID == "org-must-not-be-used-as-workspace" {
		t.Fatal("credentials.organization_id was incorrectly used as the workspace account ID")
	}
	if file.Email != "stock@example.com" || file.Name != "Stock Account" || file.PlanType != "self_serve_business_usage_based" || file.ChatGPTPlanType != file.PlanType {
		t.Fatalf("unexpected CPA profile fields: %#v", file)
	}
	if file.AccessToken != token || file.RefreshToken != "refresh-secret" || file.IDToken != "id-secret" || file.SessionToken != "session-secret" {
		t.Fatalf("unexpected CPA credential mapping: %#v", file)
	}
	if file.LastRefresh != now.Format(time.RFC3339) || file.Disabled || file.Expired != "" {
		t.Fatalf("unexpected CPA state fields: %#v", file)
	}
	if !strings.Contains(string(encoded), `"disabled":false`) {
		t.Fatalf("CPA auth-file must serialize disabled=false explicitly: %s", encoded)
	}
}

func TestConvertSub2AccountToCPAAuthFileRejectsMissingWorkspaceAndEmailMismatch(t *testing.T) {
	missingWorkspace := supplyUploadTestJWT(t, map[string]any{"email": "stock@example.com"})
	if _, err := ConvertSub2AccountToCPAAuthFile(json.RawMessage(`{"credentials":{"access_token":"`+missingWorkspace+`","email":"stock@example.com"}}`), "stock@example.com", time.Now()); err == nil || !strings.Contains(err.Error(), "workspace_id") {
		t.Fatalf("missing workspace error = %v", err)
	}
	wrongEmail := supplyUploadTestJWT(t, map[string]any{
		"email":                       "wrong@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-one"},
	})
	if _, err := ConvertSub2AccountToCPAAuthFile(json.RawMessage(`{"credentials":{"access_token":"`+wrongEmail+`","email":"wrong@example.com"}}`), "stock@example.com", time.Now()); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("email mismatch error = %v", err)
	}
}

func TestPreparePickupDeliveryForCPAAndDigestUsesConvertedAuthFile(t *testing.T) {
	now := time.Date(2026, time.July, 31, 12, 30, 0, 0, time.UTC)
	token := supplyUploadTestJWT(t, map[string]any{
		"email":                       "stock@example.com",
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-one"},
	})
	delivery := pickupSub2Delivery{Items: []SupplyDeliveryItem{{
		ID:          "item-1",
		OrderID:     "order-1",
		Ordinal:     1,
		IdentityID:  "identity-1",
		Email:       "stock@example.com",
		State:       supplyItemAllocated,
		ExpiresAt:   now.Add(time.Hour),
		Sub2Account: json.RawMessage(`{"credentials":{"access_token":"` + token + `","email":"stock@example.com"}}`),
	}}}
	if err := preparePickupDeliveryForHub(&delivery, "cpa", now); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(delivery.Items[0].CPAAuthFile) || !strings.Contains(string(delivery.Items[0].CPAAuthFile), `"account_id":"workspace-one"`) {
		t.Fatalf("CPA auth-file was not populated: %s", delivery.Items[0].CPAAuthFile)
	}
	cpaConfig := CustomerHubAdapterConfig{HubType: "cpa", GroupIDs: []int{2, 8}, AccountConcurrency: 30}
	digest := pickupPushRequestDigest(cpaConfig, delivery.Items[0])
	changedSub2 := delivery.Items[0]
	changedSub2.Sub2Account = json.RawMessage(`{"credentials":{"email":"changed@example.com"}}`)
	if pickupPushRequestDigest(cpaConfig, changedSub2) != digest {
		t.Fatal("CPA request digest unexpectedly used the source Sub2 account")
	}
	changedCPA := delivery.Items[0]
	changedCPA.CPAAuthFile = append(json.RawMessage(nil), delivery.Items[0].CPAAuthFile...)
	changedCPA.CPAAuthFile = bytesReplaceForTest(changedCPA.CPAAuthFile, "workspace-one", "workspace-two")
	if pickupPushRequestDigest(cpaConfig, changedCPA) == digest {
		t.Fatal("CPA request digest ignored the converted auth-file")
	}
	cpaConfig.GroupIDs = []int{999}
	cpaConfig.AccountConcurrency = 99
	cpaConfig.AccountPriority = 12
	cpaConfig.UpdateExisting = true
	if pickupPushRequestDigest(cpaConfig, delivery.Items[0]) != digest {
		t.Fatal("CPA request digest unexpectedly depended on Sub2-only adapter settings")
	}
}

func bytesReplaceForTest(value json.RawMessage, old, replacement string) json.RawMessage {
	return json.RawMessage(strings.ReplaceAll(string(value), old, replacement))
}

func containsJSONKey(payload []byte, key string) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal(payload, &object) == nil && object[key] != nil
}

func TestPickupPushLeaseWorkspaceIDs_B_ISO_10_D_01(t *testing.T) {
	now := time.Date(2026, time.August, 17, 6, 0, 0, 0, time.UTC)
	items := []SupplyDeliveryItem{
		{ID: "item-1", WorkspaceID: "ws-a"},
		{ID: "item-2", WorkspaceID: "ws-b"},
		{ID: "item-3", WorkspaceID: "ws-c"},
		{ID: "item-4", WorkspaceID: "ws-d"},
		{ID: "item-5", WorkspaceID: "ws-killed"},
	}
	latest := map[string]pickupPushLatestImport{
		"item-1": {state: "succeeded", updatedAt: now.Add(-time.Hour)},
		"item-2": {state: "cancelled", updatedAt: now.Add(-time.Hour)},
		"item-3": {state: "retryable", updatedAt: now.Add(-time.Minute)},
	}
	got := pickupPushLeaseWorkspaceIDs(items, latest, now, 100, func(workspaceID string) string {
		if workspaceID == "ws-killed" {
			return "ws_killed"
		}
		return ""
	})
	if len(got) != 2 || got[0] != "ws-c" || got[1] != "ws-d" {
		t.Fatalf("lease workspaces=%v want [ws-c ws-d]", got)
	}

	wave := pickupPushLeaseWorkspaceIDs(items[:4], nil, now, 1, nil)
	if len(wave) != 1 || wave[0] != "ws-a" {
		t.Fatalf("claim-limit lease=%v want [ws-a]", wave)
	}

	unique := pickupPushLeaseWorkspaceIDs([]SupplyDeliveryItem{
		{ID: "a", WorkspaceID: "same"},
		{ID: "b", WorkspaceID: "same"},
		{ID: "c", WorkspaceID: "other"},
	}, nil, now, 100, nil)
	if len(unique) != 2 || unique[0] != "same" || unique[1] != "other" {
		t.Fatalf("unique lease=%v", unique)
	}

	freshRunning := pickupPushLeaseWorkspaceIDs(
		[]SupplyDeliveryItem{{ID: "run", WorkspaceID: "ws-run"}},
		map[string]pickupPushLatestImport{"run": {state: "running", updatedAt: now.Add(-time.Second)}},
		now, 100, nil,
	)
	if len(freshRunning) != 0 {
		t.Fatalf("fresh running must not be leased: %v", freshRunning)
	}
}
