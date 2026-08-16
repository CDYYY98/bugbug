package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const hubWorkspaceKilledReasonPrefix = "ws_killed:"

func hubWorkspaceKilledReason(hubType string) string {
	hubType = strings.ToLower(strings.TrimSpace(hubType))
	if hubType == "" {
		hubType = "hub"
	}
	return hubWorkspaceKilledReasonPrefix + hubType
}

func hubWorkspaceResultIsKilled(reason string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(reason)), hubWorkspaceKilledReasonPrefix)
}

type hubWorkspaceSkipQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (repository *CustomerRepository) hubWorkspacePushSkipReason(ctx context.Context, hubID, hubType, workspaceID string) string {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return ""
	}
	return hubWorkspacePushSkipReasonQuery(ctx, repository.database.pool, hubID, hubType, workspaceID)
}

func hubWorkspacePushSkipReasonQuery(ctx context.Context, queryer hubWorkspaceSkipQuerier, hubID, hubType, workspaceID string) string {
	if queryer == nil {
		return ""
	}
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return ""
	}
	var suppressionCode string
	err := queryer.QueryRow(ctx, `
		SELECT reason_code
		FROM workspace_supply_suppressions
		WHERE workspace_id=$1 AND state='active'`, workspaceID).Scan(&suppressionCode)
	if err == nil {
		return "workspace_suppressed:" + strings.TrimSpace(suppressionCode)
	}
	var globalReason string
	err = queryer.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(reason, ''), 'chatgpt workspace killed')
		FROM chatgpt_workspace_kill
		WHERE workspace_id=$1`, workspaceID).Scan(&globalReason)
	if err == nil && strings.TrimSpace(globalReason) != "" {
		return globalReason
	}
	hubID = strings.TrimSpace(hubID)
	if hubID == "" {
		return ""
	}
	var state, reason string
	err = queryer.QueryRow(ctx, `
		SELECT state, COALESCE(killed_reason, '')
		FROM hub_workspace_kill
		WHERE hub_connection_id=$1::uuid AND workspace_id=$2`, hubID, workspaceID).Scan(&state, &reason)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(state, "killed") {
		return ""
	}
	if strings.TrimSpace(reason) == "" {
		return hubWorkspaceKilledReason(hubType)
	}
	return reason
}

type KillHubWorkspaceInput struct {
	HubID       string
	HubPublicID string
	HubType     string
	WorkspaceID string
	Class       ProbeClass
	Reason      string
	ProbeID     string
	Now         time.Time
}

func (repository *CustomerRepository) KillHubWorkspace(ctx context.Context, input KillHubWorkspaceInput) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	input.HubID = strings.TrimSpace(input.HubID)
	input.WorkspaceID = normalizeHubWorkspaceID(input.WorkspaceID)
	input.HubType = strings.ToLower(strings.TrimSpace(input.HubType))
	if input.HubID == "" || input.WorkspaceID == "" {
		return errors.New("hub and workspace are required")
	}
	if input.Now.IsZero() {
		input.Now = time.Now().UTC()
	}
	var hubPublicID string
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT public_id
		FROM customer_hub_connections
		WHERE id=$1::uuid`, input.HubID).Scan(&hubPublicID); err != nil {
		return fmt.Errorf("load hub identity for kill: %w", err)
	}
	input.HubPublicID = strings.TrimSpace(hubPublicID)
	if input.HubPublicID == "" {
		return errors.New("persisted hub public id is required")
	}
	if strings.TrimSpace(input.Reason) == "" {
		input.Reason = hubWorkspaceKilledReason(input.HubType)
	}
	// A push can discover a dead CPA workspace while it already owns this exact
	// workspace lease. Re-enter the locked implementation directly so the 402
	// persistence path neither self-deadlocks nor tries to acquire a second
	// connection. Only the identical full hub+workspace key is re-entrant.
	if workspaceLeaseHeld(ctx, input.HubID, input.WorkspaceID) {
		return repository.killHubWorkspaceLocked(ctx, input)
	}
	ownerID, err := newSupplyID()
	if err != nil {
		return err
	}
	return repository.withHubWorkspaceLeases(ctx, input.HubID, []string{input.WorkspaceID}, workspaceLeaseOwnerKill, ownerID, func(lockCtx context.Context) error {
		return repository.killHubWorkspaceLocked(lockCtx, input)
	})
}

