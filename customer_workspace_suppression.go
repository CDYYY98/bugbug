package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	workspaceCleanupLease       = 45 * time.Second
	workspaceCleanupQuietPeriod = workspaceCleanupLease
	workspaceCleanupLimit       = 4
)

var (
	workspaceSuppressionJSONSecretPattern = regexp.MustCompile(`(?i)("(?:api[-_]?key|password|passwd|cookie|[a-z0-9_-]*secret)"\s*:\s*")[^"]*(")`)
	workspaceSuppressionCookiePattern     = regexp.MustCompile(`(?i)((?:set-cookie|cookie)\s*[=:]\s*)[^\r\n]+`)
	workspaceSuppressionSecretPattern     = regexp.MustCompile(`(?i)((?:api[-_]?key|password|passwd|[a-z0-9_-]*secret)\s*[=:]\s*)(?:"[^"]*"|'[^']*'|[^\s,;]+)`)
)

type workspaceSuppressionSource struct {
	HubID                  string
	HubType                string
	OrganizationID         string
	HubPublicID            string
	RemoteReference        string
	ReasonCode             string
	Reason                 string
	RequireCentralEvidence bool
}

func (repository *CustomerRepository) suppressExplicitDisabledWorkspace(
	ctx context.Context,
	target customerHubStatusTarget,
	hubType string,
	signal workspaceDisabledSignal,
	now time.Time,
) (bool, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return false, errors.New("customer repository is not initialized")
	}
	workspaceID, source, ok, err := repository.resolveExplicitDisabledWorkspaceSource(ctx, target, hubType, signal)
	if err != nil || !ok {
		return false, err
	}
	bound, err := repository.workspaceSuppressionSourceBound(ctx, workspaceID, source)
	if err != nil {
		return false, err
	}
	if !bound {
		return false, nil
	}
	return repository.suppressWorkspaceSupply(ctx, workspaceID, source, now.UTC())
}

func (repository *CustomerRepository) resolveExplicitDisabledWorkspaceSource(
	ctx context.Context,
	target customerHubStatusTarget,
	hubType string,
	signal workspaceDisabledSignal,
) (string, workspaceSuppressionSource, bool, error) {
	hubType = strings.ToLower(strings.TrimSpace(hubType))
	workspaceID := normalizeHubWorkspaceID(signal.WorkspaceID)
	if hubType == "cpa" && workspaceID == "" {
		resolved, err := repository.resolveCPAWorkspaceForDisabledReference(ctx, target.ConnectionID, signal.RemoteReference)
		if err != nil {
			return "", workspaceSuppressionSource{}, false, err
		}
		workspaceID = resolved
	}
	if workspaceID == "" {
		// A CPA filename that cannot be mapped back to an exact full workspace is
		// not safe evidence. A short-id match can collide, so fail closed without
		// quarantining an unrelated workspace.
		return "", workspaceSuppressionSource{}, false, nil
	}
	code := strings.TrimSpace(signal.ReasonCode)
	if code != "401" && code != "429" {
		return "", workspaceSuppressionSource{}, false, nil
	}
	source := workspaceSuppressionSource{
		HubID: target.ConnectionID, HubType: hubType, OrganizationID: target.OrganizationID,
		HubPublicID: target.HubID, RemoteReference: signal.RemoteReference,
		ReasonCode: code, Reason: signal.Reason,
	}
	return workspaceID, source, true, nil
}

