package main

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestListInventoryShelvesKeepsRecentSoldBucket(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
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
	resetSupplyTestData(t, database)
	defer func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	}()

	now := time.Now().UTC().Truncate(time.Microsecond)
	store := openTestStore(t)
	defer store.Close()
	repository := NewCustomerRepository(database).WithStore(store)
	if _, err := repository.UpsertProduct(ctx, AdminProductInput{
		Code:               "shelf-sold-history",
		Name:               "Shelf Sold History",
		FulfillmentKind:    "sub2_bundle_v1",
		PriceFen:           100,
		BillingBaseSeconds: 3600,
		Enabled:            true,
	}, now); err != nil {
		t.Fatal(err)
	}
	seedRealSub2Inventory(t, database, store, "shelf-sold-history", "workspace-shelf-sold", "shelf-sold@example.test", 3600, now)

	live, err := repository.ListInventoryShelves(ctx, "shelf-sold-history", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Buckets) != 1 || live.Buckets[0].Available != 1 || live.Buckets[0].Sold != 0 {
		t.Fatalf("live shelves = %#v, want one unsold bucket", live.Buckets)
	}

	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_units
		SET status='delivered', updated_at=$1
		WHERE capability_code='shelf-sold-history'`, now); err != nil {
		t.Fatal(err)
	}
	recent, err := repository.ListInventoryShelves(ctx, "shelf-sold-history", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent.Buckets) != 1 || recent.Buckets[0].Available != 0 || recent.Buckets[0].Sold != 1 {
		t.Fatalf("recent sold-out shelves = %#v, want available=0 sold=1", recent.Buckets)
	}

	if _, err := database.pool.Exec(ctx, `
		UPDATE supply_units
		SET updated_at=$1
		WHERE capability_code='shelf-sold-history'`, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	stale, err := repository.ListInventoryShelves(ctx, "shelf-sold-history", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale.Buckets) != 0 {
		t.Fatalf("stale sold-out shelves = %#v, want empty", stale.Buckets)
	}
}
