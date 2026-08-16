package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type deliveryRaceFixture struct {
	ctx        context.Context
	database   *SupplyPostgres
	store      *Store
	repository *CustomerRepository
	principal  CustomerPrincipal
	product    string
	now        time.Time
}

type deliveryRaceRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn deliveryRaceRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func httpClientForHubGenerationAbsentTest(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Transport: deliveryRaceRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		status := http.StatusBadRequest
		body := `{"error":"unexpected request"}`
		switch {
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			status = http.StatusOK
			body = `{"data":{"items":[],"total":0,"pages":1}}`
		case request.URL.Path != sub2ImportPath && strings.HasPrefix(request.URL.Path, sub2HealthPath+"/") &&
			(request.Method == http.MethodGet || request.Method == http.MethodPut):
			status = http.StatusOK
			body = `{"data":{"id":42,"group_ids":[7,12]}}`
		case strings.HasPrefix(request.URL.Path, sub2GroupsPath):
			status = http.StatusOK
			body = `{"data":[{"id":12,"description":"teambug-monitor-group","is_exclusive":true}]}`
		case request.Method == http.MethodPost && (strings.HasSuffix(request.URL.Path, "/recover-state") || strings.HasSuffix(request.URL.Path, "/schedulable")):
			status = http.StatusOK
			body = `{"ok":true}`
		case request.Method == http.MethodPost && request.URL.Path == sub2ImportPath:
			status = http.StatusOK
			body = `{"created":1,"updated":0,"failed":0,"account_id":42}`
		}
		return &http.Response{
			StatusCode: status,
			Status:     http.StatusText(status),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	})}
}

func httpClientForLegacyHubGenerationTest(
	t *testing.T,
	present bool,
	email, workspaceID string,
	listCalls, importCalls *atomic.Int32,
) *http.Client {
	t.Helper()
	items := []map[string]any{}
	if present {
		items = append(items, map[string]any{
			"id": 41, "name": "legacy-present", "email": email,
			"workspace_id": workspaceID, "status": "active", "schedulable": true,
		})
	}
	listPayload, err := json.Marshal(map[string]any{"data": map[string]any{
		"items": items, "total": len(items), "pages": 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: deliveryRaceRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		status := http.StatusBadRequest
		body := []byte(`{"error":"unexpected request"}`)
		switch {
		case request.Method == http.MethodGet && request.URL.Path == sub2HealthPath:
			listCalls.Add(1)
			status = http.StatusOK
			body = listPayload
		case request.URL.Path != sub2ImportPath && strings.HasPrefix(request.URL.Path, sub2HealthPath+"/") &&
			(request.Method == http.MethodGet || request.Method == http.MethodPut):
			status = http.StatusOK
			body = []byte(`{"data":{"id":43,"group_ids":[7,12]}}`)
		case strings.HasPrefix(request.URL.Path, sub2GroupsPath):
			status = http.StatusOK
			body = []byte(`{"data":[{"id":12,"description":"teambug-monitor-group","is_exclusive":true}]}`)
		case request.Method == http.MethodPost && (strings.HasSuffix(request.URL.Path, "/recover-state") || strings.HasSuffix(request.URL.Path, "/schedulable")):
			status = http.StatusOK
			body = []byte(`{"ok":true}`)
		case request.Method == http.MethodPost && request.URL.Path == sub2ImportPath:
			importCalls.Add(1)
			status = http.StatusOK
			body = []byte(`{"created":1,"updated":0,"failed":0,"account_id":43}`)
		}
		return &http.Response{
			StatusCode: status,
			Status:     http.StatusText(status),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(body))),
			Request:    request,
		}, nil
	})}
}

