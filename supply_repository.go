package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrSupplyInsufficient = errors.New("insufficient ready supply")

type SupplyDeliveryBatchInput struct {
	ID                string
	PublicID          string
	CommerceOrderID   string
	RequestedQuantity int
}

type SupplyAllocationRecord struct {
	DeliveryItemID string
	SupplyUnitID   string
	IdentityID     string
	Email          string
	Ordinal        int
	ExpiresAt      time.Time
}

type SupplyRepository struct {
	database *SupplyPostgres
}

func NewSupplyRepository(database *SupplyPostgres) *SupplyRepository {
	return &SupplyRepository{database: database}
}

func (repository *SupplyRepository) CreateDeliveryBatch(ctx context.Context, input SupplyDeliveryBatchInput, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("supply repository is not initialized")
	}
	if input.ID == "" || input.PublicID == "" || input.RequestedQuantity < 1 {
		return errors.New("delivery batch requires IDs and a positive quantity")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin delivery batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO supply_delivery_batches(id, public_id, commerce_order_id, requested_quantity, state, created_at, updated_at)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, 'planned', $5, $5)`,
		input.ID, input.PublicID, input.CommerceOrderID, input.RequestedQuantity, now.UTC()); err != nil {
		return fmt.Errorf("insert delivery batch: %w", err)
	}
	for ordinal := 1; ordinal <= input.RequestedQuantity; ordinal++ {
		itemID, err := newSupplyID()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_delivery_items(id, batch_id, ordinal, state, created_at, updated_at)
			VALUES ($1, $2, $3, 'planned', $4, $4)`, itemID, input.ID, ordinal, now.UTC()); err != nil {
			return fmt.Errorf("insert delivery item %d: %w", ordinal, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit delivery batch: %w", err)
	}
	return nil
}

// AllocateReadyUnits reserves eligible supply for all planned items in a batch.
// With allowPartial=false, an insufficient pool rolls the entire transaction back.
func (repository *SupplyRepository) AllocateReadyUnits(
	ctx context.Context,
	batchID string,
	capabilityCode string,
	now time.Time,
	leaseUntil time.Time,
	allowPartial bool,
) ([]SupplyAllocationRecord, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("supply repository is not initialized")
	}
	if batchID == "" || capabilityCode == "" || !leaseUntil.After(now) {
		return nil, errors.New("allocation requires batch, capability, and future lease")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("begin supply allocation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	items, err := tx.Query(ctx, `
		SELECT id, ordinal
		FROM supply_delivery_items
		WHERE batch_id = $1 AND state = 'planned'
		ORDER BY ordinal
		FOR UPDATE`, batchID)
	if err != nil {
		return nil, fmt.Errorf("lock planned delivery items: %w", err)
	}
	defer items.Close()

	type plannedItem struct {
		id      string
		ordinal int
	}
	planned := make([]plannedItem, 0)
	for items.Next() {
		var item plannedItem
		if err := items.Scan(&item.id, &item.ordinal); err != nil {
			return nil, fmt.Errorf("scan planned delivery item: %w", err)
		}
		planned = append(planned, item)
	}
	if err := items.Err(); err != nil {
		return nil, fmt.Errorf("read planned delivery items: %w", err)
	}
	if len(planned) == 0 {
		return nil, errors.New("delivery batch has no planned items")
	}

	allocated := make([]SupplyAllocationRecord, 0, len(planned))
	for _, item := range planned {
		var record SupplyAllocationRecord
		err := tx.QueryRow(ctx, `
			SELECT unit.id, unit.identity_id, COALESCE(identity.canonical_email_normalized, ''), unit.expires_at
			FROM supply_units AS unit
			JOIN supply_identities AS identity ON identity.id = unit.identity_id
			WHERE unit.capability_code = $1
			  AND unit.status = 'ready'
			  AND unit.expires_at > $2
			  AND NOT EXISTS (
				SELECT 1 FROM supply_allocations AS allocation
				WHERE allocation.supply_unit_id = unit.id AND allocation.state = 'active'
			  )
			ORDER BY unit.expires_at, unit.id
			FOR UPDATE SKIP LOCKED
			LIMIT 1`, capabilityCode, now.UTC()).Scan(
			&record.SupplyUnitID,
			&record.IdentityID,
			&record.Email,
			&record.ExpiresAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			if !allowPartial {
				return nil, ErrSupplyInsufficient
			}
			break
		}
		if err != nil {
			return nil, fmt.Errorf("select ready supply unit: %w", err)
		}
		allocationID, err := newSupplyID()
		if err != nil {
			return nil, err
		}
		command, err := tx.Exec(ctx, `
			UPDATE supply_units
			SET status = 'reserved', updated_at = $2, version = version + 1
			WHERE id = $1 AND status = 'ready'`, record.SupplyUnitID, now.UTC())
		if err != nil {
			return nil, fmt.Errorf("reserve supply unit: %w", err)
		}
		if command.RowsAffected() != 1 {
			return nil, fmt.Errorf("supply unit %s lost reservation race", record.SupplyUnitID)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_allocations(id, supply_unit_id, delivery_item_id, state, lease_until, created_at)
			VALUES ($1, $2, $3, 'active', $4, $5)`, allocationID, record.SupplyUnitID, item.id, leaseUntil.UTC(), now.UTC()); err != nil {
			return nil, fmt.Errorf("create supply allocation: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE supply_delivery_items
			SET supply_unit_id = $2, state = 'allocated', updated_at = $3
			WHERE id = $1 AND state = 'planned'`, item.id, record.SupplyUnitID, now.UTC()); err != nil {
			return nil, fmt.Errorf("mark delivery item allocated: %w", err)
		}
		record.DeliveryItemID = item.id
		record.Ordinal = item.ordinal
		allocated = append(allocated, record)
	}

	batchState := "rendering"
	if len(allocated) != len(planned) {
		batchState = "partial"
	}
	if _, err := tx.Exec(ctx, `UPDATE supply_delivery_batches SET state = $2, updated_at = $3, version = version + 1 WHERE id = $1`, batchID, batchState, now.UTC()); err != nil {
		return nil, fmt.Errorf("update delivery batch state: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit supply allocation: %w", err)
	}
	return allocated, nil
}

func newSupplyID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate supply ID: %w", err)
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), nil
}
