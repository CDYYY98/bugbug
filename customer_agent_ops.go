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
	if name == "" || tier.Rate <= 0 || tier.OpenFeeFen < 0 {
		return AgentRateTier{}, ErrAgentTierInvalid
	}
	if err := assertRateMeetsFloor(tier.Rate); err != nil {
		return AgentRateTier{}, err
	}
	status := tier.Status
	if status == "" {
		status = "active"
	}
	if status != "active" && status != "disabled" {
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
	Code            string    `json:"code"`
	DefaultRate     float64   `json:"default_rate"`
	Active          bool      `json:"active"`
	CreatedBy       string    `json:"created_by"`
	CreatedAt       time.Time `json:"created_at"`
	MaxRedemptions  int       `json:"max_redemptions"`
	RedemptionCount int       `json:"redemption_count"`
}

func (repository *CustomerRepository) CreatePlatformInviteCode(ctx context.Context, actor AdminActor, defaultRate float64, maxRedemptions int, now time.Time) (PlatformInviteCode, error) {
	if !actor.can(adminRoleAdmin) {
		return PlatformInviteCode{}, ErrAdminForbidden
	}
	if defaultRate <= 0 {
		return PlatformInviteCode{}, ErrAgentRateInvalid
	}
	if maxRedemptions < 1 {
		maxRedemptions = 1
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
		INSERT INTO agent_platform_invite_codes(id, code, default_rate, active, created_by, created_at, max_redemptions, redemption_count)
		VALUES ($1,$2,$3,TRUE,$4,$5,$6,0)`, id, code, defaultRate, actor.Username, now, maxRedemptions); err != nil {
		return PlatformInviteCode{}, fmt.Errorf("create platform invite: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return PlatformInviteCode{}, err
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "agent.platform_invite.create", "platform_invite", code, map[string]any{"default_rate": defaultRate, "max_redemptions": maxRedemptions}, now)
	return PlatformInviteCode{Code: code, DefaultRate: defaultRate, Active: true, CreatedBy: actor.Username, CreatedAt: now, MaxRedemptions: maxRedemptions}, nil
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
		SELECT code, default_rate::float8, active, created_by, created_at, max_redemptions, redemption_count
		FROM agent_platform_invite_codes ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PlatformInviteCode, 0)
	for rows.Next() {
		var item PlatformInviteCode
		if err := rows.Scan(&item.Code, &item.DefaultRate, &item.Active, &item.CreatedBy, &item.CreatedAt, &item.MaxRedemptions, &item.RedemptionCount); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) LoadOrganizationAgentMeta(ctx context.Context, organizationID string) (rate float64, isTop bool, err error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || organizationID == "" {
		return 1, false, errors.New("customer repository is not initialized")
	}
	err = repository.database.pool.QueryRow(ctx, `
		SELECT COALESCE(rate::float8, 1), COALESCE(is_top_agent, FALSE)
		FROM customer_organizations WHERE id=$1`, organizationID).Scan(&rate, &isTop)
	if err != nil {
		return 1, false, err
	}
	if rate <= 0 {
		rate = 1
	}
	return rate, isTop, nil
}

func (repository *CustomerRepository) ListDirectChildren(ctx context.Context, principal CustomerPrincipal, now time.Time) ([]AgentChildSummary, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT org.public_id, org.display_name, COALESCE(u.login_normalized,''), org.rate::float8, org.is_top_agent,
			COALESCE(w.posted_balance_fen,0),
			COALESCE(w.posted_balance_fen,0) - COALESCE((
				SELECT SUM(CASE WHEN h.state IN ('held','uncertain') AND h.expires_at > $2
					THEN h.original_fen-h.captured_fen-h.released_fen ELSE 0 END)
				FROM customer_wallet_holds h WHERE h.wallet_id = w.id
			),0)
		FROM customer_organizations org
		LEFT JOIN LATERAL (
			SELECT login_normalized FROM customer_users
			WHERE organization_id = org.id AND role_code='customer_owner' ORDER BY created_at LIMIT 1
		) u ON TRUE
		LEFT JOIN customer_wallets w ON w.organization_id = org.id
		WHERE org.parent_organization_id = $1 AND org.status='active'
		ORDER BY org.created_at DESC`, principal.OrganizationID, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentChildSummary, 0)
	for rows.Next() {
		var child AgentChildSummary
		if err := rows.Scan(&child.OrganizationPublic, &child.OrganizationName, &child.Account, &child.Rate, &child.IsTopAgent, &child.BalanceFen, &child.AvailableFen); err != nil {
			return nil, err
		}
		out = append(out, child)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) AgentTopup(ctx context.Context, principal CustomerPrincipal, childPublicID string, creditFen int64, idempotencyKey string, now time.Time) (AgentTopupResult, error) {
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
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return AgentTopupResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existingChildID string
	var existingCredit, existingDebit int64
	err = tx.QueryRow(ctx, `
		SELECT child_organization_id::text, credit_fen, debit_fen FROM agent_topup_idempotency
		WHERE organization_id=$1 AND idempotency_key=$2`, principal.OrganizationID, idempotencyKey).Scan(&existingChildID, &existingCredit, &existingDebit)
	if err == nil {
		var existingPublic string
		_ = tx.QueryRow(ctx, `SELECT public_id FROM customer_organizations WHERE id=$1`, existingChildID).Scan(&existingPublic)
		if existingPublic != childPublicID || existingCredit != creditFen {
			return AgentTopupResult{}, ErrAgentIdempotencyConflict
		}
		_, _, parentPosted, parentHeld, childPosted, childHeld, lockErr := lockWalletsOrdered(ctx, tx, principal.OrganizationID, existingChildID, now)
		if lockErr != nil {
			return AgentTopupResult{}, lockErr
		}
		if err := tx.Commit(ctx); err != nil {
			return AgentTopupResult{}, err
		}
		return AgentTopupResult{
			ChildOrganizationPublic: existingPublic,
			CreditFen:               existingCredit,
			DebitFen:                existingDebit,
			ParentAvailableFen:      parentPosted - parentHeld,
			ChildAvailableFen:       childPosted - childHeld,
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return AgentTopupResult{}, err
	}

	var childOrgID string
	var childRate, parentRate float64
	var parentID sql.NullString
	if err := tx.QueryRow(ctx, `
		SELECT rate::float8 FROM customer_organizations
		WHERE id=$1 FOR SHARE`, principal.OrganizationID).Scan(&parentRate); err != nil {
		return AgentTopupResult{}, err
	}
	if err := tx.QueryRow(ctx, `
		SELECT id, rate::float8, parent_organization_id::text FROM customer_organizations
		WHERE public_id=$1 AND status='active'
		FOR SHARE`, childPublicID).Scan(&childOrgID, &childRate, &parentID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AgentTopupResult{}, ErrAgentNotDirectChild
		}
		return AgentTopupResult{}, err
	}
	if childOrgID == principal.OrganizationID {
		return AgentTopupResult{}, ErrAgentSelfTopup
	}
	if !parentID.Valid || parentID.String != principal.OrganizationID {
		return AgentTopupResult{}, ErrAgentNotDirectChild
	}
	if childRate < parentRate {
		return AgentTopupResult{}, ErrAgentRateInvalid
	}
	debit := agentTopupDebitFen(creditFen, parentRate, childRate)
	if debit < 1 {
		return AgentTopupResult{}, ErrAgentRateInvalid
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
	note := fmt.Sprintf("agent_topup child=%s credit=%d", childPublicID, creditFen)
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
	return AgentTopupResult{
		ChildOrganizationPublic: childPublicID,
		CreditFen:               creditFen,
		DebitFen:                debit,
		ParentAvailableFen:      parentPosted - parentHeld - debit,
		ChildAvailableFen:       childPosted - childHeld + creditFen,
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
		note := fmt.Sprintf("agent_topup child=%s credit=%d", publicID, input.InitialCreditFen)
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
			return CustomerPrincipal{}, ErrAgentRateInvalid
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
	return CustomerPrincipal{
		UserID: userID, OrganizationID: organizationID, OrganizationPublic: publicID, OrganizationName: orgName,
		Account: login, Email: email, DisplayName: login, Role: "customer_owner", EmailVerified: true,
		Rate: input.Rate, IsTopAgent: false,
	}, nil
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
		INSERT INTO customer_redeem_batches(id, public_id, label, amount_fen, quantity, created_by, expires_at, created_at, issuer_organization_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, batchID, publicID, label, input.AmountFen, input.Quantity, principal.Account, expiresAt, now, principal.OrganizationID); err != nil {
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

func (repository *CustomerRepository) ListAgentCDKBatches(ctx context.Context, principal CustomerPrincipal, now time.Time, limit int) ([]AdminRedeemCodeBatch, error) {
	if !agentSystemEnabled() {
		return nil, ErrAgentDisabled
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT batch.public_id, batch.label, batch.amount_fen, batch.quantity, batch.created_by, batch.expires_at, batch.created_at,
			COUNT(*) FILTER (WHERE code.state = 'unused' AND (batch.expires_at IS NULL OR batch.expires_at > $2)),
			COUNT(*) FILTER (WHERE code.state = 'unused'),
			COUNT(*) FILTER (WHERE code.state = 'redeemed'),
			COUNT(*) FILTER (WHERE code.state = 'revoked'),
			COUNT(*) FILTER (WHERE code.state = 'unused' AND batch.expires_at IS NOT NULL AND batch.expires_at <= $2)
		FROM customer_redeem_batches batch
		JOIN customer_redeem_codes code ON code.batch_id = batch.id
		WHERE batch.issuer_organization_id = $1
		GROUP BY batch.id
		ORDER BY batch.created_at DESC
		LIMIT $3`, principal.OrganizationID, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AdminRedeemCodeBatch, 0)
	for rows.Next() {
		var batch AdminRedeemCodeBatch
		if err := rows.Scan(&batch.PublicID, &batch.Label, &batch.AmountFen, &batch.Quantity, &batch.CreatedBy, &batch.ExpiresAt, &batch.CreatedAt,
			&batch.AvailableCount, &batch.UnusedCount, &batch.RedeemedCount, &batch.RevokedCount, &batch.ExpiredCount); err != nil {
			return nil, err
		}
		out = append(out, batch)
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
	tag, err := repository.database.pool.Exec(ctx, `
		UPDATE customer_organizations SET is_top_agent=$2, updated_at=$3
		WHERE public_id=$1`, organizationPublicID, isTop, now.UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrAgentInviteInvalid
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "agent.top_agent.set", "organization", organizationPublicID, map[string]any{"is_top_agent": isTop}, now.UTC())
	return nil
}

func (repository *CustomerRepository) PreviewAgentTopup(ctx context.Context, principal CustomerPrincipal, childPublicID string, creditFen int64) (debitFen int64, err error) {
	if err := assertAgentCreditFen(creditFen); err != nil {
		return 0, err
	}
	var childRate, parentRate float64
	var parentID sql.NullString
	var childOrgID string
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT id, rate::float8, parent_organization_id::text FROM customer_organizations
		WHERE public_id=$1 AND status='active'`, strings.TrimSpace(childPublicID)).Scan(&childOrgID, &childRate, &parentID); err != nil {
		return 0, ErrAgentNotDirectChild
	}
	if !parentID.Valid || parentID.String != principal.OrganizationID {
		return 0, ErrAgentNotDirectChild
	}
	if err := repository.database.pool.QueryRow(ctx, `SELECT rate::float8 FROM customer_organizations WHERE id=$1`, principal.OrganizationID).Scan(&parentRate); err != nil {
		return 0, err
	}
	if childRate < parentRate {
		return 0, ErrAgentRateInvalid
	}
	return agentTopupDebitFen(creditFen, parentRate, childRate), nil
}

func (repository *CustomerRepository) ChangeChildRate(ctx context.Context, principal CustomerPrincipal, childPublicID string, newRate float64, now time.Time) error {
	if !agentSystemEnabled() {
		return ErrAgentDisabled
	}
	if newRate <= 0 {
		return ErrAgentRateInvalid
	}
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var parentRate float64
	var allowChange bool
	if err := tx.QueryRow(ctx, `SELECT rate::float8 FROM customer_organizations WHERE id=$1 FOR UPDATE`, principal.OrganizationID).Scan(&parentRate); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `
		SELECT allow_change_rate FROM agent_rate_tiers
		WHERE status='active' AND abs(rate - $1::numeric) < 0.0000005`, parentRate).Scan(&allowChange)
	if errors.Is(err, pgx.ErrNoRows) || !allowChange {
		return ErrAgentForbidden
	}
	if err != nil {
		return err
	}
	if newRate < parentRate {
		return ErrAgentRateInvalid // R-TREE-06: cannot go below parent
	}
	if err := assertActiveTierRate(ctx, tx, newRate); err != nil {
		return err
	}
	var childOrgID string
	var parentID sql.NullString
	var currentRate float64
	if err := tx.QueryRow(ctx, `
		SELECT id, parent_organization_id::text, rate::float8 FROM customer_organizations
		WHERE public_id=$1 AND status='active' FOR UPDATE`, strings.TrimSpace(childPublicID)).Scan(&childOrgID, &parentID, &currentRate); err != nil {
		return ErrAgentNotDirectChild
	}
	if !parentID.Valid || parentID.String != principal.OrganizationID {
		return ErrAgentNotDirectChild
	}
	if err := assertAgentRateDoesNotDecrease(currentRate, newRate); err != nil {
		return err
	}
	if rateToMicros(currentRate) == rateToMicros(newRate) {
		return tx.Commit(ctx)
	}
	var grandchildInvert bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM customer_organizations
			WHERE parent_organization_id=$1 AND status='active' AND rate::float8 < $2::float8
		)`, childOrgID, newRate).Scan(&grandchildInvert); err != nil {
		return err
	}
	if grandchildInvert {
		return ErrAgentRateInvalid // R-TREE-01/06: cannot invert deeper tree
	}
	tag, err := tx.Exec(ctx, `UPDATE customer_organizations SET rate=$2, updated_at=$3 WHERE id=$1`, childOrgID, newRate, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrAgentNotDirectChild
	}
	return tx.Commit(ctx)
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
	if err := tx.QueryRow(ctx, `
		SELECT org.id, org.parent_organization_id::text, u.id
		FROM customer_organizations org
		JOIN customer_users u ON u.organization_id = org.id AND u.role_code='customer_owner'
		WHERE org.public_id=$1 AND org.status='active'
		ORDER BY u.created_at ASC
		LIMIT 1`, childPublicID).Scan(&childOrgID, &parentID, &ownerUserID); err != nil {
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
	return refund, len(codeIDs), nil
}
