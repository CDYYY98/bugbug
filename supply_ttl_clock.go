package main

import (
	"strings"
	"time"
)

const (
	team1hProductCode      = "team_1h"
	team1hCommercialTTL    = time.Hour
	team1hCommercialSlack  = 15 * time.Minute
	autoReplenishOpenCeiling = 100 * 365 * 24 * time.Hour
)

func isTeam1hProduct(productCode string) bool {
	return strings.EqualFold(strings.TrimSpace(productCode), team1hProductCode)
}

func shelfCommercialTTL(productCode string) time.Duration {
	if isTeam1hProduct(productCode) {
		return team1hCommercialTTL
	}
	return 0
}

// pinWorkspaceServiceExpiry is the first-pin clock for a new workspace.
// Existing anchors are never rewritten; callers must still ON CONFLICT DO NOTHING.
// team_1h is first pin + 1h so a Team ActiveUntil form value cannot pin a month-long shelf.
func pinWorkspaceServiceExpiry(productCode string, serviceExpiresAt, now time.Time) time.Time {
	expiresAt := serviceExpiresAt.UTC()
	if !isTeam1hProduct(productCode) {
		return expiresAt
	}
	maxExp := now.UTC().Add(team1hCommercialTTL)
	if expiresAt.After(maxExp) {
		return maxExp
	}
	return expiresAt
}

func autoReplenishCommercialCeilingLimit(productCode string, now time.Time) time.Time {
	ttl := shelfCommercialTTL(productCode)
	if ttl <= 0 {
		return now.UTC().Add(autoReplenishOpenCeiling)
	}
	return now.UTC().Add(ttl + team1hCommercialSlack)
}

// autoReplenishFreshCeiling picks the fresh-window ceiling.
// When commercial-band stock exists (clamped team_1h), use that band so leftover
// long-TTL units cannot hide the current 1h wave. When only leftovers remain,
// fall back to the global max so they can still drain.
func autoReplenishFreshCeiling(maxAll, maxCommercial *time.Time) *time.Time {
	if maxCommercial != nil && !maxCommercial.IsZero() {
		return maxCommercial
	}
	return maxAll
}

func autoReplenishFreshAfter(ceiling *time.Time, windowMinutes int) *time.Time {
	if ceiling == nil || ceiling.IsZero() {
		return nil
	}
	if windowMinutes < 1 {
		windowMinutes = 20
	}
	floor := ceiling.UTC().Add(-time.Duration(windowMinutes) * time.Minute)
	return &floor
}

// shelfDepartureAt is display-only. Purchase still keys on expiry bucket_start.
// Clamped team_1h stock: 发车 = floor10(expires - 1h).
// Leftover long-TTL or unknown SKU: 发车 = floor10(earliest effective_from).
func shelfDepartureAt(productCode string, minExpires, minEffective time.Time) time.Time {
	ttl := shelfCommercialTTL(productCode)
	if ttl > 0 && !minExpires.IsZero() && !minEffective.IsZero() {
		span := minExpires.Sub(minEffective)
		if span >= ttl-team1hCommercialSlack && span <= ttl+team1hCommercialSlack {
			return expiryBucketStart(minExpires.Add(-ttl))
		}
	}
	if !minEffective.IsZero() {
		return expiryBucketStart(minEffective)
	}
	if !minExpires.IsZero() {
		return expiryBucketStart(minExpires)
	}
	return time.Time{}
}
