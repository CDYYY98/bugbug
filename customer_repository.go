package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	// Logout is the only session expiry. Cookie/browser caps may still drop
	// the token, but the server will not idle-kick or hour-kick a live login.
	customerSessionLifetime = 10 * 365 * 24 * time.Hour
	customerSessionIdle     = customerSessionLifetime
)

var (
	ErrCustomerUnauthenticated  = errors.New("customer session is invalid")
	ErrCustomerCredentials      = errors.New("customer credentials are invalid")
	ErrCustomerAccountRequired  = errors.New("customer account is required")
	ErrCustomerPasswordRequired = errors.New("customer password is required")
	ErrCustomerEmailInvalid     = errors.New("customer email is invalid")
	ErrCustomerLoginLength      = errors.New("customer account must be between 3 and 64 characters")
	ErrCustomerLoginChars       = errors.New("customer account contains unsupported characters")
	errCustomerUsernameTaken    = errors.New("customer username already registered")
	errCustomerEmailTaken       = errors.New("customer email already registered")
)

type CustomerRepository struct {
	database             *SupplyPostgres
	store                *Store
	storeMu              sync.Mutex
	artifacts            *R2ArtifactStore
	artifactKey          ArtifactEncryptionKey
	lastDevOTP           string
	lastDevOTPEmail      string
	ingestOnce           sync.Once
	ingest               *supplyIngestRuntime
	deliveryOnce         sync.Once
	delivery             *customerParallelDeliveryRuntime
	immediateBeforeTake  func()
	legacyParallelBypass bool
	pickupPushMu         sync.Mutex
	pickupPushInFlight   int
}

type CustomerPrincipal struct {
	UserID             string  `json:"-"`
	OrganizationID     string  `json:"-"`
	OrganizationPublic string  `json:"organization_id"`
	OrganizationName   string  `json:"organization_name"`
	Account            string  `json:"account"`
	Email              string  `json:"email"`
	EmailVerified      bool    `json:"email_verified,omitempty"`
	DisplayName        string  `json:"display_name"`
	Role               string  `json:"role"`
	Rate               float64 `json:"rate"`
	IsTopAgent         bool    `json:"is_top_agent"`
	Uid                int64   `json:"uid"`
	ParentUid          *int64  `json:"parent_uid,omitempty"`
	IsSiteAdmin        bool    `json:"is_site_admin"`
	AllowCrossTopup    bool    `json:"allow_cross_topup"`
}

type CustomerWalletSummary struct {
	Currency     string `json:"currency"`
	BalanceFen   int64  `json:"balance_fen"`
	HeldFen      int64  `json:"held_fen"`
	AvailableFen int64  `json:"available_fen"`
}

type CustomerProduct struct {
	Code               string `json:"code"`
	Name               string `json:"name"`
	FulfillmentKind    string `json:"fulfillment_kind"`
	PriceFen           int64  `json:"price_fen"`
	BillingBaseSeconds int    `json:"billing_base_seconds"`
	Enabled            *bool  `json:"enabled,omitempty"`
	Version            int64  `json:"version,omitempty"`
}

type CustomerDashboard struct {
	Customer      CustomerPrincipal             `json:"customer"`
	Wallet        CustomerWalletSummary         `json:"wallet"`
	Products      []CustomerProduct             `json:"products"`
	AutoReplenish CustomerAutoReplenishSettings `json:"auto_replenish"`
	Orders        []CustomerPickupOrder         `json:"orders"`
	Ledger        []CustomerLedgerEntry         `json:"ledger"`
}

type CreateCustomerInput struct {
	OrganizationName string
	Login            string
	Email            string
	DisplayName      string
	Password         string
}

func NewCustomerRepository(database *SupplyPostgres) *CustomerRepository {
	if database == nil || database.OLTP() == nil {
		return nil
	}
	return &CustomerRepository{database: database}
}

func (repository *CustomerRepository) ForWorker() *CustomerRepository {
	if repository == nil || repository.database == nil {
		return nil
	}
	delivery := repository.parallelDeliveryRuntime()
	ingest := repository.ensureSupplyIngestRuntime()
	clone := &CustomerRepository{
		database:    repository.database.ForWorker(),
		store:       repository.store,
		artifacts:   repository.artifacts,
		artifactKey: repository.artifactKey,
		delivery:    delivery,
		ingest:      ingest,
	}
	clone.deliveryOnce.Do(func() {})
	clone.ingestOnce.Do(func() {})
	return clone
}

