package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	walletLedgerReasonCDKRedeem     = "cdk_redeem"
	walletLedgerReasonAdminTopup    = "admin_topup"
	walletLedgerReasonParentTopup   = "parent_topup"
	walletLedgerReasonOrderHold     = "order_hold"
	walletLedgerReasonOrderCapture  = "order_capture"
	walletLedgerReasonOrderRelease  = "order_release"
	walletLedgerReasonChildTopup    = "child_topup"
	walletLedgerReasonChildDeduct   = "child_deduct"
	walletLedgerReasonParentDeduct  = "parent_deduct"
	walletLedgerReasonOpenFee       = "open_fee"
	walletLedgerReasonCDKMint       = "cdk_mint"
	walletLedgerReasonCDKMintRefund = "cdk_mint_refund"
	walletLedgerReasonRateBurn      = "rate_burn"
	walletLedgerReasonLegacyUnknown = "legacy_unknown"

	defaultWalletLedgerPageSize = 20
	maxWalletLedgerPageSize     = 100
)

var (
	ErrWalletLedgerQueryInvalid = errors.New("wallet ledger query is invalid")
	ErrWalletLedgerReason       = errors.New("wallet ledger reason is invalid")
)

var walletLedgerReasonLabels = map[string]string{
	walletLedgerReasonCDKRedeem:     "CDK兑换",
	walletLedgerReasonAdminTopup:    "后台加款",
	walletLedgerReasonParentTopup:   "上级加款",
	walletLedgerReasonOrderHold:     "订单锁款",
	walletLedgerReasonOrderCapture:  "订单实扣",
	walletLedgerReasonOrderRelease:  "订单释放",
	walletLedgerReasonChildTopup:    "下级充值",
	walletLedgerReasonChildDeduct:   "扣除下级",
	walletLedgerReasonParentDeduct:  "被上级扣除",
	walletLedgerReasonOpenFee:       "开户费",
	walletLedgerReasonCDKMint:       "余额造码",
	walletLedgerReasonCDKMintRefund: "造码作废退款",
	walletLedgerReasonRateBurn:      "费率下调销毁",
	walletLedgerReasonLegacyUnknown: "历史未知",
}

var walletLedgerTabReasons = map[string][]string{
	"all":   nil,
	"topup": {walletLedgerReasonCDKRedeem, walletLedgerReasonAdminTopup, walletLedgerReasonParentTopup},
	"order": {walletLedgerReasonOrderHold, walletLedgerReasonOrderCapture, walletLedgerReasonOrderRelease},
	"agent": {walletLedgerReasonChildTopup, walletLedgerReasonChildDeduct, walletLedgerReasonParentDeduct, walletLedgerReasonOpenFee, walletLedgerReasonCDKMint, walletLedgerReasonCDKMintRefund},
	"other": {walletLedgerReasonRateBurn, walletLedgerReasonLegacyUnknown},
}

var allowedWalletLedgerPageSizes = map[int]bool{10: true, 20: true, 50: true, 100: true}

var allowedWalletLedgerWriteReasons = map[string]bool{
	walletLedgerReasonCDKRedeem:     true,
	walletLedgerReasonAdminTopup:    true,
	walletLedgerReasonParentTopup:   true,
	walletLedgerReasonOrderHold:     true,
	walletLedgerReasonOrderCapture:  true,
	walletLedgerReasonOrderRelease:  true,
	walletLedgerReasonChildTopup:    true,
	walletLedgerReasonChildDeduct:   true,
	walletLedgerReasonParentDeduct:  true,
	walletLedgerReasonOpenFee:       true,
	walletLedgerReasonCDKMint:       true,
	walletLedgerReasonCDKMintRefund: true,
	walletLedgerReasonRateBurn:      true,
}