func (repository *CustomerRepository) killHubWorkspaceLocked(ctx context.Context, input KillHubWorkspaceInput) error {
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	lockedHubPublicID := input.HubPublicID
	var organizationID, hubType, hubPublicID string
	if err := tx.QueryRow(ctx, `
		SELECT organization_id::text, hub_type, public_id
		FROM customer_hub_connections
		WHERE id=$1::uuid
		FOR UPDATE`, input.HubID).Scan(&organizationID, &hubType, &hubPublicID); err != nil {
		return fmt.Errorf("load hub for kill: %w", err)
	}
	hubPublicID = strings.TrimSpace(hubPublicID)
	if hubPublicID == "" || hubPublicID != lockedHubPublicID {
		return errors.New("hub identity changed during kill")
	}
	// The persisted Hub connection is authoritative. Callers may carry stale or
	// malformed metadata, but must never mislabel a global workspace kill.
	input.HubType = strings.ToLower(strings.TrimSpace(hubType))
	input.HubPublicID = hubPublicID
	if strings.TrimSpace(input.Reason) == "" || hubWorkspaceResultIsKilled(input.Reason) {
		input.Reason = hubWorkspaceKilledReason(input.HubType)
	}

	short := hubWorkspaceShortID(input.WorkspaceID)
	if _, err := tx.Exec(ctx, `
		INSERT INTO hub_workspace_kill (
			hub_connection_id, workspace_id, hub_type, workspace_short, state,
			killed_at, killed_reason, killed_class, probe_id, last_probed_at,
			next_probe_at, consecutive_miss, created_at, updated_at
		) VALUES (
			$1::uuid, $2, $3, $4, 'killed',
			$5, $6, $7, $8, $5,
			$5, 0, $5, $5
		)
		ON CONFLICT (hub_connection_id, workspace_id) DO UPDATE SET
			state='killed',
			killed_at=COALESCE(hub_workspace_kill.killed_at, EXCLUDED.killed_at),
			killed_reason=CASE
				WHEN hub_workspace_kill.state='killed' THEN hub_workspace_kill.killed_reason
				ELSE EXCLUDED.killed_reason
			END,
			killed_class=CASE
				WHEN hub_workspace_kill.state='killed' THEN hub_workspace_kill.killed_class
				ELSE EXCLUDED.killed_class
			END,
			probe_id=CASE
				WHEN hub_workspace_kill.state='killed' THEN hub_workspace_kill.probe_id
				ELSE EXCLUDED.probe_id
			END,
			probe_lease_until=NULL,
			probe_lease_owner='',
			updated_at=EXCLUDED.updated_at
		WHERE hub_workspace_kill.state IN ('pending', 'probing', 'alive', 'killed')`,
		input.HubID, input.WorkspaceID, input.HubType, short, input.Now.UTC(),
		input.Reason, string(input.Class), strings.TrimSpace(input.ProbeID)); err != nil {
		return fmt.Errorf("upsert hub workspace kill: %w", err)
	}

	if isUpstreamWorkspaceDead(input.Class) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO chatgpt_workspace_kill (workspace_id, first_hub_id, first_hub_type, reason, probe_id, killed_at)
			VALUES ($1, $2::uuid, $3, $4, $5, $6)
			ON CONFLICT (workspace_id) DO NOTHING`,
			input.WorkspaceID, input.HubID, input.HubType, input.Reason, strings.TrimSpace(input.ProbeID), input.Now.UTC()); err != nil {
			return fmt.Errorf("upsert chatgpt workspace kill: %w", err)
		}
	}

	redacted, _ := json.Marshal(map[string]string{"reason": input.Reason})
	if _, err := tx.Exec(ctx, `
		SELECT run.id
		FROM customer_auto_replenish_runs run
		WHERE run.hub_connection_id=$1::uuid
		  AND EXISTS (
		    SELECT 1
		    FROM customer_pickup_orders pickup
		    JOIN supply_delivery_batches batch ON batch.commerce_order_id=pickup.id
		    JOIN supply_delivery_items item ON item.batch_id=batch.id
		    LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
		    LEFT JOIN supply_identities identity ON identity.id=unit.identity_id
		    WHERE pickup.organization_id=run.organization_id
		      AND pickup.public_id=run.pickup_order_public_id
		      AND lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$2
		  )
		ORDER BY run.id
		FOR UPDATE`, input.HubID, input.WorkspaceID); err != nil {
		return fmt.Errorf("lock hub workspace auto-replenish runs: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_adapter_operations operation
		SET state='cancelled', result_redacted=$3::jsonb, updated_at=$4
		FROM supply_delivery_items item
		LEFT JOIN supply_units unit ON unit.id = item.supply_unit_id
		LEFT JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE operation.hub_id=$1::uuid
		  AND operation.operation='import'
		  AND operation.delivery_item_id = item.id
		  AND operation.state IN ('queued', 'retryable', 'running', 'uncertain')
		  AND lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$2`,
		input.HubID, input.WorkspaceID, redacted, input.Now.UTC()); err != nil {
		return fmt.Errorf("cancel hub workspace imports: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE customer_hub_credential_repush job
		SET state='skipped',
		    verify_state='none',
		    last_error=$3,
		    lease_until=NULL,
		    lease_token=NULL,
		    completed_at=$4,
		    updated_at=$4
		FROM customer_delivery_warranties warranty
		WHERE job.hub_id=$1::uuid
		  AND job.warranty_id = warranty.id
		  AND lower(warranty.workspace_external_id)=$2
		  AND job.state IN ('queued', 'retryable', 'deferred', 'applying')`,
		input.HubID, input.WorkspaceID, input.Reason, input.Now.UTC()); err != nil {
		return fmt.Errorf("skip hub workspace repush: %w", err)
	}

	if err := repository.insertKilledPickupSkipOps(ctx, tx, organizationID, input, redacted); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT item.id::text
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id=item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		JOIN customer_auto_replenish_runs run
		  ON run.pickup_order_public_id=pickup.public_id
		 AND run.hub_connection_id=$1::uuid
		JOIN supply_adapter_operations operation
		  ON operation.hub_id=run.hub_connection_id
		 AND operation.delivery_item_id=item.id
		 AND operation.operation='import'
		 AND operation.state='cancelled'
		LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
		LEFT JOIN supply_identities identity ON identity.id=unit.identity_id
		WHERE pickup.organization_id=$2::uuid
		  AND item.state='delivered'
		  AND run.schedule_cycle_started_at IS NOT NULL
		  AND run.procurement_completed_at IS NOT NULL
		  AND run.schedule_debit_quantity > run.schedule_restored_quantity
		  AND lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$3`,
		input.HubID, organizationID, input.WorkspaceID,
	)
	if err != nil {
		return fmt.Errorf("load killed schedule deliveries: %w", err)
	}
	killedScheduleItems := make([]string, 0)
	for rows.Next() {
		var itemID string
		if err := rows.Scan(&itemID); err != nil {
			rows.Close()
			return err
		}
		killedScheduleItems = append(killedScheduleItems, itemID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if err := restoreScheduleDeficitForCancelledItems(
		ctx, tx, killedScheduleItems, input.Reason,
	); err != nil {
		return fmt.Errorf("restore killed schedule deficit: %w", err)
	}

	// Mixed orders keep the detached push run so healthy workspaces still push.
	// Fence the current worker, then retry immediately for remaining seats.
	if _, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_runs run
		SET next_attempt_at=clock_timestamp(),
		    updated_at=clock_timestamp(),
		    run_version=run_version+1
		WHERE run.hub_connection_id=$1::uuid
		  AND run.completed_at IS NULL
		  AND run.procurement_completed_at IS NOT NULL
		  AND run.state IN ('pushing', 'retryable', 'blocked_hub')
		  AND EXISTS (
			SELECT 1
			FROM customer_pickup_orders pickup
			JOIN supply_delivery_batches batch ON batch.commerce_order_id = pickup.id
			JOIN supply_delivery_items item ON item.batch_id = batch.id
			LEFT JOIN supply_units unit ON unit.id = item.supply_unit_id
			LEFT JOIN supply_identities identity ON identity.id = unit.identity_id
			WHERE pickup.organization_id = run.organization_id
			  AND pickup.public_id = run.pickup_order_public_id
			  AND lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$2
		  )
		  AND EXISTS (
			SELECT 1
			FROM customer_pickup_orders pickup
			JOIN supply_delivery_batches batch ON batch.commerce_order_id = pickup.id
			JOIN supply_delivery_items item ON item.batch_id = batch.id
			WHERE pickup.organization_id = run.organization_id
			  AND pickup.public_id = run.pickup_order_public_id
			  AND item.state='delivered'
			  AND NOT EXISTS (
			    SELECT 1
			    FROM supply_adapter_operations operation
			    WHERE operation.hub_id=$1::uuid
			      AND operation.delivery_item_id=item.id
			      AND operation.operation='import'
			      AND operation.state IN ('succeeded', 'cancelled')
			  )
		  )`, input.HubID, input.WorkspaceID); err != nil {
		return fmt.Errorf("retry hub workspace auto-replenish remainder: %w", err)
	}

	// Close detached push only when this kill cancelled the last unpushed seats.
	if _, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_runs run
		SET state='cancelled',
		    next_attempt_at=NULL,
		    last_error=$3,
		    completed_at=clock_timestamp(),
		    updated_at=clock_timestamp(),
		    run_version=run_version+1
		WHERE run.hub_connection_id=$1::uuid
		  AND run.completed_at IS NULL
		  AND run.procurement_completed_at IS NOT NULL
		  AND run.state IN ('pushing', 'retryable', 'blocked_hub')
		  AND EXISTS (
			SELECT 1
			FROM customer_pickup_orders pickup
			JOIN supply_delivery_batches batch ON batch.commerce_order_id = pickup.id
			JOIN supply_delivery_items item ON item.batch_id = batch.id
			LEFT JOIN supply_units unit ON unit.id = item.supply_unit_id
			LEFT JOIN supply_identities identity ON identity.id = unit.identity_id
			WHERE pickup.organization_id = run.organization_id
			  AND pickup.public_id = run.pickup_order_public_id
			  AND lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$2
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM customer_pickup_orders pickup
			JOIN supply_delivery_batches batch ON batch.commerce_order_id = pickup.id
			JOIN supply_delivery_items item ON item.batch_id = batch.id
			WHERE pickup.organization_id = run.organization_id
			  AND pickup.public_id = run.pickup_order_public_id
			  AND item.state='delivered'
			  AND NOT EXISTS (
			    SELECT 1
			    FROM supply_adapter_operations operation
			    WHERE operation.hub_id=$1::uuid
			      AND operation.delivery_item_id=item.id
			      AND operation.operation='import'
			      AND operation.state IN ('succeeded', 'cancelled')
			  )
		  )`, input.HubID, input.WorkspaceID, input.Reason); err != nil {
		return fmt.Errorf("close hub workspace auto-replenish: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE customer_auto_replenish_settings settings
		SET policy_state=CASE
		      WHEN schedule_remaining_quantity > 0 THEN 'monitoring'
		      ELSE 'cooldown'
		    END,
		    last_trigger_reason='ws_killed',
		    last_error=$2,
		    next_evaluation_at=clock_timestamp() + interval '5 seconds',
		    updated_at=clock_timestamp(),
		    version=version+1
		WHERE settings.organization_id=$1::uuid
		  AND NOT EXISTS (
			SELECT 1 FROM customer_auto_replenish_runs active_run
			WHERE active_run.organization_id = settings.organization_id
			  AND active_run.completed_at IS NULL
		  )`, organizationID, input.Reason); err != nil {
		return fmt.Errorf("unblock auto-replenish after kill: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if strings.EqualFold(input.HubType, "cpa") {
		markCPAWorkspaceKilled(input.WorkspaceID)
	}
	return nil
}

func (repository *CustomerRepository) persistWorkspaceDead(ctx context.Context, input KillHubWorkspaceInput) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	if input.Class == "" {
		input.Class = probeClassWorkspaceDead
	}
	return repository.KillHubWorkspace(ctx, input)
}

func (repository *CustomerRepository) insertKilledPickupSkipOps(ctx context.Context, tx pgx.Tx, organizationID string, input KillHubWorkspaceInput, redacted []byte) error {
	rows, err := tx.Query(ctx, `
		SELECT item.id::text, pickup.public_id
		FROM supply_delivery_items item
		JOIN supply_delivery_batches batch ON batch.id = item.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id
		LEFT JOIN supply_units unit ON unit.id = item.supply_unit_id
		LEFT JOIN supply_identities identity ON identity.id = unit.identity_id
		WHERE pickup.organization_id=$1::uuid
		  AND item.state='delivered'
		  AND lower(COALESCE(NULLIF(item.workspace_id_snapshot, ''), identity.workspace_external_id, ''))=$2
		  AND NOT EXISTS (
			SELECT 1 FROM supply_adapter_operations operation
			WHERE operation.hub_id=$3::uuid
			  AND operation.delivery_item_id = item.id
			  AND operation.operation='import'
			  AND operation.state IN ('succeeded', 'cancelled')
		  )`, organizationID, input.WorkspaceID, input.HubID)
	if err != nil {
		return fmt.Errorf("list leftover hub workspace items: %w", err)
	}
	defer rows.Close()
	type leftover struct {
		itemID, orderPublicID string
	}
	items := make([]leftover, 0, 16)
	for rows.Next() {
		var item leftover
		if err := rows.Scan(&item.itemID, &item.orderPublicID); err != nil {
			return err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	config := CustomerHubAdapterConfig{HubType: input.HubType, InternalID: input.HubID, HubID: input.HubPublicID}
	for _, item := range items {
		key := pickupPushIdempotencyKey(config, item.orderPublicID, item.itemID)
		operationID, err := newSupplyID()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO supply_adapter_operations(
				id, hub_id, delivery_item_id, operation, idempotency_key, request_digest,
				state, attempt, result_redacted, created_at, updated_at
			) VALUES ($1,$2::uuid,$3::uuid,'import',$4,$5,'cancelled',0,$6,$7,$7)
			ON CONFLICT (hub_id, operation, idempotency_key) DO UPDATE SET
				state='cancelled',
				result_redacted=EXCLUDED.result_redacted,
				updated_at=EXCLUDED.updated_at
			WHERE supply_adapter_operations.state NOT IN ('succeeded', 'cancelled')`,
			operationID, input.HubID, item.itemID, key, "ws_killed", redacted, input.Now.UTC()); err != nil {
			return fmt.Errorf("insert killed pickup skip: %w", err)
		}
	}
	return nil
}
