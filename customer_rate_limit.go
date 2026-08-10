package main

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	customerAPIWindow     = time.Minute
	customerAPILimit      = 300
	customerOTPSendWindow = time.Minute
	customerOTPSendLimit  = 30
)

type customerAPILimiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
}

func newCustomerAPILimiter() *customerAPILimiter {
	return &customerAPILimiter{attempts: make(map[string][]time.Time)}
}

func (limiter *customerAPILimiter) allow(key string, now time.Time) (bool, time.Duration) {
	return limiter.allowLimit(key, now, customerAPIWindow, customerAPILimit)
}

func (limiter *customerAPILimiter) allowOTPSend(ip string, now time.Time) (bool, time.Duration) {
	return limiter.allowLimit("otp-send:"+ip, now, customerOTPSendWindow, customerOTPSendLimit)
}

func (limiter *customerAPILimiter) allowLimit(key string, now time.Time, window time.Duration, limit int) (bool, time.Duration) {
	if limiter == nil || key == "" {
		return true, 0
	}
	cutoff := now.Add(-window)
	limiter.mu.Lock()
	defer limiter.mu.Unlock()

	for mapKey, timestamps := range limiter.attempts {
		kept := timestamps[:0]
		for _, timestamp := range timestamps {
			if timestamp.After(cutoff) {
				kept = append(kept, timestamp)
			}
		}
		if len(kept) == 0 {
			delete(limiter.attempts, mapKey)
			continue
		}
		limiter.attempts[mapKey] = kept
	}

	timestamps := limiter.attempts[key]
	if len(timestamps) >= limit {
		retry := window - now.Sub(timestamps[0])
		if retry < time.Second {
			retry = time.Second
		}
		return false, retry
	}
	limiter.attempts[key] = append(timestamps, now)
	return true, 0
}

func customerAPILimitKey(r *http.Request, principal CustomerPrincipal) string {
	if principal.OrganizationID != "" {
		return "org:" + principal.OrganizationID
	}
	if token := customerAPITokenFromRequest(r); token != "" {
		return "token:" + customerTokenDigest(token)[:16]
	}
	return "ip:" + customerRegistrationClient(r)
}

func shouldRateLimitCustomerPath(path string) bool {
	return strings.HasPrefix(path, "/api/customer/")
}
