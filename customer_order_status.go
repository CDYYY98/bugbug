package main

import (
	"context"
	"fmt"
	"time"
)

type CustomerHubPushSummary struct {
	HubID           string `json:"hub_id"`
	HubType         string `json:"hub_type"`
	Label           string `json:"label"`
	LivePushEnabled bool   `json:"live_push_enabled"`
	LivePushAllowed bool   `json:"live_push_allowed"`
	State           string `json:"state"`
	Total           int    `json:"total"`
	Succeeded       int    `json:"succeeded"`
	Pending         int    `json:"pending"`
	Running         int    `json:"running"`
	Retryable       int    `json:"retryable"`
	Uncertain       int    `json:"uncertain"`
	Cancelled       int    `json:"cancelled"`
}

type CustomerAftercareSummary struct {
	Detected401  int `json:"detected_401"`
	Reauthorized int `json:"reauthorized"`
	Repushed     int `json:"repushed"`
}

func classifyHubPushSummary(summary CustomerHubPushSummary) string {
	switch {
	case summary.Total == 0:
		return "not_ready"
	case summary.Running > 0:
		return "pushing"
	case summary.Uncertain > 0:
		return "verifying"
	case summary.Retryable > 0:
		return "retryable"
	case summary.Succeeded+summary.Cancelled >= summary.Total:
		if summary.Cancelled > 0 {
			return "completed_with_skips"
		}
		return "succeeded"
	case summary.Succeeded > 0:
		return "partial"
	default:
		return "not_started"
	}
}

func (repository *CustomerRepository) hydratePickupOrderStatus(ctx context.Context, orders []CustomerPickupOrder) error {
	if len(orders) == 0 {
		return nil
	}
	orderIDs := make([]string, 0, len(orders))
	indexByID := make(map[string]int, len(orders))
	for index := range orders {
		orderIDs = append(orderIDs, orders[index].InternalID)
		indexByID[orders[index].InternalID] = index
		orders[index].HubPushSummaries = []CustomerHubPushSummary{}
	}

	rows, err := repository.database.pool.Query(ctx, `
		SELECT pickup.id::text, hub.public_id, hub.hub_type, hub.label,
		       hub.live_push_enabled,
		       count(item.id)::int,
		       count(item.id) FILTER (WHERE operation.state='succeeded')::int,
		       count(item.id) FILTER (WHERE operation.state IN ('running','queued'))::int,
		       count(item.id) FILTER (WHERE operation.state='retryable')::int,
		       count(item.id) FILTER (WHERE operation.state='uncertain')::int,
		       count(item.id) FILTER (WHERE operation.state='cancelled')::int
		FROM customer_pickup_orders pickup
		JOIN customer_hub_connections hub
		  ON hub.organization_id=pickup.organization_id
		 AND hub.hub_type IN ('sub2api','cpa')
		 AND octet_length(hub.api_key_cipher) > 0
		LEFT JOIN supply_delivery_batches batch ON batch.commerce_order_id=pickup.id
		LEFT JOIN supply_delivery_items item
		  ON item.batch_id=batch.id AND item.state='delivered'
		LEFT JOIN LATERAL (
			SELECT CASE
			       WHEN candidate.state IN ('running','queued') AND candidate.updated_at <= $2
			       THEN 'retryable'
			       ELSE candidate.state
			       END AS state
			FROM supply_adapter_operations candidate
			WHERE candidate.delivery_item_id=item.id
			  AND candidate.hub_id=hub.id
			  AND candidate.operation='import'
			ORDER BY candidate.created_at DESC, candidate.id DESC
			LIMIT 1
		) operation ON TRUE
		WHERE pickup.id=ANY($1::uuid[])
		GROUP BY pickup.id, hub.id, hub.public_id, hub.hub_type, hub.label, hub.live_push_enabled
		ORDER BY pickup.id, hub.hub_type, hub.public_id`,
		orderIDs, time.Now().UTC().Add(-pickupPushRunningTimeout()))
	if err != nil {
		return fmt.Errorf("load order hub push summaries: %w", err)
	}
	for rows.Next() {
		var orderID string
		var summary CustomerHubPushSummary
		if err := rows.Scan(
			&orderID, &summary.HubID, &summary.HubType, &summary.Label,
			&summary.LivePushEnabled, &summary.Total, &summary.Succeeded,
			&summary.Running, &summary.Retryable, &summary.Uncertain, &summary.Cancelled,
		); err != nil {
			rows.Close()
			return fmt.Errorf("scan order hub push summary: %w", err)
		}
		summary.LivePushAllowed = customerHubLiveAllowed()
		summary.Pending = summary.Total - summary.Succeeded - summary.Running - summary.Retryable - summary.Uncertain - summary.Cancelled
		if summary.Pending < 0 {
			summary.Pending = 0
		}
		summary.State = classifyHubPushSummary(summary)
		if index, ok := indexByID[orderID]; ok {
			orders[index].HubPushSummaries = append(orders[index].HubPushSummaries, summary)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read order hub push summaries: %w", err)
	}
	rows.Close()

	aftercareRows, err := repository.database.pool.Query(ctx, `
		SELECT event.pickup_order_id::text,
		       count(*) FILTER (WHERE event.event_kind='401_detected')::int,
		       count(*) FILTER (WHERE event.event_kind='reauth_succeeded')::int,
		       count(*) FILTER (WHERE event.event_kind='repush_succeeded')::int
		FROM customer_pickup_order_aftercare_events event
		WHERE event.pickup_order_id=ANY($1::uuid[])
		GROUP BY event.pickup_order_id`, orderIDs)
	if err != nil {
		return fmt.Errorf("load order aftercare summaries: %w", err)
	}
	defer aftercareRows.Close()
	for aftercareRows.Next() {
		var orderID string
		var summary CustomerAftercareSummary
		if err := aftercareRows.Scan(
			&orderID, &summary.Detected401, &summary.Reauthorized, &summary.Repushed,
		); err != nil {
			return fmt.Errorf("scan order aftercare summary: %w", err)
		}
		if index, ok := indexByID[orderID]; ok {
			orders[index].AftercareSummary = summary
		}
	}
	return aftercareRows.Err()
}
