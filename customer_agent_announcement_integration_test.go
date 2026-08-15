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

func TestAgentAnnouncementParentVisibleAndForeignHidden(t *testing.T) {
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
	parent := mustCreateAgentOrg(t, repository, "announce-parent", 1.0, true, "", 100000, now)
	child := mustCreateAgentOrg(t, repository, "announce-child", 1.2, false, parent.OrganizationID, 0, now)
	foreign := mustCreateAgentOrg(t, repository, "announce-foreign", 1.0, true, "", 0, now)

	const parentNotice = "上级到账说明\n工作日 10:00"
	const childNotice = "child-secret-notice"
	const foreignNotice = "foreign-secret-notice"
	if _, err := repository.SetOwnAnnouncement(ctx, parent, parentNotice, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SetOwnAnnouncement(ctx, child, childNotice, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SetOwnAnnouncement(ctx, foreign, foreignNotice, now); err != nil {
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
	if body.Announcement != childNotice || body.ParentAnnouncement != parentNotice {
		t.Fatalf("child meta=%#v", body.AgentOrganizationPortalMeta)
	}
	payload := response.Body.String()
	if strings.Contains(payload, foreignNotice) {
		t.Fatalf("foreign announcement leaked: %s", payload)
	}
	for _, childRow := range body.Children {
		encoded, err := json.Marshal(childRow)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "announcement") {
			t.Fatalf("child row leaked announcement: %s", encoded)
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
	if parentBody.Announcement != parentNotice || parentBody.ParentAnnouncement != "" {
		t.Fatalf("root meta=%#v", parentBody.AgentOrganizationPortalMeta)
	}
	if strings.Contains(parentRes.Body.String(), childNotice) || strings.Contains(parentRes.Body.String(), foreignNotice) {
		t.Fatalf("child or foreign announcement leaked to parent: %s", parentRes.Body.String())
	}
}

func TestAgentAnnouncementUpdateDoesNotTouchMoneyRateOrContact(t *testing.T) {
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
	org := mustCreateAgentOrg(t, repository, "announce-money", 1.4, false, "", 77777, now)
	if _, err := repository.SetOwnContactInfo(ctx, org, "keep-contact", now); err != nil {
		t.Fatal(err)
	}
	saved, err := repository.SetOwnAnnouncement(ctx, org, "telegram 到账说明", now.Add(time.Second))
	if err != nil || saved != "telegram 到账说明" {
		t.Fatalf("saved=%q err=%v", saved, err)
	}

	var rate float64
	var contact string
	var announcement string
	var posted int64
	if err := database.pool.QueryRow(ctx, `
		SELECT org.rate::float8, org.contact_info, org.announcement, wallet.posted_balance_fen
		FROM customer_organizations org
		JOIN customer_wallets wallet ON wallet.organization_id=org.id
		WHERE org.id=$1`, org.OrganizationID).Scan(&rate, &contact, &announcement, &posted); err != nil {
		t.Fatal(err)
	}
	if rate != 1.4 || posted != 77777 || contact != "keep-contact" || announcement != "telegram 到账说明" {
		t.Fatalf("rate=%v posted=%d contact=%q announcement=%q", rate, posted, contact, announcement)
	}

	cleared, err := repository.SetOwnAnnouncement(ctx, org, "   ", now.Add(2*time.Second))
	if err != nil || cleared != "" {
		t.Fatalf("clear saved=%q err=%v", cleared, err)
	}
	if err := database.pool.QueryRow(ctx, `
		SELECT org.contact_info, org.announcement
		FROM customer_organizations org
		WHERE org.id=$1`, org.OrganizationID).Scan(&contact, &announcement); err != nil {
		t.Fatal(err)
	}
	if contact != "keep-contact" || announcement != "" {
		t.Fatalf("clear mutated contact=%q announcement=%q", contact, announcement)
	}
}

func TestAgentAnnouncementConcurrentLastWriteWins(t *testing.T) {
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
	org := mustCreateAgentOrg(t, repository, "announce-race", 1.2, false, "", 12345, now)
	if _, err := repository.SetOwnContactInfo(ctx, org, "keep-contact", now); err != nil {
		t.Fatal(err)
	}

	const writers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, writers)
	wg.Add(writers)
	for i := 0; i < writers; i++ {
		i := i
		go func() {
			defer wg.Done()
			_, err := repository.SetOwnAnnouncement(ctx, org, "race-"+strings.Repeat("x", i+1), now.Add(time.Duration(i)*time.Millisecond))
			errCh <- err
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent announcement write: %v", err)
		}
	}

	var announcement string
	var contact string
	var rate float64
	var posted int64
	if err := database.pool.QueryRow(ctx, `
		SELECT org.announcement, org.contact_info, org.rate::float8, wallet.posted_balance_fen
		FROM customer_organizations org
		JOIN customer_wallets wallet ON wallet.organization_id=org.id
		WHERE org.id=$1`, org.OrganizationID).Scan(&announcement, &contact, &rate, &posted); err != nil {
		t.Fatal(err)
	}
	if rate != 1.2 || posted != 12345 || contact != "keep-contact" {
		t.Fatalf("money/rate/contact drifted rate=%v posted=%d contact=%q", rate, posted, contact)
	}
	if !strings.HasPrefix(announcement, "race-") {
		t.Fatalf("final announcement=%q", announcement)
	}
}

func TestAgentAnnouncementHTTPRejectsOversizeWithoutWrite(t *testing.T) {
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
	org := mustCreateAgentOrg(t, repository, "announce-http", 1.0, true, "", 0, now)
	if _, err := repository.SetOwnAnnouncement(ctx, org, "keep-me", now); err != nil {
		t.Fatal(err)
	}
	token, err := repository.CreateSession(ctx, org, now)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/customer/agent/announcement", strings.NewReader(
		`{"announcement":"`+strings.Repeat("超", maxAgentContactInfoRunes+1)+`"}`,
	))
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: token})
	response := httptest.NewRecorder()
	(&Server{customers: repository}).customerAgentAnnouncement(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var stored string
	if err := database.pool.QueryRow(ctx, `SELECT announcement FROM customer_organizations WHERE id=$1`, org.OrganizationID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "keep-me" {
		t.Fatalf("rejected write mutated announcement=%q", stored)
	}
}
