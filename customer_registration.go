package main

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	customerRegistrationWindow = 15 * time.Minute
	customerRegistrationLimit  = 5
)

type customerRegistrationRequest struct {
	Account              string `json:"account"`
	Password             string `json:"password"`
	PasswordConfirmation string `json:"password_confirmation"`
}

type customerRegistrationLimiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
}

func newCustomerRegistrationLimiter() *customerRegistrationLimiter {
	return &customerRegistrationLimiter{attempts: make(map[string][]time.Time)}
}

func (limiter *customerRegistrationLimiter) allow(client string, now time.Time) bool {
	if limiter == nil {
		return false
	}
	cutoff := now.Add(-customerRegistrationWindow)
	limiter.mu.Lock()
	defer limiter.mu.Unlock()

	for key, timestamps := range limiter.attempts {
		kept := timestamps[:0]
		for _, timestamp := range timestamps {
			if timestamp.After(cutoff) {
				kept = append(kept, timestamp)
			}
		}
		if len(kept) == 0 {
			delete(limiter.attempts, key)
			continue
		}
		limiter.attempts[key] = kept
	}

	timestamps := limiter.attempts[client]
	if len(timestamps) >= customerRegistrationLimit {
		return false
	}
	limiter.attempts[client] = append(timestamps, now)
	return true
}

func customerRegistrationClient(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get("X-Real-IP")); value != "" {
		return value
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (s *Server) customerRegister(w http.ResponseWriter, r *http.Request) {
	if !s.requireCustomerRepository(w) {
		return
	}
	if s.registrationLimiter == nil || !s.registrationLimiter.allow(customerRegistrationClient(r), time.Now()) {
		w.Header().Set("Retry-After", "900")
		writeError(w, errors.New("注册尝试过于频繁，请稍后再试"), http.StatusTooManyRequests)
		return
	}
	request, ok := decodeCustomerJSON[customerRegistrationRequest](w, r)
	if !ok {
		return
	}
	if request.Password != request.PasswordConfirmation {
		writeError(w, errors.New("两次输入的密码不一致"), http.StatusBadRequest)
		return
	}
	account, err := normalizeCustomerLogin(request.Account)
	if err != nil {
		writeError(w, errors.New("账号格式无效"), http.StatusBadRequest)
		return
	}
	principal, err := s.customers.CreateCustomer(r.Context(), CreateCustomerInput{
		OrganizationName: account + " 的组织",
		Login:            account,
		Email:            account + "@customer.invalid",
		DisplayName:      account,
		Password:         request.Password,
	}, time.Now())
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			writeError(w, errors.New("该账号已注册，请直接登录"), http.StatusConflict)
			return
		}
		writeError(w, errors.New("注册信息无效"), http.StatusBadRequest)
		return
	}
	token, err := s.customers.CreateSession(r.Context(), principal, time.Now())
	if err != nil {
		writeError(w, errors.New("无法创建登录会话"), http.StatusServiceUnavailable)
		return
	}
	setCustomerSessionCookie(w, token, customerSessionLifetime)
	writeJSON(w, map[string]any{"customer": principal}, http.StatusCreated)
}