func (repository *CustomerRepository) WithStore(store *Store) *CustomerRepository {
	if repository == nil {
		return nil
	}
	repository.bindStore(store)
	return repository
}

// bindStore publishes the credential store for background ingest/warranty workers.
// Concurrent callers may race ImportSupplyUpload; only the first non-nil bind wins.
func (repository *CustomerRepository) bindStore(store *Store) {
	if repository == nil || store == nil {
		return
	}
	repository.storeMu.Lock()
	defer repository.storeMu.Unlock()
	if repository.store == nil {
		repository.store = store
	}
}

func (repository *CustomerRepository) WithArtifactStore(store *R2ArtifactStore, key ArtifactEncryptionKey) *CustomerRepository {
	if repository == nil {
		return nil
	}
	repository.artifacts = store
	repository.artifactKey = key
	return repository
}

func (repository *CustomerRepository) CreateCustomer(ctx context.Context, input CreateCustomerInput, now time.Time) (CustomerPrincipal, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerPrincipal{}, errors.New("customer repository is not initialized")
	}
	organizationName := strings.TrimSpace(input.OrganizationName)
	email, err := normalizeCustomerEmail(input.Email)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	login := email
	if strings.TrimSpace(input.Login) != "" {
		login, err = normalizeCustomerLogin(input.Login)
		if err != nil {
			return CustomerPrincipal{}, err
		}
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if organizationName == "" || len(organizationName) > 120 || displayName == "" || len(displayName) > 120 {
		return CustomerPrincipal{}, errors.New("organization and display names are required and limited to 120 characters")
	}
	if err := validateCustomerPassword(input.Password); err != nil {
		return CustomerPrincipal{}, err
	}
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		return CustomerPrincipal{}, fmt.Errorf("hash customer password: %w", err)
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
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPrincipal{}, fmt.Errorf("begin customer creation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO customer_organizations(id, public_id, display_name, status, created_at, updated_at) VALUES ($1, $2, $3, 'active', $4, $4)`, organizationID, publicID, organizationName, now.UTC()); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("create customer organization: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_users(id, organization_id, email_normalized, login_normalized, display_name, password_hash, role_code, status, email_verified_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, 'customer_owner', 'active', $7, $7, $7)`, userID, organizationID, email, login, displayName, string(passwordHash), now.UTC()); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("create customer user: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallets(id, organization_id, currency, created_at, updated_at) VALUES ($1, $2, 'CNY', $3, $3)`, walletID, organizationID, now.UTC()); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("create customer wallet: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("commit customer creation: %w", err)
	}
	return CustomerPrincipal{UserID: userID, OrganizationID: organizationID, OrganizationPublic: publicID, OrganizationName: organizationName, Account: login, Email: email, DisplayName: displayName, Role: "customer_owner", EmailVerified: true}, nil
}

func (repository *CustomerRepository) Authenticate(ctx context.Context, account, password string) (CustomerPrincipal, error) {
	if strings.TrimSpace(account) == "" {
		return CustomerPrincipal{}, ErrCustomerAccountRequired
	}
	if password == "" {
		return CustomerPrincipal{}, ErrCustomerPasswordRequired
	}
	normalized, err := normalizeCustomerLoginOrEmail(account)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerPrincipal{}, errors.New("customer repository is not initialized")
	}
	var principal CustomerPrincipal
	var passwordHash string
	err = repository.database.pool.QueryRow(ctx, `
		SELECT user_account.id, organization.id, organization.public_id, organization.display_name,
			user_account.login_normalized, user_account.email_normalized, user_account.display_name, user_account.role_code, user_account.password_hash,
			user_account.email_verified_at IS NOT NULL,
			COALESCE(organization.rate::float8, 1), COALESCE(organization.is_top_agent, FALSE)
		FROM customer_users AS user_account
		JOIN customer_organizations AS organization ON organization.id = user_account.organization_id
		WHERE (user_account.login_normalized = $1 OR user_account.email_normalized = $1)
			AND user_account.status = 'active'
			AND organization.status = 'active'
			AND user_account.email_verified_at IS NOT NULL
			AND user_account.email_normalized NOT LIKE '%@customer.invalid'`, normalized).Scan(
		&principal.UserID, &principal.OrganizationID, &principal.OrganizationPublic, &principal.OrganizationName,
		&principal.Account, &principal.Email, &principal.DisplayName, &principal.Role, &passwordHash, &principal.EmailVerified,
		&principal.Rate, &principal.IsTopAgent,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerPrincipal{}, ErrCustomerCredentials
		}
		return CustomerPrincipal{}, fmt.Errorf("load customer login: %w", err)
	}
	if bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(password)) != nil {
		return CustomerPrincipal{}, ErrCustomerCredentials
	}
	repository.attachAgentIdentity(ctx, &principal)
	return principal, nil
}

