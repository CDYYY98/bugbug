package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAdminFieldErrorContractPreservesMachineReadableDetails(t *testing.T) {
	response := httptest.NewRecorder()
	response.Header().Set("Retry-After", "23")
	writeFieldError(response, errors.New("字段无效"), http.StatusConflict, "admin_field_conflict", "operator_username")

	var body struct {
		Error      string   `json:"error"`
		Code       string   `json:"code"`
		Status     int      `json:"status"`
		Field      string   `json:"field"`
		Fields     []string `json:"fields"`
		RetryAfter int      `json:"retry_after"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusConflict || body.Error != "字段无效" ||
		body.Code != "admin_field_conflict" || body.Status != http.StatusConflict ||
		body.Field != "operator_username" || len(body.Fields) != 1 ||
		body.Fields[0] != "operator_username" || body.RetryAfter != 23 {
		t.Fatalf("unexpected structured admin error: %#v", body)
	}
}

func TestAdminPortalErrorVisibilityAndRBACContract(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`error.field=p?.field||''`,
		`error.fields=Array.isArray(p?.fields)?p.fields:[]`,
		`error.retryAfter=Number(p?.retry_after`,
		`const setActionError=`,
		`toast(text,'error')`,
		`data-min-role="finance"`,
		`data-min-role="admin"`,
		`api('/admin/api/me')`,
		`api('/admin/api/operators')`,
		`id="key-operator"`,
		`Key 固定 90 天到期`,
		`id="supply-dry-run-submit"`,
		`application/x-ndjson`,
		`waitSupplyBatchReady`,
		`p.fulfillment_kind==='sub2_bundle_v1'`,
		`accounts.length>10000`,
		`credentials.email 与 access_token 不匹配`,
		`PUT 修复只允许全部处于 unauthorized`,
		`id="supply-action-result-rows"`,
		`HTTP 207，部分账号未完成`,
		`auditDetailText(ev.detail)`,
		`申请人不能审批自己的加款`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin visibility contract missing %q", fragment)
		}
	}
	for _, silent := range []string{`.catch(()=>{})`, `catch(_){}`, `catch(e){}`, `catch(error){}`} {
		if strings.Contains(page, silent) {
			t.Fatalf("admin portal still contains silent catch %q", silent)
		}
	}
}

func TestAdminDashboardNoLongerAdvertisesSeedInventory(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_dashboard.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, stale := range []string{"库存种子", "注入自有 ready 库存"} {
		if strings.Contains(page, stale) {
			t.Fatalf("admin dashboard still contains stale copy %q", stale)
		}
	}
	if !strings.Contains(page, "上传真实 team-sub2 供货") {
		t.Fatal("admin dashboard does not point operators to real supply upload")
	}
}

func TestSensitiveAdminRepositoryOperationsRejectViewer(t *testing.T) {
	viewer := AdminActor{Username: "reader", Role: adminRoleViewer}
	repository := &CustomerRepository{}
	if _, err := repository.ListAdminOperators(context.Background(), viewer); !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("viewer list operators error = %v", err)
	}
	if _, err := repository.AdminUpsertProduct(context.Background(), viewer, AdminProductInput{}, time.Now()); !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("viewer upsert product error = %v", err)
	}
	if _, err := repository.CreateRedeemCodes(context.Background(), viewer, AdminRedeemCodeInput{}, time.Now()); !errors.Is(err, ErrAdminForbidden) {
		t.Fatalf("viewer create CDK error = %v", err)
	}
}
