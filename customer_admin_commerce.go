package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const maximumProductPriceFen int64 = 100000000

var (
	ErrProductPriceConflict      = errors.New("product version conflict")
	ErrProductNotFound           = errors.New("product not found")
	ErrProductPriceRequiresPatch = errors.New("existing product price must use the governed price endpoint")
)

type AdminProductInput struct {
	Code               string `json:"code"`
	Name               string `json:"name"`
	FulfillmentKind    string `json:"fulfillment_kind"`
	PriceFen           int64  `json:"price_fen"`
	BillingBaseSeconds int    `json:"billing_base_seconds"`
	Enabled            bool   `json:"enabled"`
}

type AdminProductPriceInput struct {
	PriceFen        int64  `json:"price_fen"`
	ExpectedVersion int64  `json:"expected_version"`
	Reason          string `json:"reason"`
}

type AdminTopupInput struct {
	OrganizationPublicID string `json:"organization_id"`
	Account              string `json:"account"`
	AmountFen            int64  `json:"amount_fen"`
	Note                 string `json:"note"`
}

type AdminSeedInventoryInput struct {
	ProductCode string `json:"product_code"`
	Quantity    int    `json:"quantity"`
	TTLSeconds  int    `json:"ttl_seconds"`
}

func (repository *CustomerRepository) AdminUpsertProduct(ctx context.Context, actor AdminActor, input AdminProductInput, now time.Time) (CustomerProduct, error) {
	if !actor.can(adminRoleAdmin) {
		return CustomerProduct{}, ErrAdminForbidden
	}
	return repository.UpsertProduct(ctx, input, now)
}

func (repository *CustomerRepository) UpsertProduct(ctx context.Context, input AdminProductInput, now time.Time) (CustomerProduct, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerProduct{}, errors.New("customer repository is not initialized")
	}
	code := strings.ToLower(strings.TrimSpace(input.Code))
	name := strings.TrimSpace(input.Name)
	kind := strings.TrimSpace(input.FulfillmentKind)
	billingBaseSeconds := normalizeBillingBaseSeconds(input.BillingBaseSeconds)
	if code == "" || name == "" || input.PriceFen <= 0 || input.PriceFen > maximumProductPriceFen || billingBaseSeconds < minimumBillingBaseSeconds || billingBaseSeconds > maximumBillingBaseSeconds {
		return CustomerProduct{}, errors.New("product fields are invalid")
	}
	if kind == "" {
		kind = "sub2_bundle_v1"
	}
	if kind != "cpa_zip_v1" && kind != "sub2_bundle_v1" {
		return CustomerProduct{}, errors.New("fulfillment kind is invalid")
	}
	id, err := newSupplyID()
	if err != nil {
		return CustomerProduct{}, err
	}
	var version int64
	if err := repository.database.pool.QueryRow(ctx, `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, billing_base_seconds, enabled, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$8)
		ON CONFLICT (code) DO UPDATE SET
			name = EXCLUDED.name,
			fulfillment_kind = EXCLUDED.fulfillment_kind,
			billing_base_seconds = EXCLUDED.billing_base_seconds,
			enabled = EXCLUDED.enabled,
			version = customer_products.version + 1,
			updated_at = EXCLUDED.updated_at
		WHERE customer_products.price_fen = EXCLUDED.price_fen
		RETURNING version`, id, code, name, kind, input.PriceFen, billingBaseSeconds, input.Enabled, now.UTC()).Scan(&version); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerProduct{}, ErrProductPriceRequiresPatch
		}
		return CustomerProduct{}, fmt.Errorf("upsert product: %w", err)
	}
	enabled := input.Enabled
	return CustomerProduct{Code: code, Name: name, FulfillmentKind: kind, PriceFen: input.PriceFen, BillingBaseSeconds: billingBaseSeconds, Enabled: &enabled, Version: version}, nil
}

func (repository *CustomerRepository) ListAllProducts(ctx context.Context) ([]CustomerProduct, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `SELECT code, name, fulfillment_kind, price_fen, billing_base_seconds, enabled, version FROM customer_products ORDER BY code`)
	if err != nil {
		return nil, fmt.Errorf("list products: %w", err)
	}
	defer rows.Close()
	products := make([]CustomerProduct, 0)
	for rows.Next() {
		var product CustomerProduct
		var enabled bool
		if err := rows.Scan(&product.Code, &product.Name, &product.FulfillmentKind, &product.PriceFen, &product.BillingBaseSeconds, &enabled, &product.Version); err != nil {
			return nil, fmt.Errorf("scan product: %w", err)
		}
		enabledCopy := enabled
		product.Enabled = &enabledCopy
		products = append(products, product)
	}
	return products, rows.Err()
}

