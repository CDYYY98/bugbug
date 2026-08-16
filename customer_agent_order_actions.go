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

func (repository *CustomerRepository) requireAgentOrderLookup(ctx context.Context, principal CustomerPrincipal) error {
	if !agentSystemEnabled() {
		return ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	meta, err := repository.LoadOrganizationAgentPortalMeta(ctx, principal.OrganizationID)
	if err != nil {
		return err
	}
	if !meta.CanLookupAllOrders {
		return ErrAgentOrderLookupForbidden
	}
	return nil
}

func (repository *CustomerRepository) agentOrderOwnerPrincipal(ctx context.Context, publicID string) (CustomerPrincipal, error) {
	var owner CustomerPrincipal
	err := repository.database.pool.QueryRow(ctx, `
		SELECT organization_id::text, requested_by_user_id::text
		FROM customer_pickup_orders
		WHERE public_id=$1`, publicID).Scan(&owner.OrganizationID, &owner.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPrincipal{}, ErrPickupNotFound
	}
	if err != nil {
		return CustomerPrincipal{}, fmt.Errorf("load agent lookup order owner: %w", err)
	}
	return owner, nil
}

func (repository *CustomerRepository) DownloadAgentLookupArtifact(ctx context.Context, principal CustomerPrincipal, publicID, format string, now time.Time) (string, string, []byte, error) {
	if err := repository.requireAgentOrderLookup(ctx, principal); err != nil {
		return "", "", nil, err
	}
	if !validCustomerOrderPublicID(publicID) {
		return "", "", nil, ErrAgentOrderIDInvalid
	}
	normalized, err := normalizePickupDownloadFormat(format)
	if err != nil || normalized != pickupDownloadSub2 {
		return "", "", nil, errors.New("download format must be sub2")
	}
	_ = now
	return repository.loadAgentLookupSub2JSON(ctx, publicID)
}

func (repository *CustomerRepository) loadAgentLookupSub2JSON(ctx context.Context, publicID string) (string, string, []byte, error) {
	var orderID, state, kind string
	var delivered, quantity int
	err := repository.database.pool.QueryRow(ctx, `
		SELECT pickup.id::text, pickup.state, product.fulfillment_kind,
		       COALESCE(pickup.delivered_quantity, 0), pickup.quantity
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id = pickup.product_id
		WHERE pickup.public_id=$1`, publicID).Scan(&orderID, &state, &kind, &delivered, &quantity)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil, ErrPickupNotFound
	}
	if err != nil {
		return "", "", nil, fmt.Errorf("load agent lookup json: %w", err)
	}
	downloadable := state == "completed" || state == "partial" || (state == "cancelled" && delivered > 0)
	if !downloadable {
		return "", "", nil, ErrPickupNotReady
	}
	if kind != supplyFormatSub2 {
		return "", "", nil, ErrPickupPushUnsupported
	}

	rows, err := repository.database.pool.Query(ctx, `
		SELECT take.taken_at, take.artifact_json
		FROM customer_pickup_takes take
		WHERE take.pickup_order_id=$1::uuid
		ORDER BY take.wave_ordinal ASC, take.taken_at ASC`, orderID)
	if err != nil {
		return "", "", nil, fmt.Errorf("load agent lookup takes: %w", err)
	}
	defer rows.Close()

	merged := Sub2Document{Proxies: []any{}}
	var latestTaken time.Time
	for rows.Next() {
		var raw json.RawMessage
		var takenAt time.Time
		if err := rows.Scan(&takenAt, &raw); err != nil {
			return "", "", nil, fmt.Errorf("scan agent lookup take: %w", err)
		}
		doc, _, err := normalizePickupSub2Artifact(raw, takenAt)
		if err != nil {
			continue
		}
		merged.Accounts = append(merged.Accounts, doc.Accounts...)
		latestTaken = takenAt
	}
	if err := rows.Err(); err != nil {
		return "", "", nil, err
	}
	if len(merged.Accounts) == 0 {
		return "", "", nil, ErrPickupArtifact
	}
	if latestTaken.IsZero() {
		latestTaken = time.Now().UTC()
	}
	merged.ExportedAt = latestTaken.UTC().Format(time.RFC3339)
	payload, err := json.Marshal(merged)
	if err != nil {
		return "", "", nil, err
	}
	payload, err = rewriteSub2DocumentAccountType(payload, "oauth")
	if err != nil {
		return "", "", nil, err
	}
	_ = quantity
	return "sub2-" + publicID + ".json", "application/json; charset=utf-8", payload, nil
}

func (repository *CustomerRepository) RefundAgentLookupOrder(ctx context.Context, principal CustomerPrincipal, publicID string, now time.Time) (AgentPickupOrderView, error) {
	if err := repository.requireAgentOrderLookup(ctx, principal); err != nil {
		return AgentPickupOrderView{}, err
	}
	if !validCustomerOrderPublicID(publicID) {
		return AgentPickupOrderView{}, ErrAgentOrderIDInvalid
	}
	var state string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT state FROM customer_pickup_orders WHERE public_id=$1`, publicID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentPickupOrderView{}, ErrPickupNotFound
	}
	if err != nil {
		return AgentPickupOrderView{}, fmt.Errorf("load agent lookup refund state: %w", err)
	}
	if !agentOrderCanRefund(state) {
		return AgentPickupOrderView{}, ErrAgentOrderRefundUnavailable
	}
	owner, err := repository.agentOrderOwnerPrincipal(ctx, publicID)
	if err != nil {
		return AgentPickupOrderView{}, err
	}
	if _, err := repository.CancelPickupOrder(ctx, owner, publicID, now); err != nil {
		return AgentPickupOrderView{}, err
	}
	listed, err := repository.ListAgentPickupOrders(ctx, principal, AgentOrderLookupQuery{OrderID: publicID, Page: 1, PageSize: 1})
	if err != nil {
		return AgentPickupOrderView{}, err
	}
	if len(listed.Orders) != 1 {
		return AgentPickupOrderView{}, ErrPickupNotFound
	}
	return listed.Orders[0], nil
}

func (repository *CustomerRepository) agentDeliveredArtifactPreview(ctx context.Context, pickupInternalID string) (emails []string, hasJSON bool) {
	emails = make([]string, 0)
	if repository == nil || repository.database == nil || repository.database.pool == nil || strings.TrimSpace(pickupInternalID) == "" {
		return emails, false
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT artifact_json
		FROM customer_pickup_takes
		WHERE pickup_order_id=$1::uuid
		ORDER BY wave_ordinal ASC, taken_at ASC`, pickupInternalID)
	if err != nil {
		return emails, false
	}
	defer rows.Close()
	seen := make(map[string]struct{})
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil || len(raw) == 0 {
			continue
		}
		doc, _, err := normalizePickupSub2Artifact(raw, time.Time{})
		if err != nil {
			continue
		}
		hasJSON = true
		for _, account := range doc.Accounts {
			email, err := emailFromSub2Account(account)
			email = strings.TrimSpace(strings.ToLower(email))
			if err != nil || email == "" {
				continue
			}
			if _, exists := seen[email]; exists {
				continue
			}
			seen[email] = struct{}{}
			emails = append(emails, email)
		}
	}
	return emails, hasJSON
}
