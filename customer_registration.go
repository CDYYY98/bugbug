package main

import (
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Soft ceiling only — registration is gated by email OTP, not IP throttling.
	customerRegistrationWindow = time.Minute
	customerRegistrationLimit  = 120
)

type customerRegistrationRequest struct {
	Email                string `json:"email"`
	Username             string `json:"username"`
	Account              string `json:"account"`
	Password             string `json:"password"`
	PasswordConfirmation string `json:"password_confirmation"`
	VerifyCode           string `json:"verify_code"`
	InviteCode           string `json:"invite_code"`
}

type customerSendVerifyCodeRequest struct {
	Email string `json:"email"`
	Scene string `json:"scene"`
}

type customerResetPasswordRequest struct {
	Email                string `json:"email"`
	Password             string `json:"password"`
	PasswordConfirmation string `json:"password_confirmation"`
	VerifyCode           string `json:"verify_code"`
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
	if trustProxyHeaders() {
		if value := strings.TrimSpace(r.Header.Get("X-Real-IP")); value != "" {
			return value
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func trustProxyHeaders() bool {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_TRUST_PROXY"))
	return value == "1" || strings.EqualFold(value, "true")
}

func (s *Server) customerSendVerifyCode(w http.ResponseWriter, r *http.Request) {
	if !s.requireCustomerRepository(w) {
		return
	}
	if s.apiLimiter != nil {
		if ok, retry := s.apiLimiter.allowOTPSend(customerRegistrationClient(r), time.Now()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			writeError(w, errors.New("发送过于频繁，请稍后再试"), http.StatusTooManyRequests)
			return
		}
	}
	request, ok := decodeCustomerJSON[customerSendVerifyCodeRequest](w, r)
	if !ok {
		return
	}
	scene := strings.TrimSpace(request.Scene)
	if scene == "" {
		scene = "register"
	}
	retryAfter, err := s.customers.SendEmailOTP(r.Context(), request.Email, scene, time.Now(), s.mailer)
	if errors.Is(err, ErrEmailOTPRateLimited) {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeError(w, errors.New("发送过于频繁，请稍后再试"), http.StatusTooManyRequests)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法发送验证码"), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "retry_after_seconds": retryAfter}, http.StatusOK)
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
	username := strings.TrimSpace(request.Username)
	if username == "" {
		username = strings.TrimSpace(request.Account)
	}
	principal, err := s.customers.RegisterWithEmailOTP(r.Context(), request.Email, username, request.Password, request.VerifyCode, request.InviteCode, customerRegistrationClient(r), time.Now())
	if errors.Is(err, ErrEmailOTPInvalid) || errors.Is(err, ErrEmailOTPExhausted) {
		writeError(w, errors.New("验证码无效或已失效"), http.StatusBadRequest)
		return
	}
	if errors.Is(err, ErrAgentInviteRequired) || errors.Is(err, ErrAgentInviteInvalid) || errors.Is(err, ErrAgentInviteRateUnset) || errors.Is(err, ErrAgentRateInvalid) || errors.Is(err, ErrAgentTierInvalid) || errors.Is(err, ErrAgentForbidden) {
		writeError(w, errors.New("邀请码无效、上级不可开户或未配置合法费率档"), http.StatusBadRequest)
		return
	}
	if errors.Is(err, ErrWeakPassword) {
		writeError(w, errors.New("密码必须为 8–72 个 UTF-8 字节，不要求字符组合"), http.StatusBadRequest)
		return
	}
	if errors.Is(err, errCustomerAlreadyRegistered) || (err != nil && strings.Contains(err.Error(), "duplicate key")) {
		writeError(w, errors.New("该邮箱或用户名已注册，请直接登录"), http.StatusConflict)
		return
	}
	if err != nil {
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

func (s *Server) customerResetPassword(w http.ResponseWriter, r *http.Request) {
	if !s.requireCustomerRepository(w) {
		return
	}
	request, ok := decodeCustomerJSON[customerResetPasswordRequest](w, r)
	if !ok {
		return
	}
	if request.Password != request.PasswordConfirmation {
		writeError(w, errors.New("两次输入的密码不一致"), http.StatusBadRequest)
		return
	}
	principal, token, err := s.customers.ResetPasswordWithEmailOTP(r.Context(), request.Email, request.Password, request.VerifyCode, time.Now())
	if errors.Is(err, ErrEmailOTPInvalid) || errors.Is(err, ErrEmailOTPExhausted) {
		writeError(w, errors.New("验证码无效或已失效"), http.StatusBadRequest)
		return
	}
	if errors.Is(err, ErrWeakPassword) {
		writeError(w, errors.New("密码必须为 8–72 个 UTF-8 字节，不要求字符组合"), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法重置密码"), http.StatusBadRequest)
		return
	}
	setCustomerSessionCookie(w, token, customerSessionLifetime)
	writeJSON(w, map[string]any{"customer": principal}, http.StatusOK)
}
