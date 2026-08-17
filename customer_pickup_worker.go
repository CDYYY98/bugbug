package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

const (
	pickupFulfillmentScanInterval = 2 * time.Second
	pickupFulfillmentBatchLimit   = 50
)

type automaticPickupCandidate struct {
	PublicID    string
	ProductID   string
	Outstanding int
	Principal   CustomerPrincipal
}

type automaticPickupResult struct {
	progressed bool
	err        error
}

// ProcessAutomaticPickupRound fulfills unpinned pickup demand. When
// CODEXFLOW_ALLOCATION_POOL=1 it fires at most one product share-wave.
// Otherwise it processes a bounded FIFO window using a fixed worker pool.
func (repository *CustomerRepository) ProcessAutomaticPickupRound(ctx context.Context, now time.Time, limit int) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if allocationPoolEnabled() {
		return repository.ProcessAllocationPoolRound(ctx, now)
	}
	if limit < 1 || limit > pickupFulfillmentBatchLimit {
		limit = pickupFulfillmentBatchLimit
	}

	rows, err := repository.database.pool.Query(ctx, `
		WITH fifo AS (
			SELECT pickup.public_id, pickup.product_id, pickup.outstanding_quantity,
			       pickup.organization_id, pickup.requested_by_user_id,
			       pickup.priority_class, pickup.created_at,
			       pickup.reservation_expires_at <= clock_timestamp() AS expired,
			       EXISTS (
			           SELECT 1 FROM supply_delivery_batches batch
			           WHERE batch.commerce_order_id=pickup.id
			             AND (
			                 batch.state='reserved'
			                 OR (batch.state='preparing' AND batch.lease_until < clock_timestamp())
			                 OR (batch.state='retryable' AND batch.next_attempt_at <= clock_timestamp())
			             )
			       ) AS has_due_batch,
			       EXISTS (
			           SELECT 1
			           FROM supply_units unit
			           JOIN supply_identities identity ON identity.id=unit.identity_id
			           WHERE unit.capability_code=product.code
			             AND unit.status='ready'
			             AND unit.expires_at >= clock_timestamp()+interval '10 minutes'
			             AND identity.status='ready'
			             AND COALESCE(identity.workspace_external_id,'') <> ''
			             AND NOT EXISTS (
			                 SELECT 1
			                 FROM workspace_supply_suppressions suppression
			                 WHERE suppression.workspace_id=lower(btrim(identity.workspace_external_id))
			                   AND suppression.state='active'
			             )
			             AND (
			                 pickup.expiry_bucket_start IS NULL
			                 OR (
			                     unit.expires_at >= pickup.expiry_bucket_start
			                     AND unit.expires_at < pickup.expiry_bucket_start+interval '10 minutes'
			                 )
			             )
			             AND EXISTS (
			                 SELECT 1 FROM supply_credential_revisions credential
			                 WHERE credential.identity_id=unit.identity_id
			                   AND credential.kind='session'
			                   AND credential.revoked_at IS NULL
			                   AND (
			                       credential.secret_ref LIKE 'redis:sub2:workspace:%'
			                       OR credential.secret_ref LIKE 'redis:sub2:v1:%'
			                   )
			             )
			       ) AS has_sellable_inventory,
			       row_number() OVER (
			           PARTITION BY pickup.product_id
			           ORDER BY pickup.priority_class, pickup.created_at, pickup.public_id
			       ) AS product_ordinal
			FROM customer_pickup_orders AS pickup
			JOIN customer_products AS product ON product.id=pickup.product_id
			WHERE pickup.state IN ('waiting_inventory', 'partial', 'ready')
			  AND pickup.outstanding_quantity > 0
		)
		SELECT fifo.public_id, fifo.product_id, fifo.outstanding_quantity,
		       organization.id, organization.public_id, organization.display_name,
		       user_account.id, user_account.login_normalized, user_account.email_normalized,
		       user_account.display_name, user_account.role_code
		FROM fifo
		JOIN customer_organizations AS organization ON organization.id = fifo.organization_id
		JOIN customer_users AS user_account
		  ON user_account.id = fifo.requested_by_user_id
		 AND user_account.organization_id = fifo.organization_id
		WHERE fifo.product_ordinal <= $2
		ORDER BY fifo.product_ordinal, fifo.expired DESC, fifo.has_due_batch DESC,
		         fifo.has_sellable_inventory DESC, fifo.priority_class, fifo.created_at, fifo.public_id
		LIMIT $1`, limit, repository.parallelDeliveryRuntime().cfg.WorkerCount)
	if err != nil {
		return 0, fmt.Errorf("load automatic pickup product FIFO heads: %w", err)
	}
	candidates := make([]automaticPickupCandidate, 0, limit)
	for rows.Next() {
		var candidate automaticPickupCandidate
		principal := &candidate.Principal
		if err := rows.Scan(
			&candidate.PublicID, &candidate.ProductID, &candidate.Outstanding,
			&principal.OrganizationID, &principal.OrganizationPublic, &principal.OrganizationName,
			&principal.UserID, &principal.Account, &principal.Email, &principal.DisplayName, &principal.Role,
		); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan automatic pickup candidate: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	progressed := 0
	var processErrors []error
	if len(candidates) == 0 {
		return progressed, nil
	}
	if !repository.parallelDeliveryEnabled() {
		seenProducts := make(map[string]struct{}, len(candidates))
		for _, candidate := range candidates {
			if _, exists := seenProducts[candidate.ProductID]; exists {
				continue
			}
			seenProducts[candidate.ProductID] = struct{}{}
			result, takeErr := repository.TakePickupOrder(ctx, candidate.Principal, candidate.PublicID, now.UTC())
			if errors.Is(takeErr, ErrPickupNotFound) || errors.Is(takeErr, ErrPickupReservationExpired) ||
				(takeErr == nil && (result.Status == "completed" || result.Status == "partial")) {
				progressed++
			} else if takeErr != nil {
				processErrors = append(processErrors, fmt.Errorf("auto-fulfill pickup %s: %w", candidate.PublicID, takeErr))
			}
		}
		return progressed, errors.Join(processErrors...)
	}

	type reservedJob struct {
		batch   parallelDeliveryBatch
		release func()
	}
	runtime := repository.parallelDeliveryRuntime()
	blockedProducts := make(map[string]struct{}, len(candidates))
	reserved := make([]reservedJob, 0, len(candidates))
	var reservedWeight int64
	for _, candidate := range candidates {
		if _, blocked := blockedProducts[candidate.ProductID]; blocked {
			continue
		}
		weight := cappedParallelDeliveryWeight(candidate.Outstanding, runtime.cfg.AdmissionMaxWeight)
		if reservedWeight+weight > runtime.cfg.AdmissionMaxWeight {
			continue
		}
		release, acquireErr := runtime.acquire(ctx, candidate.Outstanding)
		if acquireErr != nil {
			processErrors = append(processErrors, acquireErr)
			break
		}
		batch, completed, reserveErr := repository.reserveParallelDelivery(ctx, candidate.Principal, candidate.PublicID, now.UTC())
		if reserveErr != nil {
			release()
			switch {
			case errors.Is(reserveErr, ErrPickupNotFound):
				progressed++
			case errors.Is(reserveErr, ErrPickupReservationExpired):
				_, _ = repository.CancelPickupOrder(ctx, candidate.Principal, candidate.PublicID, now.UTC())
				progressed++
			case errors.Is(reserveErr, ErrPickupNotReady):
				blockedProducts[candidate.ProductID] = struct{}{}
			default:
				processErrors = append(processErrors, fmt.Errorf("reserve automatic pickup %s: %w", candidate.PublicID, reserveErr))
			}
			continue
		}
		if completed {
			release()
			progressed++
			continue
		}
		if batch.Requested < batch.Outstanding {
			blockedProducts[candidate.ProductID] = struct{}{}
		}
		reservedWeight += weight
		reserved = append(reserved, reservedJob{batch: batch, release: release})
	}
	if len(reserved) == 0 {
		return progressed, errors.Join(processErrors...)
	}
	workerCount := min(len(reserved), runtime.cfg.WorkerCount)
	jobs := make(chan reservedJob)
	results := make(chan automaticPickupResult, len(reserved))
	for range workerCount {
		go func() {
			for job := range jobs {
				result, takeErr := repository.finishReservedParallelDelivery(ctx, job.batch, now.UTC())
				job.release()
				progress := takeErr == nil && (result.Status == "completed" || result.Status == "partial")
				if takeErr != nil {
					takeErr = fmt.Errorf("auto-fulfill pickup %s: %w", job.batch.PublicOrderID, takeErr)
				}
				results <- automaticPickupResult{progressed: progress, err: takeErr}
			}
		}()
	}
	for _, job := range reserved {
		jobs <- job
	}
	close(jobs)
	for range reserved {
		result := <-results
		if result.progressed {
			progressed++
		}
		if result.err != nil {
			processErrors = append(processErrors, result.err)
		}
	}
	return progressed, errors.Join(processErrors...)
}

func (s *Server) runPickupFulfillmentWorker() {
	if s == nil || s.workers() == nil {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(s.workerContext, 20*time.Second)
		defer cancel()
		processed := 0
		for processed < pickupFulfillmentBatchLimit {
			recovered, recoveryErr := s.workers().RecoverParallelDeliveries(ctx, time.Now(), pickupFulfillmentBatchLimit-processed)
			if recoveryErr != nil {
				log.Printf("parallel pickup recovery: %v", recoveryErr)
			}
			processed += recovered
			if processed >= pickupFulfillmentBatchLimit {
				return
			}
			progressed, err := s.workers().ProcessAutomaticPickupRound(ctx, time.Now(), pickupFulfillmentBatchLimit-processed)
			if err != nil {
				log.Printf("automatic pickup fulfillment: %v", err)
				return
			}
			if allocationPoolEnabled() {
				// Recover first, then fire at most one product wave per tick.
				// Assigned batches finish on later RecoverParallelDeliveries.
				return
			}
			if progressed == 0 {
				return
			}
			processed += progressed
		}
	}

	run()
	ticker := time.NewTicker(pickupFulfillmentScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.workerContext.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
