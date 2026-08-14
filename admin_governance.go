package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

const (
	adminRoleViewer   = "viewer"
	adminRoleOperator = "operator"
	adminRoleFinance  = "finance"
	adminRoleAdmin    = "admin"

	financeApprovalPending   = "pending"
	financeApprovalApproved  = "approved"
	financeApprovalRejected  = "rejected"
	financeApprovalExecuted  = "executed"
	financeApprovalCancelled = "cancelled"
)

var (
	ErrAdminForbidden          = errors.New("admin role is not permitted for this action")
	ErrFinanceApprovalNotFound = errors.New("finance approval not found")
	ErrFinanceSelfApprove      = errors.New("requester cannot approve their own topup")
	ErrFinanceNotPending       = errors.New("finance approval is not pending")
)

type AdminActor struct {
	Username string
	Role     string
	Scope    string
}

type AdminFinanceApproval struct {
	PublicID       string          `json:"public_id"`
	Kind           string          `json:"kind"`
	AmountFen      int64           `json:"amount_fen"`
	OrganizationID string          `json:"organization_id,omitempty"`
	State          string          `json:"state"`
	RequestedBy    string          `json:"requested_by"`
	ApprovedBy     string          `json:"approved_by,omitempty"`
	Note           string          `json:"note"`
	Payload        json.RawMessage `json:"payload"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
	ExecutedAt     *time.Time      `json:"executed_at,omitempty"`
}

type AdminAuditEvent struct {
	ID         string          `json:"id"`
	Actor      string          `json:"actor"`
	Action     string          `json:"action"`
	TargetKind string          `json:"target_kind"`
	TargetID   string          `json:"target_id"`
	Detail     json.RawMessage `json:"detail"`
	CreatedAt  time.Time       `json:"created_at"`
}

type AdminOperatorSummary struct {
	Username  string    `json:"username"`
	Role      string    `json:"role"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func adminRoleRank(role string) int {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case adminRoleViewer:
		return 1
	case adminRoleOperator:
		return 2
	case adminRoleFinance:
		return 3
	case adminRoleAdmin:
		return 4
	default:
		return 0
	}
}

func (actor AdminActor) can(minRole string) bool {
	return adminRoleRank(actor.Role) >= adminRoleRank(minRole) && actor.Username != ""
}

func (repository *CustomerRepository) ResolveAdminActor(ctx context.Context, username string) (AdminActor, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" {
		return AdminActor{}, errors.New("admin username is required")
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AdminActor{Username: username, Role: adminRoleAdmin, Scope: adminCredentialScopeAdmin}, nil
	}
	var role string
	var enabled bool
	err := repository.database.pool.QueryRow(ctx, `
		SELECT role, enabled FROM admin_operators WHERE username = $1`, username).Scan(&role, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		// Bootstrap: single Basic Auth operator is treated as admin until rows exist.
		var count int
		_ = repository.database.pool.QueryRow(ctx, `SELECT COUNT(*) FROM admin_operators`).Scan(&count)
		if count == 0 {
			return AdminActor{Username: username, Role: adminRoleAdmin, Scope: adminCredentialScopeAdmin}, nil
		}
		return AdminActor{}, ErrAdminForbidden
	}
	if err != nil {
		return AdminActor{}, fmt.Errorf("load admin operator: %w", err)
	}
	if !enabled {
		return AdminActor{}, ErrAdminForbidden
	}
	return AdminActor{Username: username, Role: role, Scope: adminCredentialScopeAdmin}, nil
}

func (repository *CustomerRepository) EnsureAdminOperator(ctx context.Context, username, role, passwordHash string, keepExistingHash bool) error {
	username = strings.ToLower(strings.TrimSpace(username))
	role = strings.ToLower(strings.TrimSpace(role))
	if username == "" || adminRoleRank(role) == 0 {
		return errors.New("admin operator fields are invalid")
	}
	id, err := newSupplyID()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if keepExistingHash {
		_, err = repository.database.pool.Exec(ctx, `
			INSERT INTO admin_operators(id, username, role, password_hash, enabled, created_at, updated_at)
			VALUES ($1,$2,$3,$4,TRUE,$5,$5)
			ON CONFLICT (username) DO UPDATE
			SET role = EXCLUDED.role,
			    enabled = TRUE,
			    password_hash = CASE
			        WHEN admin_operators.password_hash = '' THEN EXCLUDED.password_hash
			        ELSE admin_operators.password_hash
			    END,
			    updated_at = EXCLUDED.updated_at`,
			id, username, role, passwordHash, now)
		return err
	}
	_, err = repository.database.pool.Exec(ctx, `
		INSERT INTO admin_operators(id, username, role, password_hash, enabled, created_at, updated_at)
		VALUES ($1,$2,$3,$4,TRUE,$5,$5)
		ON CONFLICT (username) DO UPDATE
		SET role = EXCLUDED.role, password_hash = EXCLUDED.password_hash, enabled = TRUE, updated_at = EXCLUDED.updated_at`,
		id, username, role, passwordHash, now)
	return err
}