func (repository *CustomerRepository) UpdateProductPrice(ctx context.Context, actor AdminActor, code string, input AdminProductPriceInput, now time.Time) (CustomerProduct, error) {
	if !actor.can(adminRoleAdmin) {
		return CustomerProduct{}, ErrAdminForbidden
	}
	code = strings.ToLower(strings.TrimSpace(code))
	reason := strings.TrimSpace(input.Reason)
	if code == "" || input.PriceFen <= 0 || input.PriceFen > maximumProductPriceFen || input.ExpectedVersion <= 0 || reason == "" {
		return CustomerProduct{}, errors.New("product price fields are invalid")
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerProduct{}, errors.New("customer repository is not initialized")
	}
	now = now.UTC()
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return CustomerProduct{}, fmt.Errorf("begin product price update: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var product CustomerProduct
	var enabled bool
	if err := tx.QueryRow(ctx, `
		SELECT code, name, fulfillment_kind, price_fen, billing_base_seconds, enabled, version
		FROM customer_products
		WHERE code = $1
		FOR UPDATE`, code).Scan(
		&product.Code, &product.Name, &product.FulfillmentKind, &product.PriceFen,
		&product.BillingBaseSeconds, &enabled, &product.Version,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerProduct{}, ErrProductNotFound
		}
		return CustomerProduct{}, fmt.Errorf("lock product price: %w", err)
	}
	if product.Version != input.ExpectedVersion {
		return CustomerProduct{}, ErrProductPriceConflict
	}

	oldPriceFen := product.PriceFen
	oldVersion := product.Version
	tag, err := tx.Exec(ctx, `
		UPDATE customer_products
		SET price_fen = $2, version = version + 1, updated_at = $3
		WHERE code = $1 AND version = $4`, code, input.PriceFen, now, input.ExpectedVersion)
	if err != nil {
		return CustomerProduct{}, fmt.Errorf("update product price: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return CustomerProduct{}, ErrProductPriceConflict
	}

	if err := writeAdminAudit(ctx, tx, actor.Username, "product.price.update", "product", code, map[string]any{
		"old_price_fen":    oldPriceFen,
		"new_price_fen":    input.PriceFen,
		"old_version":      oldVersion,
		"new_version":      oldVersion + 1,
		"expected_version": input.ExpectedVersion,
		"reason":           reason,
	}, now); err != nil {
		return CustomerProduct{}, fmt.Errorf("write product price audit: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerProduct{}, fmt.Errorf("commit product price update: %w", err)
	}

	product.PriceFen = input.PriceFen
	product.Version = oldVersion + 1
	product.Enabled = &enabled
	return product, nil
}

func (repository *CustomerRepository) AdminTopup(ctx context.Context, input AdminTopupInput, now time.Time) (CustomerWalletSummary, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerWalletSummary{}, errors.New("customer repository is not initialized")
	}
	if input.AmountFen <= 0 || input.AmountFen > 100000000 {
		return CustomerWalletSummary{}, errors.New("topup amount is invalid")
	}
	hasOrganization := strings.TrimSpace(input.OrganizationPublicID) != ""
	hasAccount := strings.TrimSpace(input.Account) != ""
	if hasOrganization == hasAccount {
		return CustomerWalletSummary{}, errors.New("exactly one of organization_id or account is required")
	}
	var organizationID string
	switch {
	case strings.TrimSpace(input.OrganizationPublicID) != "":
		if err := repository.database.pool.QueryRow(ctx, `SELECT id FROM customer_organizations WHERE public_id = $1`, strings.TrimSpace(input.OrganizationPublicID)).Scan(&organizationID); err != nil {
			return CustomerWalletSummary{}, errors.New("organization not found")
		}
	case strings.TrimSpace(input.Account) != "":
		login, err := normalizeCustomerLoginOrEmail(input.Account)
		if err != nil {
			return CustomerWalletSummary{}, err
		}
		if err := repository.database.pool.QueryRow(ctx, `SELECT organization_id FROM customer_users WHERE login_normalized = $1`, login).Scan(&organizationID); err != nil {
			return CustomerWalletSummary{}, errors.New("account not found")
		}
	default:
		return CustomerWalletSummary{}, errors.New("organization_id or account is required")
	}
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return CustomerWalletSummary{}, fmt.Errorf("begin topup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var walletID string
	var balance int64
	if err := tx.QueryRow(ctx, `SELECT id, posted_balance_fen FROM customer_wallets WHERE organization_id = $1 FOR UPDATE`, organizationID).Scan(&walletID, &balance); err != nil {
		return CustomerWalletSummary{}, fmt.Errorf("lock wallet: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_wallets SET posted_balance_fen = posted_balance_fen + $2, updated_at = $3, version = version + 1 WHERE id = $1`, walletID, input.AmountFen, now.UTC()); err != nil {
		return CustomerWalletSummary{}, fmt.Errorf("credit wallet: %w", err)
	}
	ledgerID, err := newSupplyID()
	if err != nil {
		return CustomerWalletSummary{}, err
	}
	note := strings.TrimSpace(input.Note)
	if note == "" {
		note = "admin_topup"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallet_ledger(id, wallet_id, kind, amount_fen, note, created_at) VALUES ($1,$2,'adjustment',$3,$4,$5)`, ledgerID, walletID, input.AmountFen, note, now.UTC()); err != nil {
		return CustomerWalletSummary{}, fmt.Errorf("write topup ledger: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerWalletSummary{}, fmt.Errorf("commit topup: %w", err)
	}
	repository.wakeBalanceBlockedAutoReplenish(ctx, organizationID)
	var held int64
	_ = repository.database.pool.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN state IN ('held','uncertain') AND expires_at > now() THEN original_fen-captured_fen-released_fen ELSE 0 END),0) FROM customer_wallet_holds WHERE wallet_id = $1`, walletID).Scan(&held)
	return CustomerWalletSummary{Currency: "CNY", BalanceFen: balance + input.AmountFen, HeldFen: held, AvailableFen: balance + input.AmountFen - held}, nil
}

func (repository *CustomerRepository) wakeBalanceBlockedAutoReplenish(ctx context.Context, organizationID string) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || strings.TrimSpace(organizationID) == "" {
		return
	}
	persistCtx, cancel := autoReplenishPersistContext(ctx)
	defer cancel()
	_, _ = repository.database.pool.Exec(persistCtx, `
		UPDATE customer_auto_replenish_runs
		SET next_attempt_at=clock_timestamp(),
		    updated_at=clock_timestamp()
		WHERE organization_id=$1
		  AND state='blocked_balance'
		  AND pickup_order_public_id IS NULL
		  AND procurement_completed_at IS NULL
		  AND completed_at IS NULL`, organizationID)
}

func (repository *CustomerRepository) SeedInventory(ctx context.Context, input AdminSeedInventoryInput, now time.Time) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	productCode := strings.ToLower(strings.TrimSpace(input.ProductCode))
	if productCode == "" || input.Quantity < 1 || input.Quantity > 500 {
		return 0, errors.New("seed inventory input is invalid")
	}
	ttl := input.TTLSeconds
	if ttl <= 0 {
		ttl = 3600
	}
	if ttl > 86400 {
		ttl = 86400
	}
	var enabled bool
	if err := repository.database.pool.QueryRow(ctx, `SELECT enabled FROM customer_products WHERE code = $1`, productCode).Scan(&enabled); err != nil || !enabled {
		return 0, errors.New("product is unavailable")
	}
	created := 0
	for i := 0; i < input.Quantity; i++ {
		identityID, err := newSupplyID()
		if err != nil {
			return created, err
		}
		unitID, err := newSupplyID()
		if err != nil {
			return created, err
		}
		email := fmt.Sprintf("unit-%s-%d@owned.invalid", productCode, now.UnixNano()+int64(i))
		if _, err := repository.database.pool.Exec(ctx, `INSERT INTO supply_identities(id, provider_code, provider_subject_id, status, canonical_email_normalized, first_seen_at, created_at, updated_at) VALUES ($1,'owned',$2,'ready',$3,$4,$4,$4)`, identityID, unitID, email, now.UTC()); err != nil {
			return created, fmt.Errorf("create identity: %w", err)
		}
		if _, err := repository.database.pool.Exec(ctx, `INSERT INTO supply_units(id, identity_id, capability_code, status, effective_from, expires_at, created_at, updated_at) VALUES ($1,$2,$3,'ready',$4,$5,$4,$4)`, unitID, identityID, productCode, now.UTC(), now.UTC().Add(time.Duration(ttl)*time.Second)); err != nil {
			return created, fmt.Errorf("create supply unit: %w", err)
		}
		created++
	}
	return created, nil
}
