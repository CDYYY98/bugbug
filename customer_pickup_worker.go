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
	PublicID  string
	Principal CustomerPrincipal
}

// ProcessAutomaticPickupRound processes the FIFO head of every product queue.
// Inventory shortage blocks only newer orders for the same product; unrelated
// products continue through their own FIFO queues.
func (repository *CustomerRepository) ProcessAutomaticPickupRound(ctx context.Context, now time.Time, limit int) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > pickupFulfillmentBatchLimit {
		limit = pickupFulfillmentBatchLimit
	}

	rows, err := repository.database.pool.Query(ctx, `
		WITH fifo AS (
			SELECT DISTINCT ON (pickup.product_id)
			       pickup.public_id, pickup.organization_id, pickup.requested_by_user_id,
			       pickup.priority_class, pickup.created_at
			FROM customer_pickup_orders AS pickup
			WHERE pickup.state IN ('waiting_inventory', 'partial', 'ready')
			  AND pickup.outstanding_quantity > 0
			ORDER BY pickup.product_id, pickup.priority_class, pickup.created_at, pickup.public_id
		)
		SELECT fifo.public_id,
		       organization.id, organization.public_id, organization.display_name,
		       user_account.id, user_account.login_normalized, user_account.email_normalized,
		       user_account.display_name, user_account.role_code
		FROM fifo
		JOIN customer_organizations AS organization ON organization.id = fifo.organization_id
		JOIN customer_users AS user_account
		  ON user_account.id = fifo.requested_by_user_id
		 AND user_account.organization_id = fifo.organization_id
		ORDER BY fifo.priority_class, fifo.created_at, fifo.public_id
		LIMIT $1`, limit)
	if err != nil {
		return 0, fmt.Errorf("load automatic pickup product FIFO heads: %w", err)
	}
	candidates := make([]automaticPickupCandidate, 0, limit)
	for rows.Next() {
		var candidate automaticPickupCandidate
		principal := &candidate.Principal
		if err := rows.Scan(
			&candidate.PublicID,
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
	for _, candidate := range candidates {
		result, err := repository.TakePickupOrder(ctx, candidate.Principal, candidate.PublicID, now.UTC())
		if errors.Is(err, ErrPickupNotFound) || errors.Is(err, ErrPickupReservationExpired) {
			progressed++
			continue
		}
		if err != nil {
			processErrors = append(processErrors, fmt.Errorf("auto-fulfill pickup %s: %w", candidate.PublicID, err))
			continue
		}
		if result.Status == "completed" || result.Status == "partial" {
			progressed++
		}
	}
	return progressed, errors.Join(processErrors...)
}

func (s *Server) runPickupFulfillmentWorker() {
	if s == nil || s.customers == nil {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(s.workerContext, 20*time.Second)
		defer cancel()
		processed := 0
		for processed < pickupFulfillmentBatchLimit {
			progressed, err := s.customers.ProcessAutomaticPickupRound(ctx, time.Now(), pickupFulfillmentBatchLimit-processed)
			if err != nil {
				log.Printf("automatic pickup fulfillment: %v", err)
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
