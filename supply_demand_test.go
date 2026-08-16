package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestAdminSupplyDemandJSONContract(t *testing.T) {
	deadline := time.Date(2026, time.August, 16, 12, 30, 0, 0, time.UTC)
	payload, err := json.Marshal(AdminSupplyDemandSnapshot{
		AsOf:                   deadline.Add(-time.Minute),
		TotalRecommendedSupply: 4,
		Products: []AdminSupplyProductDemand{{
			ProductCode:                  "sub2",
			ProductName:                  "Sub2",
			ActiveOrderCount:             2,
			ConfirmedOutstanding:         9,
			AutoReplenishOutstanding:     4,
			ManualOutstanding:            5,
			AllocatedInFlight:            1,
			SellableReady:                4,
			RecommendedSupply:            4,
			ExpiringWithin10m:            4,
			EarliestReservationExpiresAt: &deadline,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := string(payload)
	for _, field := range []string{
		`"as_of"`,
		`"total_recommended_supply":4`,
		`"products"`,
		`"product_code":"sub2"`,
		`"active_order_count":2`,
		`"confirmed_outstanding":9`,
		`"auto_replenish_outstanding":4`,
		`"manual_outstanding":5`,
		`"allocated_in_flight":1`,
		`"sellable_ready":4`,
		`"recommended_supply":4`,
		`"expiring_within_10m":4`,
		`"earliest_reservation_expires_at"`,
	} {
		if !strings.Contains(body, field) {
			t.Fatalf("supply demand JSON missing %s: %s", field, body)
		}
	}
}

func TestAdminSupplyDemandQueryUsesHardDemandAndSellableRules(t *testing.T) {
	query := adminSupplyDemandQuery()
	for _, clause := range []string{
		"hold.state='held'",
		"hold.expires_at > clock.as_of",
		"hold.original_fen > hold.captured_fen + hold.released_fen",
		"LEAST(pickup.reservation_expires_at, hold.expires_at)",
		"allocation.state='active'",
		"allocation.lease_until > clock.as_of",
		"batch.state IN ('allocating','rendering','delivering','partial','reserved','preparing','retryable','uncertain')",
		"item.state IN ('allocated','rendered','reserved','prepared','uncertain')",
		"demand_product.code=allocated_unit.capability_code",
		"allocated_unit.expires_at >= clock.sellable_deadline",
		"allocated_identity.status='ready'",
		"COALESCE(allocated_identity.workspace_external_id, '') <> ''",
		"allocated_unit.expires_at >= demand.expiry_bucket_start",
		"allocated_unit.expires_at < demand.expiry_bucket_start + interval '10 minutes'",
		"credential.kind='session'",
		"credential.revoked_at IS NULL",
		"credential.secret_ref LIKE 'redis:sub2:workspace:%'",
		"credential.secret_ref LIKE 'redis:sub2:v1:%'",
		"LEAST(",
		"extract(epoch FROM pickup.expiry_bucket_start) / 600",
		"unit.expires_at >= need.bucket_start",
		"unit.expires_at < need.bucket_start + interval '10 minutes'",
		"unit.status = 'ready'",
		"identity.status = 'ready'",
		"chatgpt_workspace_kill",
		"hub_workspace_kill",
		"demand.outstanding_quantity::bigint > demand.allocated_in_flight",
	} {
		if !strings.Contains(query, clause) {
			t.Fatalf("supply demand query missing %q", clause)
		}
	}
	if strings.Contains(query, "$DEADLINE") {
		t.Fatal("sellable deadline placeholder was not bound")
	}
	if strings.Contains(query, "%!") {
		t.Fatalf("supply demand query contains fmt formatting failure: %s", query)
	}
}

func TestAdminSupplyDemandGlobalRolePolicy(t *testing.T) {
	tests := []struct {
		name  string
		role  string
		allow bool
	}{
		{name: "admin", role: adminRoleAdmin, allow: true},
		{name: "operator", role: adminRoleOperator, allow: false},
		{name: "viewer", role: adminRoleViewer, allow: false},
		{name: "finance", role: adminRoleFinance, allow: false},
		{name: "unknown", role: "unknown", allow: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actor := AdminActor{Username: "supply-demand-actor", Role: test.role}
			if got := canViewGlobalSupplyDemand(actor); got != test.allow {
				t.Fatalf("canViewGlobalSupplyDemand(%q)=%v, want %v", test.role, got, test.allow)
			}
		})
	}
	if canViewGlobalSupplyDemand(AdminActor{Role: adminRoleAdmin}) {
		t.Fatal("actor without username must not be authorized")
	}
}

func TestAdminSupplyDemandRouteRequiresAuthAndDegradesWithoutPostgres(t *testing.T) {
	server, err := NewServer(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	hash, err := bcrypt.GenerateFromPassword([]byte("supply-demand-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	server.auth = &serverBasicAuth{
		username:     "supply-demand-admin",
		passwordHash: hash,
		customers:    server.customers,
	}

	unauthorized := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/admin/api/supply/demand", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous supply demand status=%d body=%s, want 401", unauthorized.Code, unauthorized.Body.String())
	}

	request := httptest.NewRequest(http.MethodGet, "/admin/api/supply/demand", nil)
	request.SetBasicAuth("supply-demand-admin", "supply-demand-password")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("authenticated supply demand status=%d body=%s, want 503", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("supply demand Cache-Control=%q, want no-store", got)
	}
}

func TestAdminSupplyDemandWarmCacheStillRequiresAuthentication(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("warm-cache-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	customers := &CustomerRepository{}
	server := &Server{
		auth:          &serverBasicAuth{username: "warm-cache-admin", passwordHash: hash, customers: customers},
		customers:     customers,
		mux:           http.NewServeMux(),
		workerContext: context.Background(),
	}
	server.mux.HandleFunc("GET /admin/api/supply/demand", server.adminSupplyDemand)
	server.supplyDemandCache.remember(AdminSupplyDemandSnapshot{
		TotalRecommendedSupply: 2,
		Products:               []AdminSupplyProductDemand{{ProductCode: "sub2"}},
	}, time.Now())

	warmAnonymous := httptest.NewRecorder()
	server.Handler().ServeHTTP(warmAnonymous, httptest.NewRequest(http.MethodGet, "/admin/api/supply/demand", nil))
	if warmAnonymous.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous warm-cache supply demand status=%d body=%s, want 401", warmAnonymous.Code, warmAnonymous.Body.String())
	}
	warmRequest := httptest.NewRequest(http.MethodGet, "/admin/api/supply/demand", nil)
	warmRequest.SetBasicAuth("warm-cache-admin", "warm-cache-password")
	warmResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(warmResponse, warmRequest)
	if warmResponse.Code != http.StatusOK {
		t.Fatalf("authenticated warm-cache supply demand status=%d body=%s, want 200", warmResponse.Code, warmResponse.Body.String())
	}
	if got := warmResponse.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("warm-cache supply demand Cache-Control=%q, want no-store", got)
	}
}

func TestAdminSupplyDemandCacheCopiesProductsAndExpires(t *testing.T) {
	cache := &adminSupplyDemandCache{}
	now := time.Date(2026, time.August, 16, 14, 0, 0, 0, time.UTC)
	deadline := now.Add(10 * time.Minute)
	wantDeadline := deadline
	original := AdminSupplyDemandSnapshot{
		AsOf:                   now,
		TotalRecommendedSupply: 2,
		Products: []AdminSupplyProductDemand{{
			ProductCode:                  "sub2",
			RecommendedSupply:            2,
			EarliestReservationExpiresAt: &deadline,
		}},
	}
	cache.remember(original, now)
	original.Products[0].RecommendedSupply = 98
	*original.Products[0].EarliestReservationExpiresAt = deadline.Add(time.Hour)

	first, ok := cache.load(now.Add(time.Second))
	if !ok {
		t.Fatal("fresh supply demand cache entry was not returned")
	}
	if first.Products[0].RecommendedSupply != 2 || !first.Products[0].EarliestReservationExpiresAt.Equal(wantDeadline) {
		t.Fatalf("cached snapshot changed with original input: %#v", first)
	}
	first.Products[0].RecommendedSupply = 99
	*first.Products[0].EarliestReservationExpiresAt = wantDeadline.Add(2 * time.Hour)
	second, ok := cache.load(now.Add(2 * time.Second))
	if !ok || second.Products[0].RecommendedSupply != 2 || !second.Products[0].EarliestReservationExpiresAt.Equal(wantDeadline) {
		t.Fatalf("cached snapshot was mutated through returned slice: %#v", second)
	}
	if _, ok := cache.load(now.Add(adminSupplyDemandCacheTTL)); ok {
		t.Fatal("supply demand cache entry remained valid at its deadline")
	}
}

func TestAdminSupplyDemandCacheCoalescesConcurrentLoads(t *testing.T) {
	server := &Server{workerContext: context.Background()}
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	loader := func(ctx context.Context, now time.Time) (AdminSupplyDemandSnapshot, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return AdminSupplyDemandSnapshot{
				AsOf:     now,
				Products: []AdminSupplyProductDemand{{ProductCode: "sub2"}},
			}, nil
		case <-ctx.Done():
			return AdminSupplyDemandSnapshot{}, ctx.Err()
		}
	}

	const concurrency = 24
	results := make(chan AdminSupplyDemandSnapshot, concurrency)
	errorsFound := make(chan error, concurrency)
	var ready sync.WaitGroup
	ready.Add(concurrency)
	start := make(chan struct{})
	for index := 0; index < concurrency; index++ {
		go func() {
			ready.Done()
			<-start
			snapshot, err := server.loadAdminSupplyDemandSnapshot(loader)
			if err != nil {
				errorsFound <- err
				return
			}
			results <- snapshot
		}()
	}
	ready.Wait()
	close(start)
	<-started
	close(release)

	for index := 0; index < concurrency; index++ {
		select {
		case err := <-errorsFound:
			t.Fatalf("concurrent supply demand load failed: %v", err)
		case snapshot := <-results:
			if len(snapshot.Products) != 1 || snapshot.Products[0].ProductCode != "sub2" {
				t.Fatalf("unexpected concurrent snapshot: %#v", snapshot)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for concurrent supply demand load")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent supply demand loader calls=%d, want 1", got)
	}
}

func TestAdminSupplyDemandCacheDoesNotRememberErrors(t *testing.T) {
	server := &Server{workerContext: context.Background()}
	var calls atomic.Int32
	expected := errors.New("postgres unavailable")
	loader := func(context.Context, time.Time) (AdminSupplyDemandSnapshot, error) {
		if calls.Add(1) == 1 {
			return AdminSupplyDemandSnapshot{}, expected
		}
		return AdminSupplyDemandSnapshot{TotalRecommendedSupply: 3}, nil
	}

	if _, err := server.loadAdminSupplyDemandSnapshot(loader); !errors.Is(err, expected) {
		t.Fatalf("first supply demand load error=%v, want %v", err, expected)
	}
	snapshot, err := server.loadAdminSupplyDemandSnapshot(loader)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.TotalRecommendedSupply != 3 || calls.Load() != 2 {
		t.Fatalf("error was cached: snapshot=%#v calls=%d", snapshot, calls.Load())
	}
}

func TestAdminSupplyDemandCacheDoesNotServeExpiredSnapshotOnError(t *testing.T) {
	server := &Server{workerContext: context.Background()}
	server.supplyDemandCache.remember(
		AdminSupplyDemandSnapshot{TotalRecommendedSupply: 7},
		time.Now().Add(-adminSupplyDemandCacheTTL),
	)
	expected := errors.New("refresh failed")
	_, err := server.loadAdminSupplyDemandSnapshot(func(context.Context, time.Time) (AdminSupplyDemandSnapshot, error) {
		return AdminSupplyDemandSnapshot{}, expected
	})
	if !errors.Is(err, expected) {
		t.Fatalf("expired supply demand cache returned error=%v, want %v", err, expected)
	}
}

func TestAdminSupplyDemandCacheIsScopedToServer(t *testing.T) {
	firstServer := &Server{workerContext: context.Background()}
	secondServer := &Server{workerContext: context.Background()}
	var firstCalls atomic.Int32
	var secondCalls atomic.Int32
	first, err := firstServer.loadAdminSupplyDemandSnapshot(func(context.Context, time.Time) (AdminSupplyDemandSnapshot, error) {
		firstCalls.Add(1)
		return AdminSupplyDemandSnapshot{TotalRecommendedSupply: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := secondServer.loadAdminSupplyDemandSnapshot(func(context.Context, time.Time) (AdminSupplyDemandSnapshot, error) {
		secondCalls.Add(1)
		return AdminSupplyDemandSnapshot{TotalRecommendedSupply: 2}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.TotalRecommendedSupply != 1 || second.TotalRecommendedSupply != 2 || firstCalls.Load() != 1 || secondCalls.Load() != 1 {
		t.Fatalf("supply demand cache leaked across servers: first=%#v second=%#v calls=%d/%d", first, second, firstCalls.Load(), secondCalls.Load())
	}
}

func TestAdminSupplyDemandQueryUsesServerLifecycleContext(t *testing.T) {
	workerContext, cancelWorkers := context.WithCancel(context.Background())
	server := &Server{workerContext: workerContext}
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := server.loadAdminSupplyDemandSnapshot(func(ctx context.Context, _ time.Time) (AdminSupplyDemandSnapshot, error) {
			if _, ok := ctx.Deadline(); !ok {
				return AdminSupplyDemandSnapshot{}, errors.New("supply demand query context has no deadline")
			}
			close(started)
			<-ctx.Done()
			return AdminSupplyDemandSnapshot{}, ctx.Err()
		})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for supply demand loader")
	}
	cancelWorkers()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("supply demand query error=%v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supply demand query did not stop with server lifecycle")
	}
}
