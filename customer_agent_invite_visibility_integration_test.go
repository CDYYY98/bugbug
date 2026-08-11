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

func TestCustomerAgentChildrenReturnsOnlyAuthenticatedOrganizationInvite(t *testing.T) {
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
	parent := mustCreateAgentOrg(t, repository, "invite-parent", 1.0, true, "", 0, now)
	child := mustCreateAgentOrg(t, repository, "invite-child", 1.2, false, parent.OrganizationID, 0, now)
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_organizations
		SET invite_code=$2, invite_default_rate=$3, invite_code_active=TRUE
		WHERE id=$1`, parent.OrganizationID, "INV-PARENT-ONLY", 1.2); err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(ctx, `
		UPDATE customer_organizations
		SET invite_code=$2, invite_default_rate=$3, invite_code_active=TRUE
		WHERE id=$1`, child.OrganizationID, "INV-CHILD-SECRET", 1.4); err != nil {
		t.Fatal(err)
	}
	token, err := repository.CreateSession(ctx, parent, now)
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

	var body CustomerAgentChildrenResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.InviteCode != "INV-PARENT-ONLY" || body.InviteDefaultRate == nil || *body.InviteDefaultRate != 1.2 {
		t.Fatalf("self invite metadata = %#v", body.AgentOrganizationPortalMeta)
	}
	if strings.Contains(response.Body.String(), "INV-CHILD-SECRET") {
		t.Fatalf("child invite leaked to parent response: %s", response.Body.String())
	}
}