func insertLegacyPickupPushOperation(
	t *testing.T,
	fixture *deliveryRaceFixture,
	config CustomerHubAdapterConfig,
	delivery pickupSub2Delivery,
	state string,
) (operationID, key, legacyDigest string) {
	t.Helper()
	if len(delivery.Items) != 1 {
		t.Fatalf("legacy fixture delivery items=%d, want 1", len(delivery.Items))
	}
	var err error
	operationID, err = newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	item := delivery.Items[0]
	key = pickupPushIdempotencyKey(config, delivery.PublicOrderID, item.ID)
	legacyDigest = pickupPushLegacyRequestDigest(config, item)
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		INSERT INTO supply_adapter_operations(
			id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
			state, attempt, result_redacted, created_at, updated_at
		) VALUES ($1,$2,$3,'import',$4,$5,$6,1,'{}'::jsonb,$7,$7)`,
		operationID, config.InternalID, item.ID, key, legacyDigest, state, fixture.now,
	); err != nil {
		t.Fatal(err)
	}
	return operationID, key, legacyDigest
}

func mustCustomerHubHTTPAdapter(t *testing.T, config CustomerHubAdapterConfig, client *http.Client) *CustomerHubHTTPAdapter {
	t.Helper()
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func validDeliveryTestDatabaseURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") ||
		strings.TrimPrefix(parsed.Path, "/") != "codexflow_delivery_test" {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "127.0.0.1", "localhost", "::1", "codexflow-postgres":
	default:
		return false
	}
	for _, key := range []string{"host", "hostaddr", "port", "user", "password", "dbname", "service"} {
		if parsed.Query().Has(key) {
			return false
		}
	}
	return true
}

func TestValidDeliveryTestDatabaseURL(t *testing.T) {
	if !validDeliveryTestDatabaseURL("postgres://user:pass@127.0.0.1:5432/codexflow_delivery_test?sslmode=disable") {
		t.Fatal("expected local isolated database URL to be accepted")
	}
	for _, unsafe := range []string{
		"postgres://user:pass@remote.example/codexflow_delivery_test",
		"postgres://user:pass@localhost/production",
		"postgres://user:pass@localhost/codexflow_delivery_test?host=remote.example",
		"postgres://user:pass@localhost/codexflow_delivery_test?service=production",
	} {
		if validDeliveryTestDatabaseURL(unsafe) {
			t.Fatalf("unsafe delivery test database URL accepted: %s", unsafe)
		}
	}
}

func newDeliveryRaceFixture(t *testing.T, suffix string, balanceFen int64) *deliveryRaceFixture {
	t.Helper()
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	if !validDeliveryTestDatabaseURL(databaseURL) || os.Getenv("CODEXFLOW_DELIVERY_DESTRUCTIVE_TEST") != "1" {
		t.Fatal("parallel delivery tests require explicit opt-in and codexflow_delivery_test")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ApplyMigrations(ctx); err != nil {
		database.Close()
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	store := openDeliveryEvidenceStore(t)
	repository := NewCustomerRepository(database).WithStore(store)
	now := time.Now().UTC().Truncate(time.Microsecond)
	product := "delivery-race-" + suffix
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code:               product,
		Name:               product,
		FulfillmentKind:    supplyFormatSub2,
		PriceFen:           500,
		BillingBaseSeconds: 3600,
		Enabled:            true,
	}, now); err != nil {
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	principal, err := repository.CreateCustomer(ctx, CreateCustomerInput{
		OrganizationName: "Delivery Race " + suffix,
		Email:            suffix + "@delivery-race.example.test",
		DisplayName:      "Delivery Race",
		Password:         "integration-test-password-123",
	}, now)
	if err != nil {
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	if _, err := repository.AdminTopup(ctx, AdminTopupInput{
		Account: principal.Email, AmountFen: balanceFen, Note: "parallel_delivery_race",
	}, now); err != nil {
		store.Close()
		database.Close()
		t.Fatal(err)
	}
	fixture := &deliveryRaceFixture{
		ctx: ctx, database: database, store: store, repository: repository,
		principal: principal, product: product, now: now,
	}
	t.Cleanup(func() {
		if strings.TrimSpace(os.Getenv("CODEXFLOW_DELIVERY_PRESERVE_EVIDENCE")) != "1" {
			resetCustomerTestData(t, database)
			resetSupplyTestData(t, database)
		}
		cleanupDeliveryEvidenceStore(t, store)
		_ = store.Close()
		database.Close()
	})
	return fixture
}

func openDeliveryEvidenceStore(t *testing.T) *Store {
	t.Helper()
	redisURL := strings.TrimSpace(os.Getenv("CODEXFLOW_TEST_REDIS_URL"))
	if redisURL == "" {
		return openTestStore(t)
	}
	prefix := fmt.Sprintf("codexflow-delivery-test-%d", time.Now().UnixNano())
	store, err := OpenStoreWithRedis(t.TempDir(), redisURL, prefix)
	if err != nil {
		t.Fatalf("open explicitly configured test Redis: %v", err)
	}
	return store
}

func cleanupDeliveryEvidenceStore(t *testing.T, store *Store) {
	t.Helper()
	if store == nil || strings.TrimSpace(os.Getenv("CODEXFLOW_TEST_REDIS_URL")) == "" {
		return
	}
	ctx := context.Background()
	var cursor uint64
	for {
		keys, next, err := store.client.Scan(ctx, cursor, store.key("*"), 200).Result()
		if err != nil {
			t.Errorf("scan delivery test Redis prefix: %v", err)
			return
		}
		if len(keys) > 0 {
			if err := store.client.Del(ctx, keys...).Err(); err != nil {
				t.Errorf("clean delivery test Redis prefix: %v", err)
				return
			}
		}
		cursor = next
		if cursor == 0 {
			return
		}
	}
}

func (fixture *deliveryRaceFixture) seed(t *testing.T, start, count int) {
	t.Helper()
	for index := start; index < start+count; index++ {
		seedRealSub2Inventory(
			t,
			fixture.database,
			fixture.store,
			fixture.product,
			fmt.Sprintf("ws-%s-%04d", fixture.product, index),
			fmt.Sprintf("%s-%04d@example.test", fixture.product, index),
			3600,
			fixture.now,
		)
	}
}

func (fixture *deliveryRaceFixture) seedVersioned(t *testing.T, index int) {
	t.Helper()
	workspaceID := fmt.Sprintf("ws-%s-%04d", fixture.product, index)
	email := fmt.Sprintf("%s-%04d@example.test", fixture.product, index)
	accessToken := testToken(t, email, workspaceID)
	fingerprint := supplyCredentialFingerprint(accessToken, "", "")
	accountJSON, err := json.Marshal(map[string]any{
		"name": email, "type": "codex", "platform": "openai",
		"credentials": map[string]any{"email": email, "access_token": accessToken},
	})
	if err != nil {
		t.Fatal(err)
	}
	secretRef := sub2VersionedSecretRef(workspaceID, email, fingerprint)
	if err := fixture.store.WriteStagingSub2Secrets(fixture.ctx, []supplyStagingSecretWrite{{
		WorkspaceID: workspaceID, Email: email, Fingerprint: fingerprint,
		SecretRef: secretRef, AccountJSON: accountJSON, ByteSize: len(accountJSON),
	}}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.PersistSub2SecretRefs(fixture.ctx, []string{secretRef}); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(
		t, fixture.database, fixture.store, fixture.product, workspaceID, email, 3600, fixture.now,
	)
	if _, err := fixture.database.pool.Exec(fixture.ctx, `
		UPDATE supply_credential_revisions
		SET secret_ref=$3,fingerprint=$4
		WHERE identity_id=(
			SELECT id FROM supply_identities
			WHERE workspace_external_id=$1 AND canonical_email_normalized=$2
		)`, workspaceID, email, secretRef, fingerprint); err != nil {
		t.Fatal(err)
	}
}

func strictDeliveryAccounts(t *testing.T, payload []byte, want int) map[string]struct{} {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		t.Fatalf("decode Sub2 artifact: %v", err)
	}
	if len(top) != 3 || top["accounts"] == nil || top["exported_at"] == nil || top["proxies"] == nil {
		t.Fatalf("Sub2 artifact has non-canonical top-level keys: %v", top)
	}
	var accounts []json.RawMessage
	if err := json.Unmarshal(top["accounts"], &accounts); err != nil {
		t.Fatalf("decode Sub2 accounts: %v", err)
	}
	if len(accounts) != want {
		t.Fatalf("Sub2 account count = %d, want %d", len(accounts), want)
	}
	unique := make(map[string]struct{}, len(accounts))
	for index, account := range accounts {
		email, err := emailFromSub2Account(account)
		if err != nil {
			t.Fatalf("account %d email: %v", index, err)
		}
		workspace, err := workspaceFromSub2Account(account)
		if err != nil {
			t.Fatalf("account %d workspace: %v", index, err)
		}
		key := workspace + "\x00" + email
		if _, exists := unique[key]; exists {
			t.Fatalf("duplicate Sub2 account %q", key)
		}
		unique[key] = struct{}{}
	}
	return unique
}

func TestCustomerParallelDeliveryRaceMatrix(t *testing.T) {
	t.Run("R-DELIV-01_same_order_concurrent_take", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r01", 20000)
		fixture.seed(t, 0, 20)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 20, "r01-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}

		const callers = 20
		start := make(chan struct{})
		results := make([]CustomerPickupTakeResult, callers)
		errs := make([]error, callers)
		var wait sync.WaitGroup
		for index := range results {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				<-start
				results[index], errs[index] = fixture.repository.TakePickupOrder(
					fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
				)
			}(index)
		}
		close(start)
		wait.Wait()

		var digest string
		for index := range results {
			if errs[index] != nil {
				t.Fatalf("take %d: %v", index, errs[index])
			}
			if results[index].Status != "completed" {
				t.Fatalf("take %d status = %q", index, results[index].Status)
			}
			strictDeliveryAccounts(t, results[index].Artifact, 20)
			sum := sha256.Sum256(results[index].Artifact)
			got := hex.EncodeToString(sum[:])
			if digest == "" {
				digest = got
			} else if got != digest {
				t.Fatalf("take %d returned artifact SHA %s, want %s", index, got, digest)
			}
		}
		var takes, batches, allocations, captures int
		if err := fixture.database.pool.QueryRow(fixture.ctx, `
			SELECT
				(SELECT COUNT(*) FROM customer_pickup_takes take JOIN customer_pickup_orders pickup ON pickup.id = take.pickup_order_id WHERE pickup.public_id = $1),
				(SELECT COUNT(*) FROM supply_delivery_batches batch JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id WHERE pickup.public_id = $1),
				(SELECT COUNT(*) FROM supply_allocations allocation JOIN supply_delivery_items item ON item.id = allocation.delivery_item_id JOIN supply_delivery_batches batch ON batch.id = item.batch_id JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id WHERE pickup.public_id = $1),
				(SELECT COUNT(*) FROM customer_wallet_ledger ledger JOIN customer_pickup_orders pickup ON pickup.id = ledger.pickup_order_id WHERE pickup.public_id = $1 AND ledger.kind = 'capture')`,
			order.PublicID,
		).Scan(&takes, &batches, &allocations, &captures); err != nil {
			t.Fatal(err)
		}
		if takes != 1 || batches != 1 || allocations != 20 || captures != 1 {
			t.Fatalf("persisted counts takes=%d batches=%d allocations=%d captures=%d", takes, batches, allocations, captures)
		}
	})

	t.Run("R-DELIV-02_orders_contend_without_double_sale", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r02", 100000)
		const orders = 12
		const quantity = 3
		fixture.seed(t, 0, orders*quantity)
		created := make([]CustomerPickupOrder, orders)
		for index := range created {
			var err error
			created[index], err = fixture.repository.CreatePickupOrder(
				fixture.ctx, fixture.principal, fixture.product, quantity,
				fmt.Sprintf("r02-order-%d", index), fixture.now,
			)
			if err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		results := make([]CustomerPickupTakeResult, orders)
		errs := make([]error, orders)
		var wait sync.WaitGroup
		for index := range created {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				<-start
				results[index], errs[index] = fixture.repository.TakePickupOrder(
					fixture.ctx, fixture.principal, created[index].PublicID, fixture.now.Add(time.Second),
				)
			}(index)
		}
		close(start)
		wait.Wait()
		all := make(map[string]struct{}, orders*quantity)
		for index := range results {
			if errs[index] != nil {
				t.Fatalf("order %d: %v", index, errs[index])
			}
			for key := range strictDeliveryAccounts(t, results[index].Artifact, quantity) {
				if _, exists := all[key]; exists {
					t.Fatalf("account %q was sold to multiple orders", key)
				}
				all[key] = struct{}{}
			}
		}
		if len(all) != orders*quantity {
			t.Fatalf("global unique accounts = %d, want %d", len(all), orders*quantity)
		}
	})

	t.Run("R-DELIV-02_quantity_100_uses_capped_admission", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r02-q100", 100000)
		fixture.seed(t, 0, 100)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 100, "r02-q100-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		result, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil || result.Status != "completed" {
			t.Fatalf("quantity 100 result=%#v err=%v", result, err)
		}
		strictDeliveryAccounts(t, result.Artifact, 100)
	})

	t.Run("R-DELIV-11_parallel_ingest_versioned_secret_is_sellable", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r11-versioned", 1000)
		fixture.seedVersioned(t, 0)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r11-versioned-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		result, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil || result.Status != "completed" {
			t.Fatalf("versioned credential delivery result=%#v err=%v", result, err)
		}
		strictDeliveryAccounts(t, result.Artifact, 1)
	})

	t.Run("R-DELIV-03_partial_delivery_conserves_inventory", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r03", 20000)
		fixture.seed(t, 0, 19)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 20, "r03-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		first, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		if first.Status != "partial" || first.Order.DeliveredQuantity != 19 || first.Order.OutstandingQuantity != 1 {
			t.Fatalf("partial result = %#v", first)
		}
		strictDeliveryAccounts(t, first.Artifact, 19)
		second, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(2*time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		if second.Status != "partial" || len(second.Artifact) != 0 {
			t.Fatalf("empty retry = %#v", second)
		}
	})

	for _, shortage := range []struct {
		name      string
		quantity  int
		available int
	}{
		{name: "50_percent", quantity: 20, available: 10},
		{name: "1_percent", quantity: 100, available: 99},
	} {
		shortage := shortage
		t.Run("R-DELIV-03_shortage_"+shortage.name, func(t *testing.T) {
			fixture := newDeliveryRaceFixture(t, "r03-"+shortage.name, 100000)
			fixture.seed(t, 0, shortage.available)
			order, err := fixture.repository.CreatePickupOrder(
				fixture.ctx, fixture.principal, fixture.product, shortage.quantity,
				"r03-"+shortage.name+"-order", fixture.now,
			)
			if err != nil {
				t.Fatal(err)
			}
			result, err := fixture.repository.TakePickupOrder(
				fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
			)
			if err != nil || result.Status != "partial" ||
				result.Order.DeliveredQuantity != shortage.available ||
				result.Order.OutstandingQuantity != shortage.quantity-shortage.available {
				t.Fatalf("shortage result=%#v err=%v", result, err)
			}
			strictDeliveryAccounts(t, result.Artifact, shortage.available)
		})
	}

	t.Run("R-DELIV-05_missing_secret_rolls_back", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r05", 1000)
		fixture.seed(t, 0, 1)
		email := fixture.product + "-0000@example.test"
		workspace := "ws-" + fixture.product + "-0000"
		if err := fixture.store.client.Del(
			fixture.ctx,
			fixture.store.key("sub2:workspace:"+workspace+sub2PersonEmailMarker+email),
		).Err(); err != nil {
			t.Fatal(err)
		}
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r05-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		); err == nil {
			t.Fatal("take with a missing Redis secret unexpectedly succeeded")
		}
		var delivered, quarantined, takes, activeAllocations, deadBatches int
		if err := fixture.database.pool.QueryRow(fixture.ctx, `
			SELECT
				(SELECT COUNT(*) FROM supply_units WHERE capability_code=$1 AND status = 'delivered'),
				(SELECT COUNT(*) FROM supply_units WHERE capability_code=$1 AND status = 'quarantined'),
				(SELECT COUNT(*) FROM customer_pickup_takes take JOIN customer_pickup_orders pickup ON pickup.id=take.pickup_order_id WHERE pickup.public_id=$2),
				(SELECT COUNT(*) FROM supply_allocations allocation JOIN supply_delivery_items item ON item.id=allocation.delivery_item_id JOIN supply_delivery_batches batch ON batch.id=item.batch_id JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id WHERE pickup.public_id=$2 AND allocation.state='active'),
				(SELECT COUNT(*) FROM supply_delivery_batches batch JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id WHERE pickup.public_id=$2 AND batch.state='dead')`,
			fixture.product, order.PublicID,
		).Scan(&delivered, &quarantined, &takes, &activeAllocations, &deadBatches); err != nil {
			t.Fatal(err)
		}
		if delivered != 0 || quarantined != 1 || takes != 0 || activeAllocations != 0 || deadBatches != 1 {
			t.Fatalf(
				"failed prepare delivered=%d quarantined=%d takes=%d active_allocations=%d dead_batches=%d",
				delivered, quarantined, takes, activeAllocations, deadBatches,
			)
		}
		result, retryErr := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(2*time.Second),
		)
		if retryErr != nil || result.Status != "waiting_inventory" {
			t.Fatalf("poisoned inventory retry result=%#v err=%v", result, retryErr)
		}
		if err := fixture.database.pool.QueryRow(fixture.ctx,
			`SELECT COUNT(*) FROM supply_delivery_batches WHERE state='dead'`,
		).Scan(&deadBatches); err != nil {
			t.Fatal(err)
		}
		if deadBatches != 1 {
			t.Fatalf("poisoned inventory created repeated dead batches: %d", deadBatches)
		}
	})

	t.Run("R-DELIV-09_expiry_races_take_to_one_terminal_state", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r09", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r09-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		expiry := fixture.now.Add(2 * time.Second)
		if _, err := fixture.database.pool.Exec(fixture.ctx,
			`UPDATE customer_pickup_orders SET reservation_expires_at = $2 WHERE public_id = $1`,
			order.PublicID, expiry,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx,
			`UPDATE customer_wallet_holds SET expires_at = $2 WHERE commerce_order_id = (SELECT id FROM customer_pickup_orders WHERE public_id = $1)`,
			order.PublicID, expiry,
		); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		errs := make([]error, 2)
		var wait sync.WaitGroup
		wait.Add(2)
		go func() {
			defer wait.Done()
			<-start
			_, errs[0] = fixture.repository.TakePickupOrder(
				fixture.ctx, fixture.principal, order.PublicID, expiry.Add(-time.Second),
			)
		}()
		go func() {
			defer wait.Done()
			<-start
			_, errs[1] = fixture.repository.TakePickupOrder(
				fixture.ctx, fixture.principal, order.PublicID, expiry.Add(time.Second),
			)
		}()
		close(start)
		wait.Wait()
		loaded, err := fixture.repository.PickupOrder(fixture.ctx, fixture.principal, order.PublicID)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.State != "completed" && loaded.State != "cancelled" {
			t.Fatalf("expiry race state = %q", loaded.State)
		}
		var delivered, captures, releases int
		if err := fixture.database.pool.QueryRow(fixture.ctx, `
			SELECT
				(SELECT COUNT(*) FROM supply_units WHERE status = 'delivered'),
				(SELECT COUNT(*) FROM customer_wallet_ledger WHERE kind = 'capture'),
				(SELECT COUNT(*) FROM customer_wallet_ledger WHERE kind = 'release')`,
		).Scan(&delivered, &captures, &releases); err != nil {
			t.Fatal(err)
		}
		if loaded.State == "completed" && (delivered != 1 || captures != 1) {
			t.Fatalf("completed race delivered=%d captures=%d releases=%d errors=%v", delivered, captures, releases, errs)
		}
		if loaded.State == "cancelled" && (delivered != 0 || captures != 0 || releases != 1) {
			t.Fatalf("cancelled race delivered=%d captures=%d releases=%d errors=%v", delivered, captures, releases, errs)
		}
	})

	t.Run("R-DELIV-09_finalise_rechecks_database_and_hold_clocks", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r09-clock", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r09-clock-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		batch, _, err := fixture.repository.reserveParallelDelivery(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := fixture.repository.prepareParallelDelivery(
			fixture.ctx, batch, fixture.now.Add(time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			UPDATE customer_pickup_orders
			SET reservation_expires_at=clock_timestamp()+interval '100 milliseconds'
			WHERE id=$1`, batch.OrderID); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			UPDATE customer_wallet_holds
			SET expires_at=clock_timestamp()+interval '100 milliseconds'
			WHERE commerce_order_id=$1`, batch.OrderID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)
		_, finaliseErr := fixture.repository.finaliseParallelDelivery(
			fixture.ctx, prepared, fixture.now,
		)
		if !errors.Is(finaliseErr, ErrPickupReservationExpired) {
			t.Fatalf("expired finalise error=%v, want reservation expired", finaliseErr)
		}
		if err := fixture.repository.transitionParallelDeliveryFailure(
			prepared.Batch, finaliseErr, fixture.now,
		); err != nil {
			t.Fatal(err)
		}
		expiredOrder, err := fixture.repository.PickupOrder(
			fixture.ctx, fixture.principal, order.PublicID,
		)
		if err != nil || expiredOrder.State != "cancelled" {
			t.Fatalf("expired order=%#v err=%v, want cancelled", expiredOrder, err)
		}
	})

	t.Run("R-DELIV-10_cancel_races_finalise", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r10", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r10-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var takeErr, cancelErr error
		var wait sync.WaitGroup
		wait.Add(2)
		go func() {
			defer wait.Done()
			<-start
			_, takeErr = fixture.repository.TakePickupOrder(
				fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
			)
		}()
		go func() {
			defer wait.Done()
			<-start
			_, cancelErr = fixture.repository.CancelPickupOrder(
				fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
			)
		}()
		close(start)
		wait.Wait()
		loaded, err := fixture.repository.PickupOrder(fixture.ctx, fixture.principal, order.PublicID)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.State != "completed" && loaded.State != "cancelled" {
			t.Fatalf("cancel race state=%q takeErr=%v cancelErr=%v", loaded.State, takeErr, cancelErr)
		}
		var delivered, captures, releases int
		if err := fixture.database.pool.QueryRow(fixture.ctx, `
			SELECT
				(SELECT COUNT(*) FROM supply_units WHERE status = 'delivered'),
				(SELECT COUNT(*) FROM customer_wallet_ledger WHERE kind = 'capture'),
				(SELECT COUNT(*) FROM customer_wallet_ledger WHERE kind = 'release')`,
		).Scan(&delivered, &captures, &releases); err != nil {
			t.Fatal(err)
		}
		if loaded.State == "completed" && (delivered != 1 || captures != 1) {
			t.Fatalf("completed race delivered=%d captures=%d releases=%d", delivered, captures, releases)
		}
		if loaded.State == "cancelled" && (delivered != 0 || captures != 0 || releases != 1) {
			t.Fatalf("cancelled race delivered=%d captures=%d releases=%d", delivered, captures, releases)
		}
	})

	t.Run("R-DELIV-12_wallet_capture_never_exceeds_balance", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r12", 1000)
		fixture.seed(t, 0, 2)
		orders := make([]CustomerPickupOrder, 2)
		for index := range orders {
			var err error
			orders[index], err = fixture.repository.CreatePickupOrder(
				fixture.ctx, fixture.principal, fixture.product, 1,
				fmt.Sprintf("r12-order-%d", index), fixture.now,
			)
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx,
			`UPDATE customer_wallets SET posted_balance_fen = 500 WHERE organization_id = $1`,
			fixture.principal.OrganizationID,
		); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		results := make([]CustomerPickupTakeResult, 2)
		errs := make([]error, 2)
		var wait sync.WaitGroup
		for index := range orders {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				<-start
				results[index], errs[index] = fixture.repository.TakePickupOrder(
					fixture.ctx, fixture.principal, orders[index].PublicID, fixture.now.Add(time.Second),
				)
			}(index)
		}
		close(start)
		wait.Wait()
		completed, balanceFailures := 0, 0
		for index := range results {
			switch {
			case errs[index] == nil && results[index].Status == "completed":
				completed++
			case errors.Is(errs[index], ErrPickupBalance):
				balanceFailures++
			default:
				t.Fatalf("unexpected wallet race result %d: status=%q err=%v", index, results[index].Status, errs[index])
			}
		}
		if completed != 1 || balanceFailures != 1 {
			t.Fatalf("wallet race completed=%d balance_failures=%d", completed, balanceFailures)
		}
		var posted int64
		if err := fixture.database.pool.QueryRow(fixture.ctx,
			`SELECT posted_balance_fen FROM customer_wallets WHERE organization_id = $1`,
			fixture.principal.OrganizationID,
		).Scan(&posted); err != nil {
			t.Fatal(err)
		}
		if posted != 0 {
			t.Fatalf("wallet posted balance = %d, want 0", posted)
		}
	})

	t.Run("R-DELIV-13_multiwave_and_R-DELIV-14_atomic_download", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r13-r14", 20000)
		fixture.seed(t, 0, 7)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 20, "r13-r14-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		first, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil || first.Status != "partial" {
			t.Fatalf("first wave = %#v, %v", first, err)
		}
		_, oldPayload, err := fixture.repository.DownloadPickupSub2(
			fixture.ctx, fixture.principal, order.PublicID,
		)
		if err != nil {
			t.Fatal(err)
		}
		strictDeliveryAccounts(t, oldPayload, 7)
		fixture.seed(t, 7, 13)

		const readers = 50
		start := make(chan struct{})
		payloads := make([][]byte, readers)
		errs := make([]error, readers+1)
		var final CustomerPickupTakeResult
		var wait sync.WaitGroup
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			final, errs[readers] = fixture.repository.TakePickupOrder(
				fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(2*time.Second),
			)
		}()
		for index := 0; index < readers; index++ {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				<-start
				_, payloads[index], errs[index] = fixture.repository.DownloadPickupSub2(
					fixture.ctx, fixture.principal, order.PublicID,
				)
			}(index)
		}
		close(start)
		wait.Wait()
		if errs[readers] != nil || final.Status != "completed" {
			t.Fatalf("second wave = %#v, %v", final, errs[readers])
		}
		for index := 0; index < readers; index++ {
			if errs[index] != nil {
				t.Fatalf("download %d: %v", index, errs[index])
			}
			var document struct {
				Accounts []json.RawMessage `json:"accounts"`
			}
			if err := json.Unmarshal(payloads[index], &document); err != nil {
				t.Fatalf("download %d JSON: %v", index, err)
			}
			if len(document.Accounts) != 7 && len(document.Accounts) != 20 {
				t.Fatalf("download %d observed torn account count %d", index, len(document.Accounts))
			}
			strictDeliveryAccounts(t, payloads[index], len(document.Accounts))
		}
		_, merged, err := fixture.repository.DownloadPickupSub2(
			fixture.ctx, fixture.principal, order.PublicID,
		)
		if err != nil {
			t.Fatal(err)
		}
		strictDeliveryAccounts(t, merged, 20)
	})

	t.Run("R-DELIV-15_repeated_download_sha_is_stable", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r15", 20000)
		fixture.seed(t, 0, 20)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 20, "r15-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		); err != nil {
			t.Fatal(err)
		}
		var takenAt time.Time
		if err := fixture.database.pool.QueryRow(fixture.ctx, `
			SELECT max(take.taken_at)
			FROM customer_pickup_takes take
			JOIN customer_pickup_orders pickup ON pickup.id = take.pickup_order_id
			WHERE pickup.public_id = $1 AND pickup.organization_id = $2`,
			order.PublicID, fixture.principal.OrganizationID,
		).Scan(&takenAt); err != nil {
			t.Fatal(err)
		}
		const downloads = 100
		digests := make([][sha256.Size]byte, downloads)
		payloads := make([][]byte, downloads)
		errs := make([]error, downloads)
		var wait sync.WaitGroup
		for index := range digests {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				_, payload, err := fixture.repository.DownloadPickupSub2(
					fixture.ctx, fixture.principal, order.PublicID,
				)
				errs[index] = err
				if err == nil {
					payloads[index] = payload
					digests[index] = sha256.Sum256(payload)
				}
			}(index)
		}
		wait.Wait()
		for index := range digests {
			if errs[index] != nil {
				t.Fatalf("download %d: %v", index, errs[index])
			}
			strictDeliveryAccounts(t, payloads[index], 20)
			if digests[index] != digests[0] {
				t.Fatalf("download %d SHA changed", index)
			}
		}
		var firstDocument Sub2Document
		if err := json.Unmarshal(payloads[0], &firstDocument); err != nil {
			t.Fatalf("decode first stable download: %v", err)
		}
		if want := takenAt.UTC().Format(time.RFC3339); firstDocument.ExportedAt != want {
			t.Fatalf("stable download exported_at=%q want delivery time %q", firstDocument.ExportedAt, want)
		}
	})

	t.Run("R-DELIV-17_concurrent_hub_push_is_idempotent", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r17", 20000)
		fixture.seed(t, 0, 20)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 20, "r17-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		); err != nil {
			t.Fatal(err)
		}
		hubID, err := newSupplyID()
		if err != nil {
			t.Fatal(err)
		}
		config := CustomerHubAdapterConfig{
			InternalID: hubID, HubID: "r17-hub", HubType: "sub2api",
			GroupIDs: []int{7}, AccountConcurrency: 4, UpdateExisting: true,
		}
		adapter := NewMockSupplyAdapter()
		const callers = 20
		start := make(chan struct{})
		errs := make([]error, callers)
		var wait sync.WaitGroup
		for index := range errs {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				<-start
				_, errs[index] = fixture.repository.pushPickupOrderWithAdapter(
					fixture.ctx, fixture.principal, order.PublicID, config, adapter,
					fixture.now.Add(2*time.Second),
				)
			}(index)
		}
		close(start)
		wait.Wait()
		for index, err := range errs {
			if err != nil {
				t.Fatalf("push %d: %v", index, err)
			}
		}
		if got := adapter.ExternalOperationCount(); got != 20 {
			t.Fatalf("external operations = %d, want 20 unique item operations", got)
		}
	})

	t.Run("R-DELIV-18_uncertain_hub_operation_is_not_blind_retried", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r18", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r18-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		); err != nil {
			t.Fatal(err)
		}
		delivery, err := fixture.repository.loadPickupSub2Delivery(
			fixture.ctx, fixture.principal, order.PublicID, true, true,
		)
		if err != nil || len(delivery.Items) != 1 {
			t.Fatalf("load delivery = %#v, %v", delivery, err)
		}
		hubID, err := newSupplyID()
		if err != nil {
			t.Fatal(err)
		}
		config := CustomerHubAdapterConfig{
			InternalID: hubID, HubID: "r18-hub", HubType: "sub2api",
			GroupIDs: []int{7}, AccountConcurrency: 1, UpdateExisting: true,
		}
		adapter := NewMockSupplyAdapter()
		adapter.SetFailure(delivery.Items[0].ID, ErrSupplyOperationUncertain)
		first, err := fixture.repository.pushPickupOrderWithAdapter(
			fixture.ctx, fixture.principal, order.PublicID, config, adapter, fixture.now.Add(2*time.Second),
		)
		if err != nil || first.State != "uncertain" {
			t.Fatalf("first uncertain push = %#v, %v", first, err)
		}
		second, err := fixture.repository.pushPickupOrderWithAdapter(
			fixture.ctx, fixture.principal, order.PublicID, config, adapter, fixture.now.Add(3*time.Second),
		)
		if err != nil || second.State != "uncertain" {
			t.Fatalf("second uncertain push = %#v, %v", second, err)
		}
		key := pickupPushIdempotencyKey(config, order.PublicID, delivery.Items[0].ID)
		if calls := adapter.CallCount(key); calls != 1 {
			t.Fatalf("uncertain external operation calls = %d, want 1", calls)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			UPDATE supply_adapter_operations
			SET state='running',updated_at=$2
			WHERE hub_id=$1 AND idempotency_key=$3`,
			config.InternalID, fixture.now.Add(-10*time.Minute), key); err != nil {
			t.Fatal(err)
		}
		adapter.ClearFailure(delivery.Items[0].ID)
		third, err := fixture.repository.pushPickupOrderWithAdapter(
			fixture.ctx, fixture.principal, order.PublicID, config, adapter, fixture.now.Add(10*time.Minute),
		)
		if err != nil || third.State != "succeeded" {
			t.Fatalf("stale running push = %#v, %v", third, err)
		}
		if calls := adapter.CallCount(key); calls != 2 {
			t.Fatalf("stale running operation should reclaim: calls=%d want 2", calls)
		}
		if _, payload, err := fixture.repository.DownloadPickupSub2(
			fixture.ctx, fixture.principal, order.PublicID,
		); err != nil {
			t.Fatalf("download after uncertain push: %v", err)
		} else {
			strictDeliveryAccounts(t, payload, 1)
		}

		fixture.seed(t, 1, 1)
		rotatedOrder, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r06-rotated-order", fixture.now.Add(3*time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		rotatedBatch, _, err := fixture.repository.reserveParallelDelivery(
			fixture.ctx, fixture.principal, rotatedOrder.PublicID, fixture.now.Add(4*time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		rotatedToken := strings.TrimSuffix(
			testToken(t, rotatedBatch.Items[0].Email, rotatedBatch.Items[0].WorkspaceID),
			"signature",
		) + "rotated"
		rotatedAccount, err := json.Marshal(map[string]any{
			"name": rotatedBatch.Items[0].Email, "type": "codex", "platform": "openai",
			"credentials": map[string]any{
				"email": rotatedBatch.Items[0].Email, "access_token": rotatedToken,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.store.UpsertAuthorizedSub2Account(
			fixture.ctx, rotatedBatch.Items[0].WorkspaceID, rotatedBatch.Items[0].Email,
			rotatedAccount, fixture.now.Add(5*time.Second).Format(time.RFC3339),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.repository.finishReservedParallelDelivery(
			fixture.ctx, rotatedBatch, fixture.now.Add(6*time.Second),
		); err == nil {
			t.Fatal("credential rotation after reserve did not fail closed")
		}
		var delivered, quarantined, dead int
		if err := fixture.database.pool.QueryRow(fixture.ctx, `
			SELECT
				(SELECT count(*) FROM supply_units WHERE status='delivered'),
				(SELECT count(*) FROM supply_units WHERE status='quarantined'),
				(SELECT count(*) FROM supply_delivery_batches WHERE state='dead')`,
		).Scan(&delivered, &quarantined, &dead); err != nil {
			t.Fatal(err)
		}
		if delivered != 1 || quarantined != 1 || dead != 1 {
			t.Fatalf("credential rotation conservation delivered=%d quarantined=%d dead=%d", delivered, quarantined, dead)
		}
	})

	t.Run("R-DELIV-17_hub_config_generation_fails_closed", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r17-generation", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r17-generation-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.repository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		); err != nil {
			t.Fatal(err)
		}
		delivery, err := fixture.repository.loadPickupSub2Delivery(
			fixture.ctx, fixture.principal, order.PublicID, true, true,
		)
		if err != nil || len(delivery.Items) != 1 {
			t.Fatalf("load generation delivery=%#v err=%v", delivery, err)
		}
		hubID, err := newSupplyID()
		if err != nil {
			t.Fatal(err)
		}
		config := CustomerHubAdapterConfig{
			InternalID: hubID, HubID: "r17-generation-hub", HubType: "sub2api",
			BaseURL: "https://hub-generation.example.test", APIKey: "key-one",
			GroupIDs: []int{7}, AccountConcurrency: 1, UpdateExisting: true,
		}
		adapter := NewMockSupplyAdapter()
		adapter.SetFailure(delivery.Items[0].ID, errors.New("temporary hub failure"))
		first, err := fixture.repository.pushPickupOrderWithAdapter(
			fixture.ctx, fixture.principal, order.PublicID, config, adapter, fixture.now.Add(2*time.Second),
		)
		if err != nil || first.State != "retryable" {
			t.Fatalf("initial retryable generation push=%#v err=%v", first, err)
		}
		key := pickupPushIdempotencyKey(config, order.PublicID, delivery.Items[0].ID)
		rotated := config
		rotated.BaseURL = "https://replacement-generation.example.test"
		rotated.APIKey = "key-two"
		generationClient := httpClientForHubGenerationAbsentTest(t)
		rotatedAdapter, err := NewCustomerHubHTTPAdapter(rotated, generationClient)
		if err != nil {
			t.Fatal(err)
		}
		second, err := fixture.repository.pushPickupOrderWithAdapter(
			fixture.ctx, fixture.principal, order.PublicID, rotated, rotatedAdapter, fixture.now.Add(3*time.Second),
		)
		if err != nil || second.State != "uncertain" {
			t.Fatalf("rotated retry generation push=%#v err=%v", second, err)
		}
		if calls := adapter.CallCount(key); calls != 1 {
			t.Fatalf("rotated retry reached external adapter: calls=%d", calls)
		}
		third, err := fixture.repository.pushPickupOrderWithAdapter(
			fixture.ctx, fixture.principal, order.PublicID, rotated,
			mustCustomerHubHTTPAdapter(t, rotated, generationClient), fixture.now.Add(4*time.Second),
		)
		if err != nil || third.State != "succeeded" {
			t.Fatalf("verified absent generation retry=%#v err=%v", third, err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			UPDATE supply_adapter_operations
			SET state='succeeded'
			WHERE hub_id=$1 AND idempotency_key=$2`, config.InternalID, key); err != nil {
			t.Fatal(err)
		}
		fourth, err := fixture.repository.pushPickupOrderWithAdapter(
			fixture.ctx, fixture.principal, order.PublicID, rotated,
			mustCustomerHubHTTPAdapter(t, rotated, generationClient), fixture.now.Add(5*time.Second),
		)
		if err != nil || fourth.State != "succeeded" {
			t.Fatalf("rotated succeeded generation push=%#v err=%v", fourth, err)
		}
		if calls := adapter.CallCount(key); calls != 1 {
			t.Fatalf("succeeded generation was pushed again: calls=%d", calls)
		}
	})

	for _, present := range []bool{false, true} {
		name := "absent"
		if present {
			name = "present"
		}
		t.Run("R-DELIV-17_legacy_hub_generation_"+name, func(t *testing.T) {
			fixture := newDeliveryRaceFixture(t, "r17-legacy-"+name, 1000)
			fixture.seed(t, 0, 1)
			order, err := fixture.repository.CreatePickupOrder(
				fixture.ctx, fixture.principal, fixture.product, 1,
				"r17-legacy-"+name+"-order", fixture.now,
			)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fixture.repository.TakePickupOrder(
				fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
			); err != nil {
				t.Fatal(err)
			}
			delivery, err := fixture.repository.loadPickupSub2Delivery(
				fixture.ctx, fixture.principal, order.PublicID, true, true,
			)
			if err != nil || len(delivery.Items) != 1 {
				t.Fatalf("load legacy generation delivery=%#v err=%v", delivery, err)
			}
			hubID, err := newSupplyID()
			if err != nil {
				t.Fatal(err)
			}
			config := CustomerHubAdapterConfig{
				InternalID: hubID, HubID: "r17-legacy-" + name + "-hub", HubType: "sub2api",
				BaseURL: "https://legacy-generation.example.test", APIKey: "rotated-key",
				GroupIDs: []int{7}, AccountConcurrency: 1, UpdateExisting: true,
			}
			operationID, _, legacyDigest := insertLegacyPickupPushOperation(
				t, fixture, config, delivery, string(supplyOperationRetryable),
			)
			var listCalls, importCalls atomic.Int32
			client := httpClientForLegacyHubGenerationTest(
				t, present, delivery.Items[0].Email, delivery.Items[0].WorkspaceID,
				&listCalls, &importCalls,
			)
			adapter := mustCustomerHubHTTPAdapter(t, config, client)

			first, err := fixture.repository.pushPickupOrderWithAdapter(
				fixture.ctx, fixture.principal, order.PublicID, config, adapter,
				fixture.now.Add(2*time.Second),
			)
			if err != nil || first.State != "uncertain" {
				t.Fatalf("legacy first push=%#v err=%v, want uncertain", first, err)
			}
			if listCalls.Load() != 0 || importCalls.Load() != 0 {
				t.Fatalf("legacy fail-closed reached hub: lists=%d imports=%d", listCalls.Load(), importCalls.Load())
			}
			var state, persistedDigest string
			if err := fixture.database.pool.QueryRow(fixture.ctx, `
				SELECT state, request_digest FROM supply_adapter_operations WHERE id=$1`,
				operationID,
			).Scan(&state, &persistedDigest); err != nil {
				t.Fatal(err)
			}
			if state != string(supplyOperationUncertain) || persistedDigest != legacyDigest {
				t.Fatalf("legacy first state/digest=%s/%s, want uncertain/original", state, persistedDigest)
			}

			second, err := fixture.repository.pushPickupOrderWithAdapter(
				fixture.ctx, fixture.principal, order.PublicID, config,
				mustCustomerHubHTTPAdapter(t, config, client), fixture.now.Add(3*time.Second),
			)
			if err != nil || second.State != "succeeded" {
				t.Fatalf("legacy verified %s push=%#v err=%v", name, second, err)
			}
			currentDigest := pickupPushRequestDigest(config, delivery.Items[0])
			if err := fixture.database.pool.QueryRow(fixture.ctx, `
				SELECT state, request_digest FROM supply_adapter_operations WHERE id=$1`,
				operationID,
			).Scan(&state, &persistedDigest); err != nil {
				t.Fatal(err)
			}
			if present {
				if state != string(supplyOperationSucceeded) || persistedDigest != legacyDigest || importCalls.Load() != 0 {
					t.Fatalf("legacy present state/digest/imports=%s/%s/%d, want succeeded/original/0", state, persistedDigest, importCalls.Load())
				}
			} else if state != string(supplyOperationSucceeded) || persistedDigest != currentDigest || importCalls.Load() != 1 {
				t.Fatalf("legacy absent state/digest/imports=%s/%s/%d, want succeeded/current/1", state, persistedDigest, importCalls.Load())
			}
			if listCalls.Load() != 2 {
				t.Fatalf("legacy %s verifier lists=%d, want 2", name, listCalls.Load())
			}
		})
	}

	t.Run("R-DELIV-04_and_R-DELIV-20_reserved_batch_recovers_after_restart", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r04-r20", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r04-r20-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		batch, completed, err := fixture.repository.reserveParallelDelivery(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil || completed || batch.ID == "" {
			t.Fatalf("reserve before simulated restart = %#v completed=%v err=%v", batch, completed, err)
		}
		var takes int
		if err := fixture.database.pool.QueryRow(fixture.ctx, `SELECT count(*) FROM customer_pickup_takes`).Scan(&takes); err != nil || takes != 0 {
			t.Fatalf("takes before recovery=%d err=%v", takes, err)
		}
		redisOptions := *fixture.store.client.Options()
		restartedStore := &Store{
			client: redis.NewClient(&redisOptions),
			aead:   fixture.store.aead,
			prefix: fixture.store.prefix,
		}
		defer restartedStore.Close()
		restartedRepository := NewCustomerRepository(fixture.database).WithStore(restartedStore)
		progressed, err := restartedRepository.RecoverParallelDeliveries(fixture.ctx, fixture.now.Add(2*time.Second), 10)
		if err != nil || progressed != 1 {
			t.Fatalf("recover reserved batch progressed=%d err=%v", progressed, err)
		}
		result, err := restartedRepository.TakePickupOrder(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(3*time.Second),
		)
		if err != nil || result.Status != "completed" {
			t.Fatalf("recovered order result=%#v err=%v", result, err)
		}
		strictDeliveryAccounts(t, result.Artifact, 1)
	})

	t.Run("R-DELIV-06_delivery_uses_immutable_identity_snapshot", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r06", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r06-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		batch, _, err := fixture.repository.reserveParallelDelivery(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			UPDATE supply_identities
			SET workspace_external_id='mutated-after-reserve',
			    canonical_email_normalized='mutated-after-reserve@example.test'
			WHERE id=$1`, batch.Items[0].IdentityID); err != nil {
			t.Fatal(err)
		}
		result, err := fixture.repository.finishReservedParallelDelivery(
			fixture.ctx, batch, fixture.now.Add(2*time.Second),
		)
		if err != nil || result.Status != "completed" {
			t.Fatalf("finish from snapshot result=%#v err=%v", result, err)
		}
		strictDeliveryAccounts(t, result.Artifact, 1)
		if _, payload, err := fixture.repository.DownloadPickupSub2(
			fixture.ctx, fixture.principal, order.PublicID,
		); err != nil {
			t.Fatalf("download immutable snapshot: %v", err)
		} else {
			strictDeliveryAccounts(t, payload, 1)
		}
	})

	t.Run("R-DELIV-07_conflicted_finalise_retries_as_complete_stage", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r07", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r07-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		batch, _, err := fixture.repository.reserveParallelDelivery(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := fixture.repository.prepareParallelDelivery(
			fixture.ctx, batch, fixture.now.Add(time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			CREATE OR REPLACE FUNCTION delivery_r07_serialization_failure()
			RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF OLD.status='reserved' AND NEW.status='delivered' THEN
					RAISE EXCEPTION 'injected finalise serialization failure' USING ERRCODE='40001';
				END IF;
				RETURN NEW;
			END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			CREATE TRIGGER delivery_r07_serialization_failure
			BEFORE UPDATE ON supply_units
			FOR EACH ROW EXECUTE FUNCTION delivery_r07_serialization_failure()`); err != nil {
			t.Fatal(err)
		}
		dropConflict := func() {
			_, _ = fixture.database.pool.Exec(fixture.ctx,
				`DROP TRIGGER IF EXISTS delivery_r07_serialization_failure ON supply_units`)
			_, _ = fixture.database.pool.Exec(fixture.ctx,
				`DROP FUNCTION IF EXISTS delivery_r07_serialization_failure()`)
		}
		defer dropConflict()
		_, conflictErr := fixture.repository.finaliseParallelDelivery(
			fixture.ctx, prepared, fixture.now.Add(2*time.Second),
		)
		if conflictErr == nil {
			t.Fatal("serialization-conflicted finalise unexpectedly succeeded")
		}
		if !strings.Contains(conflictErr.Error(), "SQLSTATE 40001") {
			t.Fatalf("finalise conflict = %v, want SQLSTATE 40001", conflictErr)
		}
		if err := fixture.repository.markParallelDeliveryRetryable(
			fixture.ctx, prepared.Batch, conflictErr, fixture.now.Add(2*time.Second),
		); err != nil {
			t.Fatal(err)
		}
		dropConflict()
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			UPDATE supply_delivery_batches
			SET next_attempt_at=clock_timestamp()-interval '1 second'
			WHERE id=$1 AND state='retryable'`, prepared.Batch.ID); err != nil {
			t.Fatal(err)
		}
		progressed, err := fixture.repository.RecoverParallelDeliveries(
			fixture.ctx, fixture.now.Add(10*time.Second), 10,
		)
		if err != nil || progressed != 1 {
			t.Fatalf("recover conflicted finalise progressed=%d err=%v", progressed, err)
		}
	})

	t.Run("R-DELIV-08_expired_lease_dual_recovery_finalises_once", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r08", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r08-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		batch, _, err := fixture.repository.reserveParallelDelivery(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			UPDATE supply_delivery_batches
			SET state='preparing',lease_until=$2,attempt_count=1,version=version+1
			WHERE id=$1`, batch.ID, fixture.now.Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		errs := make([]error, 2)
		var wait sync.WaitGroup
		for index := range errs {
			wait.Add(1)
			go func(index int) {
				defer wait.Done()
				<-start
				_, errs[index] = fixture.repository.RecoverParallelDeliveries(
					fixture.ctx, fixture.now.Add(3*time.Second), 10,
				)
			}(index)
		}
		close(start)
		wait.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		var completedBatches, takes int
		if err := fixture.database.pool.QueryRow(fixture.ctx, `
			SELECT
				(SELECT count(*) FROM supply_delivery_batches WHERE id=$1 AND state='completed'),
				(SELECT count(*) FROM customer_pickup_takes WHERE pickup_order_id=$2)`,
			batch.ID, batch.OrderID).Scan(&completedBatches, &takes); err != nil {
			t.Fatal(err)
		}
		if completedBatches != 1 || takes != 1 {
			t.Fatalf("dual recovery completed_batches=%d takes=%d", completedBatches, takes)
		}
	})

	t.Run("R-DELIV-08_stale_worker_cannot_kill_new_lease", func(t *testing.T) {
		fixture := newDeliveryRaceFixture(t, "r08-stale", 1000)
		fixture.seed(t, 0, 1)
		order, err := fixture.repository.CreatePickupOrder(
			fixture.ctx, fixture.principal, fixture.product, 1, "r08-stale-order", fixture.now,
		)
		if err != nil {
			t.Fatal(err)
		}
		batch, _, err := fixture.repository.reserveParallelDelivery(
			fixture.ctx, fixture.principal, order.PublicID, fixture.now.Add(time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		stalePrepared, err := fixture.repository.prepareParallelDelivery(
			fixture.ctx, batch, fixture.now.Add(2*time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.database.pool.Exec(fixture.ctx, `
			UPDATE supply_delivery_batches SET lease_until=$2 WHERE id=$1`,
			batch.ID, fixture.now.Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		currentPrepared, err := fixture.repository.prepareParallelDelivery(
			fixture.ctx, batch, fixture.now.Add(3*time.Second),
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.repository.transitionParallelDeliveryFailure(
			stalePrepared.Batch, errors.New("injected permanent identity mismatch"), fixture.now.Add(4*time.Second),
		); err == nil || !strings.Contains(err.Error(), "CAS failed") {
			t.Fatalf("stale worker transition error=%v, want CAS failure", err)
		}
		result, err := fixture.repository.finaliseParallelDelivery(
			fixture.ctx, currentPrepared, fixture.now.Add(5*time.Second),
		)
		if err != nil || result.Status != "completed" {
			t.Fatalf("current lease finalise result=%#v err=%v", result, err)
		}
	})
}
