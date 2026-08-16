package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const maxAgentDeductReasonRunes = 200

func normalizeAgentDeductReason(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", ErrAgentRateInvalid
	}
	normalized := strings.ReplaceAll(raw, "\r\n", " ")
	normalized = strings.ReplaceAll(normalized, "\r", " ")
	normalized = strings.ReplaceAll(normalized, "\n", " ")
	normalized = strings.TrimSpace(normalized)
	if utf8.RuneCountInString(normalized) > maxAgentDeductReasonRunes {
		return "", ErrAgentRateInvalid
	}
	return normalized, nil
}

func (repository *CustomerRepository) AgentDeduct(ctx context.Context, principal CustomerPrincipal, childPublicID string, deductFen int64, idempotencyKey string, now time.Time) (AgentDeductResult, error) {
	preview, err := repository.PreviewAgentDeduct(ctx, principal, childPublicID, deductFen)
	if err != nil {
		return AgentDeductResult{}, err
	}
	return repository.agentDeduct(ctx, principal, childPublicID, deductFen, &preview.RefundFen, "", idempotencyKey, now)
}

func (repository *CustomerRepository) AgentDeductWithExpectedRefund(ctx context.Context, principal CustomerPrincipal, childPublicID string, deductFen int64, expectedRefundFen *int64, reason, idempotencyKey string, now time.Time) (AgentDeductResult, error) {
	return repository.agentDeduct(ctx, principal, childPublicID, deductFen, expectedRefundFen, reason, idempotencyKey, now)
}

func (repository *CustomerRepository) PreviewAgentDeduct(ctx context.Context, principal CustomerPrincipal, childPublicID string, deductFen int64) (AgentDeductPreview, error) {
	if !agentSystemEnabled() {
		return AgentDeductPreview{}, ErrAgentDisabled
	}
	if err := assertAgentCreditFen(deductFen); err != nil {
		return AgentDeductPreview{}, err
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AgentDeductPreview{}, errors.New("customer repository is not initialized")
	}
	target, err := lookupAgentOrg(ctx, repository.database.pool, childPublicID)
	if err != nil {
		return AgentDeductPreview{}, err
	}
	if err := authorizeAgentDeduct(principal.OrganizationID, target); err != nil {
		return AgentDeductPreview{}, err
	}
	var parentRate float64
	if err := repository.database.pool.QueryRow(ctx, `SELECT rate::float8 FROM customer_organizations WHERE id=$1`, principal.OrganizationID).Scan(&parentRate); err != nil {
		return AgentDeductPreview{}, err
	}
	if target.Rate < parentRate {
		return AgentDeductPreview{}, ErrAgentRateInvalid
	}
	refund := agentDeductRefundFen(deductFen, parentRate, target.Rate)
	if refund < 1 {
		return AgentDeductPreview{}, ErrAgentRateInvalid
	}
	now := time.Now().UTC()
	_, parentPosted, parentHeld, err := lockWalletAvailablePreview(ctx, repository.database.pool, principal.OrganizationID, now)
	if err != nil {
		return AgentDeductPreview{}, err
	}
	_, childPosted, childHeld, err := lockWalletAvailablePreview(ctx, repository.database.pool, target.ID, now)
	if err != nil {
		return AgentDeductPreview{}, err
	}
	return AgentDeductPreview{
		ChildOrganizationPublic: target.PublicID,
		Uid:                     target.UID,
		Account:                 target.Account,
		DeductFen:               deductFen,
		RefundFen:               refund,
		ParentRate:              parentRate,
		ChildRate:               target.Rate,
		EstimatedSpreadFen:      deductFen - refund,
		ChildAvailableFen:       childPosted - childHeld,
		ParentAvailableFen:      parentPosted - parentHeld,
	}, nil
}

func lockWalletAvailablePreview(ctx context.Context, querier agentRowQuerier, organizationID string, now time.Time) (walletID string, posted, held int64, err error) {
	if err = querier.QueryRow(ctx, `SELECT id, posted_balance_fen FROM customer_wallets WHERE organization_id = $1`, organizationID).Scan(&walletID, &posted); err != nil {
		return "", 0, 0, err
	}
	if err = querier.QueryRow(ctx, `
		SELECT COALESCE(SUM(CASE WHEN state IN ('held','uncertain') AND expires_at > $2
			THEN original_fen - captured_fen - released_fen ELSE 0 END), 0)
		FROM customer_wallet_holds WHERE wallet_id = $1`, walletID, now.UTC()).Scan(&held); err != nil {
		return "", 0, 0, err
	}
	return walletID, posted, held, nil
}

