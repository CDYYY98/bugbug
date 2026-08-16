package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAgent_R_AGENT_ORDER_LookupIntegration(t *testing.T) {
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

	repo := NewCustomerRepository(database)
	now := time.Now().UTC()
	admin := mustCreateSiteAdminOrg(t, repo, "lookup-admin", 500000, now)
	top := mustCreateAgentOrg(t, repo, "lookup-top", 1.0, true, admin.OrganizationID, 200000, now)
	nestedTop := mustCreateAgentOrg(t, repo, "lookup-nested-top", 1.0, true, top.OrganizationID, 0, now)
	second := mustCreateAgentOrg(t, repo, "lookup-second", 1.2, false, top.OrganizationID, 100000, now)
	crossOnly := mustCreateAgentOrg(t, repo, "lookup-cross", 1.2, false, admin.OrganizationID, 0, now)
	if _, err := database.pool.Exec(ctx, `UPDATE customer_organizations SET allow_cross_topup=TRUE WHERE id=$1`, crossOnly.OrganizationID); err != nil {
		t.Fatal(err)
	}

	productID := upsertAgentLookupProduct(t, repo, database, "lookup-order-product", now)
	firstID := mustNewCustomerPublicID(t)
	secondID := mustNewCustomerPublicID(t)
	otherID := mustNewCustomerPublicID(t)
	insertAgentLookupOrder(t, database, second, productID, firstID, "waiting_inventory", now)
	insertAgentLookupOrder(t, database, second, productID, secondID, "completed", now.Add(time.Minute))
	insertAgentLookupOrder(t, database, crossOnly, productID, otherID, "ready", now.Add(2*time.Minute))

	assertLookupFlag(t, repo, admin.OrganizationID, true)
	assertLookupFlag(t, repo, top.OrganizationID, true)
	assertLookupFlag(t, repo, nestedTop.OrganizationID, false)
	assertLookupFlag(t, repo, second.OrganizationID, false)
	assertLookupFlag(t, repo, crossOnly.OrganizationID, false)

	listed, err := repo.ListAgentPickupOrders(ctx, admin, AgentOrderLookupQuery{OrderID: firstID, Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("R-AGENT-ORDER-01 admin lookup: %v", err)
	}
	if len(listed.Orders) != 1 || listed.Orders[0].OwnerUID != second.Uid || listed.Orders[0].OrderID != firstID {
		t.Fatalf("R-AGENT-ORDER-01 listed=%+v", listed)
	}

	topListed, err := repo.ListAgentPickupOrders(ctx, top, AgentOrderLookupQuery{OrderID: firstID, Page: 1, PageSize: 20})
	if err != nil || len(topListed.Orders) != 1 {
		t.Fatalf("R-AGENT-ORDER-02 top lookup err=%v listed=%+v", err, topListed)
	}

	if _, err := repo.ListAgentPickupOrders(ctx, second, AgentOrderLookupQuery{OrderID: firstID, Page: 1, PageSize: 20}); err != ErrAgentOrderLookupForbidden {
		t.Fatalf("R-AGENT-ORDER-03 second want forbidden got %v", err)
	}
	if _, err := repo.ListAgentPickupOrders(ctx, second, AgentOrderLookupQuery{OrderID: "cus_short", Page: 1, PageSize: 20}); err != ErrAgentOrderLookupForbidden {
		t.Fatalf("unauthorized invalid order_id want forbidden got %v", err)
	}
	if _, err := repo.ListAgentPickupOrders(ctx, nestedTop, AgentOrderLookupQuery{OrderID: firstID, Page: 1, PageSize: 20}); err != ErrAgentOrderLookupForbidden {
		t.Fatalf("R-AGENT-ORDER-04 nested top want forbidden got %v", err)
	}
	if _, err := repo.ListAgentPickupOrders(ctx, crossOnly, AgentOrderLookupQuery{OrderID: firstID, Page: 1, PageSize: 20}); err != ErrAgentOrderLookupForbidden {
		t.Fatalf("R-AGENT-ORDER-05 cross want forbidden got %v", err)
	}

	if _, err := repo.PickupOrder(ctx, second, otherID); err != ErrPickupNotFound {
		t.Fatalf("R-AGENT-ORDER-06 own-org PickupOrder want not found got %v", err)
	}

	missingID := "cus_zzzzzzzzzzzzzzzz"
	if !validCustomerOrderPublicID(missingID) {
		t.Fatal("test missing id must be well-formed")
	}
	if _, err := repo.ListAgentPickupOrders(ctx, admin, AgentOrderLookupQuery{OrderID: missingID, Page: 1, PageSize: 20}); err != ErrPickupNotFound {
		t.Fatalf("R-AGENT-ORDER-07 missing want not found got %v", err)
	}

	payload, err := json.Marshal(listed.Orders[0])
	if err != nil {
		t.Fatal(err)
	}
	if found := agentPickupOrderViewHasForbiddenJSON(payload); len(found) > 0 {
		t.Fatalf("R-AGENT-ORDER-08 forbidden %v in %s", found, payload)
	}

	byUID, err := repo.ListAgentPickupOrders(ctx, admin, AgentOrderLookupQuery{UID: &second.Uid, Page: 1, PageSize: 20})
	if err != nil {
		t.Fatal(err)
	}
	if byUID.Total != 2 {
		t.Fatalf("R-AGENT-ORDER-09 uid total=%d want 2", byUID.Total)
	}
	for _, order := range byUID.Orders {
		if order.OwnerUID != second.Uid {
			t.Fatalf("R-AGENT-ORDER-09 leaked %+v", order)
		}
	}

	if _, err := repo.ListAgentPickupOrders(ctx, admin, AgentOrderLookupQuery{OrderID: firstID, UID: &crossOnly.Uid, Page: 1, PageSize: 20}); err != ErrPickupNotFound {
		t.Fatalf("R-AGENT-ORDER-10 mismatched uid want not found got %v", err)
	}

	empty, err := repo.ListAgentPickupOrders(ctx, admin, AgentOrderLookupQuery{Page: 1, PageSize: 20})
	if err != nil || empty.Total < 3 || len(empty.Orders) < 3 {
		t.Fatalf("R-AGENT-ORDER-11 empty query total=%d orders=%d err=%v", empty.Total, len(empty.Orders), err)
	}
	if _, err := parseAgentOrderLookupQuery(httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?page_size=101", nil)); err != ErrAgentListQueryInvalid {
		t.Fatalf("R-AGENT-ORDER-11 page_size=101 got %v", err)
	}

	server := &Server{customers: repo}
	unauth := httptest.NewRecorder()
	server.customerAgentOrders(unauth, httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("R-AGENT-ORDER-12 unauth status=%d body=%s", unauth.Code, unauth.Body.String())
	}

	secondToken, err := repo.CreateSession(ctx, second, now)
	if err != nil {
		t.Fatal(err)
	}
	forbiddenReq := httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id="+firstID, nil)
	forbiddenReq.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: secondToken})
	forbidden := httptest.NewRecorder()
	server.customerAgentOrders(forbidden, forbiddenReq)
	if forbidden.Code != http.StatusForbidden || !strings.Contains(forbidden.Body.String(), "agent_order_lookup_forbidden") {
		t.Fatalf("R-AGENT-ORDER-03 http status=%d body=%s", forbidden.Code, forbidden.Body.String())
	}
	forbiddenBadIDReq := httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id=cus_short&page_size=101", nil)
	forbiddenBadIDReq.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: secondToken})
	forbiddenBadID := httptest.NewRecorder()
	server.customerAgentOrders(forbiddenBadID, forbiddenBadIDReq)
	if forbiddenBadID.Code != http.StatusForbidden {
		t.Fatalf("unauthorized invalid query status=%d body=%s", forbiddenBadID.Code, forbiddenBadID.Body.String())
	}

	adminToken, err := repo.CreateSession(ctx, admin, now)
	if err != nil {
		t.Fatal(err)
	}
	badIDReq := httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id=cus_short", nil)
	badIDReq.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: adminToken})
	badID := httptest.NewRecorder()
	server.customerAgentOrders(badID, badIDReq)
	if badID.Code != http.StatusBadRequest {
		t.Fatalf("invalid order_id status=%d body=%s", badID.Code, badID.Body.String())
	}

	okReq := httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id="+firstID, nil)
	okReq.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: adminToken})
	ok := httptest.NewRecorder()
	server.customerAgentOrders(ok, okReq)
	if ok.Code != http.StatusOK {
		t.Fatalf("admin http lookup status=%d body=%s", ok.Code, ok.Body.String())
	}
	var body AgentPickupOrderListResponse
	if err := json.Unmarshal(ok.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.CanLookupAllOrders || len(body.Orders) != 1 || body.Orders[0].OwnerUID != second.Uid {
		t.Fatalf("admin http body=%s", ok.Body.String())
	}

	paged, err := repo.ListAgentPickupOrders(ctx, admin, AgentOrderLookupQuery{OrderID: firstID, Page: 2, PageSize: 20})
	if err != nil || len(paged.Orders) != 1 || paged.Orders[0].OrderID != firstID || paged.Page != 1 || paged.Total != 1 {
		t.Fatalf("exact order_id must ignore page err=%v listed=%+v", err, paged)
	}
	page2Req := httptest.NewRequest(http.MethodGet, "/api/customer/agent/orders?order_id="+firstID+"&page=2", nil)
	page2Req.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: adminToken})
	page2 := httptest.NewRecorder()
	server.customerAgentOrders(page2, page2Req)
	if page2.Code != http.StatusOK || !strings.Contains(page2.Body.String(), firstID) {
		t.Fatalf("exact order_id page=2 status=%d body=%s", page2.Code, page2.Body.String())
	}

	publicMux := http.NewServeMux()
	registerAgentRoutes(server, publicMux, http.NewServeMux())
	post := httptest.NewRecorder()
	publicMux.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/api/customer/agent/orders", strings.NewReader("{}")))
	if post.Code != http.StatusNotFound && post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("R-AGENT-ORDER-14 POST status=%d want 404 or 405 body=%s", post.Code, post.Body.String())
	}

	childrenReq := httptest.NewRequest(http.MethodGet, "/api/customer/agent/children?page=1&page_size=1", nil)
	childrenReq.AddCookie(&http.Cookie{Name: customerSessionCookie, Value: adminToken})
	children := httptest.NewRecorder()
	server.customerAgentChildren(children, childrenReq)
	if children.Code != http.StatusOK || !strings.Contains(children.Body.String(), `"can_lookup_all_orders":true`) {
		t.Fatalf("children lookup flag status=%d body=%s", children.Code, children.Body.String())
	}
}

