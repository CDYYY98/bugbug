package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrEmailOTPRateLimited       = errors.New("email otp send rate limited")
	ErrEmailOTPInvalid           = errors.New("email otp is invalid")
	ErrEmailOTPExhausted         = errors.New("email otp attempts exhausted")
	ErrWeakPassword              = errors.New("customer password must be 8 to 72 UTF-8 bytes")
	errCustomerAlreadyRegistered = errors.New("customer email or username already registered")
)

type emailOTPConfig struct {
	ExpireMinutes  int
	IntervalSec    int
	MaxAttempts    int
	Length         int
	DevCodeCapture bool
}

// customerRegisterEmailOTPRequired is on by default. Set
// CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP=0 to skip register OTP (SMTP outage
// kill switch). Password reset still requires a code.
func customerRegisterEmailOTPRequired() bool {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_CUSTOMER_REGISTER_EMAIL_OTP"))
	if value == "0" || strings.EqualFold(value, "false") {
		return false
	}
	return true
}

func loadEmailOTPConfig() emailOTPConfig {
	expire, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("CODEXFLOW_EMAIL_OTP_EXPIRE_MIN")))
	interval, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("CODEXFLOW_EMAIL_OTP_INTERVAL_SEC")))
	attempts, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("CODEXFLOW_EMAIL_OTP_MAX_ATTEMPTS")))
	length, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("CODEXFLOW_EMAIL_OTP_LENGTH")))
	if expire <= 0 {
		expire = 10
	}
	if interval <= 0 {
		interval = 15
	}
	if attempts <= 0 {
		attempts = 5
	}
	if length <= 0 {
		length = 6
	}
	return emailOTPConfig{
		ExpireMinutes:  expire,
		IntervalSec:    interval,
		MaxAttempts:    attempts,
		Length:         length,
		DevCodeCapture: strings.TrimSpace(os.Getenv("CODEXFLOW_EMAIL_OTP_DEV_CAPTURE")) == "1",
	}
}

func validateCustomerPassword(password string) error {
	// bcrypt accepts at most 72 bytes. Customer passwords intentionally have
	// no composition rule; the contract is valid UTF-8 and 8–72 UTF-8 bytes.
	if !utf8.ValidString(password) || len([]byte(password)) < 8 || len([]byte(password)) > 72 {
		return ErrWeakPassword
	}
	return nil
}

func emailOTPPepper() ([]byte, error) {
	if value := strings.TrimSpace(os.Getenv("CODEXFLOW_EMAIL_OTP_PEPPER")); value != "" {
		return []byte(value), nil
	}
	if value := strings.TrimSpace(os.Getenv("CODEXFLOW_MASTER_KEY")); value != "" {
		return []byte(value), nil
	}
	if strings.TrimSpace(os.Getenv("CODEXFLOW_EMAIL_OTP_DEV_CAPTURE")) == "1" ||
		strings.TrimSpace(os.Getenv("CODEXFLOW_SMTP_ENABLED")) != "1" {
		return []byte("codexflow-otp-dev-pepper"), nil
	}
	return nil, errors.New("CODEXFLOW_EMAIL_OTP_PEPPER or CODEXFLOW_MASTER_KEY is required when SMTP is enabled")
}

func hashEmailOTP(code string) string {
	pepper, err := emailOTPPepper()
	if err != nil || len(pepper) == 0 {
		pepper = []byte("codexflow-otp-dev-pepper")
	}
	mac := hmac.New(sha256.New, pepper)
	_, _ = mac.Write([]byte(strings.TrimSpace(code)))
	return hex.EncodeToString(mac.Sum(nil))
}

func requireEmailOTPPepper() error {
	_, err := emailOTPPepper()
	return err
}

func generateEmailOTP(length int) (string, error) {
	if length < 4 {
		length = 6
	}
	var builder strings.Builder
	builder.Grow(length)
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", err
		}
		builder.WriteByte(byte('0' + n.Int64()))
	}
	return builder.String(), nil
}

