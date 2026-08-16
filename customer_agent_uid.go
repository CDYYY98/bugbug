package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type agentOrgRow struct {
	ID          string
	PublicID    string
	Account     string
	UID         int64
	ParentID    sql.NullString
	ParentUID   sql.NullInt64
	Rate        float64
	IsTop       bool
	IsSiteAdmin bool
	AllowCross  bool
}

type agentRowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func agentTargetIsUID(raw string) bool {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return err == nil && n >= 1001
}

func agentTargetKey(uid *int64, publicID string) string {
	if uid != nil && *uid >= 1001 {
		return strconv.FormatInt(*uid, 10)
	}
	return strings.TrimSpace(publicID)
}

func parentUIDPointer(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	uid := value.Int64
	return &uid
}

func (repository *CustomerRepository) attachAgentIdentity(ctx context.Context, principal *CustomerPrincipal) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal == nil || principal.OrganizationID == "" {
		return
	}
	var uid int64
	var parentUID sql.NullInt64
	var siteAdmin, allowCross bool
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT COALESCE(org.uid, 0), parent.uid, COALESCE(org.is_site_admin, FALSE), COALESCE(org.allow_cross_topup, FALSE)
		FROM customer_organizations org
		LEFT JOIN customer_organizations parent ON parent.id = org.parent_organization_id
		WHERE org.id=$1`, principal.OrganizationID).Scan(&uid, &parentUID, &siteAdmin, &allowCross); err != nil {
		return
	}
	principal.Uid = uid
	principal.IsSiteAdmin = siteAdmin
	principal.AllowCrossTopup = allowCross
	principal.ParentUid = parentUIDPointer(parentUID)
}

func lookupAgentOrg(ctx context.Context, querier agentRowQuerier, raw string) (agentOrgRow, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return agentOrgRow{}, ErrAgentNotDirectChild
	}
	var uidArg int64 = -1
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 1001 {
		uidArg = n
	}
	var row agentOrgRow
	err := querier.QueryRow(ctx, `
		SELECT org.id, org.public_id, COALESCE(u.login_normalized, ''), org.uid,
			org.parent_organization_id::text, parent.uid,
			org.rate::float8, org.is_top_agent, org.is_site_admin, org.allow_cross_topup
		FROM customer_organizations org
		LEFT JOIN customer_organizations parent ON parent.id = org.parent_organization_id
		LEFT JOIN LATERAL (
			SELECT login_normalized FROM customer_users
			WHERE organization_id = org.id AND role_code='customer_owner'
			ORDER BY created_at LIMIT 1
		) u ON TRUE
		WHERE org.status='active' AND (org.public_id=$1 OR org.uid=$2)
		LIMIT 1`, raw, uidArg).Scan(
		&row.ID, &row.PublicID, &row.Account, &row.UID,
		&row.ParentID, &row.ParentUID, &row.Rate, &row.IsTop, &row.IsSiteAdmin, &row.AllowCross)
	if errors.Is(err, pgx.ErrNoRows) {
		return agentOrgRow{}, ErrAgentNotDirectChild
	}
	if err != nil {
		return agentOrgRow{}, err
	}
	return row, nil
}

func loadPayerAgentFlags(ctx context.Context, querier agentRowQuerier, organizationID string) (uid int64, siteAdmin, allowCross bool, err error) {
	err = querier.QueryRow(ctx, `
		SELECT COALESCE(uid, 0), COALESCE(is_site_admin, FALSE), COALESCE(allow_cross_topup, FALSE)
		FROM customer_organizations WHERE id=$1`, organizationID).Scan(&uid, &siteAdmin, &allowCross)
	return uid, siteAdmin, allowCross, err
}

func authorizeAgentDeduct(actorOrgID string, target agentOrgRow) error {
	if target.ID == actorOrgID {
		return ErrAgentSelfTopup
	}
	if !target.ParentID.Valid || target.ParentID.String != actorOrgID {
		return ErrAgentNotDirectChild
	}
	return nil
}

func authorizeAgentTopup(payerOrgID string, payerSiteAdmin, payerAllowCross bool, target agentOrgRow, raw string) (cross bool, err error) {
	if target.ID == payerOrgID {
		return false, ErrAgentSelfTopup
	}
	direct := target.ParentID.Valid && target.ParentID.String == payerOrgID
	if direct {
		return false, nil
	}
	if !payerSiteAdmin && !payerAllowCross {
		return false, ErrAgentNotDirectChild
	}
	if !agentTargetIsUID(raw) {
		return false, ErrAgentCrossTopupForbidden
	}
	if target.IsSiteAdmin || !target.ParentID.Valid {
		return false, ErrAgentForbidden
	}
	return true, nil
}

func (repository *CustomerRepository) LookupAgentDirectory(ctx context.Context, principal CustomerPrincipal, uid int64) (AgentChildSummary, error) {
	if !agentSystemEnabled() {
		return AgentChildSummary{}, ErrAgentDisabled
	}
	if uid < 1001 {
		return AgentChildSummary{}, ErrAgentRateInvalid
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AgentChildSummary{}, errors.New("customer repository is not initialized")
	}
	_, siteAdmin, _, err := loadPayerAgentFlags(ctx, repository.database.pool, principal.OrganizationID)
	if err != nil {
		return AgentChildSummary{}, err
	}
	if !siteAdmin {
		return AgentChildSummary{}, ErrAgentSiteAdminRequired
	}
	now := time.Now().UTC()
	var child AgentChildSummary
	var parentUID sql.NullInt64
	err = repository.database.pool.QueryRow(ctx, `
		SELECT org.uid, parent.uid, org.public_id, org.display_name, COALESCE(u.login_normalized,''),
			org.rate::float8, org.is_top_agent, org.allow_cross_topup, org.allow_order_lookup,
			COALESCE(w.posted_balance_fen,0),
			COALESCE(w.posted_balance_fen,0) - COALESCE((
				SELECT SUM(CASE WHEN h.state IN ('held','uncertain') AND h.expires_at > $2
					THEN h.original_fen-h.captured_fen-h.released_fen ELSE 0 END)
				FROM customer_wallet_holds h WHERE h.wallet_id = w.id
			),0),
			COALESCE((
				SELECT SUM(l.amount_fen) FROM customer_wallet_ledger l
				WHERE l.wallet_id = w.id AND l.kind = 'agent_topup_credit'
			),0)
		FROM customer_organizations org
		LEFT JOIN customer_organizations parent ON parent.id = org.parent_organization_id
		LEFT JOIN LATERAL (
			SELECT login_normalized FROM customer_users
			WHERE organization_id = org.id AND role_code='customer_owner' ORDER BY created_at LIMIT 1
		) u ON TRUE
		LEFT JOIN customer_wallets w ON w.organization_id = org.id
		WHERE org.uid=$1 AND org.status='active'`, uid, now).Scan(
		&child.Uid, &parentUID, &child.OrganizationPublic, &child.OrganizationName, &child.Account,
		&child.Rate, &child.IsTopAgent, &child.AllowCrossTopup, &child.AllowOrderLookup, &child.BalanceFen, &child.AvailableFen,
		&child.TotalTopupFen)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentChildSummary{}, ErrAgentNotDirectChild
	}
	if err != nil {
		return AgentChildSummary{}, err
	}
	child.ParentUid = parentUIDPointer(parentUID)
	return child, nil
}

func (repository *CustomerRepository) SetAgentCrossTopup(ctx context.Context, principal CustomerPrincipal, uid int64, allow bool, now time.Time) error {
	return repository.SetAgentPermissions(ctx, principal, uid, &allow, nil, now)
}

func (repository *CustomerRepository) SetAgentPermissions(ctx context.Context, principal CustomerPrincipal, uid int64, allowCrossTopup, allowOrderLookup *bool, now time.Time) error {
	if !agentSystemEnabled() {
		return ErrAgentDisabled
	}
	if uid < 1001 {
		return ErrAgentRateInvalid
	}
	if allowCrossTopup == nil && allowOrderLookup == nil {
		return ErrAgentPermissionPatchEmpty
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, siteAdmin, _, err := loadPayerAgentFlags(ctx, tx, principal.OrganizationID)
	if err != nil {
		return err
	}
	if !siteAdmin {
		return ErrAgentSiteAdminRequired
	}
	target, err := lookupAgentOrg(ctx, tx, strconv.FormatInt(uid, 10))
	if err != nil {
		return err
	}
	if target.IsSiteAdmin {
		return ErrAgentForbidden
	}
	sets := make([]string, 0, 3)
	args := []any{target.ID}
	if allowCrossTopup != nil {
		args = append(args, *allowCrossTopup)
		sets = append(sets, fmt.Sprintf("allow_cross_topup=$%d", len(args)))
	}
	if allowOrderLookup != nil {
		args = append(args, *allowOrderLookup)
		sets = append(sets, fmt.Sprintf("allow_order_lookup=$%d", len(args)))
	}
	args = append(args, now.UTC())
	sets = append(sets, fmt.Sprintf("updated_at=$%d", len(args)))
	tag, err := tx.Exec(ctx, `UPDATE customer_organizations SET `+strings.Join(sets, ", ")+` WHERE id=$1`, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrAgentNotDirectChild
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) ReparentAgentByUID(ctx context.Context, principal CustomerPrincipal, childUID, parentUID int64, now time.Time) error {
	if !agentSystemEnabled() {
		return ErrAgentDisabled
	}
	if childUID < 1001 || parentUID < 1001 || childUID == parentUID {
		return ErrAgentReparentInvalid
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, siteAdmin, _, err := loadPayerAgentFlags(ctx, tx, principal.OrganizationID)
	if err != nil {
		return err
	}
	if !siteAdmin {
		return ErrAgentSiteAdminRequired
	}
	child, err := lookupAgentOrg(ctx, tx, strconv.FormatInt(childUID, 10))
	if err != nil {
		return err
	}
	parent, err := lookupAgentOrg(ctx, tx, strconv.FormatInt(parentUID, 10))
	if err != nil {
		return err
	}
	if child.IsSiteAdmin {
		return ErrAgentForbidden
	}
	if child.Rate < parent.Rate {
		return ErrAgentRateInvalid
	}
	var cycle bool
	if err := tx.QueryRow(ctx, `
		WITH RECURSIVE walk(id) AS (
			SELECT $1::uuid
			UNION ALL
			SELECT org.parent_organization_id
			FROM customer_organizations org
			JOIN walk ON walk.id = org.id
			WHERE org.parent_organization_id IS NOT NULL
		)
		SELECT EXISTS(SELECT 1 FROM walk WHERE id=$2::uuid)`, parent.ID, child.ID).Scan(&cycle); err != nil {
		return err
	}
	if cycle {
		return ErrAgentReparentInvalid
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_organizations
		SET parent_organization_id=$2, updated_at=$3
		WHERE id=$1`, child.ID, parent.ID, now.UTC()); err != nil {
		return fmt.Errorf("reparent agent: %w", err)
	}
	return tx.Commit(ctx)
}