type CustomerLedgerEntry struct {
	ID              string    `json:"id"`
	Kind            string    `json:"kind"`
	Reason          string    `json:"reason"`
	ReasonLabel     string    `json:"reason_label"`
	AmountFen       int64     `json:"amount_fen"`
	Note            string    `json:"note"`
	OrderID         string    `json:"order_id,omitempty"`
	CounterpartyUID *int64    `json:"counterparty_uid,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

type CustomerLedgerReasonOption struct {
	Reason string `json:"reason"`
	Label  string `json:"label"`
}

type CustomerLedgerListQuery struct {
	Page     int
	PageSize int
	Tab      string
	Reason   string
}

type CustomerLedgerListResult struct {
	Entries       []CustomerLedgerEntry        `json:"entries"`
	Page          int                          `json:"page"`
	PageSize      int                          `json:"page_size"`
	Total         int64                        `json:"total"`
	LastPage      int                          `json:"last_page"`
	ReasonOptions []CustomerLedgerReasonOption `json:"reason_options"`
}

type walletLedgerWrite struct {
	WalletID        string
	PickupOrderID   string
	RedeemCodeID    string
	Kind            string
	Reason          string
	AmountFen       int64
	Note            string
	CounterpartyUID *int64
	CreatedAt       time.Time
}

func walletLedgerReasonLabel(reason string) string {
	if label := walletLedgerReasonLabels[reason]; label != "" {
		return label
	}
	return walletLedgerReasonLabels[walletLedgerReasonLegacyUnknown]
}

func walletLedgerTabReasonOptions(tab string) []CustomerLedgerReasonOption {
	reasons := walletLedgerTabReasons[tab]
	if tab == "all" || reasons == nil {
		reasons = []string{
			walletLedgerReasonCDKRedeem,
			walletLedgerReasonAdminTopup,
			walletLedgerReasonParentTopup,
			walletLedgerReasonOrderHold,
			walletLedgerReasonOrderCapture,
			walletLedgerReasonOrderRelease,
			walletLedgerReasonChildTopup,
			walletLedgerReasonChildDeduct,
			walletLedgerReasonParentDeduct,
			walletLedgerReasonOpenFee,
			walletLedgerReasonCDKMint,
			walletLedgerReasonCDKMintRefund,
			walletLedgerReasonRateBurn,
			walletLedgerReasonLegacyUnknown,
		}
	}
	options := make([]CustomerLedgerReasonOption, 0, len(reasons))
	for _, reason := range reasons {
		options = append(options, CustomerLedgerReasonOption{Reason: reason, Label: walletLedgerReasonLabel(reason)})
	}
	return options
}

func reasonAllowedForWalletLedgerTab(tab, reason string) bool {
	if reason == "" {
		return true
	}
	if _, ok := walletLedgerReasonLabels[reason]; !ok {
		return false
	}
	if tab == "all" {
		return true
	}
	for _, item := range walletLedgerTabReasons[tab] {
		if item == reason {
			return true
		}
	}
	return false
}

func normalizeCustomerLedgerListQuery(query CustomerLedgerListQuery) (CustomerLedgerListQuery, error) {
	if query.Page == 0 {
		query.Page = 1
	}
	if query.PageSize == 0 {
		query.PageSize = defaultWalletLedgerPageSize
	}
	if query.Page < 1 || !allowedWalletLedgerPageSizes[query.PageSize] {
		return query, ErrWalletLedgerQueryInvalid
	}
	query.Tab = strings.TrimSpace(query.Tab)
	if query.Tab == "" {
		query.Tab = "all"
	}
	if _, ok := walletLedgerTabReasons[query.Tab]; !ok {
		return query, ErrWalletLedgerQueryInvalid
	}
	query.Reason = strings.TrimSpace(query.Reason)
	if !reasonAllowedForWalletLedgerTab(query.Tab, query.Reason) {
		return query, ErrWalletLedgerQueryInvalid
	}
	return query, nil
}

func parseCustomerLedgerListQuery(r *http.Request) (CustomerLedgerListQuery, error) {
	query := CustomerLedgerListQuery{Page: 1, PageSize: defaultWalletLedgerPageSize, Tab: "all"}
	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		page, err := strconv.Atoi(raw)
		if err != nil || page < 1 {
			return query, ErrWalletLedgerQueryInvalid
		}
		query.Page = page
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("page_size")); raw != "" {
		size, err := strconv.Atoi(raw)
		if err != nil || size < 1 {
			return query, ErrWalletLedgerQueryInvalid
		}
		query.PageSize = size
	}
	query.Tab = r.URL.Query().Get("tab")
	query.Reason = r.URL.Query().Get("reason")
	return normalizeCustomerLedgerListQuery(query)
}

func walletCounterpartyUID(uid int64) *int64 {
	if uid < 1001 {
		return nil
	}
	value := uid
	return &value
}

func insertWalletLedger(ctx context.Context, tx pgx.Tx, write walletLedgerWrite) error {
	if write.WalletID == "" {
		return errors.New("wallet ledger wallet_id is required")
	}
	if write.Kind == "" {
		return errors.New("wallet ledger kind is required")
	}
	if write.AmountFen == 0 {
		return errors.New("wallet ledger amount must be non-zero")
	}
	if write.Reason == "" || write.Reason == walletLedgerReasonLegacyUnknown || !allowedWalletLedgerWriteReasons[write.Reason] {
		return fmt.Errorf("%w: %s", ErrWalletLedgerReason, write.Reason)
	}
	ledgerID, err := newSupplyID()
	if err != nil {
		return err
	}
	createdAt := write.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	var pickup any
	if write.PickupOrderID != "" {
		pickup = write.PickupOrderID
	}
	var redeem any
	if write.RedeemCodeID != "" {
		redeem = write.RedeemCodeID
	}
	var counterparty any
	if write.CounterpartyUID != nil && *write.CounterpartyUID >= 1001 {
		counterparty = *write.CounterpartyUID
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_wallet_ledger(
			id, wallet_id, pickup_order_id, kind, amount_fen, note, redeem_code_id, created_at, reason, counterparty_uid
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		ledgerID, write.WalletID, pickup, write.Kind, write.AmountFen, write.Note, redeem, createdAt, write.Reason, counterparty); err != nil {
		return fmt.Errorf("write wallet ledger: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) ListLedger(ctx context.Context, principal CustomerPrincipal, query CustomerLedgerListQuery) (CustomerLedgerListResult, error) {
	var out CustomerLedgerListResult
	query, err := normalizeCustomerLedgerListQuery(query)
	if err != nil {
		return out, err
	}
	out.Page = query.Page
	out.PageSize = query.PageSize
	out.LastPage = 1
	out.Entries = make([]CustomerLedgerEntry, 0)
	out.ReasonOptions = walletLedgerTabReasonOptions(query.Tab)
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return out, errors.New("customer repository is not initialized")
	}
	args := []any{principal.OrganizationID}
	filterSQL := ""
	if query.Reason != "" {
		args = append(args, query.Reason)
		filterSQL = ` AND ledger.reason = $` + strconv.Itoa(len(args))
	} else if reasons := walletLedgerTabReasons[query.Tab]; len(reasons) > 0 {
		args = append(args, reasons)
		filterSQL = ` AND ledger.reason = ANY($` + strconv.Itoa(len(args)) + `)`
	}
	countSQL := `
		SELECT COUNT(*)
		FROM customer_wallet_ledger ledger
		JOIN customer_wallets wallet ON wallet.id = ledger.wallet_id
		WHERE wallet.organization_id = $1` + filterSQL
	if err := repository.database.pool.QueryRow(ctx, countSQL, args...).Scan(&out.Total); err != nil {
		return out, fmt.Errorf("count ledger: %w", err)
	}
	out.LastPage = agentListLastPage(out.Total, query.PageSize)
	if out.Total == 0 {
		return out, nil
	}
	listArgs := append(append([]any{}, args...), query.PageSize, (query.Page-1)*query.PageSize)
	listSQL := `
		SELECT ledger.id, ledger.kind, ledger.reason, ledger.amount_fen, COALESCE(ledger.note, ''),
			COALESCE(pickup.public_id, ''), ledger.counterparty_uid, ledger.created_at
		FROM customer_wallet_ledger ledger
		JOIN customer_wallets wallet ON wallet.id = ledger.wallet_id
		LEFT JOIN customer_pickup_orders pickup ON pickup.id = ledger.pickup_order_id
		WHERE wallet.organization_id = $1` + filterSQL + `
		ORDER BY ledger.created_at DESC, ledger.id DESC
		LIMIT $` + strconv.Itoa(len(args)+1) + ` OFFSET $` + strconv.Itoa(len(args)+2)
	rows, err := repository.database.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return out, fmt.Errorf("list ledger: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var entry CustomerLedgerEntry
		if err := rows.Scan(&entry.ID, &entry.Kind, &entry.Reason, &entry.AmountFen, &entry.Note, &entry.OrderID, &entry.CounterpartyUID, &entry.CreatedAt); err != nil {
			return out, fmt.Errorf("scan ledger: %w", err)
		}
		entry.ReasonLabel = walletLedgerReasonLabel(entry.Reason)
		out.Entries = append(out.Entries, entry)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}
