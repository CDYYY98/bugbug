package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

var (
	ErrAgentInviteRequired         = errors.New("invite code is required")
	ErrAgentInviteInvalid          = errors.New("invite code is invalid")
	ErrAgentInviteRateUnset        = errors.New("invite default rate is not set")
	ErrAgentRateInvalid            = errors.New("agent rate is invalid")
	ErrAgentNotDirectChild         = errors.New("target is not a direct child organization")
	ErrAgentInsufficientBalance    = errors.New("insufficient available balance")
	ErrAgentForbidden              = errors.New("agent operation forbidden")
	ErrAgentDisabled               = errors.New("agent system is disabled")
	ErrAgentSelfTopup              = errors.New("cannot top up self")
	ErrAgentIdempotencyConflict    = errors.New("agent topup idempotency conflict")
	ErrAgentNotTopAgent            = errors.New("only top agents may redeem platform codes")
	ErrAgentTierInvalid            = errors.New("rate tier is invalid")
	ErrAgentRateResidualHold       = errors.New("rate decrease blocked by residual wallet hold")
	ErrAgentRateUnusedCDK          = errors.New("rate decrease blocked by unused self-issued CDK")
	ErrAgentRateCooldown           = errors.New("rate change is cooling down")
	ErrAgentExpectedStateConflict  = errors.New("agent rate expected state conflict")
	ErrAgentTopupExpectedRequired  = errors.New("agent topup expected debit is required")
	ErrAgentTopupExpectedConflict  = errors.New("agent topup expected debit conflict")
	ErrAgentDeductExpectedRequired = errors.New("agent deduct expected refund is required")
	ErrAgentDeductExpectedConflict = errors.New("agent deduct expected refund conflict")
	ErrAgentCDKRateInversion       = errors.New("agent CDK is missing issuer rate snapshot")
	ErrAgentCDKCreditTooSmall      = errors.New("agent CDK credit is less than one fen after rate conversion")
	ErrAgentCrossTopupForbidden    = errors.New("cross-account topup is not allowed")
	ErrAgentSiteAdminRequired      = errors.New("site admin permission required")
	ErrAgentReparentInvalid        = errors.New("agent reparent is invalid")
	ErrAgentListQueryInvalid       = errors.New("agent list query is invalid")
	ErrAgentContactInvalid         = errors.New("agent contact info is invalid")
	ErrAgentOrderLookupForbidden   = errors.New("agent order lookup forbidden")
	ErrAgentOrderIDInvalid         = errors.New("agent order id is invalid")
	ErrAgentOrderRefundUnavailable = errors.New("agent order refund unavailable")
	ErrAgentPermissionPatchEmpty   = errors.New("agent permission patch is empty")
)

const maxAgentContactInfoRunes = 2000

type AgentRateTier struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Rate            float64 `json:"rate"`
	OpenFeeFen      int64   `json:"open_fee_fen"`
	AllowOpenChild  bool    `json:"allow_open_child"`
	AllowChangeRate bool    `json:"allow_change_rate"`
	Status          string  `json:"status"`
	SortOrder       int     `json:"sort_order"`
}

type AgentChildSummary struct {
	Uid                int64   `json:"uid"`
	ParentUid          *int64  `json:"parent_uid"`
	OrganizationPublic string  `json:"organization_id"`
	OrganizationName   string  `json:"organization_name"`
	Account            string  `json:"account"`
	Rate               float64 `json:"rate"`
	BalanceFen         int64   `json:"balance_fen"`
	AvailableFen       int64   `json:"available_fen"`
	IsTopAgent         bool    `json:"is_top_agent"`
	AllowCrossTopup    bool    `json:"allow_cross_topup"`
	AllowOrderLookup   bool    `json:"allow_order_lookup"`
	Depth              int     `json:"depth"`
	TotalTopupFen      int64   `json:"total_topup_fen"`
	ChildCount         int64   `json:"child_count"`
	Direct             bool    `json:"direct"`
}

type AgentChildListQuery struct {
	Page     int
	PageSize int
	Type     string
	Q        string
}

type AgentCDKBatchListQuery struct {
	Page     int
	PageSize int
}

type AgentTopupHistoryEntry struct {
	CreatedAt time.Time `json:"created_at"`
	PayerUid  *int64    `json:"payer_uid"`
	CreditFen int64     `json:"credit_fen"`
	Cross     bool      `json:"cross"`
}

