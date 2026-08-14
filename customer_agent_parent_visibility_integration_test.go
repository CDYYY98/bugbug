package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCustomerAgentChildrenReturnsOnlyAuthenticatedOrganizationParentName(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_AGENT_V1", "1")
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	defer resetCustomerTestData(t, database)

	repository := NewCustomerRepository(database)
	now := time.Now().UTC()
	parent := mustCreateAgentOrg(t, repository, "parent-private-account", 1.0, true, "", 0, now)
	child := mustCreateAgentOrg(t, repository, "child-account", 1.2, false, parent.OrganizationID, 0, now)
	unrelated := mustCreateAgentOrg(t, repository, "unrelated-account", 1.0, true, "", 0, now)

	const parentVisibleName = "Visible Parent Agency"
	const unrelatedVisibleName = "Foreign Agent Agency"
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_organizations
		SET display_name=$2, invite_code=$3, invite_default_rate=1.2, invite_code_active=TRUE
		WHERE id=$1`, parent.OrganizationID, parentVisibleName, "INV-PARENT-SECRET"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_organizations SET display_name=$2 WHERE id=$1`,
		unrelated.OrganizationID, unrelatedVisibleName); err != nil {
		t.Fatal(err)
	}

	childToken, err := repository.CreateSession(ctx, child, now)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(
		http.MethodGet,
		"/api/customer/agent/children?organization_id="+unrelated.OrganizationPublic,
		nil,
	)
	request.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: childToken})
	response := httptest.NewRecorder()
	(&Server{customers: repository}).customerAgentChildren(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}

	var body CustomerAgentChildrenResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.ParentAgentName == nil || *body.ParentAgentName != parentVisibleName {
		t.Fatalf("parent_agent_name=%v want %q; body=%s", body.ParentAgentName, parentVisibleName, response.Body.String())
	}
	responseText := response.Body.String()
	for _, secret := range []string{
		parent.OrganizationID,
		parent.OrganizationPublic,
		parent.Account,
		parent.Email,
		"INV-PARENT-SECRET",
		unrelated.OrganizationPublic,
		unrelatedVisibleName,
	} {
		if strings.Contains(responseText, secret) {
			t.Fatalf("parent or foreign organization detail %q leaked: %s", secret, responseText)
		}
	}
	var rootFields map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &rootFields); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		"parent_organization_id",
		"parent_agent_id",
		"parent_agent_account",
		"parent_agent_email",
		"parent_agent_rate",
		"parent_agent_invite_code",
	} {
		if _, exposed := rootFields[forbidden]; exposed {
			t.Fatalf("forbidden parent field %q exposed: %s", forbidden, responseText)
		}
	}
}

func TestCustomerAgentChildrenReturnsNullParentNameForRootOrganization(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	t.Setenv("CODEXFLOW_AGENT_V1", "1")
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	defer resetCustomerTestData(t, database)

	repository := NewCustomerRepository(database)
	now := time.Now().UTC()
	root := mustCreateAgentOrg(t, repository, "root-agent", 1.0, true, "", 0, now)
	token, err := repository.CreateSession(ctx, root, now)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/customer/agent/children", nil)
	request.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	response := httptest.NewRecorder()
	(&Server{customers: repository}).customerAgentChildren(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}

	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if value, exists := body["parent_agent_name"]; !exists || value != nil {
		t.Fatalf("root parent_agent_name must be explicit null: %s", response.Body.String())
	}
}
