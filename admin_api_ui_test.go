package main

import (
	"os"
	"strings"
	"testing"
)

func TestAdminAPIKeyRoleSelectExplainsAndHidesAdminOnlyRoles(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	required := []string{
		"option.textContent=`${option.value} · 仅 admin scope`",
		"option.disabled=supplier",
		"option.hidden=supplier",
		"finance/admin 仅用于 admin scope",
		"admin scope 可选择 viewer、operator、finance 或 admin",
	}
	for _, fragment := range required {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin API Key role selector missing %q", fragment)
		}
	}
}

func TestAdminAPIKeyUIExplainsTeamproScopeOwnershipAndRotation(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		`<option value="supplier" selected>supplier scope · 普通外部供货</option>`,
		`<option value="admin">admin scope · teampro / 内部供应链</option>`,
		`<option value="operator" selected>operator · 供应与售后</option>`,
		`默认保持最小权限`,
		`才手工选择 admin`,
		`绑定同一个 operator_username`,
		`先签发同绑定的新 Key、Probe 成功并切流，再撤销旧 Key`,
		`supplier：仅上传与本人查询`,
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin API Key UI missing teampro safety guidance %q", fragment)
		}
	}
}

func TestAdminOperatorFormKeepsStableReferenceAcrossAwait(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		"$('#operator-form').onsubmit=async e=>{e.preventDefault();const form=e.currentTarget;",
		"body:JSON.stringify({username,role,password:form.password.value})",
		"form.reset()",
	} {
		if !strings.Contains(page, fragment) {
			t.Fatalf("admin operator form missing stable async form handling %q", fragment)
		}
	}
	for _, stale := range []string{"formJSON(e.currentTarget)", "e.currentTarget.reset()"} {
		if strings.Contains(page, stale) {
			t.Fatalf("admin operator form still uses event currentTarget after await: %q", stale)
		}
	}
}

func TestAsyncAdminFormsKeepFormReferenceAcrossAwait(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	required := []string{
		"$('#customer-form').onsubmit=async e=>{e.preventDefault();const form=e.currentTarget;",
		"$('#operator-form').onsubmit=async e=>{e.preventDefault();const form=e.currentTarget;",
		"form.reset();await loadAudit()",
	}
	for _, fragment := range required {
		if !strings.Contains(page, fragment) {
			t.Fatalf("async admin form handler missing %q", fragment)
		}
	}
	if strings.Contains(page, "e.currentTarget.reset()") {
		t.Fatal("async admin form handler still dereferences event.currentTarget after await")
	}
}