type AgentOrganizationPortalMeta struct {
	Uid                int64    `json:"uid"`
	ParentUid          *int64   `json:"parent_uid,omitempty"`
	Rate               float64  `json:"rate"`
	IsTopAgent         bool     `json:"is_top_agent"`
	IsSiteAdmin        bool     `json:"is_site_admin"`
	AllowCrossTopup    bool     `json:"allow_cross_topup"`
	InviteCode         string   `json:"invite_code"`
	InviteDefaultRate  *float64 `json:"invite_default_rate"`
	ParentAgentName    *string  `json:"parent_agent_name"`
	ContactInfo        string   `json:"contact_info"`
	ParentContactInfo  string   `json:"parent_contact_info"`
	Announcement       string   `json:"announcement"`
	ParentAnnouncement string   `json:"parent_announcement"`
	CanLookupAllOrders bool     `json:"can_lookup_all_orders"`
}

type CustomerAgentChildrenResponse struct {
	Children []AgentChildSummary `json:"children"`
	Page     int                 `json:"page"`
	PageSize int                 `json:"page_size"`
	Total    int64               `json:"total"`
	LastPage int                 `json:"last_page"`
	AgentOrganizationPortalMeta
}

type CustomerAgentCDKBatchesResponse struct {
	Batches  []AdminRedeemCodeBatch `json:"batches"`
	Page     int                    `json:"page"`
	PageSize int                    `json:"page_size"`
	Total    int64                  `json:"total"`
	LastPage int                    `json:"last_page"`
}

type AgentTopupResult struct {
	ChildOrganizationPublic string `json:"child_organization_id"`
	Uid                     int64  `json:"uid"`
	Account                 string `json:"account"`
	CreditFen               int64  `json:"credit_fen"`
	DebitFen                int64  `json:"debit_fen"`
	ParentAvailableFen      int64  `json:"parent_available_fen"`
	ChildAvailableFen       int64  `json:"child_available_fen"`
	Cross                   bool   `json:"cross"`
}

type AgentTopupPreview struct {
	ChildOrganizationPublic string  `json:"child_organization_id"`
	Uid                     int64   `json:"uid"`
	Account                 string  `json:"account"`
	CreditFen               int64   `json:"credit_fen"`
	DebitFen                int64   `json:"debit_fen"`
	ParentRate              float64 `json:"parent_rate"`
	ChildRate               float64 `json:"child_rate"`
	EstimatedSpreadFen      int64   `json:"estimated_spread_fen"`
	Cross                   bool    `json:"cross"`
}

type AgentDeductPreview struct {
	ChildOrganizationPublic string  `json:"child_organization_id"`
	Uid                     int64   `json:"uid"`
	Account                 string  `json:"account"`
	DeductFen               int64   `json:"deduct_fen"`
	RefundFen               int64   `json:"refund_fen"`
	ParentRate              float64 `json:"parent_rate"`
	ChildRate               float64 `json:"child_rate"`
	EstimatedSpreadFen      int64   `json:"estimated_spread_fen"`
	ChildAvailableFen       int64   `json:"child_available_fen"`
	ParentAvailableFen      int64   `json:"parent_available_fen"`
}

type AgentDeductResult struct {
	ChildOrganizationPublic string `json:"child_organization_id"`
	Uid                     int64  `json:"uid"`
	Account                 string `json:"account"`
	DeductFen               int64  `json:"deduct_fen"`
	RefundFen               int64  `json:"refund_fen"`
	ParentAvailableFen      int64  `json:"parent_available_fen"`
	ChildAvailableFen       int64  `json:"child_available_fen"`
}

type AgentRateChangePreview struct {
	ChildOrganizationPublic string     `json:"child_organization_id"`
	Uid                     int64      `json:"uid"`
	CurrentRate             float64    `json:"current_rate"`
	NewRate                 float64    `json:"new_rate"`
	PostedFen               int64      `json:"posted_fen"`
	HeldFen                 int64      `json:"held_fen"`
	AvailableFen            int64      `json:"available_fen"`
	NewAvailableFen         int64      `json:"new_available_fen"`
	BurnedFen               int64      `json:"burned_fen"`
	WalletVersion           int64      `json:"wallet_version"`
	CanCommit               bool       `json:"can_commit"`
	Blockers                []string   `json:"blockers"`
	CooldownUntil           *time.Time `json:"cooldown_until,omitempty"`
}

