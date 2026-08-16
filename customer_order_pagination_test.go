package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestOrderNeedsAttentionStateMatrix(t *testing.T) {
	tests := []struct {
		name  string
		order CustomerPickupOrder
		want  bool
	}{
		{name: "waiting inventory", order: CustomerPickupOrder{State: "waiting_inventory"}, want: true},
		{name: "ready", order: CustomerPickupOrder{State: "ready"}, want: true},
		{name: "partial delivery", order: CustomerPickupOrder{State: "partial"}, want: true},
		{name: "uncertain delivery", order: CustomerPickupOrder{State: "uncertain"}, want: true},
		{name: "hub pushing", order: CustomerPickupOrder{State: "completed", HubPushState: "pushing"}, want: true},
		{name: "hub verifying", order: CustomerPickupOrder{State: "completed", HubPushState: "verifying"}, want: true},
		{name: "hub retryable", order: CustomerPickupOrder{State: "completed", HubPushState: "retryable"}, want: true},
		{name: "hub partial", order: CustomerPickupOrder{State: "completed", HubPushState: "partial"}, want: true},
		{name: "aftercare pending", order: CustomerPickupOrder{State: "completed", AftercareSummary: CustomerAftercareSummary{State: "pending"}}, want: true},
		{name: "aftercare manual", order: CustomerPickupOrder{State: "completed", AftercareSummary: CustomerAftercareSummary{State: "manual"}}, want: true},
		{name: "completed", order: CustomerPickupOrder{State: "completed", HubPushState: "succeeded", AftercareSummary: CustomerAftercareSummary{State: "succeeded"}}},
		{name: "completed with skips", order: CustomerPickupOrder{State: "completed", HubPushState: "completed_with_skips", AftercareSummary: CustomerAftercareSummary{State: "not_started"}}},
		{name: "cancelled", order: CustomerPickupOrder{State: "cancelled"}},
		{name: "hub not started", order: CustomerPickupOrder{State: "completed", HubPushState: "not_started"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := orderNeedsAttention(test.order); got != test.want {
				t.Fatalf("orderNeedsAttention()=%v want %v for %#v", got, test.want, test.order)
			}
		})
	}
}

func TestCustomerOrderTotalPages(t *testing.T) {
	tests := []struct {
		total    int64
		pageSize int
		want     int
	}{
		{total: 0, pageSize: 20, want: 0},
		{total: 1, pageSize: 20, want: 1},
		{total: 20, pageSize: 20, want: 1},
		{total: 21, pageSize: 20, want: 2},
		{total: 125, pageSize: 20, want: 7},
	}
	for _, test := range tests {
		if got := customerOrderTotalPages(test.total, test.pageSize); got != test.want {
			t.Fatalf("customerOrderTotalPages(%d,%d)=%d want %d", test.total, test.pageSize, got, test.want)
		}
	}
}

func TestParseCustomerOrderIntegerQueries(t *testing.T) {
	value, queryErr := parseCustomerOrderIntQuery(url.Values{}, "page", 1, 1, 100, "invalid_order_page")
	if queryErr != nil || value != 1 {
		t.Fatalf("default page=%d error=%#v", value, queryErr)
	}
	for _, raw := range []string{"", "0", "-1", "+1", " 1", "1.5", "101", "2147483648"} {
		_, queryErr := parseCustomerOrderIntQuery(url.Values{"page": {raw}}, "page", 1, 1, 100, "invalid_order_page")
		if queryErr == nil || queryErr.Code != "invalid_order_page" || queryErr.Field != "page" {
			t.Fatalf("page %q error=%#v", raw, queryErr)
		}
	}
	if _, queryErr := parseCustomerOrderIntQuery(url.Values{"page": {"1", "2"}}, "page", 1, 1, 100, "invalid_order_page"); queryErr == nil {
		t.Fatal("duplicate page parameter was accepted")
	}
}

func TestParseCustomerOrderFlagQuery(t *testing.T) {
	value, queryErr := parseCustomerOrderFlagQuery(url.Values{}, "downloadable", "invalid_order_downloadable")
	if queryErr != nil || value {
		t.Fatalf("default downloadable=%v error=%#v", value, queryErr)
	}
	for raw, want := range map[string]bool{"0": false, "1": true} {
		value, queryErr := parseCustomerOrderFlagQuery(url.Values{"downloadable": {raw}}, "downloadable", "invalid_order_downloadable")
		if queryErr != nil || value != want {
			t.Fatalf("downloadable %q parsed=%v error=%#v", raw, value, queryErr)
		}
	}
	for _, raw := range []string{"", "true", "2", "-1", " 1"} {
		if _, queryErr := parseCustomerOrderFlagQuery(url.Values{"downloadable": {raw}}, "downloadable", "invalid_order_downloadable"); queryErr == nil || queryErr.Code != "invalid_order_downloadable" || queryErr.Field != "downloadable" {
			t.Fatalf("downloadable %q error=%#v", raw, queryErr)
		}
	}
	if _, queryErr := parseCustomerOrderFlagQuery(url.Values{"downloadable": {"1", "0"}}, "downloadable", "invalid_order_downloadable"); queryErr == nil {
		t.Fatal("duplicate downloadable parameter was accepted")
	}
}

