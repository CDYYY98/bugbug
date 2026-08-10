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

func TestAdminOperatorFormKeepsStableReferenceAcrossAwait(t *testing.T) {
	payload, err := os.ReadFile("templates/admin_customers.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(payload)
	for _, fragment := range []string{
		"$('#operator-form').onsubmit=async e=>{e.preventDefault();const form=e.currentTarget;",
		"body:JSON.stringify(formJSON(form))",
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