func (repository *CustomerRepository) SendEmailOTP(ctx context.Context, email, scene string, now time.Time, mailer *SMTPMailer) (retryAfterSec int, err error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, errors.New("customer repository is not initialized")
	}
	normalized, err := normalizeCustomerEmail(email)
	if err != nil {
		return 0, err
	}
	scene = strings.ToLower(strings.TrimSpace(scene))
	if scene != "register" && scene != "reset" {
		return 0, ErrEmailOTPInvalid
	}
	if scene == "register" && !customerRegisterEmailOTPRequired() {
		return 0, nil
	}
	cfg := loadEmailOTPConfig()
	if mailer != nil && mailer.Enabled() {
		if err := requireEmailOTPPepper(); err != nil {
			return 0, err
		}
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, otpAdvisoryKey(scene, normalized)); err != nil {
		return 0, fmt.Errorf("otp advisory lock: %w", err)
	}

	if scene == "reset" {
		var exists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM customer_users AS user_account
				JOIN customer_organizations AS organization ON organization.id = user_account.organization_id
				WHERE user_account.email_normalized = $1
					AND user_account.status = 'active'
					AND organization.status = 'active'
					AND user_account.email_verified_at IS NOT NULL
					AND user_account.email_normalized NOT LIKE '%@customer.invalid'
			)`, normalized).Scan(&exists); err != nil {
			return 0, fmt.Errorf("check reset email: %w", err)
		}
		if !exists {
			if err := tx.Commit(ctx); err != nil {
				return 0, err
			}
			return cfg.IntervalSec, nil
		}
	}

	var lastSent time.Time
	err = tx.QueryRow(ctx, `
		SELECT last_sent_at
		FROM customer_email_otps
		WHERE email_normalized = $1 AND scene = $2 AND consumed_at IS NULL
		ORDER BY created_at DESC
		LIMIT 1
		FOR UPDATE`, normalized, scene).Scan(&lastSent)
	if err == nil && now.UTC().Sub(lastSent) < time.Duration(cfg.IntervalSec)*time.Second {
		remain := int((time.Duration(cfg.IntervalSec)*time.Second - now.UTC().Sub(lastSent)).Seconds())
		if remain < 1 {
			remain = 1
		}
		return remain, ErrEmailOTPRateLimited
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("load otp rate: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE customer_email_otps
		SET consumed_at = $3, attempts = max_attempts
		WHERE email_normalized = $1 AND scene = $2 AND consumed_at IS NULL`,
		normalized, scene, now.UTC()); err != nil {
		return 0, fmt.Errorf("invalidate prior otp: %w", err)
	}

	code, err := generateEmailOTP(cfg.Length)
	if err != nil {
		return 0, err
	}
	id, err := newSupplyID()
	if err != nil {
		return 0, err
	}
	expiresAt := now.UTC().Add(time.Duration(cfg.ExpireMinutes) * time.Minute)
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_email_otps(id, email_normalized, scene, code_sha256, attempts, max_attempts, expires_at, created_at, last_sent_at)
		VALUES ($1,$2,$3,$4,0,$5,$6,$7,$7)`,
		id, normalized, scene, hashEmailOTP(code), cfg.MaxAttempts, expiresAt, now.UTC()); err != nil {
		return 0, fmt.Errorf("store otp: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	if cfg.DevCodeCapture {
		repository.lastDevOTP = code
		repository.lastDevOTPEmail = normalized
	}
	subject := "【BugTeam】注册验证码"
	body := fmt.Sprintf("您的验证码是 %s，%d 分钟内有效。如非本人操作请忽略。\n\n— BugTeam 爆炸车 Team 补货运营台", code, cfg.ExpireMinutes)
	if scene == "reset" {
		subject = "【BugTeam】找回密码验证码"
		body = fmt.Sprintf("您正在找回密码，验证码是 %s，%d 分钟内有效。如非本人操作请忽略。\n\n— BugTeam 爆炸车 Team 补货运营台", code, cfg.ExpireMinutes)
	}
	if mailer == nil || !mailer.Enabled() {
		if cfg.DevCodeCapture {
			return cfg.IntervalSec, nil
		}
		return 0, errors.New("smtp mailer is not configured")
	}
	if err := mailer.Send(normalized, subject, body); err != nil {
		return 0, fmt.Errorf("send otp email: %w", err)
	}
	return cfg.IntervalSec, nil
}

func (repository *CustomerRepository) consumeEmailOTPTx(ctx context.Context, tx pgx.Tx, email, scene, code string, now time.Time) error {
	normalized, err := normalizeCustomerEmail(email)
	if err != nil {
		return err
	}
	scene = strings.ToLower(strings.TrimSpace(scene))
	var id string
	var attempts, maxAttempts int
	var codeHash string
	var expiresAt time.Time
	err = tx.QueryRow(ctx, `
		SELECT id, code_sha256, attempts, max_attempts, expires_at
		FROM customer_email_otps
		WHERE email_normalized = $1 AND scene = $2 AND consumed_at IS NULL
		ORDER BY created_at DESC
		LIMIT 1
		FOR UPDATE`, normalized, scene).Scan(&id, &codeHash, &attempts, &maxAttempts, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEmailOTPInvalid
	}
	if err != nil {
		return err
	}
	if !expiresAt.After(now.UTC()) {
		return ErrEmailOTPInvalid
	}
	if attempts >= maxAttempts {
		return ErrEmailOTPExhausted
	}
	if hashEmailOTP(code) != codeHash {
		if _, err := tx.Exec(ctx, `UPDATE customer_email_otps SET attempts = attempts + 1 WHERE id = $1`, id); err != nil {
			return err
		}
		if attempts+1 >= maxAttempts {
			return ErrEmailOTPExhausted
		}
		return ErrEmailOTPInvalid
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_email_otps SET consumed_at = $2, attempts = attempts + 1 WHERE id = $1`, id, now.UTC()); err != nil {
		return err
	}
	return nil
}

