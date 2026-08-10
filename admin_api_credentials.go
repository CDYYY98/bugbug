package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const adminAPICredentialLifetime = 90 * 24 * time.Hour

const adminAPIKeyNameMaxLength = 80

const (
	adminCredentialScopeAdmin    = "admin"
	adminCredentialScopeSupplier = "supplier"
)

var ErrAdminAPICredential = errors.New("admin api credential is invalid")

type AdminAPICredential struct {
	ID               string     `json:"id"`
	KeyName          string     `json:"key_name"`
	Label            string     `json:"label"` // Deprecated compatibility alias for key_name.
	Prefix           string     `json:"prefix"`
	Role             string     `json:"role"`
	Scope            string     `json:"scope"`
	OperatorUsername string     `json:"operator_username"`
	CreatedBy        string     `json:"created_by"`
	CreatedAt        time.Time  `json:"created_at"`
	LastUsedAt       *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt        time.Time  `json:"expires_at"`
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
}

type AdminAPICredentialCreated struct {
	AdminAPICredential
	Token string `json:"token"`
}

func (repository *CustomerRepository) ListAdminAPICredentials(ctx context.Context, actor AdminActor) ([]AdminAPICredential, error) {
	if !actor.can(adminRoleAdmin) {
		return nil, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT id, label, token_prefix, role, scope, operator_username, created_by, created_at, last_used_at, expires_at, revoked_at
		FROM admin_api_credentials
		ORDER BY created_at DESC
		LIMIT 100`)
	if err != nil {
		return nil, fmt.Errorf("list admin api credentials: %w", err)
	}
	defer rows.Close()
	items := make([]AdminAPICredential, 0)
	for rows.Next() {
		var item AdminAPICredential
		if err := rows.Scan(&item.ID, &item.KeyName, &item.Prefix, &item.Role, &item.Scope, &item.OperatorUsername, &item.CreatedBy, &item.CreatedAt, &item.LastUsedAt, &item.ExpiresAt, &item.RevokedAt); err != nil {
			return nil, fmt.Errorf("scan admin api credential: %w", err)
		}
		item.Label = item.KeyName
		items = append(items, item)
	}
	return items, rows.Err()
}

func (repository *CustomerRepository) CreateAdminAPICredential(ctx context.Context, actor AdminActor, operatorUsername, keyName, role, scope string, now time.Time) (AdminAPICredentialCreated, error) {
	if !actor.can(adminRoleAdmin) {
		return AdminAPICredentialCreated{}, ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return AdminAPICredentialCreated{}, errors.New("customer repository is not initialized")
	}
	keyName, err := normalizeAdminAPIKeyName(keyName, "")
	if err != nil {
		return AdminAPICredentialCreated{}, ErrAdminAPICredential
	}
	operatorUsername = strings.ToLower(strings.TrimSpace(operatorUsername))
	if operatorUsername == "" {
		return AdminAPICredentialCreated{}, ErrAdminAPICredential
	}
	var operatorRole string
	var operatorEnabled bool
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT role, enabled
		FROM admin_operators
		WHERE username = $1`, operatorUsername).Scan(&operatorRole, &operatorEnabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AdminAPICredentialCreated{}, ErrAdminAPICredential
		}
		return AdminAPICredentialCreated{}, fmt.Errorf("load bound admin operator: %w", err)
	}
	if !operatorEnabled || adminRoleRank(operatorRole) == 0 {
		return AdminAPICredentialCreated{}, ErrAdminAPICredential
	}
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope == "" {
		scope = adminCredentialScopeAdmin
	}
	if scope != adminCredentialScopeAdmin && scope != adminCredentialScopeSupplier {
		return AdminAPICredentialCreated{}, ErrAdminAPICredential
	}
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		role = operatorRole
	}
	if adminRoleRank(role) == 0 || adminRoleRank(role) > adminRoleRank(operatorRole) {
		return AdminAPICredentialCreated{}, ErrAdminAPICredential
	}
	if scope == adminCredentialScopeSupplier && role != adminRoleViewer && role != adminRoleOperator {
		return AdminAPICredentialCreated{}, ErrAdminAPICredential
	}
	id, err := newSupplyID()
	if err != nil {
		return AdminAPICredentialCreated{}, err
	}
	token, err := newAdminAPIToken()
	if err != nil {
		return AdminAPICredentialCreated{}, err
	}
	prefix := token[:16]
	expiresAt := now.UTC().Add(adminAPICredentialLifetime)
	if _, err := repository.database.pool.Exec(ctx, `
		INSERT INTO admin_api_credentials(id, label, token_prefix, token_sha256, role, scope, operator_username, created_by, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		id, keyName, prefix, customerTokenDigest(token), role, scope, operatorUsername, strings.ToLower(strings.TrimSpace(actor.Username)), now.UTC(), expiresAt); err != nil {
		return AdminAPICredentialCreated{}, fmt.Errorf("create admin api credential: %w", err)
	}
	return AdminAPICredentialCreated{
		AdminAPICredential: AdminAPICredential{
			ID:               id,
			KeyName:          keyName,
			Label:            keyName,
			Prefix:           prefix,
			Role:             role,
			Scope:            scope,
			OperatorUsername: operatorUsername,
			CreatedBy:        strings.ToLower(strings.TrimSpace(actor.Username)),
			CreatedAt:        now.UTC(),
			ExpiresAt:        expiresAt,
		},
		Token: token,
	}, nil
}

// normalizeAdminAPIKeyName treats key_name as the canonical API field while
// accepting label from older clients. The existing label database column is
// intentionally retained so deployed data needs no migration.
func normalizeAdminAPIKeyName(keyName, legacyLabel string) (string, error) {
	keyName = strings.TrimSpace(keyName)
	legacyLabel = strings.TrimSpace(legacyLabel)
	if keyName == "" {
		keyName = legacyLabel
	} else if legacyLabel != "" && legacyLabel != keyName {
		return "", ErrAdminAPICredential
	}
	if keyName == "" || utf8.RuneCountInString(keyName) > adminAPIKeyNameMaxLength {
		return "", ErrAdminAPICredential
	}
	for _, value := range keyName {
		if unicode.IsControl(value) {
			return "", ErrAdminAPICredential
		}
	}
	return keyName, nil
}

func (repository *CustomerRepository) RevokeAdminAPICredential(ctx context.Context, actor AdminActor, credentialID string, now time.Time) error {
	if !actor.can(adminRoleAdmin) {
		return ErrAdminForbidden
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil || strings.TrimSpace(credentialID) == "" {
		return ErrAdminAPICredential
	}
	command, err := repository.database.pool.Exec(ctx, `
		UPDATE admin_api_credentials
		SET revoked_at = $2
		WHERE id = $1 AND revoked_at IS NULL`, strings.TrimSpace(credentialID), now.UTC())
	if err != nil {
		return fmt.Errorf("revoke admin api credential: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrAdminAPICredential
	}
	return nil
}

func (repository *CustomerRepository) ResolveAdminAPIToken(ctx context.Context, token string, now time.Time) (AdminActor, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || !strings.HasPrefix(token, "adm_") {
		return AdminActor{}, ErrAdminAPICredential
	}
	now = now.UTC()
	var credentialID, keyRole, credentialScope, operatorUsername, operatorRole string
	var operatorEnabled bool
	err := repository.database.pool.QueryRow(ctx, `
		SELECT credential.id, credential.role, credential.scope, credential.operator_username,
			COALESCE(operator.role, ''), COALESCE(operator.enabled, FALSE)
		FROM admin_api_credentials AS credential
		LEFT JOIN admin_operators AS operator ON operator.username = credential.operator_username
		WHERE credential.token_sha256 = $1
			AND credential.revoked_at IS NULL
			AND credential.expires_at > $2`, customerTokenDigest(token), now).Scan(
		&credentialID, &keyRole, &credentialScope, &operatorUsername, &operatorRole, &operatorEnabled,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminActor{}, ErrAdminAPICredential
	}
	if err != nil {
		return AdminActor{}, fmt.Errorf("resolve admin api token: %w", err)
	}
	operatorUsername = strings.ToLower(strings.TrimSpace(operatorUsername))
	if !operatorEnabled || operatorUsername == "" || adminRoleRank(operatorRole) == 0 {
		return AdminActor{}, ErrAdminForbidden
	}
	credentialScope = strings.ToLower(strings.TrimSpace(credentialScope))
	effectiveRole := lowerAdminRole(keyRole, operatorRole)
	if effectiveRole == "" || (credentialScope != adminCredentialScopeAdmin && credentialScope != adminCredentialScopeSupplier) {
		return AdminActor{}, ErrAdminForbidden
	}
	if credentialScope == adminCredentialScopeSupplier && effectiveRole != adminRoleViewer && effectiveRole != adminRoleOperator {
		return AdminActor{}, ErrAdminForbidden
	}
	if _, err := repository.database.pool.Exec(ctx, `UPDATE admin_api_credentials SET last_used_at = $2 WHERE id = $1`, credentialID, now); err != nil {
		return AdminActor{}, fmt.Errorf("touch admin api credential: %w", err)
	}
	return AdminActor{Username: operatorUsername, Role: effectiveRole, Scope: credentialScope}, nil
}

func lowerAdminRole(first, second string) string {
	first = strings.ToLower(strings.TrimSpace(first))
	second = strings.ToLower(strings.TrimSpace(second))
	firstRank := adminRoleRank(first)
	secondRank := adminRoleRank(second)
	if firstRank == 0 || secondRank == 0 {
		return ""
	}
	if firstRank <= secondRank {
		return first
	}
	return second
}

func newAdminAPIToken() (string, error) {
	payload := make([]byte, 32)
	if _, err := rand.Read(payload); err != nil {
		return "", fmt.Errorf("generate admin api token: %w", err)
	}
	return "adm_" + base64.RawURLEncoding.EncodeToString(payload), nil
}

func adminAPITokenFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	token := strings.TrimSpace(r.Header.Get("X-Admin-Token"))
	if token == "" {
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			token = strings.TrimSpace(auth[7:])
		}
	}
	if !strings.HasPrefix(token, "adm_") {
		return ""
	}
	return token
}
