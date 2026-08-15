package main

import (
	"net/http"
	"testing"
)

func TestParseAgentChildListQuery(t *testing.T) {
	ok, err := parseAgentChildListQuery(httptestRequest("/api/customer/agent/children"))
	if err != nil {
		t.Fatal(err)
	}
	if ok.Page != 1 || ok.PageSize != 10 || ok.Type != "uid" {
		t.Fatalf("defaults = %+v", ok)
	}

	paged, err := parseAgentChildListQuery(httptestRequest("/api/customer/agent/children?page=2&page_size=20&type=account&q=alice"))
	if err != nil {
		t.Fatal(err)
	}
	if paged.Page != 2 || paged.PageSize != 20 || paged.Type != "account" || paged.Q != "alice" {
		t.Fatalf("paged = %+v", paged)
	}

	single, err := parseAgentChildListQuery(httptestRequest("/api/customer/agent/children?page=1&page_size=1"))
	if err != nil {
		t.Fatal(err)
	}
	if single.PageSize != 1 {
		t.Fatalf("page_size=1 = %+v", single)
	}
	mid, err := parseAgentChildListQuery(httptestRequest("/api/customer/agent/children?page_size=15"))
	if err != nil || mid.PageSize != 15 {
		t.Fatalf("page_size=15 = %+v err=%v", mid, err)
	}

	for _, raw := range []string{
		"/api/customer/agent/children?page=0",
		"/api/customer/agent/children?page=-1",
		"/api/customer/agent/children?page_size=0",
		"/api/customer/agent/children?page_size=1000",
		"/api/customer/agent/children?type=email",
	} {
		if _, err := parseAgentChildListQuery(httptestRequest(raw)); err != ErrAgentListQueryInvalid {
			t.Fatalf("%s want invalid, got %v", raw, err)
		}
	}
}

func TestAgentListLastPage(t *testing.T) {
	if got := agentListLastPage(0, 10); got != 1 {
		t.Fatalf("empty last_page=%d", got)
	}
	if got := agentListLastPage(10, 10); got != 1 {
		t.Fatalf("exact page last_page=%d", got)
	}
	if got := agentListLastPage(11, 10); got != 2 {
		t.Fatalf("overflow last_page=%d", got)
	}
}

func TestParseAgentTopupLedgerNote(t *testing.T) {
	payer, cross := parseAgentTopupLedgerNote("agent_topup uid=1036 payer_uid=1001 child=cus_x credit=1200 cross=true")
	if payer == nil || *payer != 1001 || !cross {
		t.Fatalf("payer=%v cross=%v", payer, cross)
	}
	payer, cross = parseAgentTopupLedgerNote("agent_topup uid=1036 child=cus_x credit=1200 cross=false")
	if payer != nil || cross {
		t.Fatalf("legacy note payer=%v cross=%v", payer, cross)
	}
}

func httptestRequest(rawURL string) *http.Request {
	request, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		panic(err)
	}
	return request
}
