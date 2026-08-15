package main

import (
	"sync"
	"time"
)

const (
	workerBreakerTripAfter = 5
	workerBreakerOpenFor   = 2 * time.Minute
)

type workerBreaker struct {
	name      string
	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

func newWorkerBreaker(name string) *workerBreaker {
	return &workerBreaker{name: name}
}

func (breaker *workerBreaker) allow() bool {
	if breaker == nil {
		return true
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	return time.Now().Before(breaker.openUntil) == false
}

func (breaker *workerBreaker) success() {
	if breaker == nil {
		return
	}
	breaker.mu.Lock()
	breaker.failures = 0
	breaker.openUntil = time.Time{}
	breaker.mu.Unlock()
}

func (breaker *workerBreaker) failure() {
	if breaker == nil {
		return
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	breaker.failures++
	if breaker.failures >= workerBreakerTripAfter {
		breaker.openUntil = time.Now().Add(workerBreakerOpenFor)
		breaker.failures = 0
	}
}

func (breaker *workerBreaker) open() bool {
	if breaker == nil {
		return false
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	return time.Now().Before(breaker.openUntil)
}

var (
	cpaTTLDeleteBreaker     = newWorkerBreaker("cpa_ttl_delete")
	hubWorkspaceProbeBreaker = newWorkerBreaker("hub_workspace_probe")
	credentialRepushBreaker = newWorkerBreaker("credential_repush")
	hubStatusBreaker        = newWorkerBreaker("hub_status")
	commerceOutboxBreaker   = newWorkerBreaker("commerce_outbox")
)

func workerBreakerOpenNames() []string {
	open := make([]string, 0, 5)
	for _, breaker := range []*workerBreaker{
		cpaTTLDeleteBreaker, hubWorkspaceProbeBreaker, credentialRepushBreaker, hubStatusBreaker, commerceOutboxBreaker,
	} {
		if breaker.open() {
			open = append(open, breaker.name)
		}
	}
	return open
}