func (repository *CustomerRepository) resolveCPAWorkspaceForDisabledReference(ctx context.Context, hubID, reference string) (string, error) {
	reference = normalizeCPAAuthFileName(reference)
	if strings.TrimSpace(hubID) == "" || reference == "" {
		return "", nil
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT DISTINCT workspace_id FROM (
			SELECT lower(btrim(warranty.workspace_external_id)) AS workspace_id
			FROM customer_delivery_warranties warranty
			WHERE warranty.hub_id=$1::uuid
			  AND warranty.hub_account_id IS NOT NULL
			  AND lower(btrim(warranty.hub_account_id))=$2
			UNION
			SELECT lower(btrim(COALESCE(NULLIF(item.workspace_id_snapshot,''), identity.workspace_external_id,'')))
			FROM supply_adapter_operations operation
			JOIN supply_delivery_items item ON item.id=operation.delivery_item_id
			LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
			LEFT JOIN supply_identities identity ON identity.id=COALESCE(item.identity_id_snapshot,unit.identity_id)
			WHERE operation.hub_id=$1::uuid
			  AND operation.operation='import'
			  AND operation.state='succeeded'
			  AND operation.external_reference IS NOT NULL
			  AND lower(btrim(operation.external_reference))=$2
		) mapped
		WHERE workspace_id <> ''`, hubID, reference)
	if err != nil {
		return "", fmt.Errorf("resolve CPA disabled workspace: %w", err)
	}
	defer rows.Close()
	workspaceID := ""
	for rows.Next() {
		var candidate string
		if err := rows.Scan(&candidate); err != nil {
			return "", err
		}
		candidate = normalizeHubWorkspaceID(candidate)
		if candidate == "" {
			continue
		}
		if workspaceID != "" && workspaceID != candidate {
			return "", nil
		}
		workspaceID = candidate
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return workspaceID, nil
}

func (repository *CustomerRepository) workspaceSuppressionSourceBound(
	ctx context.Context,
	workspaceID string,
	source workspaceSuppressionSource,
) (bool, error) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	hubType := strings.ToLower(strings.TrimSpace(source.HubType))
	if repository == nil || repository.database == nil || repository.database.pool == nil ||
		workspaceID == "" || strings.TrimSpace(source.HubID) == "" ||
		strings.TrimSpace(source.OrganizationID) == "" || strings.TrimSpace(source.HubPublicID) == "" {
		return false, nil
	}
	if hubType == "sub2api" {
		accountID, err := strconv.ParseInt(strings.TrimSpace(source.RemoteReference), 10, 64)
		if err != nil || accountID <= 0 {
			return false, nil
		}
		var bound bool
		err = repository.database.pool.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM customer_hub_connections hub
				WHERE hub.id=$1::uuid
				  AND hub.organization_id=$2::uuid
				  AND hub.public_id=$3
				  AND hub.hub_type='sub2api'
				  AND (
					EXISTS(
						SELECT 1 FROM customer_delivery_warranties warranty
						WHERE warranty.hub_id=hub.id
						  AND lower(btrim(warranty.workspace_external_id))=$4
						  AND warranty.hub_account_id IS NOT NULL
						  AND lower(btrim(warranty.hub_account_id))=$5::text
					)
					OR EXISTS(
						SELECT 1
						FROM supply_adapter_operations operation
						JOIN supply_delivery_items item ON item.id=operation.delivery_item_id
						LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
						LEFT JOIN supply_identities identity
						  ON identity.id=COALESCE(item.identity_id_snapshot,unit.identity_id)
						WHERE operation.hub_id=hub.id
						  AND operation.operation='import'
						  AND operation.state='succeeded'
						  AND operation.hub_sub2_account_id=$5::bigint
						  AND lower(btrim(COALESCE(NULLIF(item.workspace_id_snapshot,''),identity.workspace_external_id,'')))=$4
					)
				  )
			)`, source.HubID, source.OrganizationID, source.HubPublicID, workspaceID, strconv.FormatInt(accountID, 10)).Scan(&bound)
		if err != nil {
			return false, fmt.Errorf("validate Sub2 workspace suppression source: %w", err)
		}
		return bound, nil
	}
	if hubType != "cpa" {
		return false, nil
	}
	reference := normalizeCPAAuthFileName(source.RemoteReference)
	if reference == "" {
		return false, nil
	}
	var bound bool
	err := repository.database.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM customer_hub_connections hub
			WHERE hub.id=$1::uuid
			  AND hub.organization_id=$2::uuid
			  AND hub.public_id=$3
			  AND hub.hub_type='cpa'
			  AND (
				EXISTS(
					SELECT 1 FROM customer_delivery_warranties warranty
					WHERE warranty.hub_id=hub.id
					  AND lower(btrim(warranty.workspace_external_id))=$4
					  AND warranty.hub_account_id IS NOT NULL
					  AND lower(btrim(warranty.hub_account_id))=$5
				)
				OR EXISTS(
					SELECT 1
					FROM supply_adapter_operations operation
					JOIN supply_delivery_items item ON item.id=operation.delivery_item_id
					LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
					LEFT JOIN supply_identities identity
					  ON identity.id=COALESCE(item.identity_id_snapshot,unit.identity_id)
					WHERE operation.hub_id=hub.id
					  AND operation.operation='import'
					  AND operation.state='succeeded'
					  AND operation.external_reference IS NOT NULL
					  AND lower(btrim(operation.external_reference))=$5
					  AND lower(btrim(COALESCE(NULLIF(item.workspace_id_snapshot,''),identity.workspace_external_id,'')))=$4
				)
			  )
		)`, source.HubID, source.OrganizationID, source.HubPublicID, workspaceID, reference).Scan(&bound)
	if err != nil {
		return false, fmt.Errorf("validate CPA workspace suppression source: %w", err)
	}
	return bound, nil
}

func (repository *CustomerRepository) suppressWorkspaceSupply(
	ctx context.Context,
	workspaceID string,
	source workspaceSuppressionSource,
	now time.Time,
) (bool, error) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	source.HubType = strings.ToLower(strings.TrimSpace(source.HubType))
	if workspaceID == "" || (source.ReasonCode != "401" && source.ReasonCode != "429") ||
		(source.HubType != "sub2api" && source.HubType != "cpa") {
		return false, errors.New("workspace suppression input is invalid")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Product locks always precede workspace locks. This closes the legacy
	// pickup gap where a new workspace could be inserted after candidate
	// enumeration but before unit selection.
	if err := lockWorkspaceSupplyProductsTx(ctx, tx, workspaceID); err != nil {
		return false, err
	}
	if err := lockWorkspaceSuppressionsTx(ctx, tx, []string{workspaceID}); err != nil {
		return false, err
	}
	if source.RequireCentralEvidence {
		confirmed, err := hasRecentOperatorDisabledWorkspaceEvidence(
			ctx, tx, workspaceID, source.ReasonCode, now,
		)
		if err != nil {
			return false, err
		}
		if !confirmed {
			return false, nil
		}
	}

	var priorState, priorReasonCode, priorReason, priorSourceHubID, priorSourceHubType, priorSourceReference string
	var priorGeneration int64
	err = tx.QueryRow(ctx, `
		SELECT state,generation,reason_code,COALESCE(reason,''),COALESCE(source_hub_id::text,''),
		       COALESCE(source_hub_type,''),COALESCE(source_reference,'')
		FROM workspace_supply_suppressions
		WHERE workspace_id=$1
		FOR UPDATE`, workspaceID).Scan(
		&priorState, &priorGeneration, &priorReasonCode, &priorReason, &priorSourceHubID,
		&priorSourceHubType, &priorSourceReference,
	)
	newActivation := errors.Is(err, pgx.ErrNoRows) || priorState == "cleared"
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	generation := priorGeneration
	if generation < 1 {
		generation = 1
	} else if priorState == "cleared" {
		generation++
	}
	cleanupScopeHubID := strings.TrimSpace(source.HubID)
	persistSourceHubID := strings.TrimSpace(source.HubID)
	persistSourceHubType := strings.TrimSpace(source.HubType)
	persistSourceReference := safeWorkspaceSuppressionText(source.RemoteReference)
	persistReason := safeWorkspaceSuppressionText(source.Reason)
	if priorState == "active" && priorSourceHubID != "" &&
		!(priorReasonCode == "401" && source.ReasonCode == "429") {
		// Keep a later signal from another customer organization from widening
		// the remote cleanup scope of an already-active generation. A 401 -> 429
		// upgrade is the only transition that may move the trusted source.
		cleanupScopeHubID = priorSourceHubID
		// Persist the same source identity as the cleanup scope. Keeping only the
		// local variable above is insufficient: a second cross-organization
		// signal would otherwise overwrite source_hub_id, and the following
		// round would trust that new organization as the cleanup owner.
		persistSourceHubID = priorSourceHubID
		persistSourceHubType = priorSourceHubType
		persistSourceReference = priorSourceReference
		persistReason = priorReason
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace_supply_suppressions(
			workspace_id,state,reason_code,reason,source_hub_id,source_hub_type,source_reference,
			generation,detected_at,last_signal_at,updated_at)
		VALUES($1,'active',$2,$3,$4::uuid,$5,$6,$7,$8,$8,$8)
		ON CONFLICT(workspace_id) DO UPDATE SET
			state='active',
			reason_code=CASE
			  WHEN workspace_supply_suppressions.state='active'
			   AND workspace_supply_suppressions.reason_code='429'
			   AND EXCLUDED.reason_code='401'
			  THEN workspace_supply_suppressions.reason_code ELSE EXCLUDED.reason_code END,
			reason=CASE
			  WHEN workspace_supply_suppressions.state='active'
			   AND workspace_supply_suppressions.reason_code='429'
			   AND EXCLUDED.reason_code='401'
			  THEN workspace_supply_suppressions.reason ELSE EXCLUDED.reason END,
			source_hub_id=CASE
			  WHEN workspace_supply_suppressions.state='active'
			   AND workspace_supply_suppressions.reason_code='429'
			   AND EXCLUDED.reason_code='401'
			  THEN workspace_supply_suppressions.source_hub_id ELSE EXCLUDED.source_hub_id END,
			source_hub_type=CASE
			  WHEN workspace_supply_suppressions.state='active'
			   AND workspace_supply_suppressions.reason_code='429'
			   AND EXCLUDED.reason_code='401'
			  THEN workspace_supply_suppressions.source_hub_type ELSE EXCLUDED.source_hub_type END,
			source_reference=CASE
			  WHEN workspace_supply_suppressions.state='active'
			   AND workspace_supply_suppressions.reason_code='429'
			   AND EXCLUDED.reason_code='401'
			  THEN workspace_supply_suppressions.source_reference ELSE EXCLUDED.source_reference END,
			generation=CASE
				WHEN workspace_supply_suppressions.state='cleared' THEN workspace_supply_suppressions.generation+1
				ELSE workspace_supply_suppressions.generation END,
			detected_at=CASE
				WHEN workspace_supply_suppressions.state='cleared' THEN EXCLUDED.detected_at
				ELSE workspace_supply_suppressions.detected_at END,
			last_signal_at=GREATEST(workspace_supply_suppressions.last_signal_at,EXCLUDED.last_signal_at),
			cleared_at=NULL,cleared_by_identity_id=NULL,cleared_fingerprint='',
			updated_at=EXCLUDED.updated_at,version=workspace_supply_suppressions.version+1`,
		workspaceID, source.ReasonCode, persistReason, persistSourceHubID, persistSourceHubType, persistSourceReference, generation, now.UTC()); err != nil {
		return false, fmt.Errorf("persist workspace suppression: %w", err)
	}
	if !newActivation {
		// A later disabled signal means the account reappeared in this Hub after
		// the first cleanup. Requeue the source Hub even when the prior job had
		// succeeded. Clearing the old lease fences an in-flight finisher; DELETE
		// is idempotent and a second exact-workspace scan is safe.
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_hub_cleanup_jobs(
				workspace_id,hub_connection_id,suppression_generation,state,next_attempt_at,
				rerun_requested,created_at,updated_at)
			SELECT $1,hub.id,$3,'queued',$4,FALSE,$4,$4
			FROM customer_hub_connections hub
			WHERE hub.api_key_cipher IS NOT NULL
			  AND length(hub.api_key_cipher)>0
			  AND hub.organization_id=(
				SELECT organization_id FROM customer_hub_connections
				WHERE id=$2::uuid
			  )
			ON CONFLICT(workspace_id,hub_connection_id) DO UPDATE SET
				suppression_generation=EXCLUDED.suppression_generation,
				state=CASE
				  WHEN workspace_hub_cleanup_jobs.state='running'
				   AND workspace_hub_cleanup_jobs.suppression_generation=EXCLUDED.suppression_generation
				  THEN 'running' ELSE 'queued' END,
				rerun_requested=CASE
				  WHEN workspace_hub_cleanup_jobs.state='running'
				   AND workspace_hub_cleanup_jobs.suppression_generation=EXCLUDED.suppression_generation
				  THEN TRUE ELSE FALSE END,
				attempt_count=CASE
				  WHEN workspace_hub_cleanup_jobs.state='running'
				   AND workspace_hub_cleanup_jobs.suppression_generation=EXCLUDED.suppression_generation
				  THEN workspace_hub_cleanup_jobs.attempt_count ELSE 0 END,
				next_attempt_at=CASE
				  WHEN workspace_hub_cleanup_jobs.state='running'
				   AND workspace_hub_cleanup_jobs.suppression_generation=EXCLUDED.suppression_generation
				  THEN workspace_hub_cleanup_jobs.next_attempt_at ELSE EXCLUDED.next_attempt_at END,
				lease_until=CASE
				  WHEN workspace_hub_cleanup_jobs.state='running'
				   AND workspace_hub_cleanup_jobs.suppression_generation=EXCLUDED.suppression_generation
				  THEN workspace_hub_cleanup_jobs.lease_until ELSE NULL END,
				lease_token=CASE
				  WHEN workspace_hub_cleanup_jobs.state='running'
				   AND workspace_hub_cleanup_jobs.suppression_generation=EXCLUDED.suppression_generation
				  THEN workspace_hub_cleanup_jobs.lease_token ELSE NULL END,
				last_error=CASE
				  WHEN workspace_hub_cleanup_jobs.state='running'
				   AND workspace_hub_cleanup_jobs.suppression_generation=EXCLUDED.suppression_generation
				  THEN workspace_hub_cleanup_jobs.last_error ELSE '' END,
				deleted_count=CASE
				  WHEN workspace_hub_cleanup_jobs.state='running'
				   AND workspace_hub_cleanup_jobs.suppression_generation=EXCLUDED.suppression_generation
				  THEN workspace_hub_cleanup_jobs.deleted_count ELSE 0 END,
				updated_at=EXCLUDED.updated_at,completed_at=NULL,
				version=workspace_hub_cleanup_jobs.version+1`,
			workspaceID, cleanupScopeHubID, generation, now.UTC()); err != nil {
			return false, fmt.Errorf("requeue workspace Hub cleanup: %w", err)
		}
		return false, tx.Commit(ctx)
	}

	batchIDs, orderIDs, err := lockWorkspaceSuppressionBatches(ctx, tx, workspaceID)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_identities
		SET workspace_suppression_generation=$2,
		    workspace_suppression_previous_status=CASE
		      WHEN status='quarantined' AND workspace_suppression_previous_status IS NOT NULL
		      THEN workspace_suppression_previous_status ELSE status END,
		    status='quarantined',updated_at=$3,version=version+1
		WHERE lower(btrim(COALESCE(workspace_external_id,'')))=$1
		  AND status IN ('verifying','ready','quarantined')`, workspaceID, generation, now.UTC()); err != nil {
		return false, fmt.Errorf("quarantine workspace identities: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_units unit
		SET workspace_suppression_generation=$2,
		    workspace_suppression_previous_status=CASE
		      WHEN unit.status='quarantined' AND unit.workspace_suppression_previous_status IS NOT NULL
		      THEN unit.workspace_suppression_previous_status ELSE unit.status END,
		    status='quarantined',updated_at=$3,version=unit.version+1
		FROM supply_identities identity
		WHERE identity.id=unit.identity_id
		  AND lower(btrim(COALESCE(identity.workspace_external_id,'')))=$1
		  AND unit.status IN ('verifying','ready','reserved','quarantined')`, workspaceID, generation, now.UTC()); err != nil {
		return false, fmt.Errorf("quarantine workspace units: %w", err)
	}
	if err := cancelWorkspaceSuppressionBatchesTx(ctx, tx, workspaceID, batchIDs, orderIDs, now); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_hub_credential_repush job
		SET state='skipped',verify_state='none',last_error='workspace_suppressed',
		    lease_until=NULL,lease_token=NULL,completed_at=$2,updated_at=$2
		FROM customer_delivery_warranties warranty
		WHERE warranty.id=job.warranty_id
		  AND lower(btrim(warranty.workspace_external_id))=$1
		  AND job.state IN ('queued','applying','retryable','deferred')`,
		workspaceID, now.UTC()); err != nil {
		return false, fmt.Errorf("skip suppressed credential repush: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace_hub_cleanup_jobs(
			workspace_id,hub_connection_id,suppression_generation,state,next_attempt_at,
			rerun_requested,created_at,updated_at)
		SELECT $1,hub.id,$2,'queued',$3,FALSE,$3,$3
		FROM customer_hub_connections hub
		WHERE hub.api_key_cipher IS NOT NULL AND length(hub.api_key_cipher)>0
		  AND hub.organization_id=(
			SELECT organization_id FROM customer_hub_connections
			WHERE id=$4::uuid
		  )
		ON CONFLICT(workspace_id,hub_connection_id) DO UPDATE SET
			suppression_generation=EXCLUDED.suppression_generation,
			state='queued',attempt_count=0,next_attempt_at=EXCLUDED.next_attempt_at,
			lease_until=NULL,lease_token=NULL,last_error='',deleted_count=0,
			updated_at=EXCLUDED.updated_at,completed_at=NULL,
			version=workspace_hub_cleanup_jobs.version+1
		WHERE workspace_hub_cleanup_jobs.suppression_generation<>EXCLUDED.suppression_generation`,
		workspaceID, generation, now.UTC(), cleanupScopeHubID); err != nil {
		return false, fmt.Errorf("enqueue workspace Hub cleanup: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	if allocationPoolEnabled() {
		for _, orderID := range orderIDs {
			if code := repository.allocationProductCodeForOrder(ctx, orderID); code != "" {
				_ = repository.openAllocationWindowForCode(ctx, code, now)
			}
		}
	}
	return true, nil
}

func lockWorkspaceSuppressionBatches(ctx context.Context, tx pgx.Tx, workspaceID string) ([]string, []string, error) {
	rows, err := tx.Query(ctx, `
		SELECT batch.id::text,COALESCE(batch.commerce_order_id::text,'')
		FROM supply_delivery_batches batch
		WHERE batch.state IN ('planned','allocating','rendering','delivering','reserved','preparing','retryable','partial','uncertain')
		  AND EXISTS (
			SELECT 1
			FROM supply_delivery_items item
			LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
			LEFT JOIN supply_identities identity ON identity.id=COALESCE(item.identity_id_snapshot,unit.identity_id)
			WHERE item.batch_id=batch.id
			  AND item.state NOT IN ('delivered','failed','cancelled')
			  AND lower(btrim(COALESCE(NULLIF(item.workspace_id_snapshot,''),identity.workspace_external_id,'')))=$1
		  )
		ORDER BY batch.id
		FOR UPDATE`, workspaceID)
	if err != nil {
		return nil, nil, fmt.Errorf("lock suppressed workspace batches: %w", err)
	}
	defer rows.Close()
	batchIDs := make([]string, 0)
	orderIDs := make([]string, 0)
	seenOrder := map[string]struct{}{}
	for rows.Next() {
		var batchID, orderID string
		if err := rows.Scan(&batchID, &orderID); err != nil {
			return nil, nil, err
		}
		batchIDs = append(batchIDs, batchID)
		if orderID != "" {
			if _, seen := seenOrder[orderID]; !seen {
				seenOrder[orderID] = struct{}{}
				orderIDs = append(orderIDs, orderID)
			}
		}
	}
	return batchIDs, orderIDs, rows.Err()
}

func cancelWorkspaceSuppressionBatchesTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID string,
	batchIDs, orderIDs []string,
	now time.Time,
) error {
	if len(batchIDs) == 0 {
		return nil
	}
	// A mixed wave is cancelled as one atomic unit. Healthy seats return to ready;
	// suppressed seats were changed to quarantined immediately above.
	if _, err := tx.Exec(ctx, `
		WITH releasable AS MATERIALIZED (
			SELECT DISTINCT reserved_unit.id
			FROM supply_delivery_items item
			JOIN supply_units reserved_unit ON reserved_unit.id=item.supply_unit_id
			LEFT JOIN supply_identities identity
			  ON identity.id=COALESCE(item.identity_id_snapshot,reserved_unit.identity_id)
			WHERE item.batch_id=ANY($1::uuid[])
			  AND reserved_unit.status='reserved'
			  AND lower(btrim(COALESCE(NULLIF(item.workspace_id_snapshot,''),identity.workspace_external_id,'')))<>$3
		)
		UPDATE supply_units unit
		SET status='ready',updated_at=$2,version=unit.version+1
		FROM releasable
		WHERE unit.id=releasable.id AND unit.status='reserved'`,
		batchIDs, now.UTC(), workspaceID); err != nil {
		return fmt.Errorf("release healthy mixed-batch units: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_allocations allocation
		SET state='released',released_at=$2,version=allocation.version+1
		FROM supply_delivery_items item
		WHERE item.batch_id=ANY($1::uuid[])
		  AND allocation.delivery_item_id=item.id
		  AND allocation.state='active'`, batchIDs, now.UTC()); err != nil {
		return fmt.Errorf("release suppressed batch allocations: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_adapter_operations operation
		SET state='cancelled',result_redacted=jsonb_build_object('reason','workspace_suppressed'),updated_at=$2
		FROM supply_delivery_items item
		WHERE item.batch_id=ANY($1::uuid[])
		  AND operation.delivery_item_id=item.id
		  AND operation.state IN ('queued','retryable','running','uncertain')`, batchIDs, now.UTC()); err != nil {
		return fmt.Errorf("cancel suppressed adapter operations: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_delivery_items
		SET state='cancelled',updated_at=$2
		WHERE batch_id=ANY($1::uuid[])
		  AND state IN ('planned','allocated','rendered','reserved','prepared','uncertain')`, batchIDs, now.UTC()); err != nil {
		return fmt.Errorf("cancel suppressed delivery items: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE supply_delivery_batches
		SET state='dead',lease_until=NULL,next_attempt_at=NULL,
		    error_code='workspace_suppressed',error_message='workspace disabled by Hub',
		    updated_at=$2,version=version+1
		WHERE id=ANY($1::uuid[])
		  AND state IN ('planned','allocating','rendering','delivering','reserved','preparing','retryable','partial','uncertain')`,
		batchIDs, now.UTC()); err != nil {
		return fmt.Errorf("stop suppressed delivery batches: %w", err)
	}
	if len(orderIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE customer_pickup_orders
			SET state=CASE WHEN delivered_quantity>0 THEN 'partial' ELSE 'waiting_inventory' END,
			    delivery_batch_id=NULL,updated_at=$2
			WHERE id=ANY($1::uuid[])
			  AND state IN ('waiting_inventory','partial','ready')`, orderIDs, now.UTC()); err != nil {
			return fmt.Errorf("restore suppressed order demand: %w", err)
		}
	}
	return nil
}

func safeWorkspaceSuppressionText(value string) string {
	value = safeManualAccountError(strings.TrimSpace(value))
	value = workspaceSuppressionJSONSecretPattern.ReplaceAllString(value, `${1}[REDACTED]${2}`)
	value = workspaceSuppressionCookiePattern.ReplaceAllString(value, `${1}[REDACTED]`)
	value = workspaceSuppressionSecretPattern.ReplaceAllString(value, `${1}[REDACTED]`)
	if len(value) > 500 {
		value = value[:500]
	}
	return value
}

func safeWorkspaceSuppressionError(err error) string {
	if err == nil {
		return ""
	}
	return safeWorkspaceSuppressionText(err.Error())
}

type workspaceHubCleanupJob struct {
	WorkspaceID     string
	HubID           string
	OrganizationID  string
	HubPublicID     string
	HubType         string
	Generation      int64
	LeaseToken      string
	SourceHubID     string
	SourceReference string
}

func (repository *CustomerRepository) ProcessWorkspaceHubCleanupRound(ctx context.Context, now time.Time, limit int, client *http.Client) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || !customerHubLiveAllowed() {
		return 0, nil
	}
	if limit < 1 || limit > 20 {
		limit = workspaceCleanupLimit
	}
	processed := 0
	var failures []error
	for processed < limit && ctx.Err() == nil {
		job, ok, err := repository.claimWorkspaceHubCleanup(ctx, now)
		if err != nil {
			return processed, err
		}
		if !ok {
			break
		}
		deleted, runErr := repository.executeWorkspaceHubCleanup(ctx, job, client)
		if finishErr := repository.finishWorkspaceHubCleanup(ctx, job, deleted, runErr, now); finishErr != nil {
			failures = append(failures, errors.New(safeWorkspaceSuppressionError(finishErr)))
		} else if runErr != nil {
			failures = append(failures, errors.New(safeWorkspaceSuppressionError(runErr)))
		}
		processed++
	}
	if _, restoreErr := repository.restoreEligibleWorkspaceSuppressions(ctx, now.UTC(), 20); restoreErr != nil {
		failures = append(failures, restoreErr)
	}
	return processed, errors.Join(failures...)
}