type AgentRateChangeInput struct {
	Uid                     *int64  `json:"uid"`
	ChildOrganizationPublic string  `json:"child_organization_id"`
	NewRate                 float64 `json:"new_rate"`
	ExpectedRate            float64 `json:"expected_rate"`
	ExpectedAvailableFen    int64   `json:"expected_available_fen"`
	ExpectedWalletVersion   int64   `json:"expected_wallet_version"`
	IdempotencyKey          string  `json:"idempotency_key"`
}

type AgentRateChangeResult struct {
	ChildOrganizationPublic string  `json:"child_organization_id"`
	OldRate                 float64 `json:"old_rate"`
	NewRate                 float64 `json:"new_rate"`
	OldAvailableFen         int64   `json:"old_available_fen"`
	NewAvailableFen         int64   `json:"new_available_fen"`
	BurnedFen               int64   `json:"burned_fen"`
}

type AgentOpenChildInput struct {
	Email             string
	Username          string
	Password          string
	Rate              float64
	InitialCreditFen  int64
	EnableInvite      bool
	InviteDefaultRate float64
}

type inviteResolution struct {
	SourceKind            string
	PlatformInviteID      string
	InviterOrganizationID string
	ParentOrganizationID  string
	Rate                  float64
	IsTopAgent            bool
	InviteCode            string
	ParentRate            float64
}

func newAgentInviteCode() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "INV-" + strings.ToUpper(hex.EncodeToString(buf)), nil
}

func assertActiveTierRate(ctx context.Context, tx pgx.Tx, rate float64) error {
	var ok bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM agent_rate_tiers
			WHERE status='active' AND abs(rate - $1::numeric) < 0.0000005
		)`, rate).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrAgentTierInvalid
	}
	if err := assertRateMeetsFloor(rate); err != nil {
		return err
	}
	return nil
}

func assertParentMayOpenChildren(ctx context.Context, tx pgx.Tx, parentOrganizationID string) (parentRate float64, err error) {
	if err = tx.QueryRow(ctx, `SELECT rate::float8 FROM customer_organizations WHERE id=$1`, parentOrganizationID).Scan(&parentRate); err != nil {
		return 0, err
	}
	var allowOpen bool
	var status string
	err = tx.QueryRow(ctx, `
		SELECT allow_open_child, status FROM agent_rate_tiers
		WHERE abs(rate - $1::numeric) < 0.0000005
		ORDER BY CASE WHEN status='active' THEN 0 ELSE 1 END
		LIMIT 1`, parentRate).Scan(&allowOpen, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return parentRate, ErrAgentForbidden
	}
	if err != nil {
		return parentRate, err
	}
	if status != "active" || !allowOpen {
		return parentRate, ErrAgentForbidden
	}
	return parentRate, nil
}

func debitWalletPosted(ctx context.Context, tx pgx.Tx, walletID string, amount int64, now time.Time) error {
	if amount <= 0 {
		return nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE customer_wallets
		SET posted_balance_fen = posted_balance_fen - $2, version = version + 1, updated_at = $3
		WHERE id = $1 AND posted_balance_fen >= $2`, walletID, amount, now.UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrAgentInsufficientBalance
	}
	return nil
}