func TestParseCustomerOrderSnapshot(t *testing.T) {
	if snapshot, queryErr := parseCustomerOrderSnapshot(url.Values{}); queryErr != nil || snapshot != nil {
		t.Fatalf("missing snapshot=%v error=%#v", snapshot, queryErr)
	}
	for _, raw := range []string{"0", "42", strconv.FormatInt(int64(^uint64(0)>>1), 10)} {
		snapshot, queryErr := parseCustomerOrderSnapshot(url.Values{"snapshot": {raw}})
		if queryErr != nil || snapshot == nil || strconv.FormatInt(*snapshot, 10) != raw {
			t.Fatalf("snapshot %q parsed=%v error=%#v", raw, snapshot, queryErr)
		}
	}
	for _, raw := range []string{"", "-1", "+1", " 1", "1.5", "9223372036854775808"} {
		if _, queryErr := parseCustomerOrderSnapshot(url.Values{"snapshot": {raw}}); queryErr == nil || queryErr.Code != "invalid_order_snapshot" {
			t.Fatalf("snapshot %q error=%#v", raw, queryErr)
		}
	}
	if _, queryErr := parseCustomerOrderSnapshot(url.Values{"snapshot": {"1", "2"}}); queryErr == nil {
		t.Fatal("duplicate snapshot parameter was accepted")
	}
}

func TestParseCustomerOrderCursor(t *testing.T) {
	valid := formatCreatedCursor(time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC), "cus_0123456789abcdef")
	for _, values := range []url.Values{{}, {"cursor": {""}}} {
		cursor, queryErr := parseCustomerOrderCursor(values)
		if queryErr != nil || cursor != "" {
			t.Fatalf("empty cursor=%q error=%#v", cursor, queryErr)
		}
	}
	cursor, queryErr := parseCustomerOrderCursor(url.Values{"cursor": {valid}})
	if queryErr != nil || cursor != valid {
		t.Fatalf("valid cursor=%q error=%#v", cursor, queryErr)
	}
	for _, values := range []url.Values{
		{"cursor": {"invalid"}},
		{"cursor": {" " + valid}},
		{"cursor": {valid + " "}},
		{"cursor": {valid, valid}},
	} {
		if _, queryErr := parseCustomerOrderCursor(values); queryErr == nil || queryErr.Code != "invalid_order_cursor" {
			t.Fatalf("values=%v error=%#v", values, queryErr)
		}
	}
}

func TestParseCustomerOrderStatusIDs(t *testing.T) {
	first := "cus_0123456789abcdef"
	second := "cus_fedcba9876543210"
	ids, queryErr := parseCustomerOrderStatusIDs(url.Values{"ids": {first + "," + second + "," + first}})
	if queryErr != nil || len(ids) != 2 || ids[0] != first || ids[1] != second {
		t.Fatalf("ids=%v error=%#v", ids, queryErr)
	}
	fifty := make([]string, 50)
	for index := range fifty {
		fifty[index] = fmt.Sprintf("cus_%016x", index)
	}
	ids, queryErr = parseCustomerOrderStatusIDs(url.Values{"ids": {strings.Join(fifty, ",")}})
	if queryErr != nil || len(ids) != 50 {
		t.Fatalf("50 ids count=%d error=%#v", len(ids), queryErr)
	}
	for _, values := range []url.Values{
		{},
		{"ids": {""}},
		{"ids": {"cus_short"}},
		{"ids": {first, second}},
		{"ids": {strings.Repeat(first+",", 50) + first}},
	} {
		if _, queryErr := parseCustomerOrderStatusIDs(values); queryErr == nil || queryErr.Code != "invalid_order_ids" {
			t.Fatalf("values=%v error=%#v", values, queryErr)
		}
	}
}

func TestWriteCustomerOrderPageOutOfRange(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeCustomerOrderPageOutOfRange(recorder, 7)
	var payload struct {
		Code       string   `json:"code"`
		Status     int      `json:"status"`
		Field      string   `json:"field"`
		Fields     []string `json:"fields"`
		TotalPages int      `json:"total_pages"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusBadRequest || payload.Code != "order_page_out_of_range" || payload.Status != http.StatusBadRequest || payload.Field != "page" || len(payload.Fields) != 1 || payload.Fields[0] != "page" || payload.TotalPages != 7 {
		t.Fatalf("out-of-range response status=%d payload=%#v", recorder.Code, payload)
	}
}

func TestCustomerOrderHistorySQLKeepsDownloadableFilter(t *testing.T) {
	source, err := os.ReadFile("customer_order_pagination.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{
		"NOT $3 OR delivered_quantity > 0",
		"NOT $3 OR pickup.delivered_quantity > 0",
		"DownloadableOnly: true",
	} {
		if !strings.Contains(string(source), fragment) {
			t.Fatalf("order history query missing %q", fragment)
		}
	}
}

func TestCustomerAttentionSQLMatchesActionableStates(t *testing.T) {
	for _, fragment := range []string{
		"hub_candidates AS MATERIALIZED",
		"JOIN customer_pickup_push_jobs push_job ON push_job.pickup_order_id=scoped.id",
		"operation.delivery_item_id=delivery.delivery_item_id",
		"push_job.state IN ('queued','running','retryable')",
		"operation.state IN ('queued','running','uncertain','retryable')",
		"scoped.state IN ('waiting_inventory','ready','partial','uncertain')",
		"DISTINCT ON (candidate.hub_id)",
		"ON hub.id=repush.hub_id\n\t AND hub.organization_id=$1",
	} {
		if !strings.Contains(customerAttentionOrdersCTE, fragment) {
			t.Fatalf("attention query missing %q", fragment)
		}
	}
}