func (repository *CustomerRepository) claimWorkspaceHubCleanup(ctx context.Context, now time.Time) (workspaceHubCleanupJob, bool, error) {
	token, err := newSupplyID()
	if err != nil {
		return workspaceHubCleanupJob{}, false, err
	}
	var job workspaceHubCleanupJob
	err = repository.database.pool.QueryRow(ctx, `
		WITH candidate AS (
			SELECT cleanup.workspace_id,cleanup.hub_connection_id
			FROM workspace_hub_cleanup_jobs cleanup
			JOIN workspace_supply_suppressions suppression
			  ON suppression.workspace_id=cleanup.workspace_id
			 AND suppression.state='active'
			 AND suppression.generation=cleanup.suppression_generation
			WHERE (
				(cleanup.state IN ('queued','retryable') AND cleanup.next_attempt_at<=$1)
				OR (cleanup.state='running' AND cleanup.lease_until<=$1)
			)
			ORDER BY cleanup.next_attempt_at,cleanup.workspace_id,cleanup.hub_connection_id
			FOR UPDATE OF cleanup, suppression SKIP LOCKED
			LIMIT 1
		), claimed AS (
			UPDATE workspace_hub_cleanup_jobs cleanup
			SET state='running',attempt_count=attempt_count+1,
			    lease_until=$2,lease_token=$3::uuid,rerun_requested=FALSE,
			    updated_at=$1,version=version+1
			FROM candidate
			WHERE cleanup.workspace_id=candidate.workspace_id
			  AND cleanup.hub_connection_id=candidate.hub_connection_id
			RETURNING cleanup.workspace_id,cleanup.hub_connection_id,cleanup.suppression_generation,cleanup.lease_token
		)
		SELECT claimed.workspace_id,claimed.hub_connection_id::text,hub.organization_id::text,
		       hub.public_id,hub.hub_type,claimed.suppression_generation,claimed.lease_token::text,
		       COALESCE(suppression.source_hub_id::text,''),suppression.source_reference
		FROM claimed
		JOIN customer_hub_connections hub ON hub.id=claimed.hub_connection_id
		JOIN workspace_supply_suppressions suppression ON suppression.workspace_id=claimed.workspace_id`,
		now.UTC(), now.UTC().Add(workspaceCleanupLease), token).Scan(
		&job.WorkspaceID, &job.HubID, &job.OrganizationID, &job.HubPublicID, &job.HubType,
		&job.Generation, &job.LeaseToken, &job.SourceHubID, &job.SourceReference,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return workspaceHubCleanupJob{}, false, nil
	}
	if err != nil {
		return workspaceHubCleanupJob{}, false, err
	}
	return job, true, nil
}

