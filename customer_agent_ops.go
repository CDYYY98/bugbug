package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

func (repository *CustomerRepository) organizationRate(ctx context.Context, tx pgx.Tx, organizationID string) (rate float64, isTop bool, parentID *string, err error) {
	var parent sql.NullString
	err = tx.QueryRow(ctx, `SELECT rate::float8, is_top_agent, parent_organization_id::text FROM customer_organizations WHERE id = $1`, organizationID).Scan(&rate, &isTop, &parent)
	if err != nil {
		return 0, false, nil, err
	}
	if parent.Valid && parent.String != "" {
		value := parent.String
		return rate, isTop, &value, nil
	}
	return rate, isTop, nil, nil
}

func (repository *CustomerRepository) ListAgentRateTiers(ctx context.Context, activeOnly bool) ([]AgentRateTier, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	query := `SELECT id::text, name, rate::float8, open_fee_fen, allow_open_child, allow_change_rate, status, sort_order FROM agent_rate_tiers`
	if activeOnly {
		query += ` WHERE status = 'active'`
	}
	query += ` ORDER BY sort_order, rate`
	rows, err := repository.database.pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentRateTier, 0)
	for rows.Next() {
		var tier AgentRateTier
		if err := rows.Scan(&tier.ID, &tier.Name, &tier.Rate, &tier.OpenFeeFen, &tier.AllowOpenChild, &tier.AllowChangeRate, &tier.Status, &tier.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, tier)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) UpsertAgentRateTier(ctx context.Context, actor AdminActor, tier AgentRateTier, now time.Time) (AgentRateTier, error) {
	if !actor.can(adminRoleAdmin) {
		return AgentRateTier{}, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AgentRateTier{}, errors.New("customer repository is not initialized")
	}
	name := strings.TrimSpace(tier.Name)
	if name == "" || !isLegalAgentRate(tier.Rate) || tier.OpenFeeFen < 0 {
		return AgentRateTier{}, ErrAgentTierInvalid
	}
	if err := assertRateMeetsFloor(tier.Rate); err != nil {
		return AgentRateTier{}, err
	}
	status := tier.Status
	if status == "" {
		status = "active"
	}
	if status != "active" {
		return AgentRateTier{}, ErrAgentTierInvalid
	}
	now = now.UTC()
	id := strings.TrimSpace(tier.ID)
	if id == "" {
		var err error
		id, err = newSupplyID()
		if err != nil {
			return AgentRateTier{}, err
		}
		if _, err := repository.database.pool.Exec(ctx, `
			INSERT INTO agent_rate_tiers(id, name, rate, open_fee_fen, allow_open_child, allow_change_rate, status, sort_order, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`,
			id, name, tier.Rate, tier.OpenFeeFen, tier.AllowOpenChild, tier.AllowChangeRate, status, tier.SortOrder, now); err != nil {
			return AgentRateTier{}, fmt.Errorf("insert rate tier: %w", err)
		}
	} else {
		tag, err := repository.database.pool.Exec(ctx, `
			UPDATE agent_rate_tiers SET name=$2, rate=$3, open_fee_fen=$4, allow_open_child=$5, allow_change_rate=$6, status=$7, sort_order=$8, updated_at=$9
			WHERE id=$1`, id, name, tier.Rate, tier.OpenFeeFen, tier.AllowOpenChild, tier.AllowChangeRate, status, tier.SortOrder, now)
		if err != nil {
			return AgentRateTier{}, fmt.Errorf("update rate tier: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return AgentRateTier{}, ErrAgentTierInvalid
		}
	}
	tier.ID = id
	tier.Name = name
	tier.Status = status
	return tier, nil
}

type PlatformInviteCode struct {
	Code        string    `json:"code"`
	DefaultRate float64   `json:"default_rate"`
	Active      bool      `json:"active"`
	CreatedBy   string    `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
}

func (repository *CustomerRepository) CreatePlatformInviteCode(ctx context.Context, actor AdminActor, defaultRate float64, now time.Time) (PlatformInviteCode, error) {
	if !actor.can(adminRoleAdmin) {
		return PlatformInviteCode{}, ErrAdminForbidden
	}
	if rateToMicros(defaultRate) != agentMinimumRateMicros {
		return PlatformInviteCode{}, ErrAgentRateInvalid
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return PlatformInviteCode{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := assertActiveTierRate(ctx, tx, defaultRate); err != nil {
		return PlatformInviteCode{}, err
	}
	code, err := newAgentInviteCode()
	if err != nil {
		return PlatformInviteCode{}, err
	}
	id, err := newSupplyID()
	if err != nil {
		return PlatformInviteCode{}, err
	}
	now = now.UTC()
	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_platform_invite_codes(id, code, default_rate, active, created_by, created_at)
		VALUES ($1,$2,$3,TRUE,$4,$5)`, id, code, defaultRate, actor.Username, now); err != nil {
		return PlatformInviteCode{}, fmt.Errorf("create platform invite: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return PlatformInviteCode{}, err
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "agent.platform_invite.create", "platform_invite", code, map[string]any{"default_rate": defaultRate, "unlimited": true}, now)
	return PlatformInviteCode{Code: code, DefaultRate: defaultRate, Active: true, CreatedBy: actor.Username, CreatedAt: now}, nil
}

func (repository *CustomerRepository) RevokePlatformInviteCode(ctx context.Context, actor AdminActor, code string, now time.Time) error {
	if !actor.can(adminRoleAdmin) {
		return ErrAdminForbidden
	}
	code = strings.ToUpper(strings.TrimSpace(code))
	tag, err := repository.database.pool.Exec(ctx, `
		UPDATE agent_platform_invite_codes SET active=FALSE, revoked_at=$2
		WHERE upper(code)=$1 AND active`, code, now.UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrAgentInviteInvalid
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "agent.platform_invite.revoke", "platform_invite", code, nil, now.UTC())
	return nil
}

func (repository *CustomerRepository) ListPlatformInviteCodes(ctx context.Context, actor AdminActor) ([]PlatformInviteCode, error) {
	if !actor.can(adminRoleAdmin) {
		return nil, ErrAdminForbidden
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT code, default_rate::float8, active, created_by, created_at
		FROM agent_platform_invite_codes ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PlatformInviteCode, 0)
	for rows.Next() {
		var item PlatformInviteCode
		if err := rows.Scan(&item.Code, &item.DefaultRate, &item.Active, &item.CreatedBy, &item.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) LoadOrganizationAgentMeta(ctx context.Context, organizationID string) (rate float64, isTop bool, err error) {
	meta, err := repository.LoadOrganizationAgentPortalMeta(ctx, organizationID)
	if err != nil {
		return 1, false, err
	}
	return meta.Rate, meta.IsTopAgent, nil
}

func (repository *CustomerRepository) LoadOrganizationAgentPortalMeta(ctx context.Context, organizationID string) (AgentOrganizationPortalMeta, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || organizationID == "" {
		return AgentOrganizationPortalMeta{}, errors.New("customer repository is not initialized")
	}
	var meta AgentOrganizationPortalMeta
	var defaultRate sql.NullFloat64
	var parentUID sql.NullInt64
	var parentAgentName sql.NullString
	var allowOrderLookup bool
	err := repository.database.pool.QueryRow(ctx, `
		SELECT
			COALESCE(org.uid, 0),
			parent.uid,
			COALESCE(org.rate::float8, 1),
			COALESCE(org.is_top_agent, FALSE),
			COALESCE(org.is_site_admin, FALSE),
			COALESCE(org.allow_cross_topup, FALSE),
			COALESCE(org.allow_order_lookup, FALSE),
			CASE WHEN org.invite_code_active THEN COALESCE(org.invite_code, '') ELSE '' END,
			CASE WHEN org.invite_code_active THEN org.invite_default_rate::float8 ELSE NULL END,
			parent.display_name,
			COALESCE(org.contact_info, ''),
			COALESCE(parent.contact_info, ''),
			COALESCE(org.announcement, ''),
			COALESCE(parent.announcement, '')
		FROM customer_organizations org
		LEFT JOIN customer_organizations parent ON parent.id = org.parent_organization_id
		WHERE org.id=$1`, organizationID).Scan(
		&meta.Uid, &parentUID, &meta.Rate, &meta.IsTopAgent, &meta.IsSiteAdmin, &meta.AllowCrossTopup, &allowOrderLookup, &meta.InviteCode, &defaultRate, &parentAgentName, &meta.ContactInfo, &meta.ParentContactInfo, &meta.Announcement, &meta.ParentAnnouncement)
	if err != nil {
		return AgentOrganizationPortalMeta{}, err
	}
	if meta.Rate <= 0 {
		meta.Rate = 1
	}
	if defaultRate.Valid {
		rate := defaultRate.Float64
		meta.InviteDefaultRate = &rate
	}
	meta.ParentUid = parentUIDPointer(parentUID)
	if parentAgentName.Valid {
		name := parentAgentName.String
		meta.ParentAgentName = &name
	}
	meta.CanLookupAllOrders = agentCanLookupAllPickupOrders(meta.IsSiteAdmin, allowOrderLookup)
	return meta, nil
}

func (repository *CustomerRepository) AgentTopup(ctx context.Context, principal CustomerPrincipal, childPublicID string, creditFen int64, idempotencyKey string, now time.Time) (AgentTopupResult, error) {
	preview, err := repository.PreviewAgentTopup(ctx, principal, childPublicID, creditFen)
	if err != nil {
		return AgentTopupResult{}, err
	}
	return repository.agentTopup(ctx, principal, childPublicID, creditFen, &preview.DebitFen, idempotencyKey, now)
}

func (repository *CustomerRepository) AgentTopupWithExpectedDebit(ctx context.Context, principal CustomerPrincipal, childPublicID string, creditFen int64, expectedDebitFen *int64, idempotencyKey string, now time.Time) (AgentTopupResult, error) {
	return repository.agentTopup(ctx, principal, childPublicID, creditFen, expectedDebitFen, idempotencyKey, now)
}

func (repository *CustomerRepository) agentTopup(ctx context.Context, principal CustomerPrincipal, childPublicID string, creditFen int64, expectedDebitFen *int64, idempotencyKey string, now time.Time) (AgentTopupResult, error) {
	if !agentSystemEnabled() {
		return AgentTopupResult{}, ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AgentTopupResult{}, errors.New("customer repository is not initialized")
	}
	childPublicID = strings.TrimSpace(childPublicID)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if childPublicID == "" || len(idempotencyKey) < 8 || len(idempotencyKey) > 128 {
		return AgentTopupResult{}, ErrAgentRateInvalid
	}
	if err := assertAgentCreditFen(creditFen); err != nil {
		return AgentTopupResult{}, err
	}
	if expectedDebitFen == nil {
		return AgentTopupResult{}, ErrAgentTopupExpectedRequired
	}
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return AgentTopupResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	target, err := lookupAgentOrg(ctx, tx, childPublicID)
	if err != nil {
		return AgentTopupResult{}, err
	}
	var existingChildID string
	var existingCredit, existingDebit int64
	err = tx.QueryRow(ctx, `
		SELECT child_organization_id::text, credit_fen, debit_fen FROM agent_topup_idempotency
		WHERE organization_id=$1 AND idempotency_key=$2`, principal.OrganizationID, idempotencyKey).Scan(&existingChildID, &existingCredit, &existingDebit)
	if err == nil {
		if existingChildID != target.ID || existingCredit != creditFen {
			return AgentTopupResult{}, ErrAgentIdempotencyConflict
		}
		if existingDebit != *expectedDebitFen {
			return AgentTopupResult{}, ErrAgentTopupExpectedConflict
		}
		_, _, parentPosted, parentHeld, childPosted, childHeld, lockErr := lockWalletsOrdered(ctx, tx, principal.OrganizationID, existingChildID, now)
		if lockErr != nil {
			return AgentTopupResult{}, lockErr
		}
		if err := tx.Commit(ctx); err != nil {
			return AgentTopupResult{}, err
		}
		return AgentTopupResult{
			ChildOrganizationPublic: target.PublicID,
			Uid:                     target.UID,
			Account:                 target.Account,
			CreditFen:               existingCredit,
			DebitFen:                existingDebit,
			ParentAvailableFen:      parentPosted - parentHeld,
			ChildAvailableFen:       childPosted - childHeld,
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return AgentTopupResult{}, err
	}

	var childRate, parentRate float64
	if err := tx.QueryRow(ctx, `
		SELECT rate::float8 FROM customer_organizations
		WHERE id=$1 FOR SHARE`, principal.OrganizationID).Scan(&parentRate); err != nil {
		return AgentTopupResult{}, err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM customer_organizations WHERE id=$1 FOR SHARE`, target.ID); err != nil {
		return AgentTopupResult{}, err
	}
	payerUID, payerAdmin, payerCross, err := loadPayerAgentFlags(ctx, tx, principal.OrganizationID)
	if err != nil {
		return AgentTopupResult{}, err
	}
	cross, err := authorizeAgentTopup(principal.OrganizationID, payerAdmin, payerCross, target, childPublicID)
	if err != nil {
		return AgentTopupResult{}, err
	}
	childOrgID := target.ID
	childRate = target.Rate
	if !cross && childRate < parentRate {
		return AgentTopupResult{}, ErrAgentRateInvalid
	}
	debit := agentTopupDebitFen(creditFen, parentRate, childRate)
	if debit < 1 {
		return AgentTopupResult{}, ErrAgentRateInvalid
	}
	if debit != *expectedDebitFen {
		return AgentTopupResult{}, ErrAgentTopupExpectedConflict
	}

	parentWallet, childWallet, parentPosted, parentHeld, childPosted, childHeld, err := lockWalletsOrdered(ctx, tx, principal.OrganizationID, childOrgID, now)
	if err != nil {
		return AgentTopupResult{}, fmt.Errorf("lock wallets: %w", err)
	}
	if parentPosted-parentHeld < debit {
		return AgentTopupResult{}, ErrAgentInsufficientBalance
	}
	if err := debitWalletPosted(ctx, tx, parentWallet, debit, now); err != nil {
		return AgentTopupResult{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen = posted_balance_fen + $2, version = version + 1, updated_at=$3 WHERE id=$1`, childWallet, creditFen, now); err != nil {
		return AgentTopupResult{}, err
	}
	debitLedger, err := newSupplyID()
	if err != nil {
		return AgentTopupResult{}, err
	}
	creditLedger, err := newSupplyID()
	if err != nil {
		return AgentTopupResult{}, err
	}
	note := fmt.Sprintf("agent_topup uid=%d payer_uid=%d child=%s credit=%d cross=%t", target.UID, payerUID, target.PublicID, creditFen, cross)
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_topup_debit',$3,$4,$5)`, debitLedger, parentWallet, -debit, note, now); err != nil {
		return AgentTopupResult{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_topup_credit',$3,$4,$5)`, creditLedger, childWallet, creditFen, note, now); err != nil {
		return AgentTopupResult{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_topup_idempotency(organization_id, idempotency_key, child_organization_id, credit_fen, debit_fen, created_at)
		VALUES ($1,$2,$3,$4,$5,$6)`, principal.OrganizationID, idempotencyKey, childOrgID, creditFen, debit, now); err != nil {
		return AgentTopupResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AgentTopupResult{}, err
	}
	repository.wakeBalanceBlockedAutoReplenish(ctx, childOrgID)
	return AgentTopupResult{
		ChildOrganizationPublic: target.PublicID,
		Uid:                     target.UID,
		Account:                 target.Account,
		CreditFen:               creditFen,
		DebitFen:                debit,
		ParentAvailableFen:      parentPosted - parentHeld - debit,
		ChildAvailableFen:       childPosted - childHeld + creditFen,
		Cross:                   cross,
	}, nil
}

func (repository *CustomerRepository) OpenAgentChild(ctx context.Context, principal CustomerPrincipal, input AgentOpenChildInput, now time.Time) (CustomerPrincipal, error) {
	if !agentSystemEnabled() {
		return CustomerPrincipal{}, ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerPrincipal{}, errors.New("customer repository is not initialized")
	}
	if err := validateCustomerPassword(input.Password); err != nil {
		return CustomerPrincipal{}, err
	}
	email, err := normalizeCustomerEmail(input.Email)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	login, err := normalizeCustomerLogin(input.Username)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	if input.Rate <= 0 || input.InitialCreditFen < 0 {
		return CustomerPrincipal{}, ErrAgentRateInvalid
	}
	if input.InitialCreditFen > 0 {
		if err := assertAgentCreditFen(input.InitialCreditFen); err != nil {
			return CustomerPrincipal{}, err
		}
	}
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPrincipal{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var parentRate float64
	var lockID string
	if err := tx.QueryRow(ctx, `SELECT id FROM customer_organizations WHERE id=$1 FOR UPDATE`, principal.OrganizationID).Scan(&lockID); err != nil {
		return CustomerPrincipal{}, err
	}
	parentRate, err = assertParentMayOpenChildren(ctx, tx, principal.OrganizationID)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	if input.Rate < parentRate {
		return CustomerPrincipal{}, ErrAgentRateInvalid
	}
	var openFee int64
	err = tx.QueryRow(ctx, `
		SELECT open_fee_fen FROM agent_rate_tiers
		WHERE status='active' AND abs(rate - $1::numeric) < 0.0000005`, input.Rate).Scan(&openFee)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerPrincipal{}, ErrAgentTierInvalid
	}
	if err != nil {
		return CustomerPrincipal{}, err
	}
	if err := assertRateMeetsFloor(input.Rate); err != nil {
		return CustomerPrincipal{}, err
	}

	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM customer_users WHERE login_normalized=$1 OR email_normalized=$2)`, login, email).Scan(&taken); err != nil {
		return CustomerPrincipal{}, err
	}
	if taken {
		return CustomerPrincipal{}, errCustomerAlreadyRegistered
	}

	debit := int64(0)
	if input.InitialCreditFen > 0 {
		debit = agentTopupDebitFen(input.InitialCreditFen, parentRate, input.Rate)
	}
	need := openFee + debit
	parentWallet, parentPosted, parentHeld, err := lockWalletAvailable(ctx, tx, principal.OrganizationID, now)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	if need > 0 && parentPosted-parentHeld < need {
		return CustomerPrincipal{}, ErrAgentInsufficientBalance
	}

	organizationID, err := newSupplyID()
	if err != nil {
		return CustomerPrincipal{}, err
	}
	userID, err := newSupplyID()
	if err != nil {
		return CustomerPrincipal{}, err
	}
	walletID, err := newSupplyID()
	if err != nil {
		return CustomerPrincipal{}, err
	}
	publicID, err := newCustomerPublicID()
	if err != nil {
		return CustomerPrincipal{}, err
	}
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	orgName := login + " 的组织"
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_organizations(id, public_id, display_name, status, parent_organization_id, rate, is_top_agent, created_at, updated_at)
		VALUES ($1,$2,$3,'active',$4,$5,FALSE,$6,$6)`, organizationID, publicID, orgName, principal.OrganizationID, input.Rate, now); err != nil {
		return CustomerPrincipal{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_users(id, organization_id, email_normalized, login_normalized, display_name, password_hash, role_code, status, email_verified_at, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,'customer_owner','active',$7,$7,$7)`, userID, organizationID, email, login, login, string(passwordHash), now); err != nil {
		return CustomerPrincipal{}, err
	}
	initialBalance := input.InitialCreditFen
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallets(id, organization_id, currency, posted_balance_fen, created_at, updated_at) VALUES ($1,$2,'CNY',$3,$4,$4)`, walletID, organizationID, initialBalance, now); err != nil {
		return CustomerPrincipal{}, err
	}
	if openFee > 0 {
		if err := debitWalletPosted(ctx, tx, parentWallet, openFee, now); err != nil {
			return CustomerPrincipal{}, err
		}
		ledgerID, _ := newSupplyID()
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_open_fee',$3,$4,$5)`, ledgerID, parentWallet, -openFee, "open_child "+publicID, now); err != nil {
			return CustomerPrincipal{}, err
		}
	}
	if debit > 0 {
		if err := debitWalletPosted(ctx, tx, parentWallet, debit, now); err != nil {
			return CustomerPrincipal{}, err
		}
		dLedger, _ := newSupplyID()
		cLedger, _ := newSupplyID()
		payerUID := principal.Uid
		if payerUID < 1001 {
			payerUID, _, _, _ = loadPayerAgentFlags(ctx, tx, principal.OrganizationID)
		}
		note := fmt.Sprintf("agent_topup uid=0 payer_uid=%d child=%s credit=%d cross=false", payerUID, publicID, input.InitialCreditFen)
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_topup_debit',$3,$4,$5)`, dLedger, parentWallet, -debit, note, now); err != nil {
			return CustomerPrincipal{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_topup_credit',$3,$4,$5)`, cLedger, walletID, input.InitialCreditFen, note, now); err != nil {
			return CustomerPrincipal{}, err
		}
	}
	if input.EnableInvite {
		inviteRate := input.InviteDefaultRate
		if inviteRate <= 0 {
			inviteRate = input.Rate
		}
		if inviteRate < input.Rate {
			return CustomerPrincipal{}, ErrAgentRateInvalid
		}
		if err := assertActiveTierRate(ctx, tx, inviteRate); err != nil {
			return CustomerPrincipal{}, err
		}
		code, err := newAgentInviteCode()
		if err != nil {
			return CustomerPrincipal{}, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE customer_organizations
			SET invite_code=$2, invite_default_rate=$3, invite_code_active=TRUE, updated_at=$4
			WHERE id=$1`, organizationID, code, inviteRate, now); err != nil {
			return CustomerPrincipal{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerPrincipal{}, err
	}
	principalOut := CustomerPrincipal{
		UserID: userID, OrganizationID: organizationID, OrganizationPublic: publicID, OrganizationName: orgName,
		Account: login, Email: email, DisplayName: login, Role: "customer_owner", EmailVerified: true,
		Rate: input.Rate, IsTopAgent: false,
	}
	repository.attachAgentIdentity(ctx, &principalOut)
	return principalOut, nil
}

func (repository *CustomerRepository) SetOwnInviteCode(ctx context.Context, principal CustomerPrincipal, defaultRate float64, rotate bool, now time.Time) (string, float64, error) {
	if !agentSystemEnabled() {
		return "", 0, ErrAgentDisabled
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := assertParentMayOpenChildren(ctx, tx, principal.OrganizationID); err != nil {
		return "", 0, err
	}
	var parentRate float64
	var existingCode sql.NullString
	if err := tx.QueryRow(ctx, `SELECT rate::float8, invite_code FROM customer_organizations WHERE id=$1 FOR UPDATE`, principal.OrganizationID).Scan(&parentRate, &existingCode); err != nil {
		return "", 0, err
	}
	if defaultRate <= 0 {
		defaultRate = parentRate
	}
	if defaultRate < parentRate {
		return "", 0, ErrAgentRateInvalid
	}
	if err := assertActiveTierRate(ctx, tx, defaultRate); err != nil {
		return "", 0, err
	}
	code := ""
	if rotate || !existingCode.Valid || existingCode.String == "" {
		code, err = newAgentInviteCode()
		if err != nil {
			return "", 0, err
		}
	} else {
		code = existingCode.String
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_organizations
		SET invite_code=$2, invite_default_rate=$3, invite_code_active=TRUE, updated_at=$4
		WHERE id=$1`, principal.OrganizationID, code, defaultRate, now.UTC()); err != nil {
		return "", 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, err
	}
	return code, defaultRate, nil
}

func (repository *CustomerRepository) SetOwnContactInfo(ctx context.Context, principal CustomerPrincipal, raw string, now time.Time) (string, error) {
	if !agentSystemEnabled() {
		return "", ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil || strings.TrimSpace(principal.OrganizationID) == "" {
		return "", errors.New("customer repository is not initialized")
	}
	contact, err := normalizeAgentContactInfo(raw)
	if err != nil {
		return "", err
	}
	tag, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_organizations
		SET contact_info=$2, updated_at=$3
		WHERE id=$1`, principal.OrganizationID, contact, now.UTC())
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", ErrAgentForbidden
	}
	return contact, nil
}

func (repository *CustomerRepository) SetOwnAnnouncement(ctx context.Context, principal CustomerPrincipal, raw string, now time.Time) (string, error) {
	if !agentSystemEnabled() {
		return "", ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil || strings.TrimSpace(principal.OrganizationID) == "" {
		return "", errors.New("customer repository is not initialized")
	}
	announcement, err := normalizeAgentContactInfo(raw)
	if err != nil {
		return "", err
	}
	tag, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_organizations
		SET announcement=$2, updated_at=$3
		WHERE id=$1`, principal.OrganizationID, announcement, now.UTC())
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", ErrAgentForbidden
	}
	return announcement, nil
}

func (repository *CustomerRepository) MintAgentRedeemCodes(ctx context.Context, principal CustomerPrincipal, input AdminRedeemCodeInput, now time.Time) (AdminRedeemCodeGeneration, error) {
	if !agentSystemEnabled() {
		return AdminRedeemCodeGeneration{}, ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AdminRedeemCodeGeneration{}, errors.New("customer repository is not initialized")
	}
	label := strings.TrimSpace(input.Label)
	if input.AmountFen < minimumRedeemAmountFen || input.AmountFen > maximumRedeemAmountFen || input.Quantity < 1 || input.Quantity > maximumRedeemQuantity || len(label) > 120 {
		return AdminRedeemCodeGeneration{}, errors.New("redeem code batch fields are invalid")
	}
	total := input.AmountFen * int64(input.Quantity)
	now = now.UTC()
	codes := make([]string, input.Quantity)
	for i := range codes {
		code, err := newRedeemCode()
		if err != nil {
			return AdminRedeemCodeGeneration{}, err
		}
		codes[i] = code
	}
	batchID, err := newSupplyID()
	if err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	publicID, err := newRedeemBatchPublicID()
	if err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var issuerRate float64
	if err := tx.QueryRow(ctx, `
		SELECT rate::float8
		FROM customer_organizations
		WHERE id=$1 AND status='active'
		FOR UPDATE`, principal.OrganizationID).Scan(&issuerRate); err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	walletID, posted, held, err := lockWalletAvailable(ctx, tx, principal.OrganizationID, now)
	if err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	if posted-held < total {
		return AdminRedeemCodeGeneration{}, ErrAgentInsufficientBalance
	}
	if err := debitWalletPosted(ctx, tx, walletID, total, now); err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	ledgerID, err := newSupplyID()
	if err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_cdk_mint',$3,$4,$5)`, ledgerID, walletID, -total, "mint "+publicID, now); err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	var expiresAt *time.Time
	if input.ExpiresAt != nil {
		expires := input.ExpiresAt.UTC()
		if !expires.After(now) {
			return AdminRedeemCodeGeneration{}, errors.New("redeem code expiry must be in the future")
		}
		expiresAt = &expires
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_redeem_batches(id, public_id, label, amount_fen, quantity, created_by, expires_at, created_at, issuer_organization_id, issuer_rate_snapshot)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, batchID, publicID, label, input.AmountFen, input.Quantity, principal.Account, expiresAt, now, principal.OrganizationID, issuerRate); err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	for _, code := range codes {
		codeID, idErr := newSupplyID()
		if idErr != nil {
			return AdminRedeemCodeGeneration{}, idErr
		}
		parts := strings.Split(code, "-")
		prefix := strings.Join(parts[:3], "-") + "-…"
		if _, err := tx.Exec(ctx, `
			INSERT INTO customer_redeem_codes(id, batch_id, code_sha256, code_prefix, state, created_at)
			VALUES ($1,$2,$3,$4,'unused',$5)`, codeID, batchID, customerTokenDigest(code), prefix, now); err != nil {
			return AdminRedeemCodeGeneration{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return AdminRedeemCodeGeneration{}, err
	}
	batch := AdminRedeemCodeBatch{
		PublicID: publicID, Label: label, AmountFen: input.AmountFen, Quantity: input.Quantity,
		AvailableCount: input.Quantity, UnusedCount: input.Quantity, CreatedBy: principal.Account,
		ExpiresAt: expiresAt, CreatedAt: now,
	}
	return AdminRedeemCodeGeneration{Batch: batch, Codes: codes}, nil
}

func (repository *CustomerRepository) ListAgentCDKBatches(ctx context.Context, principal CustomerPrincipal, query AgentCDKBatchListQuery, now time.Time) (CustomerAgentCDKBatchesResponse, error) {
	var out CustomerAgentCDKBatchesResponse
	query, err := normalizeAgentCDKBatchListQuery(query)
	if err != nil {
		return out, err
	}
	out.Page = query.Page
	out.PageSize = query.PageSize
	out.LastPage = 1
	out.Batches = make([]AdminRedeemCodeBatch, 0)
	if !agentSystemEnabled() {
		return out, ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return out, errors.New("customer repository is not initialized")
	}
	now = now.UTC()
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM customer_redeem_batches
		WHERE issuer_organization_id = $1`, principal.OrganizationID).Scan(&out.Total); err != nil {
		return out, err
	}
	out.LastPage = agentListLastPage(out.Total, query.PageSize)
	if out.Total == 0 {
		return out, nil
	}
	rows, err := repository.database.pool.Query(ctx, `
		WITH page AS (
			SELECT id, public_id, label, amount_fen, quantity, created_by, expires_at, created_at
			FROM customer_redeem_batches
			WHERE issuer_organization_id = $1
			ORDER BY created_at DESC, id DESC
			LIMIT $3 OFFSET $4
		)
		SELECT page.public_id, page.label, page.amount_fen, page.quantity, page.created_by, page.expires_at, page.created_at,
			COUNT(*) FILTER (WHERE code.state = 'unused' AND (page.expires_at IS NULL OR page.expires_at > $2)),
			COUNT(*) FILTER (WHERE code.state = 'unused'),
			COUNT(*) FILTER (WHERE code.state = 'redeemed'),
			COUNT(*) FILTER (WHERE code.state = 'revoked'),
			COUNT(*) FILTER (WHERE code.state = 'unused' AND page.expires_at IS NOT NULL AND page.expires_at <= $2)
		FROM page
		LEFT JOIN customer_redeem_codes code ON code.batch_id = page.id
		GROUP BY page.id, page.public_id, page.label, page.amount_fen, page.quantity, page.created_by, page.expires_at, page.created_at
		ORDER BY page.created_at DESC, page.id DESC`,
		principal.OrganizationID, now, query.PageSize, (query.Page-1)*query.PageSize)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var batch AdminRedeemCodeBatch
		if err := rows.Scan(&batch.PublicID, &batch.Label, &batch.AmountFen, &batch.Quantity, &batch.CreatedBy, &batch.ExpiresAt, &batch.CreatedAt,
			&batch.AvailableCount, &batch.UnusedCount, &batch.RedeemedCount, &batch.RevokedCount, &batch.ExpiredCount); err != nil {
			return out, err
		}
		out.Batches = append(out.Batches, batch)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) AdminSetTopAgent(ctx context.Context, actor AdminActor, organizationPublicID string, isTop bool, now time.Time) error {
	if !actor.can(adminRoleAdmin) {
		return ErrAdminForbidden
	}
	organizationPublicID = strings.TrimSpace(organizationPublicID)
	if organizationPublicID == "" {
		return ErrAgentRateInvalid
	}
	query := `
		UPDATE customer_organizations SET is_top_agent=$2, updated_at=$3
		WHERE public_id=$1`
	if isTop {
		query += ` AND rate=1.0`
	}
	tag, err := repository.database.pool.Exec(ctx, query, organizationPublicID, isTop, now.UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrAgentInviteInvalid
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "agent.top_agent.set", "organization", organizationPublicID, map[string]any{"is_top_agent": isTop}, now.UTC())
	return nil
}

func (repository *CustomerRepository) PreviewAgentTopup(ctx context.Context, principal CustomerPrincipal, childPublicID string, creditFen int64) (AgentTopupPreview, error) {
	if err := assertAgentCreditFen(creditFen); err != nil {
		return AgentTopupPreview{}, err
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AgentTopupPreview{}, errors.New("customer repository is not initialized")
	}
	target, err := lookupAgentOrg(ctx, repository.database.pool, childPublicID)
	if err != nil {
		return AgentTopupPreview{}, err
	}
	_, payerAdmin, payerCross, err := loadPayerAgentFlags(ctx, repository.database.pool, principal.OrganizationID)
	if err != nil {
		return AgentTopupPreview{}, err
	}
	cross, err := authorizeAgentTopup(principal.OrganizationID, payerAdmin, payerCross, target, childPublicID)
	if err != nil {
		return AgentTopupPreview{}, err
	}
	var parentRate float64
	if err := repository.database.pool.QueryRow(ctx, `SELECT rate::float8 FROM customer_organizations WHERE id=$1`, principal.OrganizationID).Scan(&parentRate); err != nil {
		return AgentTopupPreview{}, err
	}
	if !cross && target.Rate < parentRate {
		return AgentTopupPreview{}, ErrAgentRateInvalid
	}
	debit := agentTopupDebitFen(creditFen, parentRate, target.Rate)
	return AgentTopupPreview{
		ChildOrganizationPublic: target.PublicID,
		Uid:                     target.UID,
		Account:                 target.Account,
		CreditFen:               creditFen,
		DebitFen:                debit,
		ParentRate:              parentRate,
		ChildRate:               target.Rate,
		EstimatedSpreadFen:      creditFen - debit,
		Cross:                   cross,
	}, nil
}

type agentRateChangeState struct {
	preview       AgentRateChangePreview
	childID       string
	walletID      string
	postedFen     int64
	residualHeld  int64
	unusedCDKs    int
	cooldownUntil *time.Time
}

func (repository *CustomerRepository) inspectChildRateChange(ctx context.Context, tx pgx.Tx, principal CustomerPrincipal, childPublicID string, newRate float64, now time.Time, lock bool) (agentRateChangeState, error) {
	if !isLegalAgentRate(newRate) {
		return agentRateChangeState{}, ErrAgentRateInvalid
	}
	lockClause := ""
	if lock {
		lockClause = " FOR UPDATE"
	}
	var parentRate float64
	var allowChange bool
	if err := tx.QueryRow(ctx, `SELECT rate::float8 FROM customer_organizations WHERE id=$1`+lockClause, principal.OrganizationID).Scan(&parentRate); err != nil {
		return agentRateChangeState{}, err
	}
	err := tx.QueryRow(ctx, `
		SELECT allow_change_rate FROM agent_rate_tiers
		WHERE status='active' AND abs(rate - $1::numeric) < 0.0000005`, parentRate).Scan(&allowChange)
	if errors.Is(err, pgx.ErrNoRows) || !allowChange {
		return agentRateChangeState{}, ErrAgentForbidden
	}
	if err != nil {
		return agentRateChangeState{}, err
	}
	if rateToMicros(newRate) < rateToMicros(parentRate) {
		return agentRateChangeState{}, ErrAgentRateInvalid
	}
	if err := assertActiveTierRate(ctx, tx, newRate); err != nil {
		return agentRateChangeState{}, err
	}

	target, lookupErr := lookupAgentOrg(ctx, tx, childPublicID)
	if lookupErr != nil {
		return agentRateChangeState{}, lookupErr
	}
	childID := target.ID
	parentID := target.ParentID
	currentRate := target.Rate
	isTop := target.IsTop
	if lock {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM customer_organizations WHERE id=$1 FOR UPDATE`, childID); err != nil {
			return agentRateChangeState{}, err
		}
	}
	if isTop || !parentID.Valid || parentID.String != principal.OrganizationID {
		return agentRateChangeState{}, ErrAgentNotDirectChild
	}
	var childInvert bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM customer_organizations
			WHERE parent_organization_id=$1 AND status='active' AND rate::float8 < $2::float8
		)`, childID, newRate).Scan(&childInvert); err != nil {
		return agentRateChangeState{}, err
	}
	if childInvert {
		return agentRateChangeState{}, ErrAgentRateInvalid
	}

	var walletID string
	var posted, walletVersion int64
	if err := tx.QueryRow(ctx, `
		SELECT id, posted_balance_fen, version FROM customer_wallets
		WHERE organization_id=$1`+lockClause, childID).Scan(&walletID, &posted, &walletVersion); err != nil {
		return agentRateChangeState{}, err
	}
	var activeHeld, residualHeld int64
	if err := tx.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN state IN ('held','uncertain') AND expires_at > $2
				THEN GREATEST(original_fen-captured_fen-released_fen, 0) ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state IN ('held','uncertain')
				THEN GREATEST(original_fen-captured_fen-released_fen, 0) ELSE 0 END), 0)
		FROM customer_wallet_holds WHERE wallet_id=$1`, walletID, now).Scan(&activeHeld, &residualHeld); err != nil {
		return agentRateChangeState{}, err
	}
	available := posted - activeHeld
	if available < 0 {
		return agentRateChangeState{}, ErrAgentExpectedStateConflict
	}
	newAvailable := agentRevaluedAvailableFen(available, currentRate, newRate)
	burned := available - newAvailable

	var unusedCDKs int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM customer_redeem_batches batch
		JOIN customer_redeem_codes code ON code.batch_id=batch.id
		WHERE batch.issuer_organization_id=$1 AND code.state='unused'`, childID).Scan(&unusedCDKs); err != nil {
		return agentRateChangeState{}, err
	}
	var lastChanged sql.NullTime
	if err := tx.QueryRow(ctx, `
		SELECT MAX(created_at) FROM agent_rate_change_audits
		WHERE target_organization_id=$1 AND old_rate <> new_rate`, childID).Scan(&lastChanged); err != nil {
		return agentRateChangeState{}, err
	}

	blockers := make([]string, 0, 3)
	var cooldownUntil *time.Time
	isDecrease := rateToMicros(newRate) < rateToMicros(currentRate)
	if isDecrease && residualHeld > 0 {
		blockers = append(blockers, "residual_hold")
	}
	if isDecrease && unusedCDKs > 0 {
		blockers = append(blockers, "unused_self_issued_cdk")
	}
	if rateToMicros(newRate) != rateToMicros(currentRate) && lastChanged.Valid {
		until := lastChanged.Time.UTC().Add(24 * time.Hour)
		if until.After(now) {
			cooldownUntil = &until
			blockers = append(blockers, "cooldown")
		}
	}
	preview := AgentRateChangePreview{
		ChildOrganizationPublic: target.PublicID,
		Uid:                     target.UID,
		CurrentRate:             currentRate,
		NewRate:                 newRate,
		PostedFen:               posted,
		HeldFen:                 activeHeld,
		AvailableFen:            available,
		NewAvailableFen:         newAvailable,
		BurnedFen:               burned,
		WalletVersion:           walletVersion,
		CanCommit:               len(blockers) == 0,
		Blockers:                blockers,
		CooldownUntil:           cooldownUntil,
	}
	return agentRateChangeState{
		preview: preview, childID: childID, walletID: walletID, postedFen: posted,
		residualHeld: residualHeld, unusedCDKs: unusedCDKs, cooldownUntil: cooldownUntil,
	}, nil
}

func (repository *CustomerRepository) PreviewChildRateChange(ctx context.Context, principal CustomerPrincipal, childPublicID string, newRate float64, now time.Time) (AgentRateChangePreview, error) {
	if !agentSystemEnabled() {
		return AgentRateChangePreview{}, ErrAgentDisabled
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return AgentRateChangePreview{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	state, err := repository.inspectChildRateChange(ctx, tx, principal, childPublicID, newRate, now.UTC(), false)
	if err != nil {
		return AgentRateChangePreview{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AgentRateChangePreview{}, err
	}
	return state.preview, nil
}

func (repository *CustomerRepository) CommitChildRateChange(ctx context.Context, principal CustomerPrincipal, input AgentRateChangeInput, now time.Time) (AgentRateChangeResult, error) {
	if !agentSystemEnabled() {
		return AgentRateChangeResult{}, ErrAgentDisabled
	}
	input.ChildOrganizationPublic = agentTargetKey(input.Uid, input.ChildOrganizationPublic)
	input.IdempotencyKey = strings.TrimSpace(input.IdempotencyKey)
	if input.ChildOrganizationPublic == "" || len(input.IdempotencyKey) < 8 || len(input.IdempotencyKey) > 128 {
		return AgentRateChangeResult{}, ErrAgentRateInvalid
	}
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return AgentRateChangeResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize an actor's rate commits before reading the idempotency audit so
	// concurrent first-use requests with the same key replay instead of racing
	// into the unique constraint.
	var actorLockID string
	if err := tx.QueryRow(ctx, `
		SELECT id FROM customer_organizations WHERE id=$1 FOR UPDATE`,
		principal.OrganizationID).Scan(&actorLockID); err != nil {
		return AgentRateChangeResult{}, err
	}

	var existing AgentRateChangeResult
	var existingTarget, expectedChild string
	err = tx.QueryRow(ctx, `
		SELECT target.public_id, target.id::text, audit.old_rate::float8, audit.new_rate::float8,
			audit.old_available_fen, audit.new_available_fen, audit.burned_fen
		FROM agent_rate_change_audits audit
		JOIN customer_organizations target ON target.id=audit.target_organization_id
		WHERE audit.actor_organization_id=$1 AND audit.idempotency_key=$2`,
		principal.OrganizationID, input.IdempotencyKey).Scan(
		&existing.ChildOrganizationPublic, &existingTarget, &existing.OldRate, &existing.NewRate,
		&existing.OldAvailableFen, &existing.NewAvailableFen, &existing.BurnedFen)
	if err == nil {
		resolved, lookupErr := lookupAgentOrg(ctx, tx, input.ChildOrganizationPublic)
		if lookupErr != nil {
			return AgentRateChangeResult{}, lookupErr
		}
		expectedChild = resolved.ID
		if existingTarget != expectedChild ||
			rateToMicros(existing.NewRate) != rateToMicros(input.NewRate) {
			return AgentRateChangeResult{}, ErrAgentIdempotencyConflict
		}
		if err := tx.Commit(ctx); err != nil {
			return AgentRateChangeResult{}, err
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return AgentRateChangeResult{}, err
	}

	state, err := repository.inspectChildRateChange(ctx, tx, principal, input.ChildOrganizationPublic, input.NewRate, now, true)
	if err != nil {
		return AgentRateChangeResult{}, err
	}
	if rateToMicros(input.ExpectedRate) != rateToMicros(state.preview.CurrentRate) ||
		input.ExpectedAvailableFen != state.preview.AvailableFen ||
		input.ExpectedWalletVersion != state.preview.WalletVersion {
		return AgentRateChangeResult{}, ErrAgentExpectedStateConflict
	}
	if state.residualHeld > 0 && rateToMicros(input.NewRate) < rateToMicros(state.preview.CurrentRate) {
		return AgentRateChangeResult{}, ErrAgentRateResidualHold
	}
	if state.unusedCDKs > 0 && rateToMicros(input.NewRate) < rateToMicros(state.preview.CurrentRate) {
		return AgentRateChangeResult{}, ErrAgentRateUnusedCDK
	}
	if state.cooldownUntil != nil {
		return AgentRateChangeResult{}, ErrAgentRateCooldown
	}

	result := AgentRateChangeResult{
		ChildOrganizationPublic: state.preview.ChildOrganizationPublic,
		OldRate:                 state.preview.CurrentRate,
		NewRate:                 input.NewRate,
		OldAvailableFen:         state.preview.AvailableFen,
		NewAvailableFen:         state.preview.NewAvailableFen,
		BurnedFen:               state.preview.BurnedFen,
	}
	noOp := rateToMicros(input.NewRate) == rateToMicros(state.preview.CurrentRate)
	newPosted := state.postedFen - state.preview.BurnedFen
	if !noOp {
		tag, err := tx.Exec(ctx, `
			UPDATE customer_wallets
			SET posted_balance_fen=$2, version=version+1, updated_at=$3
			WHERE id=$1 AND version=$4`, state.walletID, newPosted, now, state.preview.WalletVersion)
		if err != nil {
			return AgentRateChangeResult{}, err
		}
		if tag.RowsAffected() != 1 {
			return AgentRateChangeResult{}, ErrAgentExpectedStateConflict
		}
		if state.preview.BurnedFen > 0 {
			ledgerID, idErr := newSupplyID()
			if idErr != nil {
				return AgentRateChangeResult{}, idErr
			}
			note := fmt.Sprintf("agent_rate_revaluation %.1f->%.1f", state.preview.CurrentRate, input.NewRate)
			if _, err := tx.Exec(ctx, `
				INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at)
				VALUES ($1,$2,'agent_rate_revaluation_burn',$3,$4,$5)`,
				ledgerID, state.walletID, -state.preview.BurnedFen, note, now); err != nil {
				return AgentRateChangeResult{}, err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE customer_organizations
			SET rate=$2,
				invite_default_rate=CASE
					WHEN invite_code_active AND invite_default_rate < $2 THEN $2
					ELSE invite_default_rate
				END,
				updated_at=$3
			WHERE id=$1`,
			state.childID, input.NewRate, now); err != nil {
			return AgentRateChangeResult{}, err
		}
	}
	auditID, err := newSupplyID()
	if err != nil {
		return AgentRateChangeResult{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_rate_change_audits(
			id, actor_organization_id, actor_user_id, target_organization_id, idempotency_key,
			expected_rate, expected_available_fen, expected_wallet_version,
			old_rate, new_rate, old_posted_fen, new_posted_fen,
			old_available_fen, new_available_fen, burned_fen, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		auditID, principal.OrganizationID, principal.UserID, state.childID, input.IdempotencyKey,
		input.ExpectedRate, input.ExpectedAvailableFen, input.ExpectedWalletVersion,
		state.preview.CurrentRate, input.NewRate, state.postedFen, newPosted,
		state.preview.AvailableFen, state.preview.NewAvailableFen, state.preview.BurnedFen, now); err != nil {
		return AgentRateChangeResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AgentRateChangeResult{}, err
	}
	return result, nil
}

// ResetChildPassword mirrors wk user_czmm: parent (or admin-equivalent top) resets a direct child's login password.
func (repository *CustomerRepository) ResetChildPassword(ctx context.Context, principal CustomerPrincipal, childPublicID, newPassword string, now time.Time) (tempPassword string, err error) {
	if !agentSystemEnabled() {
		return "", ErrAgentDisabled
	}
	childPublicID = strings.TrimSpace(childPublicID)
	if childPublicID == "" {
		return "", ErrAgentNotDirectChild
	}
	if newPassword == "" {
		newPassword, err = generateAgentTempPassword()
		if err != nil {
			return "", err
		}
	}
	if err := validateCustomerPassword(newPassword); err != nil {
		return "", err
	}
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var childOrgID, ownerUserID string
	var parentID sql.NullString
	target, lookupErr := lookupAgentOrg(ctx, tx, childPublicID)
	if lookupErr != nil {
		return "", lookupErr
	}
	childOrgID = target.ID
	parentID = target.ParentID
	if err := tx.QueryRow(ctx, `
		SELECT u.id
		FROM customer_users u
		WHERE u.organization_id=$1 AND u.role_code='customer_owner'
		ORDER BY u.created_at ASC
		LIMIT 1`, childOrgID).Scan(&ownerUserID); err != nil {
		return "", ErrAgentNotDirectChild
	}
	if childOrgID == principal.OrganizationID {
		return "", ErrAgentSelfTopup
	}
	if !parentID.Valid || parentID.String != principal.OrganizationID {
		return "", ErrAgentNotDirectChild
	}
	hash, err := hashPasswordForCustomer(newPassword)
	if err != nil {
		return "", err
	}
	tag, err := tx.Exec(ctx, `UPDATE customer_users SET password_hash=$2, updated_at=$3 WHERE id=$1`, ownerUserID, hash, now)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", ErrAgentNotDirectChild
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return newPassword, nil
}

func generateAgentTempPassword() (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, 12)
	for i := range out {
		out[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	// Ensure complexity for validateCustomerPassword.
	pass := "Aa1" + string(out)
	return pass, nil
}

func (repository *CustomerRepository) RevokeAgentCDKBatch(ctx context.Context, principal CustomerPrincipal, batchPublicID string, now time.Time) (refundedFen int64, revoked int, err error) {
	if !agentSystemEnabled() {
		return 0, 0, ErrAgentDisabled
	}
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var batchID string
	var amountFen int64
	var issuer sql.NullString
	if err := tx.QueryRow(ctx, `
		SELECT id, amount_fen, issuer_organization_id::text FROM customer_redeem_batches
		WHERE public_id=$1 FOR UPDATE`, strings.TrimSpace(batchPublicID)).Scan(&batchID, &amountFen, &issuer); err != nil {
		return 0, 0, ErrAgentInviteInvalid
	}
	if !issuer.Valid || issuer.String != principal.OrganizationID {
		return 0, 0, ErrAgentForbidden
	}
	rows, err := tx.Query(ctx, `
		SELECT id FROM customer_redeem_codes
		WHERE batch_id=$1 AND state='unused'
		FOR UPDATE`, batchID)
	if err != nil {
		return 0, 0, err
	}
	codeIDs := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, 0, err
		}
		codeIDs = append(codeIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if len(codeIDs) == 0 {
		return 0, 0, nil
	}
	for _, id := range codeIDs {
		if _, err := tx.Exec(ctx, `UPDATE customer_redeem_codes SET state='revoked' WHERE id=$1 AND state='unused'`, id); err != nil {
			return 0, 0, err
		}
	}
	refund := amountFen * int64(len(codeIDs))
	walletID, _, _, err := lockWalletAvailable(ctx, tx, principal.OrganizationID, now)
	if err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen = posted_balance_fen + $2, version=version+1, updated_at=$3 WHERE id=$1`, walletID, refund, now); err != nil {
		return 0, 0, err
	}
	ledgerID, err := newSupplyID()
	if err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_cdk_mint_refund',$3,$4,$5)`, ledgerID, walletID, refund, "revoke "+batchPublicID, now); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	repository.wakeBalanceBlockedAutoReplenish(ctx, principal.OrganizationID)
	return refund, len(codeIDs), nil
}
