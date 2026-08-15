package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func TestSupplyRepositoryPostgresAllocation(t *testing.T) {
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		resetSupplyTestData(t, database)
		database.Close()
	}()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetSupplyTestData(t, database)

	repository := NewSupplyRepository(database)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := seedReadySupply(ctx, database, "sub2", 12, now.Add(2*time.Hour), now); err != nil {
		t.Fatal(err)
	}

	const allocations = 8
	start := make(chan struct{})
	errs := make(chan error, allocations)
	results := make(chan SupplyAllocationRecord, allocations)
	var workers sync.WaitGroup
	for index := range allocations {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			batchID, err := newSupplyID()
			if err != nil {
				errs <- err
				return
			}
			if err := repository.CreateDeliveryBatch(ctx, SupplyDeliveryBatchInput{
				ID:                batchID,
				PublicID:          fmt.Sprintf("test-concurrent-%02d", index),
				RequestedQuantity: 1,
			}, now); err != nil {
				errs <- err
				return
			}
			<-start
			allocated, err := repository.AllocateReadyUnits(ctx, batchID, "sub2", now, now.Add(time.Hour), false)
			if err != nil {
				errs <- err
				return
			}
			if len(allocated) != 1 {
				errs <- fmt.Errorf("batch %s allocated %d units", batchID, len(allocated))
				return
			}
			results <- allocated[0]
		}(index)
	}
	close(start)
	workers.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Error(err)
	}
	unitIDs := make(map[string]struct{}, allocations)
	for result := range results {
		if _, duplicate := unitIDs[result.SupplyUnitID]; duplicate {
			t.Errorf("supply unit %s was allocated twice", result.SupplyUnitID)
		}
		unitIDs[result.SupplyUnitID] = struct{}{}
	}
	if got := len(unitIDs); got != allocations {
		t.Fatalf("allocated %d distinct units, want %d", got, allocations)
	}

	batchID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.CreateDeliveryBatch(ctx, SupplyDeliveryBatchInput{
		ID:                batchID,
		PublicID:          "test-all-or-nothing",
		RequestedQuantity: 5,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AllocateReadyUnits(ctx, batchID, "sub2", now, now.Add(time.Hour), false); !errors.Is(err, ErrSupplyInsufficient) {
		t.Fatalf("insufficient allocation error = %v, want %v", err, ErrSupplyInsufficient)
	}
	var activeAllocations, reservedUnits int
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM supply_allocations WHERE state = 'active'`).Scan(&activeAllocations); err != nil {
		t.Fatal(err)
	}
	if err := database.pool.QueryRow(ctx, `SELECT count(*) FROM supply_units WHERE status = 'reserved'`).Scan(&reservedUnits); err != nil {
		t.Fatal(err)
	}
	if activeAllocations != allocations || reservedUnits != allocations {
		t.Fatalf("insufficient request changed pool: active=%d reserved=%d, want %d", activeAllocations, reservedUnits, allocations)
	}
}

func resetSupplyTestData(t *testing.T, database *SupplyPostgres) {
	t.Helper()
	_, err := database.pool.Exec(context.Background(), `
		TRUNCATE supply_adapter_operations, supply_artifact_items, supply_artifacts,
			supply_allocations, supply_delivery_items, supply_delivery_batches,
			supply_units, supply_credential_revisions, supply_identity_mailbox_links,
			supply_identity_emails, supply_mailboxes, supply_workspace_ttl_anchors,
			customer_retail_401_probes, supply_identities CASCADE`)
	if err != nil {
		t.Fatal(err)
	}
}

func seedReadySupply(ctx context.Context, database *SupplyPostgres, capabilityCode string, quantity int, expiresAt time.Time, now time.Time) error {
	for index := range quantity {
		identityID, err := newSupplyID()
		if err != nil {
			return err
		}
		unitID, err := newSupplyID()
		if err != nil {
			return err
		}
		email := fmt.Sprintf("supply-%02d@example.test", index)
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO supply_identities(id, provider_code, status, canonical_email_normalized, first_seen_at, created_at, updated_at)
			VALUES ($1, 'test', 'ready', $2, $3, $3, $3)`, identityID, email, now); err != nil {
			return err
		}
		if _, err := database.pool.Exec(ctx, `
			INSERT INTO supply_units(id, identity_id, capability_code, status, effective_from, expires_at, created_at, updated_at)
			VALUES ($1, $2, $3, 'ready', $4, $5, $4, $4)`, unitID, identityID, capabilityCode, now, expiresAt); err != nil {
			return err
		}
	}
	return nil
}