func (repository *CustomerRepository) executeWorkspaceHubCleanup(ctx context.Context, job workspaceHubCleanupJob, client *http.Client) (deleted int, err error) {
	workspaceID := normalizeHubWorkspaceID(job.WorkspaceID)
	if strings.TrimSpace(job.HubID) == "" || workspaceID == "" {
		return 0, errors.New("workspace Hub cleanup lease key is incomplete")
	}
	job.WorkspaceID = workspaceID
	run := func(lockCtx context.Context) error {
		var active bool
		if queryErr := repository.database.pool.QueryRow(lockCtx, `
			SELECT EXISTS(
				SELECT 1
				FROM workspace_supply_suppressions
				WHERE workspace_id=$1 AND state='active' AND generation=$2
			)`, job.WorkspaceID, job.Generation).Scan(&active); queryErr != nil {
			return queryErr
		}
		// A newer generation, or a cleared suppression, fences the old cleanup
		// job. Treat it as an idempotent no-op; the current generation owns the
		// next cleanup job and must not be deleted by a stale worker.
		if !active {
			return nil
		}
		deleted, err = repository.executeWorkspaceHubCleanupLocked(lockCtx, job, client)
		return err
	}
	if workspaceLeaseHeld(ctx, job.HubID, job.WorkspaceID) {
		return deleted, run(ctx)
	}
	ownerID := "cleanup:" + strings.TrimSpace(job.LeaseToken)
	if ownerID == "cleanup:" {
		ownerID = "cleanup"
	}
	err = repository.withHubWorkspaceLeases(
		ctx, job.HubID, []string{job.WorkspaceID}, workspaceLeaseOwnerKill, ownerID, run,
	)
	return deleted, err
}