func (repository *CustomerRepository) agentDeduct(ctx context.Context, principal CustomerPrincipal, childPublicID string, deductFen int64, expectedRefundFen *int64, reason, idempotencyKey string, now time.Time) (AgentDeductResult, error) {
	if !agentSystemEnabled() {
		return AgentDeductResult{}, ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AgentDeductResult{}, errors.New("customer repository is not initialized")
	}
	childPublicID = strings.TrimSpace(childPublicID)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if childPublicID == "" || len(idempotencyKey) < 8 || len(idempotencyKey) > 128 {
		return AgentDeductResult{}, ErrAgentRateInvalid
	}
	if err := assertAgentCreditFen(deductFen); err != nil {
		return AgentDeductResult{}, err
	}
	if expectedRefundFen == nil {
		return AgentDeductResult{}, ErrAgentDeductExpectedRequired
	}
	reason, err := normalizeAgentDeductReason(reason)
	if err != nil {
		return AgentDeductResult{}, err
	}
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return AgentDeductResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	target, err := lookupAgentOrg(ctx, tx, childPublicID)
	if err != nil {
		return AgentDeductResult{}, err
	}
	var existingChildID string
	var existingDeduct, existingRefund int64
	err = tx.QueryRow(ctx, `
		SELECT child_organization_id::text, deduct_fen, refund_fen FROM agent_deduct_idempotency
		WHERE organization_id=$1 AND idempotency_key=$2`, principal.OrganizationID, idempotencyKey).Scan(&existingChildID, &existingDeduct, &existingRefund)
	if err == nil {
		if existingChildID != target.ID || existingDeduct != deductFen {
			return AgentDeductResult{}, ErrAgentIdempotencyConflict
		}
		if existingRefund != *expectedRefundFen {
			return AgentDeductResult{}, ErrAgentDeductExpectedConflict
		}
		_, _, parentPosted, parentHeld, childPosted, childHeld, lockErr := lockWalletsOrdered(ctx, tx, principal.OrganizationID, existingChildID, now)
		if lockErr != nil {
			return AgentDeductResult{}, lockErr
		}
		if err := tx.Commit(ctx); err != nil {
			return AgentDeductResult{}, err
		}
		return AgentDeductResult{
			ChildOrganizationPublic: target.PublicID,
			Uid:                     target.UID,
			Account:                 target.Account,
			DeductFen:               existingDeduct,
			RefundFen:               existingRefund,
			ParentAvailableFen:      parentPosted - parentHeld,
			ChildAvailableFen:       childPosted - childHeld,
		}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return AgentDeductResult{}, err
	}

	if err := authorizeAgentDeduct(principal.OrganizationID, target); err != nil {
		return AgentDeductResult{}, err
	}
	var parentRate float64
	if err := tx.QueryRow(ctx, `
		SELECT rate::float8 FROM customer_organizations
		WHERE id=$1 FOR SHARE`, principal.OrganizationID).Scan(&parentRate); err != nil {
		return AgentDeductResult{}, err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM customer_organizations WHERE id=$1 FOR SHARE`, target.ID); err != nil {
		return AgentDeductResult{}, err
	}
	if target.Rate < parentRate {
		return AgentDeductResult{}, ErrAgentRateInvalid
	}
	refund := agentDeductRefundFen(deductFen, parentRate, target.Rate)
	if refund < 1 {
		return AgentDeductResult{}, ErrAgentRateInvalid
	}
	if refund != *expectedRefundFen {
		return AgentDeductResult{}, ErrAgentDeductExpectedConflict
	}

	parentWallet, childWallet, parentPosted, parentHeld, childPosted, childHeld, err := lockWalletsOrdered(ctx, tx, principal.OrganizationID, target.ID, now)
	if err != nil {
		return AgentDeductResult{}, fmt.Errorf("lock wallets: %w", err)
	}
	if childPosted-childHeld < deductFen {
		return AgentDeductResult{}, ErrAgentInsufficientBalance
	}
	if err := debitWalletPosted(ctx, tx, childWallet, deductFen, now); err != nil {
		return AgentDeductResult{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen = posted_balance_fen + $2, version = version + 1, updated_at=$3 WHERE id=$1`, parentWallet, refund, now); err != nil {
		return AgentDeductResult{}, err
	}
	debitLedger, err := newSupplyID()
	if err != nil {
		return AgentDeductResult{}, err
	}
	creditLedger, err := newSupplyID()
	if err != nil {
		return AgentDeductResult{}, err
	}
	parentUID, _, _, err := loadPayerAgentFlags(ctx, tx, principal.OrganizationID)
	if err != nil {
		return AgentDeductResult{}, err
	}
	note := fmt.Sprintf("agent_deduct uid=%d parent_uid=%d child=%s deduct=%d refund=%d", target.UID, parentUID, target.PublicID, deductFen, refund)
	if reason != "" {
		note += " reason=" + reason
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_deduct_debit',$3,$4,$5)`, debitLedger, childWallet, -deductFen, note, now); err != nil {
		return AgentDeductResult{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id,wallet_id,kind,amount_fen,note,created_at) VALUES ($1,$2,'agent_deduct_credit',$3,$4,$5)`, creditLedger, parentWallet, refund, note, now); err != nil {
		return AgentDeductResult{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_deduct_idempotency(organization_id, idempotency_key, child_organization_id, deduct_fen, refund_fen, created_at)
		VALUES ($1,$2,$3,$4,$5,$6)`, principal.OrganizationID, idempotencyKey, target.ID, deductFen, refund, now); err != nil {
		return AgentDeductResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AgentDeductResult{}, err
	}
	return AgentDeductResult{
		ChildOrganizationPublic: target.PublicID,
		Uid:                     target.UID,
		Account:                 target.Account,
		DeductFen:               deductFen,
		RefundFen:               refund,
		ParentAvailableFen:      parentPosted - parentHeld + refund,
		ChildAvailableFen:       childPosted - childHeld - deductFen,
	}, nil
}