func assertLookupFlag(t *testing.T, repo *CustomerRepository, organizationID string, want bool) {
	t.Helper()
	meta, err := repo.LoadOrganizationAgentPortalMeta(context.Background(), organizationID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.CanLookupAllOrders != want {
		t.Fatalf("can_lookup_all_orders=%t want %t org=%s", meta.CanLookupAllOrders, want, organizationID)
	}
}

func upsertAgentLookupProduct(t *testing.T, repo *CustomerRepository, database *SupplyPostgres, code string, now time.Time) string {
	t.Helper()
	if _, err := repo.UpsertProduct(context.Background(), AdminProductInput{
		Code: code, Name: "Lookup Product", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 100, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	var productID string
	if err := database.pool.QueryRow(context.Background(), `SELECT id::text FROM customer_products WHERE code=$1`, code).Scan(&productID); err != nil {
		t.Fatal(err)
	}
	return productID
}

func insertAgentLookupOrder(t *testing.T, database *SupplyPostgres, principal CustomerPrincipal, productID, publicID, state string, now time.Time) {
	t.Helper()
	orderID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(publicID + ":" + principal.OrganizationID + ":" + strconv.FormatInt(now.UnixNano(), 10)))
	if _, err := database.pool.Exec(context.Background(), `
		INSERT INTO customer_pickup_orders(
			id, public_id, organization_id, product_id, quantity, unit_price_fen, quoted_total_fen,
			state, idempotency_key_sha256, created_at, updated_at,
			requested_by_user_id, reservation_expires_at, delivered_quantity, outstanding_quantity,
			catalog_unit_price_fen, rate_snapshot, source)
		VALUES ($1,$2,$3,$4,1,120,120,$5,$6,$7,$7,$8,$9,0,1,100,1.2,'manual')`,
		orderID, publicID, principal.OrganizationID, productID, state,
		hex.EncodeToString(sum[:]), now.UTC(), principal.UserID, now.UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
}

func mustNewCustomerPublicID(t *testing.T) string {
	t.Helper()
	id, err := newCustomerPublicID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}