func (repository *CustomerRepository) CreateSession(ctx context.Context, principal CustomerPrincipal, now time.Time) (string, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return "", errors.New("customer repository is not initialized")
	}
	if principal.UserID == "" {
		return "", errors.New("customer session requires a user")
	}
	sessionID, err := newSupplyID()
	if err != nil {
		return "", err
	}
	token, err := newCustomerSessionToken()
	if err != nil {
		return "", err
	}
	expiresAt := now.UTC().Add(customerSessionLifetime)
	idleExpiresAt := now.UTC().Add(customerSessionIdle)
	if _, err := repository.database.pool.Exec(ctx, `INSERT INTO customer_sessions(id, user_id, token_sha256, expires_at, idle_expires_at, last_seen_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $6)`, sessionID, principal.UserID, customerTokenDigest(token), expiresAt, idleExpiresAt, now.UTC()); err != nil {
		return "", fmt.Errorf("create customer session: %w", err)
	}
	return token, nil
}

func (repository *CustomerRepository) PrincipalFromSession(ctx context.Context, token string, now time.Time) (CustomerPrincipal, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || token == "" {
		return CustomerPrincipal{}, ErrCustomerUnauthenticated
	}
	now = now.UTC()
	var principal CustomerPrincipal
	var sessionID string
	err := repository.database.pool.QueryRow(ctx, `
		SELECT session.id, user_account.id, organization.id, organization.public_id, organization.display_name,
			user_account.login_normalized, user_account.email_normalized, user_account.display_name, user_account.role_code,
			COALESCE(organization.rate::float8, 1), COALESCE(organization.is_top_agent, FALSE)
		FROM customer_sessions AS session
		JOIN customer_users AS user_account ON user_account.id = session.user_id
		JOIN customer_organizations AS organization ON organization.id = user_account.organization_id
		WHERE session.token_sha256 = $1
			AND session.revoked_at IS NULL
			AND user_account.status = 'active'
			AND organization.status = 'active'`, customerTokenDigest(token)).Scan(
		&sessionID, &principal.UserID, &principal.OrganizationID, &principal.OrganizationPublic, &principal.OrganizationName,
		&principal.Account, &principal.Email, &principal.DisplayName, &principal.Role,
		&principal.Rate, &principal.IsTopAgent,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerPrincipal{}, ErrCustomerUnauthenticated
		}
		return CustomerPrincipal{}, fmt.Errorf("load customer session: %w", err)
	}
	if _, err := repository.database.pool.Exec(ctx, `UPDATE customer_sessions SET last_seen_at = $2 WHERE id = $1 AND revoked_at IS NULL`, sessionID, now); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("refresh customer session: %w", err)
	}
	repository.attachAgentIdentity(ctx, &principal)
	return principal, nil
}

