package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type aftercareEventExecer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

const insertOrderAftercareEventSQL = `
	INSERT INTO customer_pickup_order_aftercare_events(
		id, pickup_order_id, delivery_item_id, hub_id,
		event_kind, source_key, occurred_at)
	SELECT $1, pickup.id, item.id, NULLIF($3,'')::uuid,
	       $4, $5, $6
	FROM supply_delivery_items item
	JOIN supply_delivery_batches batch ON batch.id=item.batch_id
	JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
	WHERE item.id=$2::uuid
	ON CONFLICT (event_kind, source_key) DO UPDATE
	SET occurred_at=LEAST(
		customer_pickup_order_aftercare_events.occurred_at,
		EXCLUDED.occurred_at
	)`

func recordOrderAftercareEvent(
	ctx context.Context,
	execer aftercareEventExecer,
	deliveryItemID, hubID, eventKind, sourceKey string,
	now time.Time,
) error {
	if execer == nil {
		return fmt.Errorf("aftercare event store is unavailable")
	}
	deliveryItemID = strings.TrimSpace(deliveryItemID)
	eventKind = strings.TrimSpace(eventKind)
	sourceKey = strings.TrimSpace(sourceKey)
	if deliveryItemID == "" || eventKind == "" || sourceKey == "" {
		return fmt.Errorf("aftercare event identity is incomplete")
	}
	id, err := newSupplyID()
	if err != nil {
		return err
	}
	tag, err := execer.Exec(
		ctx,
		insertOrderAftercareEventSQL,
		id,
		deliveryItemID,
		strings.TrimSpace(hubID),
		eventKind,
		sourceKey,
		now.UTC(),
	)
	if err != nil {
		return fmt.Errorf("record %s aftercare event: %w", eventKind, err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("record %s aftercare event: delivery item was not attached to an order", eventKind)
	}
	return nil
}