func (repository *CustomerRepository) UpsertAdminOperator(ctx context.Context, actor AdminActor, username, role, password string, now time.Time) error {
	if !actor.can(adminRoleAdmin) {
		return ErrAdminForbidden
	}
	username = strings.ToLower(strings.TrimSpace(username))
	role = strings.ToLower(strings.TrimSpace(role))
	if username == "" || adminRoleRank(role) == 0 || len(password) < 10 {
		return errors.New("operator fields are invalid")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := repository.EnsureAdminOperator(ctx, username, role, string(hash), false); err != nil {
		return err
	}
	return repository.WriteAdminAudit(ctx, actor.Username, "admin.operator.upsert", "admin_operator", username, map[string]any{"role": role}, now)
}

func (repository *CustomerRepository) ListAdminOperators(ctx context.Context, actor AdminActor) ([]AdminOperatorSummary, error) {
	if !actor.can(adminRoleAdmin) {
		return nil, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT username, role, enabled, created_at, updated_at
		FROM admin_operators
		ORDER BY enabled DESC, username`)
	if err != nil {
		return nil, fmt.Errorf("list admin operators: %w", err)
	}
	defer rows.Close()
	items := make([]AdminOperatorSummary, 0)
	for rows.Next() {
		var item AdminOperatorSummary
		if err := rows.Scan(&item.Username, &item.Role, &item.Enabled, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan admin operator: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read admin operators: %w", err)
	}
	return items, nil
}

func (repository *CustomerRepository) WriteAdminAudit(ctx context.Context, actor, action, targetKind, targetID string, detail any, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil
	}
	return writeAdminAudit(ctx, repository.database.pool, actor, action, targetKind, targetID, detail, now)
}

type adminAuditExecer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func writeAdminAudit(ctx context.Context, executor adminAuditExecer, actor, action, targetKind, targetID string, detail any, now time.Time) error {
	id, err := newSupplyID()
	if err != nil {
		return err
	}
	body, err := json.Marshal(detail)
	if err != nil {
		body = []byte(`{}`)
	}
	_, err = executor.Exec(ctx, `
		INSERT INTO admin_audit_events(id, actor, action, target_kind, target_id, detail_redacted, created_at)
		VALUES ($1,$2,$3,$4,$5,$6::jsonb,$7)`, id, actor, action, targetKind, targetID, body, now.UTC())
	return err
}
func (repository *CustomerRepository) RequestWalletTopup(ctx context.Context, actor AdminActor, input AdminTopupInput, now time.Time) (AdminFinanceApproval, error) {
	if !(actor.can(adminRoleOperator) || actor.can(adminRoleFinance) || actor.can(adminRoleAdmin)) {
		return AdminFinanceApproval{}, ErrAdminForbidden
	}
	if input.AmountFen <= 0 || input.AmountFen > 100000000 {
		return AdminFinanceApproval{}, errors.New("topup amount is invalid")
	}
	hasOrganization := strings.TrimSpace(input.OrganizationPublicID) != ""
	hasAccount := strings.TrimSpace(input.Account) != ""
	if hasOrganization == hasAccount {
		return AdminFinanceApproval{}, errors.New("exactly one of organization_id or account is required")
	}
	var organizationID string
	var organizationPublic string
	switch {
	case strings.TrimSpace(input.OrganizationPublicID) != "":
		organizationPublic = strings.TrimSpace(input.OrganizationPublicID)
		if err := repository.database.pool.QueryRow(ctx, `SELECT id, public_id FROM customer_organizations WHERE public_id = $1`, organizationPublic).Scan(&organizationID, &organizationPublic); err != nil {
			return AdminFinanceApproval{}, errors.New("organization not found")
		}
	case strings.TrimSpace(input.Account) != "":
		login, err := normalizeCustomerLoginOrEmail(input.Account)
		if err != nil {
			return AdminFinanceApproval{}, err
		}
		if err := repository.database.pool.QueryRow(ctx, `
			SELECT organization_id, (SELECT public_id FROM customer_organizations WHERE id = customer_users.organization_id)
			FROM customer_users WHERE login_normalized = $1`, login).Scan(&organizationID, &organizationPublic); err != nil {
			return AdminFinanceApproval{}, errors.New("account not found")
		}
		input.OrganizationPublicID = organizationPublic
	default:
		return AdminFinanceApproval{}, errors.New("organization_id or account is required")
	}
	note := strings.TrimSpace(input.Note)
	if note == "" {
		note = "admin_topup_request"
	}
	payload, err := json.Marshal(map[string]any{
		"organization_id": organizationPublic,
		"account":         strings.TrimSpace(input.Account),
		"amount_fen":      input.AmountFen,
		"note":            note,
	})
	if err != nil {
		return AdminFinanceApproval{}, err
	}
	id, err := newSupplyID()
	if err != nil {
		return AdminFinanceApproval{}, err
	}
	publicID, err := newCustomerPublicID()
	if err != nil {
		return AdminFinanceApproval{}, err
	}
	publicID = "fin_" + strings.TrimPrefix(publicID, "cus_")
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO admin_finance_approvals(id, public_id, kind, payload_json, amount_fen, organization_id, state, requested_by, note, created_at, updated_at)
		VALUES ($1,$2,'wallet_topup',$3::jsonb,$4,$5,'pending',$6,$7,$8,$8)`,
		id, publicID, payload, input.AmountFen, organizationID, actor.Username, note, now.UTC()); err != nil {
		return AdminFinanceApproval{}, fmt.Errorf("create finance approval: %w", err)
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "finance.topup.request", "finance_approval", publicID, map[string]any{
		"amount_fen":      input.AmountFen,
		"organization_id": organizationPublic,
	}, now)
	return AdminFinanceApproval{
		PublicID:       publicID,
		Kind:           "wallet_topup",
		AmountFen:      input.AmountFen,
		OrganizationID: organizationPublic,
		State:          financeApprovalPending,
		RequestedBy:    actor.Username,
		Note:           note,
		Payload:        payload,
		CreatedAt:      now.UTC(),
		UpdatedAt:      now.UTC(),
	}, nil
}

func (repository *CustomerRepository) DecideFinanceApproval(ctx context.Context, actor AdminActor, publicID, decision, note string, now time.Time) (AdminFinanceApproval, CustomerWalletSummary, error) {
	if !actor.can(adminRoleFinance) {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, ErrAdminForbidden
	}
	decision = strings.ToLower(strings.TrimSpace(decision))
	if decision != "approve" && decision != "reject" {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, errors.New("decision must be approve or reject")
	}
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		id, kind, state, requestedBy string
		amount                       int64
		organizationID               *string
		payload                      []byte
		createdAt                    time.Time
		existingNote                 string
	)
	err = tx.QueryRow(ctx, `
		SELECT id, kind, payload_json, amount_fen, organization_id, state, requested_by, note, created_at
		FROM admin_finance_approvals WHERE public_id = $1 FOR UPDATE`, publicID).Scan(
		&id, &kind, &payload, &amount, &organizationID, &state, &requestedBy, &existingNote, &createdAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, ErrFinanceApprovalNotFound
	}
	if err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, fmt.Errorf("load finance approval: %w", err)
	}
	if state != financeApprovalPending {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, ErrFinanceNotPending
	}
	if strings.EqualFold(requestedBy, actor.Username) {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, ErrFinanceSelfApprove
	}
	decisionNote := strings.TrimSpace(note)
	if decisionNote == "" {
		decisionNote = existingNote
	}
	approval := AdminFinanceApproval{
		PublicID:    publicID,
		Kind:        kind,
		AmountFen:   amount,
		RequestedBy: requestedBy,
		ApprovedBy:  actor.Username,
		Note:        decisionNote,
		Payload:     payload,
		CreatedAt:   createdAt,
		UpdatedAt:   now.UTC(),
	}
	if organizationID != nil {
		var orgPublic string
		_ = tx.QueryRow(ctx, `SELECT public_id FROM customer_organizations WHERE id = $1`, *organizationID).Scan(&orgPublic)
		approval.OrganizationID = orgPublic
	}
	if decision == "reject" {
		if _, err := tx.Exec(ctx, `
			UPDATE admin_finance_approvals
			SET state = 'rejected', approved_by = $2, note = $3, updated_at = $4
			WHERE id = $1`, id, actor.Username, decisionNote, now.UTC()); err != nil {
			return AdminFinanceApproval{}, CustomerWalletSummary{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return AdminFinanceApproval{}, CustomerWalletSummary{}, err
		}
		approval.State = financeApprovalRejected
		_ = repository.WriteAdminAudit(ctx, actor.Username, "finance.topup.reject", "finance_approval", publicID, map[string]any{"amount_fen": amount}, now)
		return approval, CustomerWalletSummary{}, nil
	}

	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, fmt.Errorf("decode approval payload: %w", err)
	}
	topupInput := AdminTopupInput{
		OrganizationPublicID: fmt.Sprint(body["organization_id"]),
		Account:              fmt.Sprint(body["account"]),
		AmountFen:            amount,
		Note:                 decisionNote,
	}
	// Execute credit inside the same approval transaction by inlining wallet update.
	var walletID string
	var balance int64
	orgID := ""
	if organizationID != nil {
		orgID = *organizationID
	}
	if orgID == "" {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, errors.New("approval missing organization")
	}
	if err := tx.QueryRow(ctx, `SELECT id, posted_balance_fen FROM customer_wallets WHERE organization_id = $1 FOR UPDATE`, orgID).Scan(&walletID, &balance); err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, fmt.Errorf("lock wallet: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen = posted_balance_fen + $2, updated_at = $3, version = version + 1 WHERE id = $1`, walletID, amount, now.UTC()); err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, fmt.Errorf("credit wallet: %w", err)
	}
	ledgerID, err := newSupplyID()
	if err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, err
	}
	ledgerNote := "admin_topup_approved:" + publicID
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, kind, amount_fen, note, created_at) VALUES ($1,$2,'adjustment',$3,$4,$5)`, ledgerID, walletID, amount, ledgerNote, now.UTC()); err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, fmt.Errorf("write topup ledger: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE admin_finance_approvals
		SET state = 'executed', approved_by = $2, note = $3, updated_at = $4, executed_at = $4
		WHERE id = $1`, id, actor.Username, decisionNote, now.UTC()); err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AdminFinanceApproval{}, CustomerWalletSummary{}, err
	}
	repository.wakeBalanceBlockedAutoReplenish(ctx, orgID)
	approval.State = financeApprovalExecuted
	executedAt := now.UTC()
	approval.ExecutedAt = &executedAt
	_ = repository.WriteAdminAudit(ctx, actor.Username, "finance.topup.approve", "finance_approval", publicID, map[string]any{
		"amount_fen": amount,
		"wallet_id":  walletID,
	}, now)
	var held int64
	_ = repository.database.pool.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN state IN ('held','uncertain') AND expires_at > now() THEN original_fen-captured_fen-released_fen ELSE 0 END),0) FROM customer_wallet_holds WHERE wallet_id = $1`, walletID).Scan(&held)
	_ = topupInput
	return approval, CustomerWalletSummary{Currency: "CNY", BalanceFen: balance + amount, HeldFen: held, AvailableFen: balance + amount - held}, nil
}

func (repository *CustomerRepository) ListFinanceApprovals(ctx context.Context, limit int) ([]AdminFinanceApproval, error) {
	if limit < 1 || limit > 100 {
		limit = 50
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT a.public_id, a.kind, a.amount_fen, COALESCE(o.public_id, ''), a.state, a.requested_by, COALESCE(a.approved_by, ''), a.note, a.payload_json, a.created_at, a.updated_at, a.executed_at
		FROM admin_finance_approvals a
		LEFT JOIN customer_organizations o ON o.id = a.organization_id
		ORDER BY a.created_at DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AdminFinanceApproval, 0)
	for rows.Next() {
		var item AdminFinanceApproval
		var executedAt *time.Time
		if err := rows.Scan(&item.PublicID, &item.Kind, &item.AmountFen, &item.OrganizationID, &item.State, &item.RequestedBy, &item.ApprovedBy, &item.Note, &item.Payload, &item.CreatedAt, &item.UpdatedAt, &executedAt); err != nil {
			return nil, err
		}
		item.ExecutedAt = executedAt
		out = append(out, item)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) ListAdminAudit(ctx context.Context, limit int) ([]AdminAuditEvent, error) {
	if limit < 1 || limit > 200 {
		limit = 100
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT id::text, actor, action, target_kind, target_id, detail_redacted, created_at
		FROM admin_audit_events
		ORDER BY created_at DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AdminAuditEvent, 0)
	for rows.Next() {
		var item AdminAuditEvent
		if err := rows.Scan(&item.ID, &item.Actor, &item.Action, &item.TargetKind, &item.TargetID, &item.Detail, &item.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
