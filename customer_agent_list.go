package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAgentPageSize = 10
	maxAgentPageSize     = 100
)

func normalizeAgentChildListQuery(query AgentChildListQuery) (AgentChildListQuery, error) {
	if query.Page == 0 {
		query.Page = 1
	}
	if query.PageSize == 0 {
		query.PageSize = defaultAgentPageSize
	}
	if query.Page < 1 || query.PageSize < 1 || query.PageSize > maxAgentPageSize {
		return query, ErrAgentListQueryInvalid
	}
	query.Type = strings.TrimSpace(query.Type)
	if query.Type == "" {
		query.Type = "uid"
	}
	switch query.Type {
	case "uid", "account", "rate", "parent_uid":
	default:
		return query, ErrAgentListQueryInvalid
	}
	query.Q = strings.TrimSpace(query.Q)
	return query, nil
}

func normalizeAgentCDKBatchListQuery(query AgentCDKBatchListQuery) (AgentCDKBatchListQuery, error) {
	if query.Page == 0 {
		query.Page = 1
	}
	if query.PageSize == 0 {
		query.PageSize = defaultAgentPageSize
	}
	if query.Page < 1 || query.PageSize < 1 || query.PageSize > maxAgentPageSize {
		return query, ErrAgentListQueryInvalid
	}
	return query, nil
}

func parseAgentCDKBatchListQuery(r *http.Request) (AgentCDKBatchListQuery, error) {
	query := AgentCDKBatchListQuery{Page: 1, PageSize: defaultAgentPageSize}
	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		page, err := strconv.Atoi(raw)
		if err != nil || page < 1 {
			return query, ErrAgentListQueryInvalid
		}
		query.Page = page
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("page_size")); raw != "" {
		size, err := strconv.Atoi(raw)
		if err != nil || size < 1 {
			return query, ErrAgentListQueryInvalid
		}
		query.PageSize = size
	}
	return normalizeAgentCDKBatchListQuery(query)
}

func parseAgentChildListQuery(r *http.Request) (AgentChildListQuery, error) {
	query := AgentChildListQuery{Page: 1, PageSize: 10, Type: "uid"}
	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		page, err := strconv.Atoi(raw)
		if err != nil || page < 1 {
			return query, ErrAgentListQueryInvalid
		}
		query.Page = page
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("page_size")); raw != "" {
		size, err := strconv.Atoi(raw)
		if err != nil || size < 1 {
			return query, ErrAgentListQueryInvalid
		}
		query.PageSize = size
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("type")); raw != "" {
		query.Type = raw
	}
	query.Q = strings.TrimSpace(r.URL.Query().Get("q"))
	return normalizeAgentChildListQuery(query)
}

func agentListLastPage(total int64, pageSize int) int {
	if pageSize < 1 {
		return 1
	}
	if total <= 0 {
		return 1
	}
	return int((total + int64(pageSize) - 1) / int64(pageSize))
}

func parseAgentTopupLedgerNote(note string) (payerUID *int64, cross bool) {
	cross = strings.Contains(note, "cross=true")
	if i := strings.Index(note, "payer_uid="); i >= 0 {
		rest := note[i+len("payer_uid="):]
		end := 0
		for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}
		if end > 0 {
			if value, err := strconv.ParseInt(rest[:end], 10, 64); err == nil {
				payerUID = &value
			}
		}
	}
	return payerUID, cross
}

func (repository *CustomerRepository) ListDirectChildren(ctx context.Context, principal CustomerPrincipal, now time.Time) ([]AgentChildSummary, error) {
	result, err := repository.ListAgentDownline(ctx, principal, AgentChildListQuery{Page: 1, PageSize: 100}, now)
	if err != nil {
		return nil, err
	}
	return result.Children, nil
}

