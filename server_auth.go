package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type serverBasicAuth struct {
	username     string
	passwordHash []byte
	customers    *CustomerRepository
	mu           sync.Mutex
}

func loadServerBasicAuth() (*serverBasicAuth, error) {
	username := strings.TrimSpace(os.Getenv("CODEXFLOW_ADMIN_USERNAME"))
	passwordHash := strings.TrimSpace(os.Getenv("CODEXFLOW_ADMIN_PASSWORD_HASH"))
	if username == "" && passwordHash == "" {
		return nil, nil
	}
	if username == "" || passwordHash == "" {
		return nil, errors.New("CODEXFLOW_ADMIN_USERNAME and CODEXFLOW_ADMIN_PASSWORD_HASH must be set together")
	}
	if _, err := bcrypt.Cost([]byte(passwordHash)); err != nil {
		return nil, errors.New("CODEXFLOW_ADMIN_PASSWORD_HASH is not a valid bcrypt hash")
	}
	return &serverBasicAuth{username: username, passwordHash: []byte(passwordHash)}, nil
}

func (auth *serverBasicAuth) withCustomers(customers *CustomerRepository) {
	if auth == nil {
		return
	}
	auth.mu.Lock()
	auth.customers = customers
	auth.mu.Unlock()
}

func (auth *serverBasicAuth) authorize(request *http.Request) bool {
	if auth == nil {
		return true
	}
	username, password, ok := request.BasicAuth()
	if !ok {
		return false
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return false
	}
	// Bootstrap env operator always accepted.
	passwordMatches := bcrypt.CompareHashAndPassword(auth.passwordHash, []byte(password)) == nil
	usernameMatches := subtle.ConstantTimeCompare([]byte(username), []byte(auth.username)) == 1
	if passwordMatches && usernameMatches {
		return true
	}
	auth.mu.Lock()
	customers := auth.customers
	auth.mu.Unlock()
	if customers == nil || customers.database == nil || customers.database.pool == nil {
		return false
	}
	var hash string
	var enabled bool
	err := customers.database.pool.QueryRow(request.Context(), `
		SELECT password_hash, enabled FROM admin_operators WHERE username = $1`, strings.ToLower(username)).Scan(&hash, &enabled)
	if err != nil || !enabled || strings.TrimSpace(hash) == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

func (auth *serverBasicAuth) authorizeAdminAPI(request *http.Request) bool {
	if auth == nil {
		return true
	}
	if adminAPITokenFromRequest(request) != "" {
		actor, ok := auth.tokenActor(request)
		return ok && actor.Username != "" && actor.Scope == adminCredentialScopeAdmin
	}
	return auth.authorize(request)
}

func (auth *serverBasicAuth) tokenActor(request *http.Request) (AdminActor, bool) {
	if auth == nil {
		return AdminActor{}, false
	}
	token := adminAPITokenFromRequest(request)
	if token == "" {
		return AdminActor{}, false
	}
	auth.mu.Lock()
	customers := auth.customers
	auth.mu.Unlock()
	if customers == nil {
		return AdminActor{}, false
	}
	actor, err := customers.ResolveAdminAPIToken(request.Context(), token, time.Now())
	return actor, err == nil
}

func (auth *serverBasicAuth) usernameFrom(request *http.Request) string {
	if auth == nil {
		return "dev"
	}
	if actor, ok := auth.tokenActor(request); ok {
		return actor.Username
	}
	username, _, ok := request.BasicAuth()
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(username))
}

func (auth *serverBasicAuth) actorFrom(request *http.Request) (AdminActor, bool) {
	if auth == nil {
		return AdminActor{Username: "dev", Role: adminRoleAdmin, Scope: adminCredentialScopeAdmin}, true
	}
	if actor, ok := auth.tokenActor(request); ok {
		return actor, true
	}
	username := auth.usernameFrom(request)
	if username == "" {
		return AdminActor{}, false
	}
	auth.mu.Lock()
	customers := auth.customers
	auth.mu.Unlock()
	if customers == nil {
		return AdminActor{Username: username, Role: adminRoleAdmin, Scope: adminCredentialScopeAdmin}, true
	}
	actor, err := customers.ResolveAdminActor(request.Context(), username)
	return actor, err == nil
}

func (auth *serverBasicAuth) bootstrapOperator(ctx context.Context, customers *CustomerRepository) {
	if auth == nil || customers == nil {
		return
	}
	_ = customers.EnsureAdminOperator(ctx, auth.username, adminRoleAdmin, string(auth.passwordHash), true)
}
