package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	customerRecoveryDefaultLimit    = 50
	customerRecoveryMaxLimit        = 100
	customerRecoveryTicketTTL       = time.Hour
	customerRecoveryReplayTTL       = 10 * time.Minute
	customerRecoveryMaxTickets      = 3
	customerRecoveryLockTimeout     = 5 * time.Second
	customerRecoveryRollbackTimeout = 5 * time.Second
)

var (
	ErrCustomerRecoveryNotFound            = errors.New("customer recovery was not found")
	ErrCustomerRecoveryCursor              = errors.New("customer recovery cursor is invalid")
	ErrCustomerRecoveryState               = errors.New("customer recovery state is invalid")
	ErrCustomerRecoveryNotClaimable        = errors.New("customer recovery is not claimable")
	ErrCustomerRecoveryAlreadyClaimed      = errors.New("customer recovery was already claimed")
	ErrCustomerRecoverySuperseded          = errors.New("customer recovery credential was superseded")
	ErrCustomerRecoveryExpired             = errors.New("customer recovery entitlement expired")
	ErrCustomerRecoveryTicket              = errors.New("customer recovery ticket is invalid")
	ErrCustomerRecoveryTicketExpired       = errors.New("customer recovery ticket expired")
	ErrCustomerRecoveryIdempotency         = errors.New("customer recovery idempotency key is invalid")
	ErrCustomerRecoveryIdempotencyConflict = errors.New("customer recovery idempotency key conflicts with another claim")
	ErrCustomerRecoveryPayload             = errors.New("customer recovery payload is invalid")
	ErrCustomerRecoveryUnavailable         = errors.New("customer recovery payload is unavailable")
)

type CustomerCredentialRecovery struct {
	RecoveryID        string     `json:"recovery_id"`
	OrderID           string     `json:"order_id"`
	WorkspaceID       string     `json:"workspace_id"`
	Product           string     `json:"product"`
	ItemOrdinal       int        `json:"item_ordinal"`
	DeliveryStatus    string     `json:"delivery_status"`
	CredentialVersion *int64     `json:"credential_version,omitempty"`
	DetectedAt        time.Time  `json:"detected_at"`
	ClaimableAt       *time.Time `json:"claimable_at,omitempty"`
	ClaimedAt         *time.Time `json:"claimed_at,omitempty"`
	RecoveryExpiresAt time.Time  `json:"recovery_expires_at"`
	ClaimURL          string     `json:"claim_url,omitempty"`
	ClaimTicket       string     `json:"claim_ticket,omitempty"`
	ClaimExpiresAt    *time.Time `json:"claim_expires_at,omitempty"`

	internalID        string
	credentialVersion int64
	rowVersion        int64
}

type CustomerCredentialRecoveryPage struct {
	Recoveries   []CustomerCredentialRecovery `json:"recoveries"`
	NextBeforeID *string                      `json:"next_before_id"`
	Limit        int                          `json:"limit"`
}

type CustomerCredentialRecoveryClaim struct {
	RecoveryID        string
	CredentialVersion int64
	Filename          string
	Payload           []byte
	ContentSHA256     string
}

type credentialRecoveryDelivery struct {
	DeliveryItemID    string
	PickupOrderID     string
	OrganizationID    string
	IdentityID        string
	WorkspaceID       string
	Email             string
	RecoveryExpiresAt time.Time
	ActiveRevisionID  string
	ActiveFingerprint string
}

func validCustomerRecoveryFingerprint(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') {
			continue
		}
		return false
	}
	return true
}

func newCustomerRecoveryPublicID() (string, error) {
	token, err := newCustomerSessionToken()
	if err != nil {
		return "", err
	}
	return "rec_" + strings.ToLower(token[:20]), nil
}

func newCustomerRecoveryTicket() (string, error) {
	token, err := newCustomerSessionToken()
	if err != nil {
		return "", err
	}
	return "rct_" + token, nil
}

func normalizeCustomerRecoveryState(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "repairing", "claimable", "claimed", "manual_review", "expired":
		return value, nil
	default:
		return "", ErrCustomerRecoveryState
	}
}

func normalizeCustomerRecoveryLimit(limit int) int {
	if limit < 1 {
		return customerRecoveryDefaultLimit
	}
	if limit > customerRecoveryMaxLimit {
		return customerRecoveryMaxLimit
	}
	return limit
}

