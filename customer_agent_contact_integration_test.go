package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAgentContactInfoParentVisibleAndForeignHidden(t *testing.T) {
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
	parent := mustCreateAgentOrg(t, repository, "contact-parent", 1.0, true, "", 100000, now)
	child := mustCreateAgentOrg(t, repository, "contact-child", 1.2, false, parent.OrganizationID, 0, now)
	foreign := mustCreateAgentOrg(t, repository, "contact-foreign", 1.0, true, "", 0, now)

	const parentContact = "微信 parent-wx\nQQ 10001"
	const childContact = "wx:child-secret"
	const foreignContact = "wx:foreign-secret"
	if _, err := repository.SetOwnContactInfo(ctx, parent, parentContact, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SetOwnContactInfo(ctx, child, childContact, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SetOwnContactInfo(ctx, foreign, foreignContact, now); err != nil {
		t.Fatal(err)
	}

	childToken, err := repository.CreateSession(ctx, child, now)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/customer/agent/children", nil)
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
	if body.ContactInfo != childContact || body.ParentContactInfo != parentContact {
		t.Fatalf("child meta=%#v", body.AgentOrganizationPortalMeta)
	}
	payload := response.Body.String()
	if strings.Contains(payload, foreignContact) {
		t.Fatalf("foreign contact leaked: %s", payload)
	}
	for _, childRow := range body.Children {
		encoded, err := json.Marshal(childRow)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "contact_info") {
			t.Fatalf("child row leaked contact: %s", encoded)
		}
	}

	parentToken, err := repository.CreateSession(ctx, parent, now)
	if err != nil {
		t.Fatal(err)
	}
	parentReq := httptest.NewRequest(http.MethodGet, "/api/customer/agent/children", nil)
	parentReq.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: parentToken})
	parentRes := httptest.NewRecorder()
	(&Server{customers: repository}).customerAgentChildren(parentRes, parentReq)
	if parentRes.Code != http.StatusOK {
		t.Fatalf("parent status=%d body=%s", parentRes.Code, parentRes.Body.String())
	}
	var parentBody CustomerAgentChildrenResponse
	if err := json.Unmarshal(parentRes.Body.Bytes(), &parentBody); err != nil {
		t.Fatal(err)
	}
	if parentBody.ContactInfo != parentContact || parentBody.ParentContactInfo != "" {
		t.Fatalf("root meta=%#v", parentBody.AgentOrganizationPortalMeta)
	}
	if strings.Contains(parentRes.Body.String(), childContact) || strings.Contains(parentRes.Body.String(), foreignContact) {
		t.Fatalf("child or foreign contact leaked to parent: %s", parentRes.Body.String())
	}
}

func TestAgentContactInfoUpdateDoesNotTouchMoneyOrRate(t *testing.T) {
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
	org := mustCreateAgentOrg(t, repository, "contact-money", 1.4, false, "", 77777, now)
	saved, err := repository.SetOwnContactInfo(ctx, org, "telegram @demo", now.Add(time.Second))
	if err != nil || saved != "telegram @demo" {
		t.Fatalf("saved=%q err=%v", saved, err)
	}

	var rate float64
	var contact string
	var posted int64
	if err := database.pool.QueryRow(ctx, `
		SELECT org.rate::float8, org.contact_info, wallet.posted_balance_fen
		FROM customer_organizations org
		JOIN customer_wallets wallet ON wallet.organization_id=org.id
		WHERE org.id=$1`, org.OrganizationID).Scan(&rate, &contact, &posted); err != nil {
		t.Fatal(err)
	}
	if rate != 1.4 || posted != 77777 || contact != "telegram @demo" {
		t.Fatalf("rate=%v posted=%d contact=%q", rate, posted, contact)
	}

	cleared, err := repository.SetOwnContactInfo(ctx, org, "   ", now.Add(2*time.Second))
	if err != nil || cleared != "" {
		t.Fatalf("clear saved=%q err=%v", cleared, err)
	}
}

func TestAgentContactInfoConcurrentLastWriteWins(t *testing.T) {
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
	org := mustCreateAgentOrg(t, repository, "contact-race", 1.2, false, "", 12345, now)

	const writers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, writers)
	wg.Add(writers)
	for i := 0; i < writers; i++ {
		i := i
		go func() {
			defer wg.Done()
			_, err := repository.SetOwnContactInfo(ctx, org, "race-"+strings.Repeat("x", i+1), now.Add(time.Duration(i)*time.Millisecond))
			errCh <- err
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent contact write: %v", err)
		}
	}

	var contact string
	var rate float64
	var posted int64
	if err := database.pool.QueryRow(ctx, `
		SELECT org.contact_info, org.rate::float8, wallet.posted_balance_fen
		FROM customer_organizations org
		JOIN customer_wallets wallet ON wallet.organization_id=org.id
		WHERE org.id=$1`, org.OrganizationID).Scan(&contact, &rate, &posted); err != nil {
		t.Fatal(err)
	}
	if rate != 1.2 || posted != 12345 {
		t.Fatalf("money/rate drifted rate=%v posted=%d", rate, posted)
	}
	if !strings.HasPrefix(contact, "race-") {
		t.Fatalf("final contact=%q", contact)
	}
}

func TestAgentContactHTTPRejectsOversizeWithoutWrite(t *testing.T) {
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
	org := mustCreateAgentOrg(t, repository, "contact-http", 1.0, true, "", 0, now)
	if _, err := repository.SetOwnContactInfo(ctx, org, "keep-me", now); err != nil {
		t.Fatal(err)
	}
	token, err := repository.CreateSession(ctx, org, now)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/customer/agent/contact", strings.NewReader(
		`{"contact_info":"`+strings.Repeat("超", maxAgentContactInfoRunes+1)+`"}`,
	))
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	response := httptest.NewRecorder()
	(&Server{customers: repository}).customerAgentContact(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var stored string
	if err := database.pool.QueryRow(ctx, `SELECT contact_info FROM customer_organizations WHERE id=$1`, org.OrganizationID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "keep-me" {
		t.Fatalf("rejected write mutated contact=%q", stored)
	}
}
