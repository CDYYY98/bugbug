package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	minimumRedeemAmountFen = int64(1)
	maximumRedeemAmountFen = int64(100000000)
	maximumRedeemQuantity  = 1000
)

var (
	ErrRedeemCodeInvalid = errors.New("redeem code is invalid")
	ErrRedeemCodeUsed    = errors.New("redeem code was already used")
	ErrRedeemCodeExpired = errors.New("redeem code is expired")
	redeemCodeEncoding   = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)
)

type AdminRedeemCodeInput struct {
	AmountFen int64      `json:"amount_fen"`
	Quantity  int        `json:"quantity"`
	Label     string     `json:"label"`
	ExpiresAt *time.Time `json:"expires_at"`
}

type AdminRedeemCodeBatch struct {
	PublicID       string     `json:"public_id"`
	Label          string     `json:"label"`
	AmountFen      int64      `json:"amount_fen"`
	Quantity       int        `json:"quantity"`
	AvailableCount int        `json:"available_count"`
	UnusedCount    int        `json:"unused_count"`
	RedeemedCount  int        `json:"redeemed_count"`
	RevokedCount   int        `json:"revoked_count"`
	ExpiredCount   int        `json:"expired_count"`
	CreatedBy      string     `json:"created_by"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

type AdminRedeemCodeGeneration struct {
	Batch AdminRedeemCodeBatch `json:"batch"`
	Codes []string             `json:"codes"`
}

type CustomerRedeemResult struct {
	BatchID      string    `json:"batch_id"`
	AmountFen    int64     `json:"amount_fen"`
	FaceFen      int64     `json:"face_fen"`
	RateAdjusted bool      `json:"rate_adjusted"`
	BalanceFen   int64     `json:"balance_fen"`
	HeldFen      int64     `json:"held_fen"`
	AvailableFen int64     `json:"available_fen"`
	Currency     string    `json:"currency"`
	RedeemedAt   time.Time `json:"redeemed_at"`
}

func newRedeemCode() (string, error) {
	payload := make([]byte, 20)
	if _, err := rand.Read(payload); err != nil {
		return "", fmt.Errorf("generate redeem code: %w", err)
	}
	encoded := redeemCodeEncoding.EncodeToString(payload)
	parts := make([]string, 0, 9)
	parts = append(parts, "CDK")
	for offset := 0; offset < len(encoded); offset += 4 {
		parts = append(parts, encoded[offset:offset+4])
	}
	return strings.Join(parts, "-"), nil
}

func normalizeRedeemCode(value string) (string, error) {
	value = strings.ToUpper(strings.TrimSpace(value))
	parts := strings.Split(value, "-")
	if len(parts) != 9 || parts[0] != "CDK" {
		return "", ErrRedeemCodeInvalid
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	for _, part := range parts[1:] {
		if len(part) != 4 {
			return "", ErrRedeemCodeInvalid
		}
		for _, character := range part {
			if !strings.ContainsRune(alphabet, character) {
				return "", ErrRedeemCodeInvalid
			}
		}
	}
	return strings.Join(parts, "-"), nil
}

func newRedeemBatchPublicID() (string, error) {
	token, err := newCustomerSessionToken()
	if err != nil {
		return "", err
	}
	return "cdkb_" + strings.ToLower(token[:16]), nil
}

func (repository *CustomerRepository) CreateRedeemCodes(ctx context.Context, actor AdminActor, input AdminRedeemCodeInput, now time.Time) (AdminRedeemCodeGeneration, error) {
	if !actor.can(adminRoleAdmin) {
		return AdminRedeemCodeGeneration{}, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AdminRedeemCodeGeneration{}, errors.New("customer repository is not initialized")
	}
	label := strings.TrimSpace(input.Label)
	if input.AmountFen < minimumRedeemAmountFen || input.AmountFen > maximumRedeemAmountFen || input.Quantity < 1 || input.Quantity > maximumRedeemQuantity || len(label) > 120 {
		return AdminRedeemCodeGeneration{}, errors.New("redeem code batch fields are invalid")
	}
	now = now.UTC()
	var expiresAt *time.Time
	if input.ExpiresAt != nil {
		expires := input.ExpiresAt.UTC()
		if !expires.After(now) {
			return AdminRedeemCodeGeneration{}, errors.New("redeem code expiry must be in the future")
		}
		expiresAt = &expires
	}
	codes := make([]string, input.Quantity)
	for index := range codes {
		code, err := newRedeemCode()
		if err != nil {
			return AdminRedeemCodeGeneration{}, err
		}
		codes[index] = code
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
		return AdminRedeemCodeGeneration{}, fmt.Errorf("begin redeem code generation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_redeem_batches(id, public_id, label, amount_fen, quantity, created_by, expires_at, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, batchID, publicID, label, input.AmountFen, input.Quantity, actor.Username, expiresAt, now); err != nil {
		return AdminRedeemCodeGeneration{}, fmt.Errorf("create redeem code batch: %w", err)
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
			return AdminRedeemCodeGeneration{}, fmt.Errorf("create redeem code: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return AdminRedeemCodeGeneration{}, fmt.Errorf("commit redeem code generation: %w", err)
	}
	batch := AdminRedeemCodeBatch{
		PublicID: publicID, Label: label, AmountFen: input.AmountFen, Quantity: input.Quantity,
		AvailableCount: input.Quantity, UnusedCount: input.Quantity, CreatedBy: actor.Username,
		ExpiresAt: expiresAt, CreatedAt: now,
	}
	_ = repository.WriteAdminAudit(ctx, actor.Username, "redeem_codes.create", "redeem_code_batch", publicID, map[string]any{
		"amount_fen": input.AmountFen, "quantity": input.Quantity, "label": label, "expires_at": expiresAt,
	}, now)
	return AdminRedeemCodeGeneration{Batch: batch, Codes: codes}, nil
}

func (repository *CustomerRepository) ListRedeemCodeBatches(ctx context.Context, actor AdminActor, now time.Time, limit int) ([]AdminRedeemCodeBatch, error) {
	if !actor.can(adminRoleAdmin) {
		return nil, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	if limit < 1 || limit > 200 {
		limit = 100
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT batch.public_id, batch.label, batch.amount_fen, batch.quantity, batch.created_by, batch.expires_at, batch.created_at,
			COUNT(*) FILTER (WHERE code.state = 'unused' AND (batch.expires_at IS NULL OR batch.expires_at > $1)),
			COUNT(*) FILTER (WHERE code.state = 'unused'),
			COUNT(*) FILTER (WHERE code.state = 'redeemed'),
			COUNT(*) FILTER (WHERE code.state = 'revoked'),
			COUNT(*) FILTER (WHERE code.state = 'unused' AND batch.expires_at IS NOT NULL AND batch.expires_at <= $1)
		FROM customer_redeem_batches AS batch
		JOIN customer_redeem_codes AS code ON code.batch_id = batch.id
		GROUP BY batch.id
		ORDER BY batch.created_at DESC, batch.public_id DESC
		LIMIT $2`, now.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("list redeem code batches: %w", err)
	}
	defer rows.Close()
	items := make([]AdminRedeemCodeBatch, 0)
	for rows.Next() {
		var item AdminRedeemCodeBatch
		if err := rows.Scan(&item.PublicID, &item.Label, &item.AmountFen, &item.Quantity, &item.CreatedBy, &item.ExpiresAt, &item.CreatedAt,
			&item.AvailableCount, &item.UnusedCount, &item.RedeemedCount, &item.RevokedCount, &item.ExpiredCount); err != nil {
			return nil, fmt.Errorf("scan redeem code batch: %w", err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (repository *CustomerRepository) RedeemCode(ctx context.Context, principal CustomerPrincipal, code string, now time.Time) (CustomerRedeemResult, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.UserID == "" || principal.OrganizationID == "" {
		return CustomerRedeemResult{}, ErrCustomerUnauthenticated
	}
	canonical, err := normalizeRedeemCode(code)
	if err != nil {
		return CustomerRedeemResult{}, err
	}
	now = now.UTC()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("begin redeem code transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var codeID, batchPublicID, state string
	var amountFen int64
	var expiresAt *time.Time
	var issuerOrganizationID sql.NullString
	var issuerRateSnapshot sql.NullFloat64
	err = tx.QueryRow(ctx, `
		SELECT code.id, batch.public_id, batch.amount_fen, batch.expires_at, code.state,
			batch.issuer_organization_id::text, batch.issuer_rate_snapshot::float8
		FROM customer_redeem_codes AS code
		JOIN customer_redeem_batches AS batch ON batch.id = code.batch_id
		WHERE code.code_sha256 = $1
		FOR UPDATE OF code`, customerTokenDigest(canonical)).Scan(
		&codeID, &batchPublicID, &amountFen, &expiresAt, &state, &issuerOrganizationID, &issuerRateSnapshot)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomerRedeemResult{}, ErrRedeemCodeInvalid
	}
	if err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("lock redeem code: %w", err)
	}
	if state != "unused" {
		return CustomerRedeemResult{}, ErrRedeemCodeUsed
	}
	if expiresAt != nil && !expiresAt.After(now) {
		return CustomerRedeemResult{}, ErrRedeemCodeExpired
	}
	platformCode := !issuerOrganizationID.Valid || issuerOrganizationID.String == ""
	var recipientRate float64
	var isTop bool
	if err := tx.QueryRow(ctx, `
		SELECT rate::float8, is_top_agent
		FROM customer_organizations WHERE id=$1
		FOR SHARE`, principal.OrganizationID).Scan(&recipientRate, &isTop); err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("load recipient agent attributes: %w", err)
	}
	creditFen := amountFen
	if platformCode {
		if !isTop {
			return CustomerRedeemResult{}, ErrAgentNotTopAgent
		}
	} else {
		if !issuerRateSnapshot.Valid || issuerRateSnapshot.Float64 <= 0 {
			return CustomerRedeemResult{}, ErrAgentCDKRateInversion
		}
		creditFen = agentCDKRedeemCreditFen(amountFen, issuerRateSnapshot.Float64, recipientRate)
		if creditFen < 1 {
			return CustomerRedeemResult{}, ErrAgentCDKCreditTooSmall
		}
	}
	ledgerNote := "CDK " + batchPublicID
	if creditFen != amountFen {
		ledgerNote = fmt.Sprintf("CDK %s face=%d credit=%d", batchPublicID, amountFen, creditFen)
	}
	var walletID, currency string
	var balanceFen int64
	if err := tx.QueryRow(ctx, `
		SELECT id, currency, posted_balance_fen
		FROM customer_wallets
		WHERE organization_id = $1
		FOR UPDATE`, principal.OrganizationID).Scan(&walletID, &currency, &balanceFen); err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("lock customer wallet: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_wallets
		SET posted_balance_fen = posted_balance_fen + $2, version = version + 1, updated_at = $3
		WHERE id = $1`, walletID, creditFen, now); err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("credit redeemed balance: %w", err)
	}
	var issuerUID *int64
	if !platformCode {
		var uid int64
		if err := tx.QueryRow(ctx, `SELECT uid FROM customer_organizations WHERE id=$1`, issuerOrganizationID.String).Scan(&uid); err != nil {
			return CustomerRedeemResult{}, fmt.Errorf("load redeem issuer uid: %w", err)
		}
		issuerUID = walletCounterpartyUID(uid)
	}
	if err := insertWalletLedger(ctx, tx, walletLedgerWrite{
		WalletID: walletID, RedeemCodeID: codeID, Kind: "redeem", Reason: walletLedgerReasonCDKRedeem,
		AmountFen: creditFen, Note: ledgerNote, CounterpartyUID: issuerUID, CreatedAt: now,
	}); err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("write redeem ledger: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE customer_redeem_codes
		SET state = 'redeemed', redeemed_by_user_id = $2, redeemed_by_organization_id = $3, redeemed_at = $4
		WHERE id = $1`, codeID, principal.UserID, principal.OrganizationID, now); err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("mark redeem code used: %w", err)
	}
	var heldFen int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(CASE WHEN state IN ('held','uncertain') AND expires_at > $2 THEN original_fen-captured_fen-released_fen ELSE 0 END),0)
		FROM customer_wallet_holds
		WHERE wallet_id = $1`, walletID, now).Scan(&heldFen); err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("load wallet holds after redeem: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerRedeemResult{}, fmt.Errorf("commit redeem code transaction: %w", err)
	}
	repository.wakeBalanceBlockedAutoReplenish(ctx, principal.OrganizationID)
	newBalance := balanceFen + creditFen
	return CustomerRedeemResult{
		BatchID: batchPublicID, AmountFen: creditFen, FaceFen: amountFen, RateAdjusted: creditFen != amountFen,
		BalanceFen: newBalance, HeldFen: heldFen, AvailableFen: newBalance - heldFen, Currency: currency, RedeemedAt: now,
	}, nil
}

func (s *Server) adminCreateRedeemCodes(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	request, ok := decodeCustomerJSON[AdminRedeemCodeInput](w, r)
	if !ok {
		return
	}
	created, err := s.customers.CreateRedeemCodes(r.Context(), actor, request, time.Now())
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("仅 admin 可生成 CDK"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	if err != nil {
		message := strings.ToLower(strings.TrimSpace(err.Error()))
		switch {
		case strings.Contains(message, "expiry"):
			writeFieldError(w, errors.New("CDK 有效期必须晚于当前时间"), http.StatusBadRequest, "cdk_expiry_invalid", "expires_at")
		default:
			writeFieldsError(w, errors.New("CDK 单张额度、数量或标签无效"), http.StatusBadRequest, "cdk_batch_fields_invalid", "amount_fen", "quantity", "label")
		}
		return
	}
	writeJSON(w, created, http.StatusCreated)
}

func (s *Server) adminListRedeemCodes(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	items, err := s.customers.ListRedeemCodeBatches(r.Context(), actor, time.Now(), 100)
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("仅 admin 可查看 CDK 批次"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	if err != nil {
		writeError(w, errors.New("CDK 批次暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"batches": items}, http.StatusOK)
}

func (s *Server) customerRedeemCode(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeError(w, errors.New("兑换请求无效"), http.StatusBadRequest)
		return
	}
	result, err := s.customers.RedeemCode(r.Context(), principal, body.Code, time.Now())
	if writeCustomerRedeemError(w, err) {
		return
	}
	writeJSON(w, result, http.StatusOK)
}

func writeCustomerRedeemError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, ErrRedeemCodeInvalid):
		writeError(w, errors.New("兑换码无效"), http.StatusBadRequest)
	case errors.Is(err, ErrRedeemCodeUsed):
		writeError(w, errors.New("兑换码已使用"), http.StatusConflict)
	case errors.Is(err, ErrRedeemCodeExpired):
		writeError(w, errors.New("兑换码已过期"), http.StatusGone)
	case errors.Is(err, ErrAgentNotTopAgent):
		writeError(w, errors.New("仅顶级代理可兑换平台 CDK"), http.StatusForbidden)
	case errors.Is(err, ErrAgentCDKRateInversion):
		writeError(w, errors.New("这张代理 CDK 缺少发行费率快照，无法兑换"), http.StatusConflict)
	case errors.Is(err, ErrAgentCDKCreditTooSmall):
		writeError(w, errors.New("按费率折算后到账不足 1 分，无法兑换"), http.StatusUnprocessableEntity)
	default:
		writeError(w, errors.New("兑换暂不可用，请稍后重试"), http.StatusServiceUnavailable)
	}
	return true
}
