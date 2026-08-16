package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

func runOpsCPAProbe(ctx context.Context, repository *CustomerRepository, hubPublicID string) error {
	if repository == nil {
		return fmt.Errorf("repository is required")
	}
	hubPublicID = strings.TrimSpace(hubPublicID)
	if hubPublicID == "" {
		return fmt.Errorf("hub id is required")
	}
	var orgID, userID string
	var login, email, display, role, orgPublic, orgName string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT organization.id::text, organization.public_id, organization.display_name,
		       user_account.id::text, user_account.login_normalized, user_account.email_normalized,
		       user_account.display_name, user_account.role_code
		FROM customer_hub_connections hub
		JOIN customer_organizations organization ON organization.id = hub.organization_id
		JOIN LATERAL (
			SELECT * FROM customer_users
			WHERE organization_id = organization.id AND status = 'active'
			ORDER BY created_at, id LIMIT 1
		) user_account ON TRUE
		WHERE hub.public_id = $1`, hubPublicID).Scan(
		&orgID, &orgPublic, &orgName, &userID, &login, &email, &display, &role,
	)
	if err != nil {
		return fmt.Errorf("load hub principal: %w", err)
	}
	principal := CustomerPrincipal{
		OrganizationID: orgID, OrganizationPublic: orgPublic, OrganizationName: orgName,
		UserID: userID, Account: login, Email: email, DisplayName: display, Role: role,
	}
	config, err := repository.LoadCustomerHubAdapterConfig(ctx, principal, hubPublicID)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(config.BaseURL, "/")+cpaAuthFileByNamePath(cpaAuthFileProbeName), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+config.APIKey)
	req.Header.Set("X-Management-Key", config.APIKey)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cpa probe request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	log.Printf("ops_cpa_probe hub=%s status=%d body_len=%d", hubPublicID, resp.StatusCode, len(body))
	if resp.StatusCode >= 500 || resp.StatusCode == 0 {
		return fmt.Errorf("cpa probe unhealthy status=%d", resp.StatusCode)
	}
	return nil
}

func runOpsRepushPickup(ctx context.Context, repository *CustomerRepository, orderPublicID, hubPublicID string) error {
	if repository == nil {
		return fmt.Errorf("repository is required")
	}
	orderPublicID = strings.TrimSpace(orderPublicID)
	hubPublicID = strings.TrimSpace(hubPublicID)
	if orderPublicID == "" || hubPublicID == "" {
		return fmt.Errorf("order id and hub id are required")
	}
	var orgID, userID string
	var login, email, display, role, orgPublic, orgName string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT organization.id::text, organization.public_id, organization.display_name,
		       user_account.id::text, user_account.login_normalized, user_account.email_normalized,
		       user_account.display_name, user_account.role_code
		FROM customer_pickup_orders pickup
		JOIN customer_organizations organization ON organization.id = pickup.organization_id
		JOIN LATERAL (
			SELECT * FROM customer_users
			WHERE organization_id = organization.id AND status = 'active'
			ORDER BY created_at, id LIMIT 1
		) user_account ON TRUE
		WHERE pickup.public_id = $1`, orderPublicID).Scan(
		&orgID, &orgPublic, &orgName, &userID, &login, &email, &display, &role,
	)
	if err != nil {
		return fmt.Errorf("load order principal: %w", err)
	}
	principal := CustomerPrincipal{
		OrganizationID: orgID, OrganizationPublic: orgPublic, OrganizationName: orgName,
		UserID: userID, Account: login, Email: email, DisplayName: display, Role: role,
	}
	result, err := repository.EnqueuePickupPushJob(ctx, principal, orderPublicID, hubPublicID, "ops", time.Now().UTC())
	if err != nil {
		return err
	}
	log.Printf("ops_repush_pickup enqueued order=%s hub=%s state=%s job_state=%s total=%d message=%s",
		result.OrderID, result.HubID, result.State, result.JobState, result.Total, result.Message)
	for wave := 0; wave < 32; wave++ {
		processed, procErr := repository.ProcessPickupPushRound(ctx, time.Now().UTC(), nil)
		if procErr != nil {
			return procErr
		}
		pending, pendingErr := repository.countUnpushedDeliveredForHub(ctx, principal, orderPublicID, hubPublicID)
		if pendingErr != nil {
			return pendingErr
		}
		if pending == 0 {
			log.Printf("ops_repush_pickup drained order=%s hub=%s waves=%d", orderPublicID, hubPublicID, wave+1)
			return nil
		}
		if processed == 0 {
			time.Sleep(2 * time.Second)
		}
	}
	return fmt.Errorf("ops repush still has unpushed seats after bounded waves")
}