func (repository *CustomerRepository) executeWorkspaceHubCleanupLocked(ctx context.Context, job workspaceHubCleanupJob, client *http.Client) (int, error) {
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, CustomerPrincipal{OrganizationID: job.OrganizationID}, job.HubPublicID)
	if err != nil {
		return 0, err
	}
	adapter, err := NewCustomerHubHTTPAdapter(config, client)
	if err != nil {
		return 0, err
	}
	if config.HubType == "sub2api" {
		return adapter.DeleteSub2WorkspaceAccounts(ctx, job.WorkspaceID)
	}
	names, err := repository.cpaWorkspaceCleanupNames(ctx, adapter, job)
	if err != nil || len(names) == 0 {
		return 0, err
	}
	deleted, err := adapter.DeleteCPAAuthFiles(ctx, names)
	return len(deleted), err
}

func (adapter *CustomerHubHTTPAdapter) DeleteSub2WorkspaceAccounts(ctx context.Context, workspaceID string) (int, error) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return 0, errors.New("workspace_id is required")
	}
	accounts, err := adapter.ListSub2Accounts(ctx)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, account := range accounts {
		candidate := account
		if normalizeHubWorkspaceID(candidate.WorkspaceID) == "" {
			detail, detailErr := adapter.GetSub2Account(ctx, account.ID)
			if isSub2AccountNotFound(detailErr) {
				continue
			}
			if detailErr != nil {
				return deleted, detailErr
			}
			candidate = detail
		}
		if normalizeHubWorkspaceID(candidate.WorkspaceID) != workspaceID {
			continue
		}
		request, err := adapter.newJSONRequest(ctx, http.MethodDelete, sub2HealthPath+"/"+strconv.FormatInt(account.ID, 10), nil)
		if err != nil {
			return deleted, err
		}
		response, body, err := adapter.do(request)
		if err != nil {
			return deleted, ErrSupplyOperationUncertain
		}
		if response.StatusCode == http.StatusNotFound {
			continue
		}
		if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
			return deleted, newCustomerHubManagementError("delete_account", response.StatusCode, body, response.Status)
		}
		if message := sub2ManagementEnvelopeError(body); message != "" {
			return deleted, &CustomerHubManagementError{Operation: "delete_account", StatusCode: response.StatusCode, Message: message}
		}
		deleted++
	}
	return deleted, nil
}

