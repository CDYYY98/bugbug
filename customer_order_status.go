package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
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
	JobState        string `json:"job_state,omitempty"`
	JobError        string `json:"job_error,omitempty"`
	ErrorCode       string `json:"error_code,omitempty"`
	ErrorLabel      string `json:"error_label,omitempty"`
}

type CustomerAftercareSummary struct {
	Detected401  int    `json:"detected_401"`
	Reauthorized int    `json:"reauthorized"`
	Repushed     int    `json:"repushed"`
	Total        int    `json:"total"`
	Pending      int    `json:"pending"`
	Succeeded    int    `json:"succeeded"`
	Manual       int    `json:"manual"`
	State        string `json:"state"`
}

type CustomerAftercareTarget struct {
	Ordinal int    `json:"ordinal"`
	HubID   string `json:"hub_id"`
	HubType string `json:"hub_type"`
	Label   string `json:"label"`
	State   string `json:"state"`
}

func classifyHubPushSummary(summary CustomerHubPushSummary) string {
	switch {
	case summary.Total == 0:
		return "not_ready"
	case summary.JobState == "queued" || summary.JobState == "running":
		return "pushing"
	case summary.Running > 0:
		return "pushing"
	case summary.Uncertain > 0:
		return "verifying"
	case summary.JobState == "retryable" || summary.Retryable > 0:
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

func aggregateOrderHubPushState(summaries []CustomerHubPushSummary) string {
	if len(summaries) == 0 {
		return ""
	}
	rank := map[string]int{
		"pushing": 6, "verifying": 5, "retryable": 4, "partial": 3,
		"failed": 3, "completed_with_skips": 2, "succeeded": 1, "not_started": 0, "not_ready": 0,
	}
	best := ""
	bestRank := -1
	for _, summary := range summaries {
		if rank[summary.State] > bestRank {
			best = summary.State
			bestRank = rank[summary.State]
		}
	}
	return best
}

func classifyPickupPushErrorCode(jobState, lastError string, authStatus int) string {
	if authStatus == http.StatusUnauthorized {
		return "401"
	}
	message := strings.ToLower(strings.TrimSpace(lastError))
	switch {
	case strings.Contains(message, "ws_killed") || strings.Contains(message, "payment required"):
		return "402"
	case strings.Contains(message, "proxy configuration"):
		return "config"
	case strings.Contains(message, "cpa import http_402") || strings.Contains(message, "cpa enable http_402"):
		return "timeout"
	case strings.Contains(message, "http_402"):
		return "402"
	case strings.Contains(message, "lease busy") || strings.Contains(message, "runtime lease busy"):
		return "lease_busy"
	case strings.Contains(message, "timeout") || strings.Contains(message, "deadline exceeded") || strings.Contains(message, "admission"):
		return "timeout"
	case strings.Contains(message, "http_429") || strings.Contains(message, "too many"):
		return "429"
	case strings.Contains(message, "http_5") || strings.Contains(message, "bad gateway") || strings.Contains(message, "service unavailable"):
		return "5xx"
	case jobState == "retryable" && message != "":
		return "timeout"
	default:
		return ""
	}
}

func pickupPushErrorLabel(code string) string {
	switch code {
	case "402":
		return "已跳过"
	case "401":
		return "Hub 密钥无效"
	case "config":
		return "代理配置无效"
	case "429", "5xx", "lease_busy", "timeout":
		return "重试中"
	default:
		return ""
	}
}

func classifyAftercareSummary(summary CustomerAftercareSummary) string {
	switch {
	case summary.Total == 0:
		return "not_started"
	case summary.Pending > 0 || summary.Manual > 0:
		return "pending"
	case summary.Succeeded == summary.Total:
		return "succeeded"
	default:
		return "pending"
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
		orders[index].AftercareTargets = []CustomerAftercareTarget{}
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

	jobRows, err := repository.database.pool.Query(ctx, `
		SELECT pickup.id::text, hub.public_id, job.state, job.last_error, COALESCE(job.last_auth_status, 0)
		FROM customer_pickup_push_jobs job
		JOIN customer_pickup_orders pickup ON pickup.id = job.pickup_order_id
		JOIN customer_hub_connections hub ON hub.id = job.hub_id
		WHERE pickup.id = ANY($1::uuid[])`, orderIDs)
	if err != nil {
		return fmt.Errorf("load order hub push jobs: %w", err)
	}
	type pushJobView struct {
		state      string
		note       string
		authStatus int
	}
	jobsByOrderHub := map[string]pushJobView{}
	for jobRows.Next() {
		var orderID, hubID, state, note string
		var authStatus int
		if err := jobRows.Scan(&orderID, &hubID, &state, &note, &authStatus); err != nil {
			jobRows.Close()
			return fmt.Errorf("scan order hub push job: %w", err)
		}
		jobsByOrderHub[orderID+"\x00"+hubID] = pushJobView{state: state, note: note, authStatus: authStatus}
	}
	if err := jobRows.Err(); err != nil {
		jobRows.Close()
		return fmt.Errorf("read order hub push jobs: %w", err)
	}
	jobRows.Close()
	for index := range orders {
		for summaryIndex := range orders[index].HubPushSummaries {
			if view, ok := jobsByOrderHub[orders[index].InternalID+"\x00"+orders[index].HubPushSummaries[summaryIndex].HubID]; ok {
				orders[index].HubPushSummaries[summaryIndex].JobState = view.state
				orders[index].HubPushSummaries[summaryIndex].JobError = view.note
				orders[index].HubPushSummaries[summaryIndex].ErrorCode = classifyPickupPushErrorCode(view.state, view.note, view.authStatus)
				orders[index].HubPushSummaries[summaryIndex].ErrorLabel = pickupPushErrorLabel(orders[index].HubPushSummaries[summaryIndex].ErrorCode)
				orders[index].HubPushSummaries[summaryIndex].State = classifyHubPushSummary(orders[index].HubPushSummaries[summaryIndex])
			}
		}
		orders[index].HubPushState = aggregateOrderHubPushState(orders[index].HubPushSummaries)
	}

	aftercareTargetRows, err := repository.database.pool.Query(ctx, `
		SELECT pickup.id::text, item.ordinal,
		       hub.public_id, hub.hub_type, hub.label,
		       CASE
		         WHEN job.state='succeeded' AND (job.verify_state='ok' OR hub.hub_type='cpa') THEN 'succeeded'
		         WHEN job.state IN ('manual_review','failed') THEN 'manual'
		         ELSE 'pending'
		       END
		FROM customer_pickup_orders pickup
		JOIN supply_delivery_batches batch ON batch.commerce_order_id=pickup.id
		JOIN supply_delivery_items item ON item.batch_id=batch.id AND item.state='delivered'
		JOIN supply_units unit ON unit.id=item.supply_unit_id
		JOIN supply_identities identity ON identity.id=unit.identity_id
		JOIN LATERAL (
		    SELECT DISTINCT ON (candidate.hub_id)
		           candidate.hub_id, candidate.state, candidate.verify_state
		    FROM customer_hub_credential_repush candidate
		    WHERE candidate.delivery_item_id=item.id
		      AND candidate.identity_id=identity.id
		      AND candidate.fingerprint=identity.current_fingerprint
		      AND candidate.state<>'skipped'
		    ORDER BY candidate.hub_id, candidate.created_at DESC, candidate.id DESC
		) job ON TRUE
		JOIN customer_hub_connections hub ON hub.id=job.hub_id
		WHERE pickup.id=ANY($1::uuid[])
		ORDER BY pickup.id, item.ordinal, hub.hub_type, hub.public_id`, orderIDs)
	if err != nil {
		return fmt.Errorf("load order aftercare targets: %w", err)
	}
	for aftercareTargetRows.Next() {
		var orderID string
		var target CustomerAftercareTarget
		if err := aftercareTargetRows.Scan(
			&orderID, &target.Ordinal, &target.HubID, &target.HubType, &target.Label, &target.State,
		); err != nil {
			aftercareTargetRows.Close()
			return fmt.Errorf("scan order aftercare target: %w", err)
		}
		if index, ok := indexByID[orderID]; ok {
			orders[index].AftercareTargets = append(orders[index].AftercareTargets, target)
			summary := &orders[index].AftercareSummary
			summary.Total++
			switch target.State {
			case "succeeded":
				summary.Succeeded++
			case "manual":
				summary.Manual++
			default:
				summary.Pending++
			}
		}
	}
	if err := aftercareTargetRows.Err(); err != nil {
		aftercareTargetRows.Close()
		return fmt.Errorf("read order aftercare targets: %w", err)
	}
	aftercareTargetRows.Close()
	for index := range orders {
		orders[index].AftercareSummary.State = classifyAftercareSummary(orders[index].AftercareSummary)
	}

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
		var detected401, reauthorized, repushed int
		if err := aftercareRows.Scan(
			&orderID, &detected401, &reauthorized, &repushed,
		); err != nil {
			return fmt.Errorf("scan order aftercare summary: %w", err)
		}
		if index, ok := indexByID[orderID]; ok {
			orders[index].AftercareSummary.Detected401 = detected401
			orders[index].AftercareSummary.Reauthorized = reauthorized
			orders[index].AftercareSummary.Repushed = repushed
		}
	}
	return aftercareRows.Err()
}