func loadCredentialRecoveryDeliveryTx(
	ctx context.Context,
	tx pgx.Tx,
	deliveryItemID string,
	now time.Time,
) (credentialRecoveryDelivery, error) {
	var item credentialRecoveryDelivery
	err := tx.QueryRow(ctx, `
		SELECT delivery.id::text, pickup.id::text, pickup.organization_id::text,
		       COALESCE(delivery.identity_id_snapshot, unit.identity_id)::text,
		       COALESCE(NULLIF(delivery.workspace_id_snapshot,''), identity.workspace_external_id, ''),
		       COALESCE(NULLIF(delivery.email_snapshot,''), identity.canonical_email_normalized, ''),
		       COALESCE(delivery.expires_at_snapshot, unit.expires_at),
		       COALESCE(active.id::text, ''), COALESCE(active.fingerprint, '')
		FROM supply_delivery_items delivery
		JOIN supply_delivery_batches batch ON batch.id=delivery.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		JOIN supply_units unit ON unit.id=delivery.supply_unit_id
		JOIN supply_identities identity ON identity.id=COALESCE(delivery.identity_id_snapshot, unit.identity_id)
		LEFT JOIN LATERAL (
			SELECT revision.id, revision.fingerprint
			FROM supply_credential_revisions revision
			WHERE revision.identity_id=COALESCE(delivery.identity_id_snapshot, unit.identity_id)
			  AND revision.kind='session'
			  AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC, revision.created_at DESC, revision.id DESC
			LIMIT 1
		) active ON TRUE
		WHERE delivery.id=$1::uuid
		  AND delivery.state='delivered'
		  AND COALESCE(delivery.expires_at_snapshot, unit.expires_at)>$2
		FOR UPDATE OF delivery`, strings.TrimSpace(deliveryItemID), now.UTC()).Scan(
		&item.DeliveryItemID, &item.PickupOrderID, &item.OrganizationID, &item.IdentityID,
		&item.WorkspaceID, &item.Email, &item.RecoveryExpiresAt,
		&item.ActiveRevisionID, &item.ActiveFingerprint,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return credentialRecoveryDelivery{}, ErrCustomerRecoveryNotFound
	}
	if err != nil {
		return credentialRecoveryDelivery{}, fmt.Errorf("load recovery delivery item: %w", err)
	}
	item.WorkspaceID = strings.TrimSpace(item.WorkspaceID)
	item.Email = normalizedEmail(item.Email)
	item.ActiveFingerprint = strings.ToLower(strings.TrimSpace(item.ActiveFingerprint))
	if item.WorkspaceID == "" || item.Email == "" || item.ActiveRevisionID == "" ||
		!validCustomerRecoveryFingerprint(item.ActiveFingerprint) {
		return credentialRecoveryDelivery{}, ErrCustomerRecoveryPayload
	}
	return item, nil
}