func (repository *CustomerRepository) cpaWorkspaceCleanupNames(ctx context.Context, adapter *CustomerHubHTTPAdapter, job workspaceHubCleanupJob) ([]string, error) {
	rows, err := repository.database.pool.Query(ctx, `
		SELECT DISTINCT filename FROM (
			SELECT lower(btrim(warranty.hub_account_id)) AS filename
			FROM customer_delivery_warranties warranty
			WHERE warranty.hub_id=$1::uuid
			  AND lower(btrim(warranty.workspace_external_id))=$2
			  AND warranty.hub_account_id IS NOT NULL
			UNION
			SELECT lower(btrim(operation.external_reference))
			FROM supply_adapter_operations operation
			JOIN supply_delivery_items item ON item.id=operation.delivery_item_id
			LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
			LEFT JOIN supply_identities identity ON identity.id=COALESCE(item.identity_id_snapshot,unit.identity_id)
			WHERE operation.hub_id=$1::uuid
			  AND operation.external_reference IS NOT NULL
			  AND lower(btrim(COALESCE(NULLIF(item.workspace_id_snapshot,''),identity.workspace_external_id,'')))=$2
		) mapped
		WHERE filename<>''`, job.HubID, job.WorkspaceID)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if job.HubID == job.SourceHubID && strings.EqualFold(job.HubType, "cpa") {
		names = append(names, job.SourceReference)
	}
	// PR #111 intentionally removed the unbounded CPA auth-files list request.
	// Every CPA file this service owns is persisted as a warranty, successful
	// import, or source reference above. Keep cleanup bounded to those exact
	// names and confirm each one through the filtered lookup before deleting it.
	candidates := uniqueCPAAuthFileNames(names)
	if adapter == nil || len(candidates) == 0 {
		return candidates, nil
	}
	present := make([]string, 0, len(candidates))
	for _, name := range candidates {
		ok, lookupErr := adapter.AuthFilePresent(ctx, name)
		if lookupErr != nil {
			return nil, fmt.Errorf("check CPA auth-file %q: %w", name, lookupErr)
		}
		if ok {
			present = append(present, name)
		}
	}
	return present, nil
}