func (repository *CustomerRepository) ConsumeEmailOTP(ctx context.Context, email, scene, code string, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := repository.consumeEmailOTPTx(ctx, tx, email, scene, code, now); err != nil {
		_ = tx.Commit(ctx) // persist attempt increments
		return err
	}
	return tx.Commit(ctx)
}

func (repository *CustomerRepository) RegisterWithEmailOTP(ctx context.Context, email, username, password, verifyCode, inviteCode, clientIP string, now time.Time) (CustomerPrincipal, error) {
	if err := validateCustomerPassword(password); err != nil {
		return CustomerPrincipal{}, err
	}
	normalizedEmail, err := normalizeCustomerEmail(email)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	login, err := normalizeCustomerLogin(username)
	if err != nil {
		return CustomerPrincipal{}, err
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerPrincipal{}, errors.New("customer repository is not initialized")
	}
	if agentInviteRequired() && strings.TrimSpace(inviteCode) == "" {
		return CustomerPrincipal{}, ErrAgentInviteRequired
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPrincipal{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var loginTaken, emailTaken bool
	if err := tx.QueryRow(ctx, `
		SELECT
			EXISTS(SELECT 1 FROM customer_users WHERE login_normalized = $1),
			EXISTS(SELECT 1 FROM customer_users WHERE email_normalized = $2)`,
		login, normalizedEmail).Scan(&loginTaken, &emailTaken); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("check customer uniqueness: %w", err)
	}
	if loginTaken {
		return CustomerPrincipal{}, errCustomerUsernameTaken
	}
	if emailTaken {
		return CustomerPrincipal{}, errCustomerEmailTaken
	}
	if customerRegisterEmailOTPRequired() {
		if err := repository.consumeEmailOTPTx(ctx, tx, normalizedEmail, "register", verifyCode, now); err != nil {
			_ = tx.Commit(ctx)
			return CustomerPrincipal{}, err
		}
	}

	var invite inviteResolution
	rate := 1.0
	isTop := false
	var parentID any
	if agentInviteRequired() || strings.TrimSpace(inviteCode) != "" {
		invite, err = repository.resolveInviteCode(ctx, tx, inviteCode)
		if err != nil {
			return CustomerPrincipal{}, err
		}
		rate = invite.Rate
		isTop = invite.IsTopAgent
		if invite.ParentOrganizationID != "" {
			parentID = invite.ParentOrganizationID
		}
	} else if agentInviteRequired() {
		return CustomerPrincipal{}, ErrAgentInviteRequired
	}

	organizationName := login + " 的组织"
	passwordHash, err := hashPasswordForCustomer(password)
	if err != nil {
		return CustomerPrincipal{}, err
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
	if _, err := tx.Exec(ctx, `
		INSERT INTO customer_organizations(id, public_id, display_name, status, parent_organization_id, rate, is_top_agent, created_at, updated_at)
		VALUES ($1, $2, $3, 'active', $4, $5, $6, $7, $7)`,
		organizationID, publicID, organizationName, parentID, rate, isTop, now.UTC()); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("create customer organization: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_users(id, organization_id, email_normalized, login_normalized, display_name, password_hash, role_code, status, email_verified_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, 'customer_owner', 'active', $7, $7, $7)`, userID, organizationID, normalizedEmail, login, login, passwordHash, now.UTC()); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("create customer user: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO customer_wallets(id, organization_id, currency, created_at, updated_at) VALUES ($1, $2, 'CNY', $3, $3)`, walletID, organizationID, now.UTC()); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("create customer wallet: %w", err)
	}
	if invite.InviteCode != "" {
		redemptionID, idErr := newSupplyID()
		if idErr != nil {
			return CustomerPrincipal{}, idErr
		}
		var platformInvite any
		var inviterOrg any
		if invite.SourceKind == "platform" {
			platformInvite = invite.PlatformInviteID
		} else if invite.SourceKind == "organization" {
			inviterOrg = invite.InviterOrganizationID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO customer_invite_redemptions(id, source_kind, platform_invite_id, inviter_organization_id, new_organization_id, new_user_id, invite_code, rate, client_ip, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			redemptionID, invite.SourceKind, platformInvite, inviterOrg, organizationID, userID, invite.InviteCode, rate, strings.TrimSpace(clientIP), now.UTC()); err != nil {
			return CustomerPrincipal{}, fmt.Errorf("write invite redemption: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerPrincipal{}, fmt.Errorf("commit customer registration: %w", err)
	}
	principal := CustomerPrincipal{
		UserID: userID, OrganizationID: organizationID, OrganizationPublic: publicID, OrganizationName: organizationName,
		Account: login, Email: normalizedEmail, DisplayName: login, Role: "customer_owner", EmailVerified: true,
		Rate: rate, IsTopAgent: isTop,
	}
	repository.attachAgentIdentity(ctx, &principal)
	return principal, nil
}

func (repository *CustomerRepository) ResetPasswordWithEmailOTP(ctx context.Context, email, password, verifyCode string, now time.Time) (CustomerPrincipal, string, error) {
	if err := validateCustomerPassword(password); err != nil {
		return CustomerPrincipal{}, "", err
	}
	normalizedEmail, err := normalizeCustomerEmail(email)
	if err != nil {
		return CustomerPrincipal{}, "", err
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CustomerPrincipal{}, "", errors.New("customer repository is not initialized")
	}
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CustomerPrincipal{}, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := repository.consumeEmailOTPTx(ctx, tx, normalizedEmail, "reset", verifyCode, now); err != nil {
		_ = tx.Commit(ctx)
		return CustomerPrincipal{}, "", err
	}
	var principal CustomerPrincipal
	err = tx.QueryRow(ctx, `
		SELECT user_account.id, organization.id, organization.public_id, organization.display_name,
			user_account.login_normalized, user_account.email_normalized, user_account.display_name, user_account.role_code,
			user_account.email_verified_at IS NOT NULL,
			COALESCE(organization.rate::float8, 1), COALESCE(organization.is_top_agent, FALSE)
		FROM customer_users AS user_account
		JOIN customer_organizations AS organization ON organization.id = user_account.organization_id
		WHERE user_account.email_normalized = $1
			AND user_account.status = 'active'
			AND organization.status = 'active'
			AND user_account.email_verified_at IS NOT NULL
			AND user_account.email_normalized NOT LIKE '%@customer.invalid'`, normalizedEmail).Scan(
		&principal.UserID, &principal.OrganizationID, &principal.OrganizationPublic, &principal.OrganizationName,
		&principal.Account, &principal.Email, &principal.DisplayName, &principal.Role, &principal.EmailVerified,
		&principal.Rate, &principal.IsTopAgent,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CustomerPrincipal{}, "", ErrEmailOTPInvalid
		}
		return CustomerPrincipal{}, "", fmt.Errorf("load customer for reset: %w", err)
	}
	passwordHash, err := hashPasswordForCustomer(password)
	if err != nil {
		return CustomerPrincipal{}, "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_users SET password_hash = $2, updated_at = $3 WHERE id = $1`, principal.UserID, passwordHash, now.UTC()); err != nil {
		return CustomerPrincipal{}, "", fmt.Errorf("update customer password: %w", err)
	}
	if err := repository.revokeUserSessionsTx(ctx, tx, principal.UserID, now); err != nil {
		return CustomerPrincipal{}, "", err
	}
	sessionID, err := newSupplyID()
	if err != nil {
		return CustomerPrincipal{}, "", err
	}
	token, err := newCustomerSessionToken()
	if err != nil {
		return CustomerPrincipal{}, "", err
	}
	expiresAt := now.UTC().Add(customerSessionLifetime)
	idleExpiresAt := now.UTC().Add(customerSessionIdle)
	if _, err := tx.Exec(ctx, `INSERT INTO customer_sessions(id, user_id, token_sha256, expires_at, idle_expires_at, last_seen_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $6)`, sessionID, principal.UserID, customerTokenDigest(token), expiresAt, idleExpiresAt, now.UTC()); err != nil {
		return CustomerPrincipal{}, "", fmt.Errorf("create customer session: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CustomerPrincipal{}, "", fmt.Errorf("commit password reset: %w", err)
	}
	return principal, token, nil
}

func hashPasswordForCustomer(password string) (string, error) {
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(passwordHash), nil
}

func otpAdvisoryKey(scene, email string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(scene))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(email))
	return int64(h.Sum64())
}

// Dev helpers for tests.
func (repository *CustomerRepository) DevLastEmailOTP() (email, code string) {
	if repository == nil {
		return "", ""
	}
	return repository.lastDevOTPEmail, repository.lastDevOTP
}