func upsertCredentialRecoveryForDeliveryItemTx(
	ctx context.Context,
	tx pgx.Tx,
	deliveryItemID, sourceFingerprint string,
	now time.Time,
) error {
	if tx == nil {
		return errors.New("customer recovery transaction is unavailable")
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
		"customer-credential-recovery:"+strings.TrimSpace(deliveryItemID)); err != nil {
		return fmt.Errorf("lock customer credential recovery: %w", err)
	}
	item, err := loadCredentialRecoveryDeliveryTx(ctx, tx, deliveryItemID, now)
	if errors.Is(err, ErrCustomerRecoveryNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	sourceFingerprint = strings.ToLower(strings.TrimSpace(sourceFingerprint))
	if sourceFingerprint == "" {
		sourceFingerprint = item.ActiveFingerprint
	}
	if !validCustomerRecoveryFingerprint(sourceFingerprint) {
		return ErrCustomerRecoveryPayload
	}
	if !strings.EqualFold(sourceFingerprint, item.ActiveFingerprint) {
		return ErrCustomerRecoverySuperseded
	}

	var activeID, activeSource string
	err = tx.QueryRow(ctx, `
		SELECT id::text, source_credential_fingerprint
		FROM customer_delivery_recoveries
		WHERE delivery_item_id=$1::uuid
		  AND state IN ('repairing','claimable')
		ORDER BY detected_at DESC, id DESC
		LIMIT 1
		FOR UPDATE`, item.DeliveryItemID).Scan(&activeID, &activeSource)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("lock active customer recovery: %w", err)
	}
	if err == nil {
		if strings.EqualFold(activeSource, sourceFingerprint) {
			return nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE customer_delivery_recoveries
			SET state='superseded', updated_at=$2, version=version+1
			WHERE id=$1::uuid`, activeID, now.UTC()); err != nil {
			return fmt.Errorf("supersede prior customer recovery: %w", err)
		}
	}

	var credentialVersion int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(credential_version), 1)+1
		FROM customer_delivery_recoveries
		WHERE delivery_item_id=$1::uuid`, item.DeliveryItemID).Scan(&credentialVersion); err != nil {
		return fmt.Errorf("allocate customer recovery credential version: %w", err)
	}
	id, err := newSupplyID()
	if err != nil {
		return err
	}
	publicID, err := newCustomerRecoveryPublicID()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_delivery_recoveries(
			id, public_id, organization_id, pickup_order_id, delivery_item_id, identity_id,
			workspace_external_id, email_normalized,
			source_revision_id, source_credential_fingerprint, credential_version, state,
			recovery_expires_at, detected_at, created_at, updated_at)
		VALUES ($1,$2,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7,$8,$9::uuid,$10,$11,'repairing',$12,$13,$13,$13)`,
		id, publicID, item.OrganizationID, item.PickupOrderID, item.DeliveryItemID, item.IdentityID,
		item.WorkspaceID, item.Email, item.ActiveRevisionID, sourceFingerprint, credentialVersion,
		item.RecoveryExpiresAt.UTC(), now.UTC()); err != nil {
		return fmt.Errorf("create customer credential recovery: %w", err)
	}
	return nil
}

func upsertCredentialRecoveriesForIdentityTx(
	ctx context.Context,
	tx pgx.Tx,
	identityID, sourceFingerprint string,
	now time.Time,
) error {
	rows, err := tx.Query(ctx, `
		SELECT delivery.id::text
		FROM supply_delivery_items delivery
		JOIN supply_delivery_batches batch ON batch.id=delivery.batch_id
		JOIN customer_pickup_orders pickup ON pickup.id=batch.commerce_order_id
		JOIN supply_units unit ON unit.id=delivery.supply_unit_id
		WHERE COALESCE(delivery.identity_id_snapshot, unit.identity_id)=$1::uuid
		  AND delivery.state='delivered'
		  AND COALESCE(delivery.expires_at_snapshot, unit.expires_at)>$2
		ORDER BY delivery.id`, strings.TrimSpace(identityID), now.UTC())
	if err != nil {
		return fmt.Errorf("list delivered items for customer recovery: %w", err)
	}
	itemIDs := make([]string, 0)
	for rows.Next() {
		var itemID string
		if err := rows.Scan(&itemID); err != nil {
			rows.Close()
			return err
		}
		itemIDs = append(itemIDs, itemID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, itemID := range itemIDs {
		if err := upsertCredentialRecoveryForDeliveryItemTx(ctx, tx, itemID, sourceFingerprint, now); err != nil {
			return err
		}
	}
	return nil
}

func attachCredentialRecoveryTargetForDeliveryItemTx(
	ctx context.Context,
	tx pgx.Tx,
	deliveryItemID, sourceFingerprint, targetRevisionID, targetFingerprint string,
	now time.Time,
) error {
	sourceFingerprint = strings.ToLower(strings.TrimSpace(sourceFingerprint))
	targetFingerprint = strings.ToLower(strings.TrimSpace(targetFingerprint))
	if !validCustomerRecoveryFingerprint(sourceFingerprint) || !validCustomerRecoveryFingerprint(targetFingerprint) || strings.TrimSpace(targetRevisionID) == "" {
		return ErrCustomerRecoveryPayload
	}
	_, err := tx.Exec(ctx, `
		UPDATE customer_delivery_recoveries
		SET target_revision_id=$3::uuid,
		    target_credential_fingerprint=$4,
		    updated_at=$5,
		    version=version+1
		WHERE delivery_item_id=$1::uuid
		  AND source_credential_fingerprint=$2
		  AND EXISTS (
		      SELECT 1
		      FROM supply_credential_revisions target
		      WHERE target.id=$3::uuid
		        AND target.identity_id=customer_delivery_recoveries.identity_id
		        AND target.kind='session'
		        AND target.fingerprint=$4
		  )
		  AND state='repairing'
		  AND recovery_expires_at>$5
		  AND (target_credential_fingerprint IS NULL OR target_credential_fingerprint=$4)`,
		deliveryItemID, sourceFingerprint, targetRevisionID, targetFingerprint, now.UTC())
	if err != nil {
		return fmt.Errorf("attach customer recovery target: %w", err)
	}
	return nil
}

func attachCredentialRecoveryTargetsForIdentityTx(
	ctx context.Context,
	tx pgx.Tx,
	identityID, sourceFingerprint, targetRevisionID, targetFingerprint string,
	now time.Time,
) error {
	sourceFingerprint = strings.ToLower(strings.TrimSpace(sourceFingerprint))
	targetFingerprint = strings.ToLower(strings.TrimSpace(targetFingerprint))
	if !validCustomerRecoveryFingerprint(sourceFingerprint) || !validCustomerRecoveryFingerprint(targetFingerprint) || strings.TrimSpace(targetRevisionID) == "" {
		return ErrCustomerRecoveryPayload
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_delivery_recoveries
		SET target_revision_id=$3::uuid,
		    target_credential_fingerprint=$4,
		    updated_at=$5,
		    version=version+1
		WHERE identity_id=$1::uuid
		  AND source_credential_fingerprint=$2
		  AND EXISTS (
		      SELECT 1
		      FROM supply_credential_revisions revision
		      WHERE revision.id=$3::uuid
		        AND revision.identity_id=$1::uuid
		        AND revision.kind='session'
		        AND revision.fingerprint=$4
		  )
		  AND state='repairing'
		  AND recovery_expires_at>$5
		  AND (target_credential_fingerprint IS NULL OR target_credential_fingerprint=$4)`,
		identityID, sourceFingerprint, targetRevisionID, targetFingerprint, now.UTC()); err != nil {
		return fmt.Errorf("attach customer recovery targets: %w", err)
	}
	return nil
}