func (repository *CustomerRepository) resolveInviteCode(ctx context.Context, tx pgx.Tx, inviteCode string) (inviteResolution, error) {
	code := strings.ToUpper(strings.TrimSpace(inviteCode))
	if code == "" {
		return inviteResolution{}, ErrAgentInviteRequired
	}
	var platformID string
	var defaultRate float64
	err := tx.QueryRow(ctx, `
		SELECT id::text, default_rate::float8
		FROM agent_platform_invite_codes
		WHERE upper(code) = $1 AND active AND revoked_at IS NULL
		FOR SHARE`, code).Scan(&platformID, &defaultRate)
	if err == nil {
		if defaultRate <= 0 {
			return inviteResolution{}, ErrAgentInviteRateUnset
		}
		if err := assertActiveTierRate(ctx, tx, defaultRate); err != nil {
			return inviteResolution{}, err
		}
		if rateToMicros(defaultRate) != agentMinimumRateMicros {
			return inviteResolution{}, ErrAgentRateInvalid
		}
		var rootID string
		var rootRate float64
		rootErr := tx.QueryRow(ctx, `
			SELECT id::text, rate::float8
			FROM customer_organizations
			WHERE is_site_admin AND status='active'
			ORDER BY uid
			LIMIT 1`).Scan(&rootID, &rootRate)
		if rootErr != nil && !errors.Is(rootErr, pgx.ErrNoRows) {
			return inviteResolution{}, fmt.Errorf("lookup site admin root: %w", rootErr)
		}
		resolution := inviteResolution{
			SourceKind:       "platform",
			PlatformInviteID: platformID,
			Rate:             defaultRate,
			IsTopAgent:       true,
			InviteCode:       code,
			ParentRate:       0,
		}
		if rootID != "" {
			resolution.ParentOrganizationID = rootID
			resolution.ParentRate = rootRate
		}
		return resolution, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return inviteResolution{}, fmt.Errorf("lookup platform invite: %w", err)
	}
	var inviterID string
	var inviterRate, inviteRate float64
	var rateSet bool
	err = tx.QueryRow(ctx, `
		SELECT id::text, rate::float8, invite_default_rate IS NOT NULL, COALESCE(invite_default_rate::float8, 0)
		FROM customer_organizations
		WHERE invite_code_active AND invite_code IS NOT NULL AND upper(invite_code) = $1 AND status = 'active'
		FOR SHARE`, code).Scan(
		&inviterID, &inviterRate, &rateSet, &inviteRate)
	if errors.Is(err, pgx.ErrNoRows) {
		return inviteResolution{}, ErrAgentInviteInvalid
	}
	if err != nil {
		return inviteResolution{}, fmt.Errorf("lookup org invite: %w", err)
	}
	if !rateSet || inviteRate <= 0 {
		return inviteResolution{}, ErrAgentInviteRateUnset
	}
	if inviteRate < inviterRate {
		return inviteResolution{}, ErrAgentRateInvalid
	}
	if err := assertActiveTierRate(ctx, tx, inviteRate); err != nil {
		return inviteResolution{}, err
	}
	if _, err := assertParentMayOpenChildren(ctx, tx, inviterID); err != nil {
		return inviteResolution{}, err
	}
	return inviteResolution{
		SourceKind:            "organization",
		InviterOrganizationID: inviterID,
		ParentOrganizationID:  inviterID,
		Rate:                  inviteRate,
		IsTopAgent:            false,
		InviteCode:            code,
		ParentRate:            inviterRate,
	}, nil
}

func lockWalletAvailable(ctx context.Context, tx pgx.Tx, organizationID string, now time.Time) (walletID string, posted, held int64, err error) {
	if err = tx.QueryRow(ctx, `SELECT id, posted_balance_fen FROM customer_wallets WHERE organization_id = $1 FOR UPDATE`, organizationID).Scan(&walletID, &posted); err != nil {
		return "", 0, 0, err
	}
	if err = tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(CASE WHEN state IN ('held','uncertain') AND expires_at > $2
			THEN original_fen - captured_fen - released_fen ELSE 0 END), 0)
		FROM customer_wallet_holds WHERE wallet_id = $1`, walletID, now.UTC()).Scan(&held); err != nil {
		return "", 0, 0, err
	}
	return walletID, posted, held, nil
}

func lockWalletsOrdered(ctx context.Context, tx pgx.Tx, orgA, orgB string, now time.Time) (walletA, walletB string, postedA, heldA, postedB, heldB int64, err error) {
	first, second := orgA, orgB
	swap := orgA > orgB
	if swap {
		first, second = orgB, orgA
	}
	w1, p1, h1, err := lockWalletAvailable(ctx, tx, first, now)
	if err != nil {
		return "", "", 0, 0, 0, 0, err
	}
	w2, p2, h2, err := lockWalletAvailable(ctx, tx, second, now)
	if err != nil {
		return "", "", 0, 0, 0, 0, err
	}
	if swap {
		return w2, w1, p2, h2, p1, h1, nil
	}
	return w1, w2, p1, h1, p2, h2, nil
}

func normalizeAgentContactInfo(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", ErrAgentContactInvalid
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	var builder strings.Builder
	builder.Grow(len(normalized))
	for _, r := range normalized {
		if r < 32 && r != '\n' && r != '\t' {
			continue
		}
		builder.WriteRune(r)
	}
	normalized = strings.TrimSpace(builder.String())
	if utf8.RuneCountInString(normalized) > maxAgentContactInfoRunes {
		return "", ErrAgentContactInvalid
	}
	return normalized, nil
}
