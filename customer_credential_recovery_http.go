package main

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Server) customerListCredentialRecoveries(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerRecoveryToken(w, r)
	if !ok {
		return
	}
	limit := customerRecoveryDefaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > customerRecoveryMaxLimit {
			writeFieldError(w, errors.New("limit must be between 1 and 100"), http.StatusBadRequest, "recovery_query_invalid", "limit")
			return
		}
		limit = parsed
	}
	page, err := s.customers.ListCredentialRecoveries(
		r.Context(), principal,
		r.URL.Query().Get("state"), r.URL.Query().Get("before_id"),
		limit, time.Now().UTC(),
	)
	if err != nil {
		writeCustomerRecoveryError(w, err)
		return
	}
	setCustomerRecoveryResponseHeaders(w)
	writeJSON(w, page, http.StatusOK)
}

func (s *Server) customerClaimCredentialRecovery(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerRecoveryToken(w, r)
	if !ok {
		return
	}
	ticket := strings.TrimSpace(r.Header.Get("X-Recovery-Ticket"))
	if ticket == "" {
		writeFieldError(w, errors.New("X-Recovery-Ticket is required"), http.StatusBadRequest, "recovery_ticket_required", "X-Recovery-Ticket")
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" {
		writeFieldError(w, errors.New("Idempotency-Key is required"), http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key")
		return
	}
	claim, err := s.customers.ClaimCredentialRecovery(
		r.Context(), principal, r.PathValue("id"),
		ticket, idempotencyKey,
		time.Now().UTC(),
	)
	if err != nil {
		writeCustomerRecoveryError(w, err)
		return
	}
	setCustomerRecoveryResponseHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+claim.Filename+"\"")
	w.Header().Set("X-Recovery-ID", claim.RecoveryID)
	w.Header().Set("X-Credential-Version", strconv.FormatInt(claim.CredentialVersion, 10))
	w.Header().Set("X-Content-SHA256", claim.ContentSHA256)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(claim.Payload)
}

func (s *Server) requireCustomerRecoveryToken(w http.ResponseWriter, r *http.Request) (CustomerPrincipal, bool) {
	if !s.requireCustomerRepository(w) {
		return CustomerPrincipal{}, false
	}
	token := customerAPITokenFromRequest(r)
	if token == "" {
		writeErrorContract(w, errors.New("customer API token is required"), http.StatusUnauthorized, "unauthorized", "", nil)
		return CustomerPrincipal{}, false
	}
	principal, err := s.customers.PrincipalFromAPIToken(r.Context(), token, time.Now())
	if err != nil {
		if errors.Is(err, ErrCustomerUnauthenticated) {
			writeErrorContract(w, errors.New("customer API token is invalid or expired"), http.StatusUnauthorized, "unauthorized", "", nil)
			return CustomerPrincipal{}, false
		}
		writeErrorContract(w, errors.New("recovery credential store is temporarily unavailable"), http.StatusServiceUnavailable, "recovery_store_unavailable", "", nil)
		return CustomerPrincipal{}, false
	}
	return principal, true
}

func setCustomerRecoveryResponseHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Vary", "Cookie, Authorization, X-Customer-Token")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func writeCustomerRecoveryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrCustomerRecoveryNotFound):
		writeErrorContract(w, errors.New("recovery not found"), http.StatusNotFound, "recovery_not_found", "", nil)
	case errors.Is(err, ErrCustomerRecoveryCursor):
		writeFieldError(w, errors.New("before_id is invalid"), http.StatusBadRequest, "recovery_query_invalid", "before_id")
	case errors.Is(err, ErrCustomerRecoveryState):
		writeFieldError(w, errors.New("state is invalid"), http.StatusBadRequest, "recovery_query_invalid", "state")
	case errors.Is(err, ErrCustomerRecoveryIdempotency):
		writeFieldError(w, errors.New("Idempotency-Key must contain 8 to 256 characters"), http.StatusBadRequest, "idempotency_key_invalid", "Idempotency-Key")
	case errors.Is(err, ErrCustomerRecoveryIdempotencyConflict):
		writeErrorContract(w, errors.New("Idempotency-Key was already used for another recovery"), http.StatusConflict, "idempotency_conflict", "", nil)
	case errors.Is(err, ErrCustomerRecoveryTicket), errors.Is(err, ErrCustomerRecoveryTicketExpired):
		writeErrorContract(w, errors.New("recovery ticket is invalid or already consumed"), http.StatusConflict, "recovery_ticket_invalid", "", nil)
	case errors.Is(err, ErrCustomerRecoveryExpired), errors.Is(err, ErrCustomerRecoveryAlreadyClaimed),
		errors.Is(err, ErrCustomerRecoverySuperseded), errors.Is(err, ErrCustomerRecoveryNotClaimable):
		writeErrorContract(w, errors.New("recovery is not claimable"), http.StatusConflict, "recovery_not_claimable", "", nil)
	case errors.Is(err, ErrCustomerRecoveryPayload):
		writeErrorContract(w, errors.New("recovery payload failed identity or fingerprint validation"), http.StatusUnprocessableEntity, "recovery_payload_invalid", "", nil)
	default:
		writeErrorContract(w, errors.New("recovery credential store is temporarily unavailable"), http.StatusServiceUnavailable, "recovery_store_unavailable", "", nil)
	}
}