func verifyCredentialRecoveryForDeliveryItemTx(
	ctx context.Context,
	tx pgx.Tx,
	deliveryItemID, currentFingerprint string,
	now time.Time,
) error {
	currentFingerprint = strings.ToLower(strings.TrimSpace(currentFingerprint))
	if !validCustomerRecoveryFingerprint(currentFingerprint) {
		return ErrCustomerRecoveryPayload
	}
	var recoveryID, sourceFingerprint, targetFingerprint string
	var activeRevisionID, activeFingerprint string
	var expiresAt time.Time
	err := tx.QueryRow(ctx, `
		SELECT recovery.id::text, recovery.source_credential_fingerprint,
		       COALESCE(recovery.target_credential_fingerprint,''), recovery.recovery_expires_at,
		       COALESCE(active.id::text,''), COALESCE(active.fingerprint,'')
		FROM customer_delivery_recoveries recovery
		LEFT JOIN LATERAL (
			SELECT revision.id, revision.fingerprint
			FROM supply_credential_revisions revision
			WHERE revision.identity_id=recovery.identity_id
			  AND revision.kind='session' AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC, revision.created_at DESC, revision.id DESC
			LIMIT 1
		) active ON TRUE
		WHERE recovery.delivery_item_id=$1::uuid AND recovery.state='repairing'
		ORDER BY recovery.detected_at DESC, recovery.id DESC
		LIMIT 1
		FOR UPDATE OF recovery`, deliveryItemID).Scan(
		&recoveryID, &sourceFingerprint, &targetFingerprint, &expiresAt,
		&activeRevisionID, &activeFingerprint,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load repairing customer recovery: %w", err)
	}
	if !expiresAt.After(now.UTC()) {
		_, err = tx.Exec(ctx, `UPDATE customer_delivery_recoveries SET state='expired', updated_at=$2, version=version+1 WHERE id=$1::uuid`, recoveryID, now.UTC())
		return err
	}
	// A Hub callback can arrive after another actor has already installed a newer
	// credential. Never let that stale callback mutate the newer recovery.
	if activeRevisionID == "" || !validCustomerRecoveryFingerprint(activeFingerprint) ||
		!strings.EqualFold(activeFingerprint, currentFingerprint) {
		return nil
	}
	state := "superseded"
	if targetFingerprint == "" || strings.EqualFold(targetFingerprint, sourceFingerprint) {
		if strings.EqualFold(currentFingerprint, sourceFingerprint) {
			state = "resolved"
		} else {
			if _, err := tx.Exec(ctx, `
				UPDATE customer_delivery_recoveries
				SET target_revision_id=$2::uuid, target_credential_fingerprint=$3,
				    state='claimable', repaired_at=$4, updated_at=$4, version=version+1
				WHERE id=$1::uuid`, recoveryID, activeRevisionID, currentFingerprint, now.UTC()); err != nil {
				return err
			}
			return nil
		}
	} else if strings.EqualFold(targetFingerprint, currentFingerprint) && !strings.EqualFold(targetFingerprint, sourceFingerprint) {
		state = "claimable"
	}
	repairedAt := any(nil)
	if state == "claimable" {
		repairedAt = now.UTC()
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_delivery_recoveries
		SET state=$2,
		    repaired_at=COALESCE($3::timestamptz, repaired_at),
		    updated_at=$4,
		    version=version+1
		WHERE id=$1::uuid`, recoveryID, state, repairedAt, now.UTC()); err != nil {
		return fmt.Errorf("verify customer recovery: %w", err)
	}
	return nil
}

func resolveCredentialRecoveryIfUnchangedForDeliveryItemTx(
	ctx context.Context,
	tx pgx.Tx,
	deliveryItemID, currentFingerprint string,
	now time.Time,
) error {
	currentFingerprint = strings.ToLower(strings.TrimSpace(currentFingerprint))
	if !validCustomerRecoveryFingerprint(currentFingerprint) {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_delivery_recoveries
		SET state='resolved', updated_at=$3, version=version+1
		WHERE delivery_item_id=$1::uuid
		  AND source_credential_fingerprint=$2
		  AND state='repairing'
		  AND target_revision_id IS NULL
		  AND target_credential_fingerprint IS NULL
		  AND recovery_expires_at>$3`, deliveryItemID, currentFingerprint, now.UTC()); err != nil {
		return fmt.Errorf("resolve unchanged customer recovery: %w", err)
	}
	return nil
}

