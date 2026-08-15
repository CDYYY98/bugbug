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
	// Soft ceiling only — registration is gated by invite (+ optional email OTP), not IP throttling.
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
		failure := classifyCustomerOTPSendError(err)
		writeFieldError(w, errors.New(failure.Message), failure.Status, failure.Code, failure.Field)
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
		writeFieldError(w, errors.New("两次输入的密码不一致，请重新确认"), http.StatusBadRequest, "customer_password_mismatch", "password_confirmation")
		return
	}
	username := strings.TrimSpace(request.Username)
	if username == "" {
		username = strings.TrimSpace(request.Account)
	}
	principal, err := s.customers.RegisterWithEmailOTP(r.Context(), request.Email, username, request.Password, request.VerifyCode, request.InviteCode, customerRegistrationClient(r), time.Now())
	if err != nil {
		failure := classifyCustomerRegisterError(err)
		writeFieldError(w, errors.New(failure.Message), failure.Status, failure.Code, failure.Field)
		return
	}
	token, err := s.customers.CreateSession(r.Context(), principal, time.Now())
	if err != nil {
		writeError(w, errors.New("无法创建登录会话"), http.StatusServiceUnavailable)
		return
	}
	setCustomerSessionCookie(w, token, customerSessionLifetime)
	writeJSON(w, map[string]any{"customer": principal, "session": token}, http.StatusCreated)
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
		writeFieldError(w, errors.New("两次输入的密码不一致，请重新确认"), http.StatusBadRequest, "customer_password_mismatch", "password_confirmation")
		return
	}
	principal, token, err := s.customers.ResetPasswordWithEmailOTP(r.Context(), request.Email, request.Password, request.VerifyCode, time.Now())
	if err != nil {
		failure := classifyCustomerResetError(err)
		writeFieldError(w, errors.New(failure.Message), failure.Status, failure.Code, failure.Field)
		return
	}
	setCustomerSessionCookie(w, token, customerSessionLifetime)
	writeJSON(w, map[string]any{"customer": principal, "session": token}, http.StatusOK)
}

type customerAuthFailure struct {
	Message string
	Status  int
	Code    string
	Field   string
}

func classifyCustomerRegisterError(err error) customerAuthFailure {
	switch {
	case errors.Is(err, ErrCustomerLoginLength):
		return customerAuthFailure{"用户名须为 3–64 个字符，请改短或补全", http.StatusBadRequest, "customer_username_length", "username"}
	case errors.Is(err, ErrCustomerLoginChars):
		return customerAuthFailure{"用户名只能用英文字母、数字和 ._-，不能用中文、空格或其他符号。例如 tian-tian", http.StatusBadRequest, "customer_username_chars", "username"}
	case errors.Is(err, ErrCustomerEmailInvalid):
		return customerAuthFailure{"邮箱格式不正确，请填写有效邮箱，例如 name@example.com", http.StatusBadRequest, "customer_email_invalid", "email"}
	case errors.Is(err, ErrWeakPassword):
		return customerAuthFailure{"密码必须为 8–72 个 UTF-8 字节，不要求字符组合", http.StatusBadRequest, "customer_password_invalid", "password"}
	case errors.Is(err, ErrEmailOTPExhausted):
		return customerAuthFailure{"验证码错误次数过多，请重新发送后再试", http.StatusBadRequest, "customer_otp_exhausted", "verify_code"}
	case errors.Is(err, ErrEmailOTPInvalid):
		return customerAuthFailure{"验证码错误或已过期，请重新发送后再填写", http.StatusBadRequest, "customer_otp_invalid", "verify_code"}
	case errors.Is(err, ErrAgentInviteRequired):
		return customerAuthFailure{"请填写邀请码后再注册", http.StatusBadRequest, "customer_invite_required", "invite_code"}
	case errors.Is(err, ErrAgentInviteInvalid):
		return customerAuthFailure{"邀请码无效或不存在，请向邀请人核对后再试", http.StatusBadRequest, "customer_invite_invalid", "invite_code"}
	case errors.Is(err, ErrAgentInviteRateUnset):
		return customerAuthFailure{"该邀请码未配置费率，请联系邀请人", http.StatusBadRequest, "customer_invite_rate_unset", "invite_code"}
	case errors.Is(err, ErrAgentRateInvalid), errors.Is(err, ErrAgentTierInvalid):
		return customerAuthFailure{"邀请码费率档不合法，请联系邀请人更换邀请码", http.StatusBadRequest, "customer_invite_rate_invalid", "invite_code"}
	case errors.Is(err, ErrAgentForbidden):
		return customerAuthFailure{"上级当前不可开户，请联系邀请人", http.StatusBadRequest, "customer_invite_forbidden", "invite_code"}
	case errors.Is(err, errCustomerUsernameTaken):
		return customerAuthFailure{"该用户名已被注册，请换一个或直接登录", http.StatusConflict, "customer_username_taken", "username"}
	case errors.Is(err, errCustomerEmailTaken):
		return customerAuthFailure{"该邮箱已注册，请直接登录或使用找回密码", http.StatusConflict, "customer_email_taken", "email"}
	case errors.Is(err, errCustomerAlreadyRegistered), err != nil && strings.Contains(err.Error(), "duplicate key"):
		return customerAuthFailure{"该邮箱或用户名已注册，请直接登录", http.StatusConflict, "customer_already_registered", "username"}
	default:
		return customerAuthFailure{"注册失败，请检查用户名、邮箱、邀请码和验证码后重试", http.StatusBadRequest, "customer_register_failed", ""}
	}
}