func (repository *CustomerRepository) ListAgentDownline(ctx context.Context, principal CustomerPrincipal, query AgentChildListQuery, now time.Time) (CustomerAgentChildrenResponse, error) {
	var out CustomerAgentChildrenResponse
	query, err := normalizeAgentChildListQuery(query)
	if err != nil {
		return out, err
	}
	out.Page = query.Page
	out.PageSize = query.PageSize
	out.LastPage = 1
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return out, errors.New("customer repository is not initialized")
	}
	_, siteAdmin, _, err := loadPayerAgentFlags(ctx, repository.database.pool, principal.OrganizationID)
	if err != nil {
		return out, err
	}

	args := []any{principal.OrganizationID, now.UTC(), siteAdmin}
	filterSQL := ""
	if query.Q != "" {
		switch query.Type {
		case "uid":
			args = append(args, query.Q+"%")
			filterSQL = ` AND org.uid::text LIKE $` + strconv.Itoa(len(args))
		case "account":
			args = append(args, "%"+strings.ToLower(query.Q)+"%")
			filterSQL = ` AND COALESCE(u.login_normalized,'') LIKE $` + strconv.Itoa(len(args))
		case "rate":
			args = append(args, query.Q+"%")
			filterSQL = ` AND org.rate::text LIKE $` + strconv.Itoa(len(args))
		case "parent_uid":
			args = append(args, query.Q+"%")
			filterSQL = ` AND parent.uid::text LIKE $` + strconv.Itoa(len(args))
		}
	}

	visibleSQL := `
		WITH RECURSIVE walk AS (
			SELECT org.id, 0 AS depth
			FROM customer_organizations org
			WHERE org.id = $1
			UNION ALL
			SELECT child.id, walk.depth + 1
			FROM customer_organizations child
			JOIN walk ON child.parent_organization_id = walk.id
			WHERE child.status = 'active'
		)
		SELECT
			org.uid, parent.uid, org.public_id, org.display_name, COALESCE(u.login_normalized,''),
			org.rate::float8, org.is_top_agent, org.allow_cross_topup, org.allow_order_lookup,
			COALESCE(w.posted_balance_fen,0),
			COALESCE(w.posted_balance_fen,0) - COALESCE((
				SELECT SUM(CASE WHEN h.state IN ('held','uncertain') AND h.expires_at > $2
					THEN h.original_fen-h.captured_fen-h.released_fen ELSE 0 END)
				FROM customer_wallet_holds h WHERE h.wallet_id = w.id
			),0),
			COALESCE(walk.depth, 1),
			COALESCE((
				SELECT SUM(l.amount_fen) FROM customer_wallet_ledger l
				WHERE l.wallet_id = w.id AND l.kind = 'agent_topup_credit'
			),0),
			COALESCE((
				SELECT COUNT(*) FROM customer_organizations kids
				WHERE kids.parent_organization_id = org.id AND kids.status='active'
			),0),
			(org.parent_organization_id = $1)
		FROM customer_organizations org
		LEFT JOIN walk ON walk.id = org.id
		LEFT JOIN customer_organizations parent ON parent.id = org.parent_organization_id
		LEFT JOIN LATERAL (
			SELECT login_normalized FROM customer_users
			WHERE organization_id = org.id AND role_code='customer_owner' ORDER BY created_at LIMIT 1
		) u ON TRUE
		LEFT JOIN customer_wallets w ON w.organization_id = org.id
		WHERE org.status='active'
			AND org.id <> $1
			AND ($3 OR walk.id IS NOT NULL)` + filterSQL

	countSQL := `SELECT COUNT(*) FROM (` + visibleSQL + `) listed`
	if err := repository.database.pool.QueryRow(ctx, countSQL, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	out.LastPage = agentListLastPage(out.Total, query.PageSize)
	out.Children = make([]AgentChildSummary, 0)
	if out.Total == 0 {
		return out, nil
	}

	listArgs := append(append([]any{}, args...), query.PageSize, (query.Page-1)*query.PageSize)
	listSQL := visibleSQL + ` ORDER BY org.uid ASC LIMIT $` + strconv.Itoa(len(args)+1) + ` OFFSET $` + strconv.Itoa(len(args)+2)
	rows, err := repository.database.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var child AgentChildSummary
		var parentUID sql.NullInt64
		if err := rows.Scan(
			&child.Uid, &parentUID, &child.OrganizationPublic, &child.OrganizationName, &child.Account,
			&child.Rate, &child.IsTopAgent, &child.AllowCrossTopup, &child.AllowOrderLookup, &child.BalanceFen, &child.AvailableFen,
			&child.Depth, &child.TotalTopupFen, &child.ChildCount, &child.Direct,
		); err != nil {
			return out, err
		}
		child.ParentUid = parentUIDPointer(parentUID)
		out.Children = append(out.Children, child)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) agentOrgVisible(ctx context.Context, querier agentRowQuerier, principal CustomerPrincipal, target agentOrgRow) (bool, error) {
	if target.ID == principal.OrganizationID {
		return false, nil
	}
	_, siteAdmin, _, err := loadPayerAgentFlags(ctx, querier, principal.OrganizationID)
	if err != nil {
		return false, err
	}
	if siteAdmin {
		return true, nil
	}
	var visible bool
	err = querier.QueryRow(ctx, `
		WITH RECURSIVE walk(id) AS (
			SELECT $1::uuid
			UNION ALL
			SELECT org.id
			FROM customer_organizations org
			JOIN walk ON org.parent_organization_id = walk.id
			WHERE org.status='active'
		)
		SELECT EXISTS(SELECT 1 FROM walk WHERE id=$2::uuid AND id <> $1::uuid)`, principal.OrganizationID, target.ID).Scan(&visible)
	return visible, err
}

func (repository *CustomerRepository) ListAgentTopupHistory(ctx context.Context, principal CustomerPrincipal, uid int64, limit int) ([]AgentTopupHistoryEntry, error) {
	if !agentSystemEnabled() {
		return nil, ErrAgentDisabled
	}
	if uid < 1001 {
		return nil, ErrAgentRateInvalid
	}
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	target, err := lookupAgentOrg(ctx, repository.database.pool, strconv.FormatInt(uid, 10))
	if err != nil {
		return nil, err
	}
	visible, err := repository.agentOrgVisible(ctx, repository.database.pool, principal, target)
	if err != nil {
		return nil, err
	}
	if !visible {
		return nil, ErrAgentForbidden
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT l.created_at, l.amount_fen, COALESCE(l.note,'')
		FROM customer_wallet_ledger l
		JOIN customer_wallets w ON w.id = l.wallet_id
		WHERE w.organization_id = $1 AND l.kind = 'agent_topup_credit'
		ORDER BY l.created_at DESC
		LIMIT $2`, target.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentTopupHistoryEntry, 0)
	for rows.Next() {
		var entry AgentTopupHistoryEntry
		var note string
		if err := rows.Scan(&entry.CreatedAt, &entry.CreditFen, &note); err != nil {
			return nil, err
		}
		entry.PayerUid, entry.Cross = parseAgentTopupLedgerNote(note)
		out = append(out, entry)
	}
	return out, rows.Err()
}