func verifyCredentialRecoveriesForIdentityTx(
	ctx context.Context,
	tx pgx.Tx,
	identityID, currentFingerprint string,
	now time.Time,
) error {
	rows, err := tx.Query(ctx, `
		SELECT delivery_item_id::text
		FROM customer_delivery_recoveries
		WHERE identity_id=$1::uuid AND state='repairing'
		ORDER BY delivery_item_id`, identityID)
	if err != nil {
		return fmt.Errorf("list repairing recoveries for identity: %w", err)
	}
	itemIDs := make([]string, 0)
	for rows.Next() {
		var itemID string
		if err := rows.Scan(&itemID); err != nil {
			rows.Close()
			return err
		}
		itemIDs = append(itemIDs, itemID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, itemID := range itemIDs {
		if err := verifyCredentialRecoveryForDeliveryItemTx(ctx, tx, itemID, currentFingerprint, now); err != nil {
			return err
		}
	}
	return nil
}

func (repository *CustomerRepository) ListCredentialRecoveries(
	ctx context.Context,
	principal CustomerPrincipal,
	state, beforeID string,
	limit int,
	now time.Time,
) (CustomerCredentialRecoveryPage, error) {
	limit = normalizeCustomerRecoveryLimit(limit)
	page := CustomerCredentialRecoveryPage{
		Recoveries: []CustomerCredentialRecovery{},
		Limit:      limit,
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return page, ErrCustomerRecoveryNotFound
	}
	state, err := normalizeCustomerRecoveryState(state)
	if err != nil {
		return page, err
	}
	now = now.UTC()
	if _, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_delivery_recoveries
		SET state='expired', updated_at=$2, version=version+1
		WHERE organization_id=$1::uuid
		  AND state IN ('repairing','claimable','manual_review')
		  AND recovery_expires_at<=$2`, principal.OrganizationID, now); err != nil {
		return page, fmt.Errorf("expire customer recoveries: %w", err)
	}

	var cursorTime time.Time
	var cursorID string
	beforeID = strings.TrimSpace(beforeID)
	if beforeID != "" {
		err := repository.database.pool.QueryRow(ctx, `
			SELECT detected_at, id::text
			FROM customer_delivery_recoveries
			WHERE public_id=$1 AND organization_id=$2::uuid
			  AND state NOT IN ('resolved','superseded')
			  AND (NULLIF($3,'') IS NULL OR state=$3)`, beforeID, principal.OrganizationID, state).Scan(&cursorTime, &cursorID)
		if errors.Is(err, pgx.ErrNoRows) {
			return page, ErrCustomerRecoveryCursor
		}
		if err != nil {
			return page, fmt.Errorf("load customer recovery cursor: %w", err)
		}
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT recovery.id::text, recovery.public_id, pickup.public_id,
		       recovery.workspace_external_id, product.code, delivery.ordinal,
		       recovery.state, recovery.detected_at, recovery.repaired_at, recovery.claimed_at,
		       recovery.recovery_expires_at, recovery.credential_version,
		       recovery.target_revision_id IS NOT NULL, recovery.version
		FROM customer_delivery_recoveries recovery
		JOIN customer_pickup_orders pickup ON pickup.id=recovery.pickup_order_id
		JOIN customer_products product ON product.id=pickup.product_id
		JOIN supply_delivery_items delivery ON delivery.id=recovery.delivery_item_id
		WHERE recovery.organization_id=$1::uuid
		  AND recovery.state NOT IN ('resolved','superseded')
		  AND (NULLIF($2,'') IS NULL OR recovery.state=$2)
		  AND (
		      NULLIF($3,'') IS NULL
		      OR (recovery.detected_at, recovery.id)<($4::timestamptz,NULLIF($3,'')::uuid)
		)
		ORDER BY recovery.detected_at DESC, recovery.id DESC
		LIMIT $5`, principal.OrganizationID, state, cursorID, cursorTime, limit+1)
	if err != nil {
		return page, fmt.Errorf("list customer credential recoveries: %w", err)
	}
	for rows.Next() {
		var item CustomerCredentialRecovery
		var hasTarget bool
		if err := rows.Scan(
			&item.internalID, &item.RecoveryID, &item.OrderID,
			&item.WorkspaceID, &item.Product, &item.ItemOrdinal,
			&item.DeliveryStatus, &item.DetectedAt, &item.ClaimableAt, &item.ClaimedAt,
			&item.RecoveryExpiresAt, &item.credentialVersion, &hasTarget, &item.rowVersion,
		); err != nil {
			rows.Close()
			return page, fmt.Errorf("scan customer credential recovery: %w", err)
		}
		if hasTarget {
			version := item.credentialVersion
			item.CredentialVersion = &version
		}
		page.Recoveries = append(page.Recoveries, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return page, err
	}
	rows.Close()
	if len(page.Recoveries) > limit {
		page.Recoveries = page.Recoveries[:limit]
		next := page.Recoveries[len(page.Recoveries)-1].RecoveryID
		page.NextBeforeID = &next
	}
	if err := repository.issueCustomerRecoveryTickets(ctx, page.Recoveries, now); err != nil {
		return CustomerCredentialRecoveryPage{}, err
	}
	return page, nil
}

func (repository *CustomerRepository) issueCustomerRecoveryTickets(
	ctx context.Context,
	recoveries []CustomerCredentialRecovery,
	now time.Time,
) error {
	claimable := make([]int, 0, len(recoveries))
	for index := range recoveries {
		if recoveries[index].DeliveryStatus == "claimable" {
			claimable = append(claimable, index)
		}
	}
	if len(claimable) == 0 {
		return nil
	}
	now = now.UTC()
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return ErrCustomerRecoveryUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `
		DELETE FROM customer_delivery_recovery_tickets
		WHERE id IN (
			SELECT id
			FROM customer_delivery_recovery_tickets
			WHERE consumed_at IS NULL AND expires_at<=$1
			ORDER BY expires_at, id
			LIMIT 1000
		)`, now); err != nil {
		return fmt.Errorf("clean expired customer recovery tickets: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM customer_delivery_recovery_tickets ticket
		USING customer_delivery_recoveries recovery
		WHERE ticket.recovery_id=recovery.id
		  AND ticket.consumed_at IS NOT NULL
		  AND recovery.claim_replay_until IS NOT NULL
		  AND recovery.claim_replay_until<=$1`, now); err != nil {
		return fmt.Errorf("clean replayed customer recovery tickets: %w", err)
	}
	for _, index := range claimable {
		recovery := &recoveries[index]
		var recoveryExpiresAt time.Time
		err := tx.QueryRow(ctx, `
			SELECT recovery_expires_at
			FROM customer_delivery_recoveries
			WHERE id=$1::uuid
			  AND state='claimable'
			  AND credential_version=$2
			  AND version=$3
			  AND recovery_expires_at>$4
			FOR UPDATE`, recovery.internalID, recovery.credentialVersion, recovery.rowVersion, now).Scan(&recoveryExpiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCustomerRecoveryNotClaimable
		}
		if err != nil {
			return fmt.Errorf("lock customer recovery for ticket: %w", err)
		}
		expiresAt := now.Add(customerRecoveryTicketTTL)
		if recoveryExpiresAt.Before(expiresAt) {
			expiresAt = recoveryExpiresAt.UTC()
		}
		if !expiresAt.After(now) {
			return ErrCustomerRecoveryExpired
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM customer_delivery_recovery_tickets
			WHERE recovery_id=$1::uuid
			  AND consumed_at IS NULL
			  AND expires_at<=$2`, recovery.internalID, now); err != nil {
			return fmt.Errorf("clean recovery tickets: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM customer_delivery_recovery_tickets
			WHERE id IN (
				SELECT id
				FROM customer_delivery_recovery_tickets
				WHERE recovery_id=$1::uuid AND consumed_at IS NULL
				ORDER BY created_at DESC, id DESC
				OFFSET $2
			)`, recovery.internalID, customerRecoveryMaxTickets-1); err != nil {
			return fmt.Errorf("trim customer recovery tickets: %w", err)
		}
		ticket, err := newCustomerRecoveryTicket()
		if err != nil {
			return err
		}
		ticketID, err := newSupplyID()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO customer_delivery_recovery_tickets(
				id, recovery_id, credential_version, token_sha256, expires_at, created_at)
			VALUES ($1,$2::uuid,$3,$4,$5,$6)`,
			ticketID, recovery.internalID, recovery.credentialVersion,
			customerTokenDigest(ticket), expiresAt, now); err != nil {
			return fmt.Errorf("issue customer recovery ticket: %w", err)
		}
		recovery.ClaimURL = "/api/customer/recoveries/" + recovery.RecoveryID + "/claim"
		recovery.ClaimTicket = ticket
		recovery.ClaimExpiresAt = &expiresAt
	}
	if err := tx.Commit(ctx); err != nil {
		return ErrCustomerRecoveryUnavailable
	}
	return nil
}

func recoveryReplayUntil(now, entitlementExpiresAt time.Time) time.Time {
	replayUntil := now.UTC().Add(customerRecoveryReplayTTL)
	if entitlementExpiresAt.Before(replayUntil) {
		return entitlementExpiresAt.UTC()
	}
	return replayUntil
}

func credentialFingerprintFromSub2Account(raw json.RawMessage) (string, error) {
	accessToken, err := sub2AccountCredentialString(raw, "access_token")
	if err != nil {
		return "", err
	}
	if len(accessToken) >= 7 && strings.EqualFold(accessToken[:7], "bearer ") {
		accessToken = strings.TrimSpace(accessToken[7:])
	}
	refreshToken, err := sub2AccountCredentialString(raw, "refresh_token")
	if err != nil {
		return "", err
	}
	idToken, err := sub2AccountCredentialString(raw, "id_token")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(accessToken) == "" {
		return "", ErrCustomerRecoveryPayload
	}
	return supplyCredentialFingerprint(accessToken, refreshToken, idToken), nil
}

func renderCustomerRecoverySub2(account json.RawMessage, exportedAt time.Time) ([]byte, error) {
	document, err := json.Marshal(Sub2Document{
		Accounts:   []json.RawMessage{append(json.RawMessage(nil), account...)},
		ExportedAt: exportedAt.UTC().Format(time.RFC3339),
		Proxies:    []any{},
	})
	if err != nil {
		return nil, fmt.Errorf("encode customer recovery Sub2 document: %w", err)
	}
	return rewriteSub2DocumentAccountType(document, "oauth")
}

// A canceled lock wait can leave the pgx connection busy until the server
// finishes processing the cancel request. Keep rollback bounded and discard
// the underlying connection if cleanup itself fails.
func rollbackCustomerRecoveryTx(tx pgx.Tx) {
	if tx == nil {
		return
	}
	rollbackCtx, cancel := context.WithTimeout(context.Background(), customerRecoveryRollbackTimeout)
	err := tx.Rollback(rollbackCtx)
	cancel()
	if err == nil || errors.Is(err, pgx.ErrTxClosed) {
		return
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), customerRecoveryRollbackTimeout)
	defer closeCancel()
	_ = tx.Conn().Close(closeCtx)
}

func (repository *CustomerRepository) ClaimCredentialRecovery(
	ctx context.Context,
	principal CustomerPrincipal,
	publicID, ticket, idempotencyKey string,
	now time.Time,
) (CustomerCredentialRecoveryClaim, error) {
	claim := CustomerCredentialRecoveryClaim{}
	if repository == nil || repository.database == nil || repository.database.pool == nil || repository.store == nil || principal.OrganizationID == "" {
		return claim, ErrCustomerRecoveryUnavailable
	}
	publicID = strings.TrimSpace(publicID)
	ticket = strings.TrimSpace(ticket)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if publicID == "" {
		return claim, ErrCustomerRecoveryNotFound
	}
	if len(idempotencyKey) < 8 || len(idempotencyKey) > 256 {
		return claim, ErrCustomerRecoveryIdempotency
	}
	if len(ticket) < 32 || len(ticket) > 256 || !strings.HasPrefix(ticket, "rct_") {
		return claim, ErrCustomerRecoveryTicket
	}
	now = now.UTC()
	idempotencyDigest := customerTokenDigest(idempotencyKey)
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	defer rollbackCustomerRecoveryTx(tx)
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, customerRecoveryLockTimeout.String()); err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
		"customer-recovery-claim:"+principal.OrganizationID+":"+idempotencyDigest); err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	var idempotencyRecoveryID string
	err = tx.QueryRow(ctx, `
		SELECT public_id
		FROM customer_delivery_recoveries
		WHERE organization_id=$1::uuid
		  AND claim_idempotency_key_sha256=$2
		LIMIT 1`, principal.OrganizationID, idempotencyDigest).Scan(&idempotencyRecoveryID)
	if err == nil && idempotencyRecoveryID != publicID {
		return claim, ErrCustomerRecoveryIdempotencyConflict
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return claim, ErrCustomerRecoveryUnavailable
	}

	// Read only the immutable identity coordinates before taking the shared
	// account mutation lock. Credential writers take this advisory lock first,
	// so the claim must not lock the recovery row before waiting for it.
	var preloadedRecoveryID, identityID, preloadedWorkspaceID, preloadedEmail string
	err = tx.QueryRow(ctx, `
		SELECT id::text, identity_id::text, workspace_external_id, email_normalized
		FROM customer_delivery_recoveries
		WHERE public_id=$1 AND organization_id=$2::uuid`, publicID, principal.OrganizationID).Scan(
		&preloadedRecoveryID, &identityID, &preloadedWorkspaceID, &preloadedEmail,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return claim, ErrCustomerRecoveryNotFound
	}
	if err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
		supplyAccountMutationLockKey(preloadedWorkspaceID, preloadedEmail)); err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	var lockedWorkspaceID, lockedEmail string
	err = tx.QueryRow(ctx, `
		SELECT workspace_external_id, COALESCE(canonical_email_normalized,'')
		FROM supply_identities
		WHERE id=$1::uuid
		FOR SHARE`, identityID).Scan(&lockedWorkspaceID, &lockedEmail)
	if err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	if strings.TrimSpace(lockedWorkspaceID) != strings.TrimSpace(preloadedWorkspaceID) ||
		normalizedEmail(lockedEmail) != normalizedEmail(preloadedEmail) {
		return claim, ErrCustomerRecoverySuperseded
	}

	var internalID, state, sourceFingerprint, targetFingerprint, targetRevisionID string
	var targetSecretRef, activeRevisionID, activeFingerprint string
	var workspaceID, email string
	var credentialVersion, recoveryVersion int64
	var repairedAt *time.Time
	var entitlementExpiresAt time.Time
	var claimedKey, claimedResponse string
	var replayUntil *time.Time
	var claimedTicketID string
	err = tx.QueryRow(ctx, `
		SELECT recovery.id::text, recovery.state,
		       recovery.source_credential_fingerprint,
		       COALESCE(recovery.target_credential_fingerprint,''),
		       COALESCE(recovery.target_revision_id::text,''),
		       COALESCE(target.secret_ref,''),
		       COALESCE(active.id::text,''), COALESCE(active.fingerprint,''),
		       recovery.workspace_external_id, recovery.email_normalized,
		       recovery.credential_version, recovery.repaired_at,
		       recovery.recovery_expires_at,
		       COALESCE(recovery.claim_idempotency_key_sha256,''),
		       COALESCE(recovery.claim_response_sha256,''),
		       recovery.claim_replay_until, recovery.version
		FROM customer_delivery_recoveries recovery
		LEFT JOIN supply_credential_revisions target ON target.id=recovery.target_revision_id
		LEFT JOIN LATERAL (
			SELECT revision.id, revision.fingerprint
			FROM supply_credential_revisions revision
			WHERE revision.identity_id=recovery.identity_id
			  AND revision.kind='session' AND revision.revoked_at IS NULL
			ORDER BY revision.observed_at DESC, revision.created_at DESC, revision.id DESC
			LIMIT 1
		) active ON TRUE
		WHERE recovery.id=$1::uuid
		  AND recovery.organization_id=$2::uuid
		  AND recovery.identity_id=$3::uuid
		FOR UPDATE OF recovery`, preloadedRecoveryID, principal.OrganizationID, identityID).Scan(
		&internalID, &state, &sourceFingerprint, &targetFingerprint,
		&targetRevisionID, &targetSecretRef, &activeRevisionID, &activeFingerprint,
		&workspaceID, &email, &credentialVersion, &repairedAt, &entitlementExpiresAt,
		&claimedKey, &claimedResponse, &replayUntil, &recoveryVersion,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return claim, ErrCustomerRecoveryNotFound
	}
	if err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	if !entitlementExpiresAt.After(now) {
		_, _ = tx.Exec(ctx, `UPDATE customer_delivery_recoveries SET state='expired', updated_at=$2, version=version+1 WHERE id=$1::uuid`, internalID, now)
		if err := tx.Commit(ctx); err != nil {
			return claim, ErrCustomerRecoveryUnavailable
		}
		return claim, ErrCustomerRecoveryExpired
	}
	replay := state == "claimed" && claimedKey == idempotencyDigest && replayUntil != nil && replayUntil.After(now)
	if state == "claimed" && !replay {
		return claim, ErrCustomerRecoveryAlreadyClaimed
	}
	if state != "claimable" && !replay {
		if state == "superseded" {
			return claim, ErrCustomerRecoverySuperseded
		}
		return claim, ErrCustomerRecoveryNotClaimable
	}
	ticketDigest := customerTokenDigest(ticket)
	if replay {
		err := tx.QueryRow(ctx, `
			SELECT id::text
			FROM customer_delivery_recovery_tickets
			WHERE recovery_id=$1::uuid
			  AND credential_version=$2
			  AND token_sha256=$3
			  AND consumed_at IS NOT NULL
			  AND consumed_idempotency_key_sha256=$4
			LIMIT 1`, internalID, credentialVersion, ticketDigest, idempotencyDigest).Scan(&claimedTicketID)
		if errors.Is(err, pgx.ErrNoRows) {
			return claim, ErrCustomerRecoveryTicket
		}
		if err != nil {
			return claim, ErrCustomerRecoveryUnavailable
		}
		if !validCustomerRecoveryFingerprint(claimedResponse) {
			return claim, ErrCustomerRecoveryUnavailable
		}
		payload, err := repository.store.CustomerRecoveryReplayPayload(
			ctx, internalID, credentialVersion, claimedResponse,
		)
		if err != nil {
			return claim, ErrCustomerRecoveryUnavailable
		}
		if err := tx.Commit(ctx); err != nil {
			return claim, ErrCustomerRecoveryUnavailable
		}
		return CustomerCredentialRecoveryClaim{
			RecoveryID:        publicID,
			CredentialVersion: credentialVersion,
			Filename:          "sub2-recovery-" + publicID + "-v" + strconv.FormatInt(credentialVersion, 10) + ".json",
			Payload:           payload,
			ContentSHA256:     claimedResponse,
		}, nil
	}
	{
		var ticketExpires time.Time
		var consumedAt *time.Time
		err := tx.QueryRow(ctx, `
			SELECT id::text, expires_at, consumed_at
			FROM customer_delivery_recovery_tickets
			WHERE recovery_id=$1::uuid
			  AND credential_version=$2
			  AND token_sha256=$3
			FOR UPDATE`, internalID, credentialVersion, ticketDigest).Scan(
			&claimedTicketID, &ticketExpires, &consumedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) || consumedAt != nil {
			return claim, ErrCustomerRecoveryTicket
		}
		if err != nil {
			return claim, ErrCustomerRecoveryUnavailable
		}
		if !ticketExpires.After(now) {
			return claim, ErrCustomerRecoveryTicketExpired
		}
	}
	if targetRevisionID == "" || targetSecretRef == "" || targetFingerprint == "" ||
		activeRevisionID != targetRevisionID || !strings.EqualFold(activeFingerprint, targetFingerprint) ||
		strings.EqualFold(sourceFingerprint, targetFingerprint) {
		_, _ = tx.Exec(ctx, `UPDATE customer_delivery_recoveries SET state='superseded', updated_at=$2, version=version+1 WHERE id=$1::uuid`, internalID, now)
		if err := tx.Commit(ctx); err != nil {
			return claim, ErrCustomerRecoveryUnavailable
		}
		return claim, ErrCustomerRecoverySuperseded
	}
	recordPayloadFailure := func(message string) (CustomerCredentialRecoveryClaim, error) {
		if _, updateErr := tx.Exec(ctx, `
			UPDATE customer_delivery_recoveries
			SET last_error=$2, updated_at=$3, version=version+1
			WHERE id=$1::uuid AND state='claimable'`, internalID, message, now); updateErr != nil {
			return claim, ErrCustomerRecoveryUnavailable
		}
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return claim, ErrCustomerRecoveryUnavailable
		}
		return claim, ErrCustomerRecoveryPayload
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{targetSecretRef})
	if err != nil || len(secrets) != 1 {
		return claim, ErrCustomerRecoveryUnavailable
	}
	secret := secrets[0]
	accountFingerprint, err := credentialFingerprintFromSub2Account(secret.Account)
	if err != nil || !strings.EqualFold(accountFingerprint, targetFingerprint) ||
		(secret.Fingerprint != "" && !strings.EqualFold(secret.Fingerprint, targetFingerprint)) {
		return recordPayloadFailure("stored recovery credential fingerprint is invalid")
	}
	accountWorkspace, workspaceErr := workspaceFromSub2Account(secret.Account)
	accountEmail, emailErr := emailFromSub2Account(secret.Account)
	if workspaceErr != nil || emailErr != nil || strings.TrimSpace(accountWorkspace) != strings.TrimSpace(workspaceID) || normalizedEmail(accountEmail) != normalizedEmail(email) {
		return recordPayloadFailure("stored recovery credential identity is invalid")
	}
	exportedAt := now
	if repairedAt != nil {
		exportedAt = repairedAt.UTC()
	}
	payload, err := renderCustomerRecoverySub2(secret.Account, exportedAt)
	if err != nil {
		return recordPayloadFailure("stored recovery credential cannot be rendered")
	}
	responseSHA := sha256Hex(payload)
	replayExpiry := recoveryReplayUntil(now, entitlementExpiresAt)
	if err := repository.store.PutCustomerRecoveryReplayPayload(
		ctx, internalID, credentialVersion, responseSHA, payload, replayExpiry,
	); err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	command, err := tx.Exec(ctx, `
		UPDATE customer_delivery_recoveries
		SET state='claimed', claimed_at=$2,
		    claim_idempotency_key_sha256=$3,
		    claim_response_sha256=$4,
		    claim_replay_until=$5,
		    last_error='', updated_at=$2, version=version+1
		WHERE id=$1::uuid
		  AND state='claimable'
		  AND credential_version=$6
		  AND version=$7
		  AND target_revision_id=$8::uuid
		  AND target_credential_fingerprint=$9`,
		internalID, now, idempotencyDigest, responseSHA, replayExpiry,
		credentialVersion, recoveryVersion, targetRevisionID, targetFingerprint)
	if err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	if command.RowsAffected() != 1 {
		return claim, ErrCustomerRecoveryAlreadyClaimed
	}
	ticketCommand, err := tx.Exec(ctx, `
		UPDATE customer_delivery_recovery_tickets
		SET consumed_at=$2, consumed_idempotency_key_sha256=$3
		WHERE id=$1::uuid AND consumed_at IS NULL`, claimedTicketID, now, idempotencyDigest)
	if err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	if ticketCommand.RowsAffected() != 1 {
		return claim, ErrCustomerRecoveryTicket
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM customer_delivery_recovery_tickets
		WHERE recovery_id=$1::uuid
		  AND id<>$2::uuid
		  AND consumed_at IS NULL`, internalID, claimedTicketID); err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	if err := tx.Commit(ctx); err != nil {
		return claim, ErrCustomerRecoveryUnavailable
	}
	claim = CustomerCredentialRecoveryClaim{
		RecoveryID:        publicID,
		CredentialVersion: credentialVersion,
		Filename:          "sub2-recovery-" + publicID + "-v" + strconv.FormatInt(credentialVersion, 10) + ".json",
		Payload:           payload,
		ContentSHA256:     responseSHA,
	}
	return claim, nil
}