func (repository *CustomerRepository) RevokeSession(ctx context.Context, token string, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil || token == "" {
		return nil
	}
	if _, err := repository.database.pool.Exec(ctx, `UPDATE customer_sessions SET revoked_at = $2 WHERE token_sha256 = $1 AND revoked_at IS NULL`, customerTokenDigest(token), now.UTC()); err != nil {
		return fmt.Errorf("revoke customer session: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) revokeUserSessionsTx(ctx context.Context, tx pgx.Tx, userID string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE customer_sessions SET revoked_at = $2 WHERE user_id = $1 AND revoked_at IS NULL`, userID, now.UTC()); err != nil {
		return fmt.Errorf("revoke customer sessions: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) Dashboard(ctx context.Context, principal CustomerPrincipal) (CustomerDashboard, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || principal.OrganizationID == "" {
		return CustomerDashboard{}, errors.New("customer repository is not initialized")
	}
	var wallet CustomerWalletSummary
	err := repository.database.pool.QueryRow(ctx, `
		SELECT wallet.currency, wallet.posted_balance_fen,
			COALESCE(SUM(CASE WHEN hold.state IN ('held', 'uncertain') THEN hold.original_fen - hold.captured_fen - hold.released_fen ELSE 0 END), 0)
		FROM customer_wallets AS wallet
		LEFT JOIN customer_wallet_holds AS hold ON hold.wallet_id = wallet.id AND hold.expires_at > now()
		WHERE wallet.organization_id = $1
		GROUP BY wallet.currency, wallet.posted_balance_fen`, principal.OrganizationID).Scan(&wallet.Currency, &wallet.BalanceFen, &wallet.HeldFen)
	if err != nil {
		return CustomerDashboard{}, fmt.Errorf("load customer wallet: %w", err)
	}
	wallet.AvailableFen = wallet.BalanceFen - wallet.HeldFen
	var orgRate float64 = 1
	var isTop bool
	_ = repository.database.pool.QueryRow(ctx, `SELECT COALESCE(rate::float8, 1), COALESCE(is_top_agent, FALSE) FROM customer_organizations WHERE id=$1`, principal.OrganizationID).Scan(&orgRate, &isTop)
	if orgRate <= 0 {
		orgRate = 1
	}
	principal.Rate = orgRate
	principal.IsTopAgent = isTop
	repository.attachAgentIdentity(ctx, &principal)
	now := time.Now().UTC()
	catalog, catalogOK := loadCachedDashboardProducts(now)
	if !catalogOK {
		loaded, loadErr, _ := dashboardProductFlight.Do("enabled", func() (any, error) {
			if cached, ok := loadCachedDashboardProducts(time.Now().UTC()); ok {
				return cached, nil
			}
			rows, queryErr := repository.database.pool.Query(ctx, `SELECT code, name, fulfillment_kind, price_fen, billing_base_seconds FROM customer_products WHERE enabled ORDER BY code`)
			if queryErr != nil {
				return nil, fmt.Errorf("list customer products: %w", queryErr)
			}
			defer rows.Close()
			items := make([]CustomerProduct, 0)
			for rows.Next() {
				var product CustomerProduct
				if scanErr := rows.Scan(&product.Code, &product.Name, &product.FulfillmentKind, &product.PriceFen, &product.BillingBaseSeconds); scanErr != nil {
					return nil, fmt.Errorf("scan customer product: %w", scanErr)
				}
				items = append(items, product)
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				return nil, fmt.Errorf("read customer products: %w", rowsErr)
			}
			rememberDashboardProducts(items, time.Now().UTC())
			return items, nil
		})
		if loadErr != nil {
			return CustomerDashboard{}, loadErr
		}
		catalog, _ = loaded.([]CustomerProduct)
	}
	products := make([]CustomerProduct, 0, len(catalog))
	for _, product := range catalog {
		product.PriceFen = agentDealUnitPriceFen(product.PriceFen, orgRate)
		products = append(products, product)
	}
	settings, err := repository.AutoReplenishSettings(ctx, principal, time.Now().UTC())
	if err != nil {
		return CustomerDashboard{}, err
	}
	ordersPage, err := repository.ListPickupOrders(ctx, principal, 20, "")
	if err != nil {
		return CustomerDashboard{}, err
	}
	ledgerPage, err := repository.ListLedger(ctx, principal, 20, "")
	if err != nil {
		return CustomerDashboard{}, err
	}
	return CustomerDashboard{Customer: principal, Wallet: wallet, Products: products, AutoReplenish: settings, Orders: ordersPage.Items, Ledger: ledgerPage.Items}, nil
}

func normalizeCustomerEmail(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	parsed, err := mail.ParseAddress(normalized)
	if err != nil || parsed.Address != normalized || len(normalized) > 254 {
		return "", ErrCustomerEmailInvalid
	}
	return normalized, nil
}

func normalizeCustomerLogin(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if len(normalized) < 3 || len(normalized) > 64 {
		return "", ErrCustomerLoginLength
	}
	for _, character := range normalized {
		if (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '.' || character == '_' || character == '-' {
			continue
		}
		return "", ErrCustomerLoginChars
	}
	return normalized, nil
}

func normalizeCustomerLoginOrEmail(value string) (string, error) {
	if strings.Contains(strings.TrimSpace(value), "@") {
		return normalizeCustomerEmail(value)
	}
	return normalizeCustomerLogin(value)
}

func newCustomerPublicID() (string, error) {
	value, err := newCustomerSessionToken()
	if err != nil {
		return "", err
	}
	return "cus_" + strings.ToLower(value[:16]), nil
}

func newCustomerSessionToken() (string, error) {
	payload := make([]byte, 32)
	if _, err := rand.Read(payload); err != nil {
		return "", fmt.Errorf("generate customer session token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

func customerTokenDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", digest)
}