func classifyCustomerLoginError(err error) customerAuthFailure {
	switch {
	case errors.Is(err, ErrCustomerAccountRequired):
		return customerAuthFailure{"请填写邮箱或用户名", http.StatusBadRequest, "customer_account_required", "account"}
	case errors.Is(err, ErrCustomerPasswordRequired):
		return customerAuthFailure{"请填写密码", http.StatusBadRequest, "customer_password_required", "password"}
	case errors.Is(err, ErrCustomerLoginLength):
		return customerAuthFailure{"用户名须为 3–64 个字符；若用邮箱登录请填写完整邮箱", http.StatusBadRequest, "customer_account_length", "account"}
	case errors.Is(err, ErrCustomerLoginChars):
		return customerAuthFailure{"用户名只能用英文字母、数字和 ._-，不能用中文。邮箱登录请填写完整邮箱", http.StatusBadRequest, "customer_account_chars", "account"}
	case errors.Is(err, ErrCustomerEmailInvalid):
		return customerAuthFailure{"邮箱格式不正确，请填写有效邮箱或用户名", http.StatusBadRequest, "customer_account_email_invalid", "account"}
	case errors.Is(err, ErrCustomerCredentials):
		return customerAuthFailure{"邮箱/用户名或密码错误", http.StatusUnauthorized, "customer_credentials_invalid", "password"}
	default:
		return customerAuthFailure{"登录服务暂不可用，请稍后再试", http.StatusServiceUnavailable, "customer_login_unavailable", ""}
	}
}

func classifyCustomerResetError(err error) customerAuthFailure {
	switch {
	case errors.Is(err, ErrCustomerEmailInvalid):
		return customerAuthFailure{"邮箱格式不正确，请填写注册时使用的邮箱", http.StatusBadRequest, "customer_email_invalid", "email"}
	case errors.Is(err, ErrWeakPassword):
		return customerAuthFailure{"新密码必须为 8–72 个 UTF-8 字节，不要求字符组合", http.StatusBadRequest, "customer_password_invalid", "password"}
	case errors.Is(err, ErrEmailOTPExhausted):
		return customerAuthFailure{"验证码错误次数过多，请重新发送后再试", http.StatusBadRequest, "customer_otp_exhausted", "verify_code"}
	case errors.Is(err, ErrEmailOTPInvalid):
		return customerAuthFailure{"验证码错误或已过期，请重新发送后再填写", http.StatusBadRequest, "customer_otp_invalid", "verify_code"}
	default:
		return customerAuthFailure{"无法重置密码，请确认邮箱和验证码后重试", http.StatusBadRequest, "customer_reset_failed", ""}
	}
}

func classifyCustomerOTPSendError(err error) customerAuthFailure {
	switch {
	case errors.Is(err, ErrCustomerEmailInvalid):
		return customerAuthFailure{"邮箱格式不正确，请填写有效邮箱后再发送", http.StatusBadRequest, "customer_email_invalid", "email"}
	case errors.Is(err, ErrEmailOTPInvalid):
		return customerAuthFailure{"验证码场景无效，请从页面重新发送", http.StatusBadRequest, "customer_otp_scene_invalid", "email"}
	case err != nil && strings.Contains(err.Error(), "smtp"):
		return customerAuthFailure{"邮件服务暂不可用，请稍后再试或联系运营", http.StatusBadRequest, "customer_otp_mail_unavailable", "email"}
	default:
		return customerAuthFailure{"无法发送验证码，请确认邮箱后重试", http.StatusBadRequest, "customer_otp_send_failed", "email"}
	}
}