func (repository *CustomerRepository) finishWorkspaceHubCleanup(ctx context.Context, job workspaceHubCleanupJob, deleted int, runErr error, now time.Time) error {
	state := "succeeded"
	next := now.UTC()
	completed := any(now.UTC())
	message := ""
	if runErr != nil {
		state = "retryable"
		completed = nil
		message = safeWorkspaceSuppressionText(runErr.Error())
		var attempts int
		_ = repository.database.pool.QueryRow(ctx, `
			SELECT attempt_count FROM workspace_hub_cleanup_jobs
			WHERE workspace_id=$1 AND hub_connection_id=$2::uuid`, job.WorkspaceID, job.HubID).Scan(&attempts)
		backoff := time.Duration(1<<min(attempts, 8)) * time.Second
		if backoff > 5*time.Minute {
			backoff = 5 * time.Minute
		}
		next = now.UTC().Add(backoff)
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE workspace_hub_cleanup_jobs
		SET state=CASE
		      WHEN $11::boolean AND rerun_requested THEN 'queued'
		      ELSE $4 END,
		    next_attempt_at=CASE
		      WHEN $11::boolean AND rerun_requested THEN $8::timestamptz
		      ELSE $5::timestamptz END,
		    lease_until=NULL,lease_token=NULL,
		    rerun_requested=FALSE,
		    last_error=CASE
		      WHEN $11::boolean AND rerun_requested THEN ''
		      ELSE $6::text END,
		    deleted_count=deleted_count+$7::integer,
		    updated_at=$8::timestamptz,
		    completed_at=CASE
		      WHEN $11::boolean AND rerun_requested THEN NULL
		      ELSE $9::timestamptz END,
		    version=version+1
		WHERE workspace_id=$1 AND hub_connection_id=$2::uuid
		  AND suppression_generation=$3 AND state='running' AND lease_token=$10::uuid`,
		job.WorkspaceID, job.HubID, job.Generation, state, next, message, max(deleted, 0), now.UTC(), completed, job.LeaseToken, runErr == nil)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return errors.New("workspace Hub cleanup lease was lost")
	}
	return nil
}

func (repository *CustomerRepository) maybeRestoreWorkspaceSuppressionAfterHealthyTx(
	ctx context.Context,
	tx pgx.Tx,
	identityID, fingerprint string,
	now time.Time,
) (bool, error) {
	if tx == nil || strings.TrimSpace(identityID) == "" {
		return false, nil
	}
	var workspaceID string
	if err := tx.QueryRow(ctx, `
		SELECT lower(btrim(COALESCE(workspace_external_id,'')))
		FROM supply_identities
		WHERE id=$1::uuid`, identityID).Scan(&workspaceID); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if workspaceID == "" {
		return false, nil
	}
	if err := lockWorkspaceSuppressionsTx(ctx, tx, []string{workspaceID}); err != nil {
		return false, err
	}
	var lockedWorkspaceID string
	if err := tx.QueryRow(ctx, `
		SELECT lower(btrim(COALESCE(workspace_external_id,'')))
		FROM supply_identities
		WHERE id=$1::uuid
		FOR UPDATE`, identityID).Scan(&lockedWorkspaceID); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if lockedWorkspaceID != workspaceID {
		return false, errors.New("supply identity workspace changed during suppression restore")
	}

	var suppressionState, reasonCode string
	var generation int64
	var detectedAt, lastSignalAt time.Time
	err := tx.QueryRow(ctx, `
		SELECT state,reason_code,generation,detected_at,last_signal_at
		FROM workspace_supply_suppressions
		WHERE workspace_id=$1
		FOR UPDATE`, workspaceID).Scan(&suppressionState, &reasonCode, &generation, &detectedAt, &lastSignalAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if generation < 1 {
		return false, nil
	}
	fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	var safe bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM supply_account_health health
			JOIN supply_identities identity ON identity.id=health.identity_id
			WHERE health.identity_id=$1::uuid
			  AND health.state='healthy'
			  AND health.credentials_updated_at IS NOT NULL
			  AND health.last_checked_at IS NOT NULL
			  AND health.credentials_updated_at>$2::timestamptz
			  AND health.last_checked_at>=health.credentials_updated_at
			  AND lower(COALESCE(health.credential_fingerprint,''))=$3::text
			  AND lower(COALESCE(identity.current_fingerprint,''))=$3::text
		)`, identityID, detectedAt.UTC(), fingerprint).Scan(&safe); err != nil {
		return false, err
	}
	if !safe {
		return false, nil
	}
	clearedNow := false
	if suppressionState == "active" {
		if reasonCode != "401" {
			return false, nil
		}
		var cleanupPending bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM workspace_hub_cleanup_jobs
				WHERE workspace_id=$1 AND suppression_generation=$2
				  AND state<>'succeeded'
			)
			OR EXISTS(
				SELECT 1 FROM workspace_hub_cleanup_jobs
				WHERE workspace_id=$1 AND suppression_generation=$2
				  AND state='succeeded'
				  AND completed_at > $3::timestamptz - ($4::bigint * interval '1 millisecond')
			)
			OR $5::timestamptz > $3::timestamptz - ($4::bigint * interval '1 millisecond')`,
			workspaceID, generation, now.UTC(), workspaceCleanupQuietPeriod.Milliseconds(), lastSignalAt).Scan(&cleanupPending); err != nil {
			return false, err
		}
		if cleanupPending {
			return false, nil
		}
		command, err := tx.Exec(ctx, `
			UPDATE workspace_supply_suppressions
			SET state='cleared',cleared_at=$3,cleared_by_identity_id=$2::uuid,
			    cleared_fingerprint=$4,updated_at=$3,version=version+1
			WHERE workspace_id=$1 AND state='active' AND generation=$5 AND reason_code='401'`,
			workspaceID, identityID, now.UTC(), fingerprint, generation)
		if err != nil {
			return false, err
		}
		if command.RowsAffected() != 1 {
			return false, nil
		}
		clearedNow = true
	} else if suppressionState != "cleared" {
		return false, nil
	}

	identityTag, err := tx.Exec(ctx, `
		UPDATE supply_identities
		SET status=CASE
		      WHEN workspace_suppression_previous_status IN ('verifying','ready','quarantined')
		      THEN workspace_suppression_previous_status
		      ELSE 'quarantined'
		    END,
		    workspace_suppression_generation=NULL,
		    workspace_suppression_previous_status=NULL,updated_at=$3,version=version+1
		WHERE id=$1::uuid AND workspace_suppression_generation=$2 AND status='quarantined'`,
		identityID, generation, now.UTC())
	if err != nil {
		return false, err
	}
	unitTag, err := tx.Exec(ctx, `
		UPDATE supply_units
		SET status=CASE
		      WHEN expires_at<=$3 THEN 'expired'
		      WHEN workspace_suppression_previous_status='reserved' THEN 'ready'
		      WHEN workspace_suppression_previous_status IN ('verifying','ready','quarantined')
		      THEN workspace_suppression_previous_status
		      ELSE 'quarantined'
		    END,
		    workspace_suppression_generation=NULL,workspace_suppression_previous_status=NULL,
		    updated_at=$3,version=version+1
		WHERE identity_id=$1::uuid AND workspace_suppression_generation=$2 AND status='quarantined'`,
		identityID, generation, now.UTC())
	if err != nil {
		return false, err
	}
	restored := clearedNow || identityTag.RowsAffected() > 0 || unitTag.RowsAffected() > 0
	if restored && !credentialRepushEnvDisabled() {
		if _, err := repository.enqueueCredentialRepushForUpdatedIdentities(ctx, tx, []credentialRepushIdentity{{
			IdentityID: identityID, Fingerprint: fingerprint,
		}}, "", now.UTC(), false); err != nil {
			return false, err
		}
	}
	return restored, nil
}

func (repository *CustomerRepository) restoreEligibleWorkspaceSuppressions(ctx context.Context, now time.Time, limit int) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, nil
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT identity.id::text,COALESCE(identity.current_fingerprint,'')
		FROM workspace_supply_suppressions suppression
		JOIN supply_identities identity
		  ON lower(btrim(identity.workspace_external_id))=suppression.workspace_id
		JOIN supply_account_health health ON health.identity_id=identity.id
		WHERE suppression.reason_code='401'
		  AND suppression.state IN ('active','cleared')
		  AND identity.workspace_suppression_generation=suppression.generation
		  AND health.state='healthy'
		  AND health.credentials_updated_at IS NOT NULL
		  AND health.last_checked_at>=health.credentials_updated_at
		  AND health.credentials_updated_at>suppression.detected_at
		  AND lower(COALESCE(health.credential_fingerprint,''))=lower(COALESCE(identity.current_fingerprint,''))
		  AND (
		    suppression.state='cleared'
		    OR NOT EXISTS(
		      SELECT 1 FROM workspace_hub_cleanup_jobs cleanup
		      WHERE cleanup.workspace_id=suppression.workspace_id
		        AND cleanup.suppression_generation=suppression.generation
		        AND cleanup.state<>'succeeded'
		    )
		  )
		ORDER BY suppression.detected_at,identity.id
		LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	type candidate struct{ identityID, fingerprint string }
	candidates := make([]candidate, 0, limit)
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.identityID, &item.fingerprint); err != nil {
			rows.Close()
			return 0, err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	restored := 0
	for _, item := range candidates {
		tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return restored, err
		}
		changed, restoreErr := repository.maybeRestoreWorkspaceSuppressionAfterHealthyTx(ctx, tx, item.identityID, item.fingerprint, now.UTC())
		if restoreErr == nil {
			restoreErr = tx.Commit(ctx)
		} else {
			_ = tx.Rollback(context.Background())
		}
		if restoreErr != nil {
			return restored, restoreErr
		}
		if changed {
			restored++
			_ = repository.openAllocationWindowForIdentity(ctx, item.identityID, now)
		}
	}
	return restored, nil
}
